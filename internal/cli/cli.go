// Package cli wires the commands. It owns exit codes and flags; everything
// else is delegated so the commands stay thin and testable.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"

	"github.com/spf13/cobra"

	"github.com/fleetlint/fleetlint/internal/catalog"
	"github.com/fleetlint/fleetlint/internal/config"
	"github.com/fleetlint/fleetlint/internal/docs"
	"github.com/fleetlint/fleetlint/internal/engine"
	"github.com/fleetlint/fleetlint/internal/fixplan"
	"github.com/fleetlint/fleetlint/internal/fleet"
	"github.com/fleetlint/fleetlint/internal/model"
	"github.com/fleetlint/fleetlint/internal/repo"
	"github.com/fleetlint/fleetlint/internal/report"
	_ "github.com/fleetlint/fleetlint/internal/rules/builtin" // register Go rules
)

// Exit codes. Documented in the README and the CLI reference (exitCodes); scripts depend on them.
const (
	ExitOK       = 0
	ExitFindings = 1
	ExitConfig   = 2
	ExitInternal = 3
)

// Version is set by the build (ldflags). A `go install` binary has no ldflags,
// so it falls back to the module version Go recorded; "dev" for a source checkout.
var Version = "dev"

func init() {
	if Version != "dev" {
		return
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		Version = bi.Main.Version
	}
}

type globals struct {
	path string
	// dir is where path lies inside the repository, set by load; "" when
	// path is the repository itself.
	dir     string
	format  string
	failOn  string
	color   bool
	verbose bool
	deep    bool
	require []string
	// stderr receives warnings, such as deprecated configuration.
	stderr io.Writer
}

// Run executes the CLI and returns the process exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	g := &globals{stderr: stderr}
	var code int
	root := newRoot(g, &code, stdout, stderr) //nolint:contextcheck // cobra hands the context from ExecuteContext to each command via cmd.Context()
	root.SetArgs(withDefaultCommand(root, args))
	if err := root.ExecuteContext(ctx); err != nil {
		return classify(err), err
	}
	return code, nil
}

// newRoot is the command tree; `fleetlint docs` documents a fresh one.
func newRoot(g *globals, code *int, stdout, stderr io.Writer) *cobra.Command {
	root := &cobra.Command{
		Use:           "fleetlint",
		Short:         "Policy for a fleet of repositories",
		Long:          "fleetlint checks how a repository is set up (hooks, task runner, lint config, CI, release) against a catalog of rules, and tells you how to fix the gaps.",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       Version + "\ncatalog " + catalog.ModuleVersion() + " (" + catalog.ModulePath + ")",
	}
	root.Flags().Bool("version", false, "print the version") // explicit so cobra does not claim -v
	root.PersistentFlags().StringVarP(&g.path, "path", "C", ".", "repository, or a directory in it")
	root.PersistentFlags().StringArrayVar(&g.require, "require", nil, "catalog that must be part of the effective config (name, ref or ref#sha256-<digest>); repeatable; exit 2 when missing")
	root.PersistentFlags().BoolVar(&g.color, "color", isTerminal(stdout), "colored output")
	_ = root.PersistentFlags().SetAnnotation("color", docs.DefaultAnnotation, []string{"on when stdout is a terminal and `NO_COLOR` is unset"})
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.AddCommand(checkCmd(g, code), factsCmd(g), explainCmd(g), hierarchyCmd(g), initCmd(g, code), fixCmd(g, code), fleetCmd(g, code), baselineCmd(g), catalogCmd(g), schemaCmd(), docsCmd(), versionCmd())
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return &configError{err} })
	usageErrors(root)
	return root
}

// usageErrors makes wrong arguments a configuration error, as an unknown
// flag is, rather than an internal one.
func usageErrors(cmd *cobra.Command) {
	if valid := cmd.Args; valid != nil {
		cmd.Args = func(c *cobra.Command, args []string) error {
			if err := valid(c, args); err != nil {
				return &configError{err}
			}
			return nil
		}
	}
	for _, sub := range cmd.Commands() {
		usageErrors(sub)
	}
}

