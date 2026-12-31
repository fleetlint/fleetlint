// Package compose serves the fix templates of a catalog and assembles the
// files that depend on the project: hook configuration, check and release
// workflows, task runner files, dev container and Renovate configuration,
// from a shared head, per-stack fragments and the nested projects.
package compose

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/fleetlint/fleetlint/internal/facts"
	"github.com/fleetlint/fleetlint/internal/fix"
	"github.com/fleetlint/fleetlint/internal/repo"
	"github.com/fleetlint/fleetlint/internal/stacks"
)

// The hook configuration and the check workflow are assembled from a shared
// head, one fragment per stack and (for the workflow) a shared tail, so a
// repository with a nested project of another stack gets both stacks in one
// file.
const (
	hooksTemplate   = "pre-commit-config.yaml"
	checkTemplate   = "check.yml"
	releaseTemplate = "release.yml"
)

// Templates serves templates/ of a catalog source and assembles the
// composed ones.
type Templates struct {
	FS fs.FS
	// Stacks say which feature or image gives a stack its environment; nil
	// is the legacy set.
	Stacks []stacks.Def
}

func (t Templates) stack(id string) (stacks.Def, bool) {
	defs := t.Stacks
	if defs == nil {
		defs = stacks.Legacy()
	}
	return stacks.Find(defs, id)
}

// Origins names the catalogs in front of the source whose files were read
// so far; none when the source's own templates served everything.
func (t Templates) Origins() []string {
	if o, ok := t.FS.(interface{ Served() []string }); ok {
		return o.Served()
	}
	return nil
}

// Template returns the content of a template by name, e.g. "editorconfig"
// or "go/pre-commit-config.yaml".
func (t Templates) Template(name string) ([]byte, error) {
	if body, ok, err := t.Compose(name, fix.Project{}); ok {
		return body, err
	}
	b, err := fs.ReadFile(t.FS, "templates/"+name)
	if err != nil {
		return nil, fmt.Errorf("no template %q in this catalog", name)
	}
	return b, nil
}

// composed splits "<stack>/<file>" for the assembled templates.
func composed(name string) (stack, file string, ok bool) {
	stack, file, found := strings.Cut(name, "/")
	return stack, file, found && (file == hooksTemplate || file == checkTemplate || file == releaseTemplate || file == devcontainerTemplate || file == renovateTemplate)
}

// Compose returns a template assembled for the project: its stacks, its
// task runner and where its targets run. ok is false for templates that are
// plain files; a nil body with ok means the project does not get the file.
func (t Templates) Compose(name string, p fix.Project) (body []byte, ok bool, err error) {
	if name == repo.RunnerFile(repo.RunnerMake) || name == repo.RunnerFile(repo.RunnerJust) || name == repo.RunnerFile(repo.RunnerTask) {
		body, err = t.composeRunner(name, p)
		return body, true, err
	}
	if name == scriptsTemplate {
		body, err = t.composeScripts(p)
		return body, true, err
	}
	stack, file, ok := composed(name)
	if !ok {
		return nil, false, nil
	}
	switch {
	case file == hooksTemplate:
		body, err = t.composeHooks(stack, p)
	case file == checkTemplate:
		body, err = t.composeCheck(stack, p)
	case file == releaseTemplate:
		body, err = t.composeRelease(stack, p)
	case file == renovateTemplate:
		body, err = t.composeRenovate(stack, p)
	case p.Container == facts.ContainerDevcontainer:
		body, err = t.composeDevcontainer(stack, p)
	default:
		// Only the dev container mode has a devcontainer.json.
		return nil, true, nil
	}
	return installRunning(body, p.Version), true, err
}

var installedRe = regexp.MustCompile(`(?m)^([ \t]*FLEETLINT_VERSION: )(v\d+\.\d+\.\d+)[ \t]*$`)

// installRunning makes a workflow install the running fleetlint when that is
// a release newer than the template's. A catalog can only name a release that
// was out before it, and that one may not know the stacks and keys of a
// configuration written today.
func installRunning(body []byte, version string) []byte {
	v := "v" + strings.TrimPrefix(version, "v")
	if !semver.IsValid(v) || semver.Prerelease(v) != "" || semver.Build(v) != "" {
		return body // a development build is nothing to download
	}
	return installedRe.ReplaceAllFunc(body, func(line []byte) []byte {
		m := installedRe.FindSubmatch(line)
		if semver.Compare(v, string(m[2])) <= 0 {
			return line
		}
		return append(append([]byte{}, m[1]...), v...)
	})
}

