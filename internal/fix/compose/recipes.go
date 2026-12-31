package compose

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/goccy/go-yaml"

	"github.com/fleetlint/fleetlint/internal/facts"
	"github.com/fleetlint/fleetlint/internal/fix"
	"github.com/fleetlint/fleetlint/internal/repo"
	"github.com/fleetlint/fleetlint/internal/yamlsafe"
)

// recipes are the commands of one stack for the contract targets:
// templates/recipes/<stack>.yaml. A target the file names replaces the
// placeholder of the runner template, with no commands when the stack has
// nothing to do there; a target it does not name keeps the placeholder.
type recipes struct {
	// Needs is a file the commands work on; without it the stack keeps the
	// placeholders (an Xcode project has no `swift build`).
	Needs string `yaml:"needs,omitempty"`
	// Members says when the commands at the root cover the stack's nested
	// projects too, as a Cargo workspace's do; they then run once.
	Members *members `yaml:"members,omitempty"`
	// Versions are the tool versions the commands name as ${NAME}.
	Versions []toolVersion       `yaml:"versions,omitempty"`
	Targets  map[string][]string `yaml:"targets"`
}

// members holds when one of the root's files matches the expression.
type members struct {
	Files    []string `yaml:"files"`
	Contains string   `yaml:"contains"`
}

func (m *members) hold(p fix.Project) (bool, error) {
	if m == nil || p.Read == nil {
		return false, nil
	}
	re, err := regexp.Compile(m.Contains)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(m.Files, func(f string) bool {
		text, ok := p.Read(f)
		return ok && re.MatchString(text)
	}), nil
}

type toolVersion struct {
	Name     string `yaml:"name"`
	Value    string `yaml:"value"`
	Renovate string `yaml:"renovate"`
}

// projectRecipes are a stack's recipes for the project at Path.
type projectRecipes struct {
	fix.Nested
	recipes
}

// recipesFor reads the recipes of every stack of the project that has some.
// complete is false when a stack has none, so its targets stay to be filled in.
func (t Templates) recipesFor(p fix.Project) (found []projectRecipes, complete bool, err error) {
	projects := p.Nested
	if p.Stack != "" {
		projects = append([]fix.Nested{{Stack: p.Stack}}, projects...)
	}
	complete = true
	covered := map[string]bool{}
	for _, n := range projects {
		if n.Path != "" && covered[n.Stack] {
			continue
		}
		r, ok, err := t.readRecipes(p, n)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			complete = false
			continue
		}
		if n.Path == "" {
			if covered[n.Stack], err = r.Members.hold(p); err != nil {
				return nil, false, fmt.Errorf("templates/recipes/%s.yaml: members: %w", n.Stack, err)
			}
		}
		found = append(found, projectRecipes{Nested: n, recipes: r})
	}
	return found, complete, nil
}

// readRecipes reads the recipes for one project; ok is false when its stack
// has none, or they need a file the project lacks.
func (t Templates) readRecipes(p fix.Project, n fix.Nested) (r recipes, ok bool, err error) {
	b, err := fs.ReadFile(t.FS, "templates/recipes/"+n.Stack+".yaml")
	if errors.Is(err, fs.ErrNotExist) {
		return r, false, nil
	} else if err != nil {
		return r, false, err
	}
	if err := yamlsafe.Unmarshal(b, &r, yaml.Strict()); err != nil {
		return r, false, fmt.Errorf("templates/recipes/%s.yaml: %w", n.Stack, err)
	}
	if r.Needs != "" && p.Read != nil && !p.Has(path.Join(n.Path, r.Needs)) {
		return r, false, nil
	}
	if n.Stack == "node" {
		r.Targets = nodeTargets(r.Targets, p, n.Path)
	}
	return r, true, nil
}

var (
	makeTargetRe = regexp.MustCompile(`^([a-z][a-z-]*):`)
	taskTargetRe = regexp.MustCompile(`^  ([a-z][a-z-]*):\s*$`)
	compoundRe   = regexp.MustCompile(`[;&|<>]`)
	coverMinRe   = regexp.MustCompile(`^COVER_MIN\s.*$`)
)