func classify(err error) int {
	var ce *configError
	var scope *config.InvalidError
	if errors.As(err, &ce) || errors.As(err, &scope) {
		return ExitConfig
	}
	return ExitInternal
}

type configError struct{ err error }

func (e *configError) Error() string { return e.err.Error() }
func (e *configError) Unwrap() error { return e.err }

// load opens the repository g.path is or lies in, with its configuration:
// policy is resolved at the root, wherever the command was started.
func load(ctx context.Context, g *globals) (*repo.Repo, *config.Effective, error) {
	at := g.path
	if root, sub, ok := enclosingRepo(g.path); ok {
		at, g.dir = root, sub
	}
	r, err := repo.Open(ctx, at)
	if err != nil {
		return nil, nil, &configError{err}
	}
	if err := notACollection(r); err != nil {
		return nil, nil, err
	}
	eff, err := config.Load(r.Root, config.Options{Loader: catalog.RemoteLoader(ctx)})
	if err != nil {
		return nil, nil, &configError{err}
	}
	if err := eff.Requires(g.require); err != nil {
		return nil, nil, &configError{err}
	}
	for _, d := range eff.Deprecations {
		fmt.Fprintf(g.stderr, "fleetlint: %s: %s\n", config.FileName, d) //nolint:errcheck // a warning on stderr
	}
	return r, eff, nil
}

// noteDir says what a run started below the root reports on.
func noteDir(g *globals, r *repo.Repo, run *engine.Run) {
	if g.dir == "" {
		return
	}
	about := fmt.Sprintf("%s is not a subproject; this is about the whole repository %s", g.dir, r.Root)
	if run.Project != "" {
		about = fmt.Sprintf("this is about %s only, a subproject of %s", run.Project, r.Root)
	}
	fmt.Fprintf(g.stderr, "fleetlint: %s\n", about) //nolint:errcheck // a note on stderr
}

// notACollection refuses a directory without git that holds repositories:
// checked as one repository it would mix theirs together.
func notACollection(r *repo.Repo) error {
	if r.HasGit() {
		return nil
	}
	d, err := fleet.Discover(r.Root, fleet.DiscoverDepth, nil)
	if err != nil || len(d.Repos) == 0 {
		return nil //nolint:nilerr // an unreadable tree is checked as before
	}
	return &configError{fmt.Errorf("%s is not a git repository but holds %d repositories; check them with `fleetlint fleet --discover %s`, or one of them with `fleetlint -C <repository>`",
		r.Root, len(d.Repos), r.Root)}
}

func checkCmd(g *globals, code *int) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Evaluate the repository against its rules (default command)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, eff, err := load(cmd.Context(), g)
			if err != nil {
				return err
			}
			run, err := engine.EvaluateWith(cmd.Context(), r, eff, engine.Options{Deep: g.deep, Dir: g.dir})
			if err != nil {
				return err
			}
			noteDir(g, r, run)
			for _, n := range run.Notes {
				fmt.Fprintf(g.stderr, "fleetlint: %s: %s\n", config.FileName, n) //nolint:errcheck // a note on stderr
			}
			fixplan.MarkFixable(r, run, Version)
			if err = report.Write(cmd.OutOrStdout(), run, report.Format(g.format), report.Options{Color: g.color && g.format == "table", Verbose: g.verbose, Version: Version, Catalog: eff.Source.Describe(), Root: r.Root}); err != nil {
				return &configError{err}
			}
			*code = exitFor(run, g.failOn)
			return nil
		},
	}
	cmd.Flags().StringVarP(&g.format, "format", "f", "table", "output format: table, json, agent, sarif, markdown")
	cmd.Flags().StringVar(&g.failOn, "fail-on", "error", "lowest severity that fails the run: error, warning, info, never")
	cmd.Flags().BoolVarP(&g.verbose, "verbose", "v", false, "also list passing and not-applicable rules")
	cmd.Flags().BoolVar(&g.deep, "deep", false, "also run rules that execute repository code (make check); never used by hooks")
	return cmd
}