// runnerCmd is how the project invokes a target.
func runnerCmd(p fix.Project) string {
	if p.Runner == "" {
		return repo.RunnerCmd(repo.RunnerMake)
	}
	return repo.RunnerCmd(p.Runner)
}

// withRunner rewrites the `make <target>` invocations of a shared fragment
// for the project's task runner.
func withRunner(text string, p fix.Project) string {
	cmd := runnerCmd(p)
	if cmd == "make" {
		return text
	}
	for _, target := range []string{"check-fast", "check", "tools", "dist"} {
		text = strings.ReplaceAll(text, "make "+target, cmd+" "+target)
	}
	return text
}

// devImage is the image targets run in with `container: docker|podman`.
func (t Templates) devImage(stack string) string {
	if d, ok := t.stack(stack); ok && d.RunImage != "" {
		return d.RunImage
	}
	return devcontainerBase
}

// containerPrefix is the shell text that runs the command following it
// inside the project's container; pwd is how the runner file spells the
// working directory.
func containerPrefix(p fix.Project, pwd, image string) string {
	switch p.Container {
	case facts.ContainerDevcontainer:
		return "devcontainer up --workspace-folder . >/dev/null && devcontainer exec --workspace-folder . "
	case facts.ContainerDocker, facts.ContainerPodman:
		return fmt.Sprintf(`%s run --rm -v "%s":/work -w /work -e IN_CONTAINER=1 %s `, p.Container, pwd, image)
	}
	return ""
}

const switchComment = `# CONTAINER=1 runs every target in the container (%s); CONTAINER=0 runs it on this machine.
# Inside the container targets always run directly.`

func containerNeeds(p fix.Project) string {
	if p.Container == facts.ContainerDevcontainer {
		return "the dev container; needs Docker and the devcontainer CLI"
	}
	return "an image run with " + p.Container
}

// composeRunner returns the runner file for the project's kind, with the
// container switch when targets run in a container.
func (t Templates) composeRunner(file string, p fix.Project) ([]byte, error) {
	plain, err := t.runnerTemplate(file, p)
	if err != nil {
		return nil, err
	}
	inContainer := p.Container != "" && p.Container != facts.ContainerNone
	switch file {
	case repo.RunnerFile(repo.RunnerJust):
		return []byte(composeJustfile(plain, p, inContainer, t.devImage(p.Stack))), nil
	case repo.RunnerFile(repo.RunnerTask):
		return []byte(composeTaskfile(plain, p, inContainer, t.devImage(p.Stack))), nil
	}
	if !inContainer {
		return []byte(plain), nil
	}
	return composeMakefile(plain, p, t.devImage(p.Stack))
}

// runnerTemplate is the runner template with the commands of the project's
// stacks filled in. A repository without code has nothing to test or build:
// it gets the short form of templates/stackless/, when the catalog has one.
func (t Templates) runnerTemplate(file string, p fix.Project) (string, error) {
	if p.Read != nil && p.Stack == "" && len(p.Nested) == 0 {
		if short, err := t.fragment("stackless/" + file); err == nil {
			return short, nil
		}
	}
	plain, err := t.fragment(file)
	if err != nil {
		return "", err
	}
	return t.fillRecipes(file, plain, p)
}

var phonyRe = regexp.MustCompile(`(?m)^\.PHONY: (.*)$`)