// fillRecipes replaces the placeholder lines of a runner template with the stacks'
// commands.
func (t Templates) fillRecipes(file, plain string, p fix.Project) (string, error) {
	found, complete, err := t.recipesFor(p)
	if err != nil || len(found) == 0 {
		return plain, err
	}
	targetRe := makeTargetRe
	if file == repo.RunnerFile(repo.RunnerTask) {
		targetRe = taskTargetRe
	}
	var out []string
	target := ""
	for _, line := range strings.Split(plain, "\n") {
		if m := targetRe.FindStringSubmatch(line); m != nil {
			target = m[1]
		}
		cmds, known := commands(found, target)
		switch {
		case coverMinRe.MatchString(line):
			out = append(append(out, line), makeVersions(found)...)
		case !known || !strings.Contains(line, placeholder):
			out = append(out, line)
		default:
			if !complete {
				out = append(out, line) // a further stack is still to be filled in
			}
			out = appendCommands(out, cmds, file, p)
		}
	}
	return strings.Replace(strings.Join(out, "\n"), " Replace each TODO with the stack's commands.", "", 1), nil
}

// appendCommands adds a target's lines to the file written so far.
func appendCommands(out []string, cmds []command, file string, p fix.Project) []string {
	for _, c := range cmds {
		out = append(out, c.render(file, p))
	}
	if last := len(out) - 1; strings.TrimSpace(out[last]) == "cmds:" {
		out[last] += " []" // a Taskfile's empty list
	}
	return out
}

// placeholder starts a line of a runner template that is to be filled in.
const placeholder = `echo "TODO`

// makeVersions are the variables that pin the tools, each with the comment
// Renovate updates it by.
func makeVersions(found []projectRecipes) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range found {
		for _, v := range r.Versions {
			if seen[v.Name] {
				continue
			}
			seen[v.Name] = true
			out = append(out, "# renovate: "+v.Renovate, v.Name+" ?= "+v.Value)
		}
	}
	return out
}

// command is one recipe line of the project at dir.
type command struct {
	dir, text string
	versions  []toolVersion
}

// commands are a target's lines over all stacks; known is false when no
// stack says anything about the target. The root's line runs once even when
// two stacks share it.
func commands(found []projectRecipes, target string) (out []command, known bool) {
	for _, r := range found {
		lines, ok := r.Targets[target]
		known = known || ok
		for _, l := range lines {
			c := command{dir: r.Path, text: l, versions: r.Versions}
			if !slices.ContainsFunc(out, func(o command) bool { return o.dir == c.dir && o.text == c.text }) {
				out = append(out, c)
			}
		}
	}
	return out, known
}

func (c command) render(file string, p fix.Project) string {
	isMake := file == repo.RunnerFile(repo.RunnerMake)
	text := c.text
	if isMake {
		text = strings.ReplaceAll(text, "$", "$$")
	}
	for _, v := range c.versions {
		if isMake {
			text = strings.ReplaceAll(text, "$${"+v.Name+"}", "$("+v.Name+")")
		} else {
			text = strings.ReplaceAll(text, "${"+v.Name+"}", v.Value)
		}
	}
	if isMake {
		text = strings.ReplaceAll(text, "origin/main", "origin/$(MAIN_BRANCH)")
		text = strings.ReplaceAll(text, "--fail-under=80", "--fail-under=$(COVER_MIN)")
	}
	inDir := text
	if c.dir != "" {
		inDir = "cd " + c.dir + " && " + text
	}
	// just and task put the container command in front of each line, which
	// then has to be one command; the Makefile enters the container itself.
	prefixed := !isMake && p.Container != "" && p.Container != facts.ContainerNone
	switch {
	case prefixed && (c.dir != "" || compoundRe.MatchString(text)):
		text = "bash -c '" + inDir + "'"
	case c.dir != "":
		text = "(" + inDir + ")"
	}
	switch file {
	case repo.RunnerFile(repo.RunnerMake):
		return "\t" + text
	case repo.RunnerFile(repo.RunnerTask):
		return "      - '%RUN%" + strings.ReplaceAll(text, "'", "''") + "'"
	}
	return "    %RUN%" + text
}