func exitFor(run *engine.Run, failOn string) int {
	c := model.Summarize(run.Results)
	if c.Error > 0 {
		return ExitFindings
	}
	switch failOn {
	case "never":
		return ExitOK
	case "info":
		if c.Fail > 0 {
			return ExitFindings
		}
	case "warning":
		if c.Errors+c.Warnings > 0 {
			return ExitFindings
		}
	default:
		if c.Errors > 0 {
			return ExitFindings
		}
	}
	return ExitOK
}

func factsCmd(g *globals) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "facts",
		Short: "Show what fleetlint discovered about the repository",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, eff, err := load(cmd.Context(), g)
			if err != nil {
				return err
			}
			run, err := engine.EvaluateWith(cmd.Context(), r, eff, engine.Options{Dir: g.dir})
			if err != nil {
				return err
			}
			noteDir(g, r, run)
			if asJSON {
				_, f := run.Reported()
				return writeJSON(cmd.OutOrStdout(), f)
			}
			return writeFacts(cmd.OutOrStdout(), run)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable output")
	return cmd
}

func explainCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "explain <rule-id>",
		Short: "Print a rule's requirement, rationale and fix",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, eff, err := load(cmd.Context(), g)
			if err != nil {
				return err
			}
			for _, rule := range eff.Rules {
				if rule.ID == args[0] {
					return writeRule(cmd.OutOrStdout(), rule)
				}
			}
			return &configError{fmt.Errorf("rule %q is not in the loaded catalogs (%s)", args[0], strings.Join(eff.File.Extends, ", "))}
		},
	}
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the fleetlint version and the catalog version built in",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "fleetlint version %s\n", cmd.Root().Version)
			return err
		},
	}
}

func catalogVersionCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the catalog version the repository runs with and the catalogs it loads",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, eff, err := load(cmd.Context(), g)
			if err != nil {
				return err
			}
			var b strings.Builder
			fmt.Fprintf(&b, "catalog %s", eff.Source.Describe())
			if eff.Source.Pinned {
				fmt.Fprintf(&b, " (built in: %s)", catalog.ModuleVersion())
			}
			b.WriteString("\n")
			for _, c := range eff.Catalogs {
				line := fmt.Sprintf("  %-28s %-10s %-7s", c.Ref, orNone(c.Metadata.Version), c.Label)
				if c.Digest != "" {
					line += " sha256-" + c.Digest[:min(12, len(c.Digest))]
				}
				b.WriteString(strings.TrimRight(line, " ") + "\n")
			}
			_, err = io.WriteString(cmd.OutOrStdout(), b.String())
			return err
		},
	}
}

func catalogCmd(g *globals) *cobra.Command {
	cmd := &cobra.Command{Use: "catalog", Short: "Inspect catalogs"}
	cmd.AddCommand(catalogVersionCmd(g))
	cmd.AddCommand(&cobra.Command{
		Use:   "digest <file>",
		Short: "Print the sha256 to pin a catalog with in extends",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := os.ReadFile(args[0])
			if err != nil {
				return &configError{err}
			}
			if _, err := catalog.Parse(b); err != nil {
				return &configError{err}
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "sha256-%s\n", catalog.Digest(b))
			return err
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "presets",
		Short: "List the catalogs built into this binary",
		RunE: func(cmd *cobra.Command, _ []string) error {
			for _, p := range catalog.Presets() {
				cats, err := catalog.Loader{}.Load("fleetlint:" + p)
				if err != nil {
					return err
				}
				own := cats[len(cats)-1]
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "fleetlint:%-14s %-8s %2d rules  includes: %-22s %s\n", p, own.Metadata.Version, len(own.Rules), orNone(strings.Join(own.Metadata.Includes, ",")), strings.TrimSpace(own.Metadata.Description)); err != nil {
					return err
				}
			}
			return nil
		},
	})
	return cmd
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0 && os.Getenv("NO_COLOR") == ""
}

// withDefaultCommand makes `fleetlint [flags]` behave as `fleetlint check [flags]`:
// if no argument names a command, "check" is inserted before the first
// non-flag position so persistent flags given earlier still apply.
func withDefaultCommand(root *cobra.Command, args []string) []string {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "--version" {
			return args
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		for _, c := range root.Commands() {
			if c.Name() == a || c.HasAlias(a) {
				return args
			}
		}
	}
	return append([]string{"check"}, args...)
}