// composeMakefile wraps the Makefile template's targets in the container
// switch: outside the container every target is forwarded into it.
func composeMakefile(plain string, p fix.Project, devImage string) ([]byte, error) {
	m := phonyRe.FindStringSubmatchIndex(plain)
	if m == nil {
		return nil, fmt.Errorf("the Makefile template has no .PHONY line to take the targets from")
	}
	var b strings.Builder
	b.WriteString(plain[:m[0]])
	fmt.Fprintf(&b, switchComment+"\nCONTAINER ?= 1\n", containerNeeds(p))
	if p.Container != facts.ContainerDevcontainer {
		fmt.Fprintf(&b, "DEV_IMAGE ?= %s\n", devImage)
	}
	fmt.Fprintf(&b, "TARGETS := %s\n\nifeq ($(CONTAINER)$(IN_CONTAINER),1)\n.PHONY: $(TARGETS)\n$(TARGETS):\n", plain[m[2]:m[3]])
	forward := "make $@ $(filter-out CONTAINER=%,$(MAKEOVERRIDES)) CONTAINER=0"
	if p.Container == facts.ContainerDevcontainer {
		b.WriteString("\t@devcontainer up --workspace-folder . >/dev/null\n\tdevcontainer exec --workspace-folder . " + forward + "\n")
	} else {
		b.WriteString("\t" + containerPrefix(p, "$(CURDIR)", "$(DEV_IMAGE)") + forward + "\n")
	}
	b.WriteString("else\n" + strings.TrimRight(plain[m[0]:], "\n") + "\nendif\n")
	return []byte(b.String()), nil
}

// composeJustfile fills the justfile template: without a container the
// recipes run their commands directly, with one each command is prefixed.
func composeJustfile(plain string, p fix.Project, inContainer bool, devImage string) string {
	if !inContainer {
		return strings.ReplaceAll(strings.ReplaceAll(plain, "%SWITCH%\n", ""), "%RUN%", "")
	}
	sw := fmt.Sprintf(switchComment, containerNeeds(p)) + "\n"
	// just does not interpolate inside string literals: the image is concatenated.
	prefix := "'" + containerPrefix(p, "$PWD", "' + dev_image + '") + "'"
	if p.Container != facts.ContainerDevcontainer {
		sw += fmt.Sprintf("dev_image := env_var_or_default(\"DEV_IMAGE\", \"%s\")\n", devImage)
	}
	sw += fmt.Sprintf("run := if env_var_or_default(\"IN_CONTAINER\", \"\") == \"1\" { \"\" } else if env_var_or_default(\"CONTAINER\", \"1\") == \"0\" { \"\" } else { %s }\n", prefix)
	return strings.ReplaceAll(strings.ReplaceAll(plain, "%SWITCH%\n", sw), "%RUN%", "{{run}}")
}

// composeTaskfile does the same for a Taskfile.
func composeTaskfile(plain string, p fix.Project, inContainer bool, devImage string) string {
	if !inContainer {
		return strings.ReplaceAll(strings.ReplaceAll(plain, "%SWITCH%\n", ""), "%RUN%", "")
	}
	sw := fmt.Sprintf(switchComment, containerNeeds(p)) + "\nvars:\n"
	image := "{{.DEV_IMAGE}}"
	if p.Container != facts.ContainerDevcontainer {
		sw += fmt.Sprintf("  DEV_IMAGE: '{{.DEV_IMAGE | default \"%s\"}}'\n", devImage)
	}
	sw += fmt.Sprintf("  RUN: '{{if or (eq (.IN_CONTAINER | default \"\") \"1\") (eq (.CONTAINER | default \"1\") \"0\")}}{{else}}%s{{end}}'\n",
		strings.ReplaceAll(containerPrefix(p, "$PWD", image), "'", "''"))
	return strings.ReplaceAll(strings.ReplaceAll(plain, "%SWITCH%\n", sw), "%RUN%", "{{.RUN}}")
}

func (t Templates) fragment(name string) (string, error) {
	b, err := fs.ReadFile(t.FS, "templates/"+name)
	if err != nil {
		return "", fmt.Errorf("no template %q in this catalog", name)
	}
	return string(b), nil
}

func (t Templates) composeHooks(stack string, p fix.Project) ([]byte, error) {
	nested := p.Nested
	head, err := t.fragment("pre-commit/head.yaml")
	if err != nil {
		return nil, err
	}
	head = withRunner(head, p)
	var b strings.Builder
	b.WriteString(strings.TrimRight(head, "\n") + "\n")
	if stack != "" {
		own, err := t.fragment("pre-commit/" + stack + ".yaml")
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "\n  # %s hooks\n%s", stack, own)
	}
	for _, n := range nested {
		block, err := t.fragment("pre-commit/" + n.Stack + ".yaml")
		if err != nil {
			return nil, err
		}
		if n.Path == "" {
			fmt.Fprintf(&b, "\n  # %s hooks\n%s", n.Stack, block)
			continue
		}
		fmt.Fprintf(&b, "\n  # %s hooks for %s/: run inside that directory, on its files only\n%s", n.Stack, n.Path, scopeHooks(block, n.Path))
	}
	return []byte(b.String()), nil
}

