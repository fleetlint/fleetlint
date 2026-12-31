package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/fleetlint/fleetlint/internal/catalog"
	"github.com/fleetlint/fleetlint/internal/config"
	"github.com/fleetlint/fleetlint/internal/engine"
	"github.com/fleetlint/fleetlint/internal/facts"
	"github.com/fleetlint/fleetlint/internal/forge"
	"github.com/fleetlint/fleetlint/internal/model"
	"github.com/fleetlint/fleetlint/internal/onboard"
	"github.com/fleetlint/fleetlint/internal/repo"
)

func initCmd(g *globals, code *int) *cobra.Command {
	var preset string
	var tier int
	var force, pr bool
	var ff forgeFlags
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Write a .fleetlint.yaml with the detected tier, subprojects, stacks and artifacts",
		Long: `init detects the repository's tier, visibility, container, subprojects, stacks
and published artifacts and writes them as keys into .fleetlint.yaml.

Running it again is safe: a file that already lists everything detected is left
as it is. When something is missing, such as a subproject added since, init names
it, changes nothing and exits 2. In a subproject's directory init writes the
nested file of that subproject. --force writes the file anew; overrides, rules
and exceptions added by hand are lost.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := ff.client()
			if err != nil {
				return err
			}
			return runInit(cmd, g, code, initOptions{preset: preset, presetSet: cmd.Flags().Changed("preset"), tier: tier, force: force, pr: pr, forge: c})
		},
	}
	addForgeFlags(cmd, &ff)
	cmd.Flags().StringVar(&preset, "preset", "recommended", "preset to extend: minimal, recommended")
	cmd.Flags().IntVar(&tier, "tier", 0, "pin the tier (1 production or public, 2 a tool you rely on, 3 experiment); default: keep auto-detection")
	cmd.Flags().BoolVar(&force, "force", false, "write an existing .fleetlint.yaml anew, dropping what was added by hand")
	cmd.Flags().BoolVar(&pr, "pr", false, "commit the config on a branch and open a pull request with the report (a token for the forge, or gh, tea or glab)")
	return cmd
}

// forgeVisibility asks the forge whether the repository is public when
// nothing local says so. It returns "" when there is nothing to ask or the
// forge does not answer; the reason goes to stderr.
func forgeVisibility(cmd *cobra.Command, c forge.Client, r *repo.Repo, f facts.Facts) facts.Visibility {
	vis, host, err := lookupVisibility(cmd.Context(), c, r, f)
	kind := c.KindOf(r.RemoteURL(), f.Forge)
	switch {
	case errors.Is(err, forge.ErrUnknownHost):
		fmt.Fprintf(cmd.ErrOrStderr(), "visibility: %s was not asked; left undetected (%s to let fleetlint ask it, or pin facts.visibility)\n", host, forge.NameHint(kind, host)) //nolint:errcheck // a note on stderr
	case errors.Is(err, forge.ErrNotFound):
		fmt.Fprintf(cmd.ErrOrStderr(), "visibility: %s does not show this repository without a token; left undetected (set %s, or pin facts.visibility)\n", host, forge.TokenVar(kind)) //nolint:errcheck // a note on stderr
	case err != nil:
		fmt.Fprintf(cmd.ErrOrStderr(), "visibility: lookup on %s failed (%v); left undetected\n", host, err) //nolint:errcheck // a note on stderr
	}
	return vis
}

// lookupVisibility asks the forge of the repository's remote whether it is
// public. It returns "" and no error when there is nothing to ask.
func lookupVisibility(ctx context.Context, c forge.Client, r *repo.Repo, f facts.Facts) (facts.Visibility, string, error) {
	if f.Visibility != facts.VisibilityUnknown {
		return "", "", nil
	}
	remote := r.RemoteURL() //nolint:contextcheck // git lookups run under the repository's own bounded context
	public, asked, host, err := c.RemoteVisibility(ctx, c.KindOf(remote, f.Forge), remote)
	switch {
	case !asked:
		return "", "", nil
	case err != nil:
		return "", host, err
	case public:
		return facts.VisibilityPublic, host, nil
	}
	return facts.VisibilityPrivate, host, nil
}

// initEntry is one entry init writes under scopes: a directory with what
// detection finds in it. Path "." is the root.
type initEntry struct {
	path   string
	stacks []string
	// taskRunner is the one in use, set only when the directory has several
	// and the file therefore has a choice to record.
	taskRunner string
	// tier is set when the directory's differs from the repository's.
	tier int
	// own marks a directory with its own file: that one holds its settings,
	// and the entry lists the path alone.
	own bool
}

// initEntries is the root, then each subproject, as detected.
func initEntries(r *repo.Repo, run *engine.Run) ([]initEntry, error) {
	out := make([]initEntry, 0, len(run.Scopes))
	for _, s := range run.Scopes {
		dir, e := r, initEntry{path: ".", stacks: s.Facts.Stacks}
		if s.Path != "" {
			if e.path = s.Path; r.Has(s.Path + "/" + config.FileName) {
				out = append(out, initEntry{path: s.Path, own: true})
				continue
			}
			if s.Facts.Tier != run.Facts.Tier {
				e.tier = s.Facts.Tier
			}
			var err error
			if dir, err = r.Scoped(s.Path); err != nil {
				return nil, err
			}
		}
		if len(dir.RunnersFound()) > 1 {
			e.taskRunner = s.Facts.TaskRunner.Kind
		}
		out = append(out, e)
	}
	return out, nil
}

// renderInit writes the decisions a run goes by as keys. What only describes
// the repository (forge, layout, CI) is left to `fleetlint facts`: a copy in
// the file would go stale.
func renderInit(f facts.Facts, preset string, entries []initEntry) string {
	var b strings.Builder
	b.WriteString("# .fleetlint.yaml: https://fleetlint.org/configuration/\n")
	b.WriteString("version: 1\n")
	fmt.Fprintf(&b, "extends:\n  - fleetlint:%s\n", preset)
	fmt.Fprintf(&b, "facts:\n  tier: %d   # 1 production or public, 2 a tool you rely on, 3 an experiment\n", f.Tier)
	if f.Visibility != facts.VisibilityUnknown {
		fmt.Fprintf(&b, "  visibility: %s\n", f.Visibility)
	}
	if f.Container != facts.ContainerNone {
		fmt.Fprintf(&b, "  container: %s\n", f.Container)
	}
	writeArtifacts(&b, f.Artifacts)
	writeScopes(&b, entries)
	return b.String()
}

// writeArtifacts lists what the release publishes under facts.artifacts,
// so the file says what the release rules check. Nothing detected writes no
// key: an empty list would say nothing is ever published.
func writeArtifacts(b *strings.Builder, found []facts.Artifact) {
	if len(found) == 0 {
		return
	}
	b.WriteString("  artifacts:   # what the release publishes\n")
	for _, a := range found {
		fmt.Fprintf(b, "    - kind: %s\n", a.Kind)
		if a.Name != "" {
			fmt.Fprintf(b, "      name: %s\n", yamlScalar(a.Name))
		}
		if len(a.Workflows) > 0 {
			fmt.Fprintf(b, "      workflows: [%s]\n", yamlScalars(a.Workflows))
		}
	}
}

// writeScopes lists the root and each subproject with its stacks under
// scopes, so the file says which stack rules apply where. A root with
// nothing to pin is left out; subprojects are listed even then.
func writeScopes(b *strings.Builder, entries []initEntry) {
	header := "scopes:   # each directory is checked as a project of the stacks listed\n"
	for _, e := range entries {
		if e.path == "." && len(e.stacks) == 0 && e.taskRunner == "" {
			continue
		}
		b.WriteString(header)
		header = ""
		fmt.Fprintf(b, "  - path: %s\n", yamlScalar(e.path))
		if len(e.stacks) > 0 {
			fmt.Fprintf(b, "    stacks: [%s]\n", strings.Join(e.stacks, ", "))
		}
		if e.taskRunner != "" {
			fmt.Fprintf(b, "    taskrunner: %s\n", e.taskRunner)
		}
		if e.tier != 0 {
			fmt.Fprintf(b, "    facts: {tier: %d}\n", e.tier)
		}
	}
}

// notListed says what init would write that the existing file does not
// state. Only additions count: the file may pin what detection misses, and
// its tier, preset and policy are its own unless a flag asks for another.
func notListed(eff *config.Effective, o initOptions, f facts.Facts, entries []initEntry) []string {
	var out []string
	have := eff.File.Facts
	switch {
	case have.Tier == 0:
		out = append(out, fmt.Sprintf("facts.tier: %d (%s)", f.Tier, f.TierSource()))
	case o.tier != 0 && o.tier != have.Tier:
		out = append(out, fmt.Sprintf("facts.tier: %d (the file says %d)", o.tier, have.Tier))
	}
	if o.presetSet && !slices.Contains(eff.File.Extends, "fleetlint:"+o.preset) {
		out = append(out, "extends: fleetlint:"+o.preset)
	}
	if f.Visibility != facts.VisibilityUnknown && have.Visibility != string(f.Visibility) {
		out = append(out, "facts.visibility: "+string(f.Visibility))
	}
	if f.Container != facts.ContainerNone && have.Container == "" {
		out = append(out, "facts.container: "+f.Container)
	}
	pinned := eff.RepoFacts().Artifacts
	if pinned == nil {
		pinned = &[]facts.Artifact{}
	}
	if have.Artifacts == nil || len(*pinned) > 0 {
		for _, a := range engine.UnlistedArtifacts(*pinned, f.Artifacts) {
			out = append(out, "facts.artifacts: "+a)
		}
	}
	return append(out, scopesNotListed(eff, entries)...)
}

func scopesNotListed(eff *config.Effective, entries []initEntry) []string {
	listed := map[string]config.Scope{".": eff.Root}
	if eff.File.Scopes != nil {
		for _, sc := range *eff.File.Scopes {
			listed[path.Clean(sc.Path)] = sc
		}
	}
	off := eff.File.Scopes != nil && len(*eff.File.Scopes) == 0 // on purpose
	var out []string
	for _, e := range entries {
		sc, ok := listed[e.path]
		if !ok {
			if !off && !e.own { // its own file declares the directory
				out = append(out, fmt.Sprintf("scopes: %s [%s]", e.path, strings.Join(e.stacks, ", ")))
			}
			continue
		}
		out = append(out, e.notIn(sc)...)
	}
	return out
}

// notIn says what the entry has that the listed scope does not state.
func (e initEntry) notIn(sc config.Scope) []string {
	var out []string
	for _, s := range e.stacks {
		if !slices.Contains(sc.Stacks, s) {
			out = append(out, fmt.Sprintf("scopes: %s: stack %s", e.path, s))
		}
	}
	if e.taskRunner != "" && sc.TaskRunner == "" {
		out = append(out, fmt.Sprintf("scopes: %s: taskrunner %s (one of several)", e.path, e.taskRunner))
	}
	return out
}

// yamlString quotes a value as a YAML double-quoted scalar (JSON is one),
// so an image reference with `${{ }}` or a path with odd characters stays
// one value.
func yamlString(s string) string {
	b, _ := json.Marshal(s) //nolint:errchkjson // a string always marshals
	return string(b)
}

// plainScalar is a value YAML reads as the same string unquoted: no quotes,
// no indicator characters, nothing a 1.1 reader takes for a bool or null.
var plainScalar = regexp.MustCompile(`^[A-Za-z0-9._/][A-Za-z0-9._/-]*$`)

var yamlWords = regexp.MustCompile(`^(?i:true|false|yes|no|on|off|null|y|n)$`)

func yamlScalar(p string) string {
	if plainScalar.MatchString(p) && !yamlWords.MatchString(p) {
		return p
	}
	return yamlString(p)
}

func yamlScalars(items []string) string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = yamlScalar(it)
	}
	return strings.Join(out, ", ")
}

func writeFacts(w io.Writer, run *engine.Run) error {
	name, f := run.Reported()
	rows := make([][3]string, 0, 12+len(run.Scopes))
	rows = append(rows, [][3]string{
		{"fact", "value", "source"},
		{"name", name, ""},
		{"stacks", strings.Join(f.Stacks, ", "), string(f.Sources["stacks"])},
		{"forge", f.Forge + hostSuffix(f.ForgeHost), string(f.Sources["forge"])},
		{"visibility", string(f.Visibility), string(f.Sources["visibility"])},
		{"container", f.Container, string(f.Sources["container"])},
		{"tier", fmt.Sprint(f.Tier), f.TierSource()},
		{"layout", f.Layout, string(f.Sources["layout"])},
		{"ci", orNone(strings.Join(f.CI, ", ")), "detected"},
		{"release", releaseText(f), "detected"},
		{"artifacts", artifactsText(f), string(f.Sources["artifacts"])},
		{"taskrunner", f.TaskRunner.Kind + targetsText(f.TaskRunner.Targets), string(f.Sources["taskrunner"])},
		{"hooks", orNone(strings.Join(f.Hooks, ", ")), "detected"},
		{"owner", orNone(f.Owner), f.OwnerFrom},
	}...)
	scopeSource := "detected"
	if run.Config != nil && run.Config.File.Scopes != nil {
		scopeSource = "configured"
	}
	for _, s := range run.Scopes[1:] {
		if run.Project != "" {
			break // the facts above are one subproject's
		}
		rows = append(rows, [3]string{"scope", s.Path + " stacks=" + strings.Join(s.Facts.Stacks, ","), scopeSource})
	}
	for _, r := range rows {
		if _, err := fmt.Fprintf(w, "%-12s %-40s %s\n", r[0], r[1], r[2]); err != nil {
			return err
		}
	}
	return nil
}

func artifactsText(f facts.Facts) string {
	if len(f.Artifacts) == 0 {
		return "none detected"
	}
	parts := make([]string, 0, len(f.Artifacts))
	for _, a := range f.Artifacts {
		p := a.String()
		if len(a.Workflows) > 0 {
			p += " (" + strings.Join(a.Workflows, ", ") + ")"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, ", ")
}

func releaseText(f facts.Facts) string {
	if !f.Release.Exists {
		return "none detected"
	}
	s := strings.Join(f.Release.Mechanisms, ", ")
	if f.Release.LatestTag != "" {
		s += " latest=" + f.Release.LatestTag
	}
	return s
}

func targetsText(t []string) string {
	if len(t) == 0 {
		return ""
	}
	return " (" + strings.Join(t, ", ") + ")"
}

func hostSuffix(h string) string {
	if h == "" {
		return ""
	}
	return " (" + h + ")"
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func writeRule(w io.Writer, r model.Rule) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s\n", r.ID, r.Title)
	fmt.Fprintf(&b, "severity: %s   kind: %s   tiers: %s   stacks: %s   source: %s   label: %s\n",
		r.Severity, r.Kind, orAll(r.Tiers), orAny(r.Stacks), r.Source, r.Label)
	if r.SelectedBy != "" {
		fmt.Fprintf(&b, "selected by: %s\n", r.SelectedBy)
	}
	b.WriteString("\n")
	if policy := policyLine(r); policy != "" {
		fmt.Fprintf(&b, "Policy\n  %s\n\n", policy)
	}
	fmt.Fprintf(&b, "Requirement\n  %s\n\n", strings.TrimSpace(r.Requirement))
	if r.Rationale != "" {
		fmt.Fprintf(&b, "Why\n  %s\n\n", strings.TrimSpace(r.Rationale))
	}
	if r.When != "" {
		fmt.Fprintf(&b, "Applies when\n  %s\n\n", r.When)
	}
	if r.Expr != "" {
		fmt.Fprintf(&b, "Check\n  %s\n\n", strings.TrimSpace(r.Expr))
	}
	fmt.Fprintf(&b, "Fix\n  %s\n", r.Fix.Human)
	if r.Fix.Agent != "" {
		fmt.Fprintf(&b, "\nAgent instruction\n  %s\n", r.Fix.Agent)
	}
	if len(r.Refs) > 0 {
		b.WriteString("\nSources\n")
		for _, ref := range r.Refs {
			fmt.Fprintf(&b, "  %s\n", ref)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// policyLine describes the organization constraints on a rule, or "".
func policyLine(r model.Rule) string {
	var parts []string
	if r.Locked {
		parts = append(parts, "locked by "+r.PolicySource()+": cannot be disabled or lowered below "+r.Floor().String())
	} else if r.MinSeverity != "" {
		parts = append(parts, "severity floor "+r.MinSeverity+" set by "+r.PolicySource())
	}
	if !r.ExceptionsAllowed() {
		parts = append(parts, "exceptions are not permitted")
	}
	return strings.Join(parts, "; ")
}

func orAll(t []int) string {
	if len(t) == 0 {
		return "all"
	}
	return strings.Trim(strings.Join(strings.Fields(fmt.Sprint(t)), ","), "[]")
}

func orAny(s []string) string {
	if len(s) == 0 {
		return "any"
	}
	return strings.Join(s, ",")
}

type initOptions struct {
	preset    string
	presetSet bool
	tier      int
	force, pr bool
	forge     forge.Client
}

func runInit(cmd *cobra.Command, g *globals, code *int, o initOptions) error {
	if o.tier < 0 || o.tier > 3 {
		return &configError{errors.New("--tier must be 1, 2 or 3")}
	}
	if root, sub, ok := enclosingRepo(g.path); ok {
		return initSubproject(cmd, g, code, o, root, sub)
	}
	r, eff, err := load(cmd.Context(), g)
	if err != nil {
		return err
	}
	if _, err := (catalog.Loader{}).Load("fleetlint:" + o.preset); err != nil {
		return &configError{err}
	}
	found := facts.Discover(r, facts.Overrides{StackDefs: eff.Stacks})
	visibility := string(forgeVisibility(cmd, o.forge, r, found))
	if visibility == "" && found.Visibility == facts.VisibilityUnknown {
		visibility = eff.File.Facts.Visibility // nobody else knows: keep what the file says
	}
	// Write what the repository itself says, not what the file being
	// replaced pinned: with --force the old file's pins would otherwise be
	// copied. Detection runs under the tier and visibility the file will set.
	det := *eff
	det.File.Facts = config.FactOverrides{Tier: o.tier, Visibility: visibility}
	det.File.Scopes, det.Root = nil, config.Scope{}
	run, err := engine.Evaluate(cmd.Context(), r, &det)
	if err != nil {
		return err
	}
	entries, err := initEntries(r, run)
	if err != nil {
		return err
	}
	if eff.Exists && !o.force {
		return keepConfig(cmd, code, r, eff, o, run.Facts, entries)
	}
	content := renderInit(run.Facts, o.preset, entries)
	tierSource := run.Facts.TierSource()
	target := filepath.Join(r.Root, config.FileName)
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil { //nolint:gosec // a config file must be readable by other tools
		return err
	}
	// Report the state under the configuration just written, not the defaults.
	if run, err = reevaluate(cmd.Context(), r); err != nil {
		return err
	}
	c := model.Summarize(run.Results)
	if _, err = fmt.Fprintf(cmd.OutOrStdout(), "wrote %s\n\n%s\n%scurrent state with this config: %d passed, %d warnings, %d errors. Run `fleetlint` to see them.\n",
		config.FileName, content, tierNote(run.Facts.Tier, tierSource), c.Pass, c.Warnings, c.Errors); err != nil {
		return err
	}
	*code = ExitOK
	if !o.pr {
		return nil
	}
	return openOnboarding(cmd, r, run, o)
}

// tierNote says how an inferred tier came about, since it decides how much
// is asked for; a tier the user named needs no explanation.
func tierNote(tier int, source string) string {
	if source == string(facts.SourceConfigured) {
		return ""
	}
	return fmt.Sprintf("tier: %d (%s); change it in the file when that is wrong.\n", tier, source)
}

// enclosingRepo finds the git repository dir is a subdirectory of, and the
// path to it from there; ok is false when dir is a repository itself or in none.
func enclosingRepo(dir string) (root, sub string, ok bool) {
	abs, err := filepath.Abs(dir)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		return "", "", false
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return "", "", false
	}
	for at := abs; ; at = filepath.Dir(at) {
		if _, err := os.Stat(filepath.Join(at, ".git")); err == nil {
			rel, err := filepath.Rel(at, abs)
			return at, filepath.ToSlash(rel), err == nil && at != abs
		}
		if at == filepath.Dir(at) {
			return "", "", false
		}
	}
}

// initSubproject writes the nested configuration of a subproject: its tier
// and stacks, as far as the root file does not set them. Presets and rules
// stay in the root file, which has to exist. The file itself declares the
// directory a subproject.
func initSubproject(cmd *cobra.Command, g *globals, code *int, o initOptions, root, sub string) error {
	if o.pr || o.presetSet {
		return &configError{fmt.Errorf("%s is a directory of %s: --pr and --preset apply to the whole repository; run init there", sub, root)}
	}
	at := *g
	at.path = root
	r, eff, err := load(cmd.Context(), &at)
	if err != nil {
		return err
	}
	if !eff.Exists {
		return &configError{fmt.Errorf("%s is a directory of %s, which has no %s yet: run `fleetlint init` there first, it finds the subprojects", sub, root, config.FileName)}
	}
	sc, f, ok, err := engine.Subproject(r, eff, sub)
	if err != nil {
		return err
	}
	if !ok {
		return &configError{fmt.Errorf("a file in %s would not be read: subprojects are turned off (scopes: []), or it is a hidden, test, example or build directory. List it under scopes in %s first", sub, eff.Path)}
	}
	if o.tier != 0 && sc.Facts.Tier != 0 {
		return &configError{fmt.Errorf("the tier of %s is set under scopes in %s: change it there", sub, eff.Path)}
	}
	name := sub + "/" + config.FileName
	*code = ExitOK
	if !o.force {
		have, err := eff.LoadNested(r.Root, sub, time.Now())
		if have != nil || err != nil {
			return keepNested(cmd, name, o.tier, have, err)
		}
	}
	if o.tier != 0 {
		f.Tier = o.tier
	}
	content := renderNested(f, sc)
	if err := os.WriteFile(filepath.Join(r.Root, filepath.FromSlash(name)), []byte(content), 0o644); err != nil { //nolint:gosec // a config file must be readable by other tools
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "wrote %s\n\n%s\nIt adds to %s, which sets the presets and rules; overrides and exceptions for this directory go here.\n", name, content, eff.Path)
	return err
}

// keepNested leaves an existing nested file alone; it is an error when the
// file does not load or a tier was asked for that it does not set.
func keepNested(cmd *cobra.Command, name string, tier int, have *config.Nested, err error) error {
	if err != nil {
		return &configError{fmt.Errorf("%w\nFix it, or use --force to write the file anew", err)}
	}
	if tier != 0 && tier != have.Facts.Tier {
		return &configError{fmt.Errorf("%s already exists and does not list:\n  - facts.tier: %d\nAdd it, or use --force to write the file anew (what was added by hand is lost)", name, tier)}
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s already exists; left as it is\n", name)
	return err
}

// renderNested leaves out what the root file's entry sets: one setting has
// one place.
func renderNested(f facts.Facts, sc config.Scope) string {
	var b strings.Builder
	if sc.Facts.Tier == 0 {
		fmt.Fprintf(&b, "  tier: %d   # 1 production or public, 2 a tool you rely on, 3 an experiment\n", f.Tier)
	}
	if len(sc.Stacks) == 0 && len(f.Stacks) > 0 {
		fmt.Fprintf(&b, "  stacks: [%s]\n", strings.Join(f.Stacks, ", "))
	}
	head := "# .fleetlint.yaml: https://fleetlint.org/configuration/#nested-configuration\nversion: 1\n"
	if b.Len() > 0 {
		head += "facts:\n"
	}
	return head + b.String()
}

// keepConfig leaves an existing configuration alone: it succeeds when the
// file already lists everything detected, and is an error naming what is
// missing otherwise.
func keepConfig(cmd *cobra.Command, code *int, r *repo.Repo, eff *config.Effective, o initOptions, f facts.Facts, entries []initEntry) error {
	name := filepath.Base(eff.Path)
	if missing := notListed(eff, o, f, entries); len(missing) > 0 {
		return &configError{fmt.Errorf("%s already exists and does not list:\n  - %s\nAdd what should be checked, or use --force to write the file anew (what was added by hand is lost)", name, strings.Join(missing, "\n  - "))}
	}
	*code = ExitOK
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s already lists everything detected; left as it is\n", name); err != nil {
		return err
	}
	if !o.pr || slices.Contains(r.Tracked(), name) {
		return nil
	}
	run, err := reevaluate(cmd.Context(), r)
	if err != nil {
		return err
	}
	return openOnboarding(cmd, r, run, o)
}

func openOnboarding(cmd *cobra.Command, r *repo.Repo, run *engine.Run, o initOptions) error {
	err := onboard.Open(cmd.Context(), cmd.OutOrStdout(), r, run, Version, o.forge)
	if errors.Is(err, onboard.ErrNotReady) {
		return &configError{err}
	}
	return err
}

func reevaluate(ctx context.Context, r *repo.Repo) (*engine.Run, error) {
	eff, err := config.Load(r.Root, config.Options{Loader: catalog.RemoteLoader(ctx)})
	if err != nil {
		return nil, &configError{err}
	}
	return engine.Evaluate(ctx, r, eff)
}