var (
	hookIDRe    = regexp.MustCompile(`^(\s+- id: )(\S+)(.*)$`)
	hookNameRe  = regexp.MustCompile(`^(\s+name: )(.*)$`)
	hookEntryRe = regexp.MustCompile(`^(\s+entry: )(.*)$`)
	hookFilesRe = regexp.MustCompile(`^(\s+files: )(.*)$`)
)

// scopeHooks rewrites a stack's hook block for a project in a subdirectory:
// unique ids, the directory in the name, commands run inside the directory
// with file arguments made relative to it, and only that directory's files.
func scopeHooks(block, dir string) string {
	slug := strings.ReplaceAll(dir, "/", "-")
	prefix := "^" + regexp.QuoteMeta(dir) + "/"
	var out, hook []string
	flush := func() {
		if len(hook) == 0 {
			return
		}
		hasFiles := false
		for _, l := range hook {
			hasFiles = hasFiles || hookFilesRe.MatchString(l)
		}
		if !hasFiles {
			indent := hook[0][:strings.Index(hook[0], "- id:")] + "  "
			hook = append(hook, indent+"files: "+prefix)
		}
		out = append(out, hook...)
		hook = nil
	}
	for _, line := range strings.Split(strings.TrimRight(block, "\n"), "\n") {
		switch {
		case hookIDRe.MatchString(line):
			flush()
			hook = append(hook, hookIDRe.ReplaceAllString(line, "${1}${2}-"+slug+"${3}"))
		case len(hook) == 0:
			out = append(out, line)
		case hookNameRe.MatchString(line):
			hook = append(hook, line+" ("+dir+")")
		case hookEntryRe.MatchString(line):
			m := hookEntryRe.FindStringSubmatch(line)
			hook = append(hook, fmt.Sprintf(`%sbash -c 'cd %s && %s "${@#%s/}"' --`, m[1], dir, m[2], dir))
		case hookFilesRe.MatchString(line):
			m := hookFilesRe.FindStringSubmatch(line)
			hook = append(hook, m[1]+prefix+strings.TrimPrefix(m[2], "^"))
		default:
			hook = append(hook, line)
		}
	}
	flush()
	return strings.Join(out, "\n") + "\n"
}

var versionFileRe = regexp.MustCompile(`(-version-file:\s*)(\S+)`)

// composeCheck assembles the check workflow. On the machine it sets up
// every toolchain; with a dev container it builds the container and runs
// the check in it; with docker or podman the job runs in the image.
func (t Templates) composeCheck(stack string, p fix.Project) ([]byte, error) {
	head, err := t.fragment("check/head.yml")
	if err != nil {
		return nil, err
	}
	switch p.Container {
	case facts.ContainerDevcontainer:
		inside, err := t.fragment("check/devcontainer.yml")
		return []byte(head + withRunner(inside, p)), err
	case facts.ContainerDocker, facts.ContainerPodman:
		head = strings.Replace(head, "    runs-on: ubuntu-latest\n",
			"    runs-on: ubuntu-latest\n    container: "+t.devImage(stack)+"   # the image the task runner uses locally\n    env:\n      IN_CONTAINER: \"1\"\n", 1)
	}
	var b strings.Builder
	b.WriteString(head)
	if p.Container == "" || p.Container == facts.ContainerNone {
		if err := t.writeToolchains(&b, stack, p); err != nil {
			return nil, err
		}
	}
	if p.Runner == repo.RunnerJust || p.Runner == repo.RunnerTask {
		setup, err := t.fragment("check/runner-" + p.Runner + ".yml")
		if err != nil {
			return nil, err
		}
		b.WriteString(setup)
	}
	if err := t.writeFragments(&b, p, "check/tools.yml", "check/tail.yml"); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

// writeFragments appends shared fragments, with `make` spelled for the
// project's task runner.
func (t Templates) writeFragments(b *strings.Builder, p fix.Project, names ...string) error {
	for _, name := range names {
		part, err := t.fragment(name)
		if err != nil {
			return err
		}
		b.WriteString(withRunner(part, p))
	}
	return nil
}

// goreleaserStacks release through GoReleaser; the others build with the
// task runner's dist target and sign, attest and publish step by step.
var goreleaserStacks = map[string]bool{"go": true, "rust": true}

// composeRelease assembles the tag-triggered release workflow: the
// toolchains of the check workflow, the same tools and check, then the
// stack's publisher. Releases build on the runner itself: with docker or
// podman the job runs in the image like the check does, with a dev
// container the targets run directly because the runner has no container CLI.
func (t Templates) composeRelease(stack string, p fix.Project) ([]byte, error) {
	head, err := t.fragment("release/head.yml")
	if err != nil {
		return nil, err
	}
	switch p.Container {
	case facts.ContainerDocker, facts.ContainerPodman:
		head = strings.Replace(head, "    runs-on: ubuntu-latest\n",
			"    runs-on: ubuntu-latest\n    container: "+t.devImage(stack)+"   # the image the task runner uses locally\n", 1)
		head = strings.Replace(head, "    env:\n", "    env:\n      IN_CONTAINER: \"1\"\n", 1)
	case facts.ContainerDevcontainer:
		head = strings.Replace(head, "    env:\n", "    env:\n      CONTAINER: \"0\"   # no dev container on the release runner: targets run on its toolchains\n", 1)
	}
	var b, tools strings.Builder
	b.WriteString(head)
	if err := t.writeToolchains(&tools, stack, p); err != nil {
		return nil, err
	}
	b.WriteString(withoutCache(tools.String()))
	if p.Runner == repo.RunnerJust || p.Runner == repo.RunnerTask {
		if err := t.writeFragments(&b, p, "check/runner-"+p.Runner+".yml"); err != nil {
			return nil, err
		}
	}
	publisher := "release/dist.yml"
	if goreleaserStacks[stack] {
		publisher = "release/goreleaser.yml"
	}
	parts := []string{"check/tools.yml", "release/verify.yml", publisher}
	if _, err := fs.Stat(t.FS, "templates/release/publish-"+stack+".yml"); err == nil {
		parts = append(parts, "release/publish-"+stack+".yml")
	}
	if err := t.writeFragments(&b, p, parts...); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

var (
	cacheStepRe = regexp.MustCompile(`(?m)^\s*- uses: Swatinem/rust-cache@.*\n`)
	cacheKeyRe  = regexp.MustCompile(`(?m)^(\s*)(cache|enable-cache|bundler-cache): \S+(.*)$`)
)

// withoutCache turns the toolchain caches off for a release: a cache a pull
// request could have written must not feed the artifacts that get signed.
func withoutCache(steps string) string {
	steps = cacheStepRe.ReplaceAllString(steps, "")
	return cacheKeyRe.ReplaceAllString(steps, "${1}${2}: false   # no cache in a release build")
}

// writeToolchains adds the setup steps of the root stack and of every
// nested stack that differs from it, then the install step of every project
// whose stack has one.
func (t Templates) writeToolchains(b *strings.Builder, stack string, p fix.Project) error {
	projects := p.Nested
	if stack != "" {
		projects = append([]fix.Nested{{Stack: stack}}, projects...)
	}
	seen := map[string]bool{}
	for _, n := range projects {
		if !seen[n.Stack] { // one toolchain per stack; the root's wins
			seen[n.Stack] = true
			part, err := t.fragment("check/" + n.Stack + ".yml")
			if err != nil {
				return err
			}
			if n.Path != "" {
				fmt.Fprintf(b, "      # toolchain for %s/\n", n.Path)
			}
			b.WriteString(resolveVersions(part, p, n.Path))
		}
		if err := t.writeInstall(b, p, n); err != nil {
			return err
		}
	}
	return nil
}

// writeInstall adds the step that installs a project's dependencies from
// its lockfile. A workspace member without a lockfile of its own is
// installed with the root.
func (t Templates) writeInstall(b *strings.Builder, p fix.Project, n fix.Nested) error {
	step, err := t.fragment("check/" + n.Stack + "-install.yml")
	if err != nil {
		return nil //nolint:nilerr // the stack installs with its toolchain, or needs nothing
	}
	if n.Path != "" {
		if n.Stack == "node" && p.Read != nil && !nodeLocked(p, n.Path) && nodeLocked(p, "") {
			return nil
		}
		step = strings.Replace(step, "        run: |\n", "        working-directory: "+n.Path+"\n        run: |\n", 1)
	}
	b.WriteString(step)
	return nil
}
