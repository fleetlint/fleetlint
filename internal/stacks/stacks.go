// Package stacks reads the stack definitions a catalog ships in stacks/ and
// detects them in a repository. A stack is data: the files that mark it, and
// what `fleetlint fix` needs to give it an environment. Rules implement their
// capabilities per stack id, so a new stack is a catalog change only.
package stacks

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/goccy/go-yaml"

	"github.com/fleetlint/fleetlint/internal/repo"
	"github.com/fleetlint/fleetlint/internal/yamlsafe"
)

// Def is one stack: stacks/<id>.yaml in a catalog.
type Def struct {
	ID    string   `yaml:"id" json:"id"`
	Title string   `yaml:"title" json:"title"`
	Refs  []string `yaml:"refs,omitempty" json:"refs,omitempty"`
	// Detect lists the markers; any one that matches makes the stack present.
	Detect []Marker `yaml:"detect" json:"detect"`
	// Devcontainer is how `fleetlint fix` installs the toolchain in a dev
	// container: a feature, or an image when no feature exists.
	Devcontainer Devcontainer `yaml:"devcontainer,omitempty" json:"devcontainer,omitempty"`
	// RunImage is the image targets run in with `container: docker|podman`.
	RunImage string `yaml:"run_image,omitempty" json:"run_image,omitempty"`
	// LockfileMaintenance: the package manager keeps a lockfile Renovate can refresh.
	LockfileMaintenance bool `yaml:"lockfile_maintenance,omitempty" json:"lockfile_maintenance,omitempty"`
	// Source lists the extensions of the stack's source files (`.go`).
	Source []string `yaml:"source,omitempty" json:"source,omitempty"`
	// Infrastructure: the stack describes where code runs. Next to a stack
	// with code of its own it comes second: a Go service with an ansible.cfg
	// is a Go project.
	Infrastructure bool `yaml:"infrastructure,omitempty" json:"infrastructure,omitempty"`
	// Release names the template that builds and publishes a release,
	// templates/release/<name>.yml; empty is DefaultRelease.
	Release string `yaml:"release,omitempty" json:"release,omitempty"`
	// PostUpdateOptions go into the generated Renovate configuration.
	PostUpdateOptions []string `yaml:"post_update_options,omitempty" json:"post_update_options,omitempty"`
	// LockfileNotes remind of the lockfile when a fix adds dependencies.
	LockfileNotes []LockfileNote `yaml:"lockfile_notes,omitempty" json:"lockfile_notes,omitempty"`
}

// DefaultRelease builds with the task runner's dist target and signs,
// attests and publishes step by step.
const DefaultRelease = "dist"

// LockfileNote is what to do by hand after a fix added text matching
// Contains (any text when empty) to a manifest of that name: an install in
// locked mode refuses the manifest until its lockfile is updated.
type LockfileNote struct {
	File     string `yaml:"file" json:"file"`
	Contains string `yaml:"contains,omitempty" json:"contains,omitempty"`
	Note     string `yaml:"note" json:"note"`

	contains *regexp.Regexp
}

// Devcontainer names the dev container feature (with options) or image, or
// both when the image lacks something the feature adds.
type Devcontainer struct {
	Feature string         `yaml:"feature,omitempty" json:"feature,omitempty"`
	Options map[string]any `yaml:"options,omitempty" json:"options,omitempty"`
	Image   string         `yaml:"image,omitempty" json:"image,omitempty"`
}

// Marker is one way to recognise a stack. File is a path at the scope root;
// Glob a project file at most two directories down, outside directories that
// hold examples, fixtures or dependencies. Contains and Lacks are regular
// expressions the file's text must or must not match; With lists paths that
// must exist as well. A marker with UnlessStack does not count when one of
// those stacks is present; stacks are decided in that order.
//
// A marker in a directory below makes that directory a project of its own.
// NotIn and UnlessRoot are the exceptions: a file in a directory NotIn
// matches does not count, and with one of the UnlessRoot files at the root
// the directory is a part of the root's build.
type Marker struct {
	File        string    `yaml:"file,omitempty" json:"file,omitempty"`
	Glob        string    `yaml:"glob,omitempty" json:"glob,omitempty"`
	Contains    string    `yaml:"contains,omitempty" json:"contains,omitempty"`
	Lacks       string    `yaml:"lacks,omitempty" json:"lacks,omitempty"`
	With        []string  `yaml:"with,omitempty" json:"with,omitempty"`
	UnlessStack StackRefs `yaml:"unless_stack,omitempty" json:"unless_stack,omitempty"`
	NotIn       []string  `yaml:"not_in,omitempty" json:"not_in,omitempty"`
	UnlessRoot  []Root    `yaml:"unless_root,omitempty" json:"unless_root,omitempty"`

	contains, lacks *regexp.Regexp
}

// Root is a file directly in the root directory: its name or a glob for it,
// and a regular expression its text must match, if any.
type Root struct {
	File     string `yaml:"file,omitempty" json:"file,omitempty"`
	Glob     string `yaml:"glob,omitempty" json:"glob,omitempty"`
	Contains string `yaml:"contains,omitempty" json:"contains,omitempty"`

	contains *regexp.Regexp
}

// StackRefs is one stack id or a list of them.
type StackRefs []string

// UnmarshalYAML accepts `unless_stack: flutter` and `unless_stack: [flutter, java]`.
func (s *StackRefs) UnmarshalYAML(unmarshal func(any) error) error {
	var one string
	if err := unmarshal(&one); err == nil {
		*s = StackRefs{one}
		return nil
	}
	var list []string
	if err := unmarshal(&list); err != nil {
		return err
	}
	*s = list
	return nil
}

// Any is the implementation key for "every stack without its own".
const Any = "any"

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// NotProjects are directory names whose manifests never make a stack or a
// workspace member: dependencies, fixtures, examples and build output.
var NotProjects = map[string]bool{
	"vendor": true, "third_party": true, "node_modules": true, "testdata": true, "test": true, "tests": true,
	"__tests__": true, "__fixtures__": true, "__mocks__": true, "fixtures": true, "fixture": true,
	"examples": true, "example": true, "samples": true, "sample": true, "docs": true, "doc": true,
	"build": true, "dist": true, "target": true, "out": true,
}

//go:embed legacy.yaml
var legacyYAML []byte

// Legacy is the detection of catalogs written before stacks became data
// (engine level 2 and older); those catalogs ship no stacks/ directory.
func Legacy() []Def { return slices.Clone(legacy()) }

var legacy = sync.OnceValue(func() []Def {
	var defs []Def
	if err := yamlsafe.Unmarshal(legacyYAML, &defs, yaml.Strict()); err != nil {
		panic("stacks: legacy.yaml: " + err.Error())
	}
	for i := range defs {
		if err := defs[i].validate(); err != nil {
			panic("stacks: legacy.yaml: " + err.Error())
		}
	}
	completeOld(defs)
	return defs
})

// Load reads stacks/*.yaml. A file system without stacks/ yields no
// definitions and no error; the caller falls back to Legacy.
func Load(fsys fs.FS) ([]Def, error) {
	if fsys == nil {
		return nil, nil
	}
	entries, err := fs.ReadDir(fsys, "stacks")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var defs []Def
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		d, err := loadDef(fsys, e.Name())
		if err != nil {
			return nil, err
		}
		defs = append(defs, d)
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].ID < defs[j].ID })
	completeOld(defs)
	return defs, checkRefs(defs)
}

func loadDef(fsys fs.FS, name string) (Def, error) {
	p := path.Join("stacks", name)
	var d Def
	b, err := fs.ReadFile(fsys, p)
	if err != nil {
		return d, err
	}
	if err := yamlsafe.Unmarshal(b, &d, yaml.Strict()); err != nil {
		return d, fmt.Errorf("%s: %w", p, err)
	}
	if want := strings.TrimSuffix(name, ".yaml"); d.ID != want {
		return d, fmt.Errorf("%s: stack id %q must be %q (the file name spells the id)", p, d.ID, want)
	}
	if err := d.validate(); err != nil {
		return d, fmt.Errorf("%s: %w", p, err)
	}
	return d, nil
}

// checkRefs refuses an unless_stack that names no defined stack.
func checkRefs(defs []Def) error {
	for _, d := range defs {
		for _, m := range d.Detect {
			for _, s := range m.UnlessStack {
				if _, ok := Find(defs, s); !ok {
					return fmt.Errorf("stacks/%s.yaml: unless_stack names %q, which is not a defined stack", d.ID, s)
				}
			}
		}
	}
	return nil
}

func (d *Def) validate() error {
	if !idRe.MatchString(d.ID) || d.ID == Any {
		return fmt.Errorf("stack id %q: lowercase letters, digits and dashes, and not %q", d.ID, Any)
	}
	if d.Title == "" || len(d.Detect) == 0 {
		return fmt.Errorf("stack %s: title and at least one detect marker are required", d.ID)
	}
	for i := range d.Detect {
		if err := d.Detect[i].validate(); err != nil {
			return fmt.Errorf("stack %s: detect[%d]: %w", d.ID, i, err)
		}
	}
	if err := d.validateTraits(); err != nil {
		return fmt.Errorf("stack %s: %w", d.ID, err)
	}
	return nil
}

func (m *Marker) validate() error {
	if (m.File == "") == (m.Glob == "") {
		return errors.New("needs exactly one of file and glob")
	}
	if m.Glob != "" && !repo.ValidGlob(m.Glob) {
		return fmt.Errorf("glob %q is not valid", m.Glob)
	}
	var err error
	if m.contains, err = compileOptional(m.Contains); err != nil {
		return err
	}
	if m.lacks, err = compileOptional(m.Lacks); err != nil {
		return err
	}
	return m.validateProject()
}

// validateProject checks what decides whether the marker makes a project.
func (m *Marker) validateProject() error {
	for _, g := range m.NotIn {
		if g == "" || !repo.ValidGlob(g) {
			return fmt.Errorf("not_in: glob %q is not valid", g)
		}
	}
	for i := range m.UnlessRoot {
		u := &m.UnlessRoot[i]
		if (u.File == "") == (u.Glob == "") {
			return fmt.Errorf("unless_root[%d] needs exactly one of file and glob", i)
		}
		if name := u.File + u.Glob; strings.Contains(name, "/") || !repo.ValidGlob(name) {
			return fmt.Errorf("unless_root[%d]: %q is not the name of a file in the root directory", i, name)
		}
		var err error
		if u.contains, err = compileOptional(u.Contains); err != nil {
			return fmt.Errorf("unless_root[%d]: %w", i, err)
		}
	}
	return nil
}

func compileOptional(rx string) (*regexp.Regexp, error) {
	if rx == "" {
		return nil, nil
	}
	return regexp.Compile(rx)
}

// IDs returns the stack ids in order.
func IDs(defs []Def) []string {
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.ID)
	}
	return out
}

// Find returns the definition of a stack.
func Find(defs []Def, id string) (Def, bool) {
	for _, d := range defs {
		if d.ID == id {
			return d, true
		}
	}
	return Def{}, false
}

// Detect returns the sorted ids of the stacks present at the repository's
// (scope) root. A stack is decided after the stacks its markers' unless_stack
// name, so "java unless kotlin" sees kotlin's result; a cycle is decided
// as if those stacks were absent.
func Detect(r *repo.Repo, defs []Def) []string {
	found, decided := map[string]bool{}, map[string]bool{}
	for len(decided) < len(defs) {
		if decideReady(r, defs, found, decided) {
			continue
		}
		for _, d := range defs { // a cycle: decide the rest without waiting
			if !decided[d.ID] {
				found[d.ID], decided[d.ID] = d.present(r, found), true
			}
		}
	}
	out := []string{}
	for id, ok := range found {
		if ok {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// decideReady decides every stack whose unless_stack stacks are decided and
// reports whether it decided any.
func decideReady(r *repo.Repo, defs []Def, found, decided map[string]bool) bool {
	progress := false
	for _, d := range defs {
		if !decided[d.ID] && d.ready(decided) {
			found[d.ID] = d.present(r, found)
			decided[d.ID], progress = true, true
		}
	}
	return progress
}

// ready reports whether every stack the definition's markers defer to is decided.
func (d Def) ready(decided map[string]bool) bool {
	for _, m := range d.Detect {
		for _, s := range m.UnlessStack {
			if !decided[s] && s != d.ID {
				return false
			}
		}
	}
	return true
}

func (d Def) present(r *repo.Repo, found map[string]bool) bool {
	return slices.ContainsFunc(d.Detect, func(m Marker) bool {
		return !slices.ContainsFunc(m.UnlessStack, func(s string) bool { return found[s] }) && m.matches(r)
	})
}

// ProjectMarkers are the markers that make a directory a project, for
// workspace member discovery: every file marker and every glob marker,
// which may hold wildcards (`*.csproj`). A marker that needs another file
// (`with`) is a hint, not a manifest: Go sources next to go.mod.
func ProjectMarkers(defs []Def) []Marker {
	var out []Marker
	for _, d := range defs {
		for _, m := range d.Detect {
			if len(m.With) == 0 {
				out = append(out, m)
			}
		}
	}
	return out
}

// Marks reports whether a file of that name makes the directory a project.
func (m Marker) Marks(dir, name string) bool {
	ok, _ := path.Match(m.File+m.Glob, name)
	return ok && !m.excludes(dir)
}

// MarksDir reports whether the directory holds the marker's file.
func (m Marker) MarksDir(r *repo.Repo, dir string) bool {
	if m.excludes(dir) {
		return false
	}
	if m.File != "" {
		return r.Has(dir + "/" + m.File)
	}
	return len(r.Glob(dir+"/"+m.Glob)) > 0
}

// AtRoot reports whether the root directory itself holds the marker's file.
func (m Marker) AtRoot(r *repo.Repo) bool {
	if m.File != "" {
		return r.Has(m.File)
	}
	return atRoot(r, m.Glob, nil)
}

// BuiltByRoot reports whether the root has one of the unless_root files: the
// project files under a .NET solution are parts of its build.
func (m Marker) BuiltByRoot(r *repo.Repo) bool {
	return slices.ContainsFunc(m.UnlessRoot, func(u Root) bool { return atRoot(r, u.File+u.Glob, u.contains) })
}

func (m Marker) excludes(dir string) bool {
	return slices.ContainsFunc(m.NotIn, func(g string) bool { return repo.MatchGlob(g, dir) })
}

// atRoot reports whether a file directly in the root directory matches the
// name and, if there is an expression, has a text that matches it.
func atRoot(r *repo.Repo, name string, contains *regexp.Regexp) bool {
	return slices.ContainsFunc(r.Glob(name), func(f string) bool {
		if strings.Contains(f, "/") || contains == nil {
			return !strings.Contains(f, "/")
		}
		text, ok := r.Text(f)
		return ok && contains.MatchString(text)
	})
}

func (m Marker) matches(r *repo.Repo) bool {
	for _, w := range m.With {
		if !r.Has(w) {
			return false
		}
	}
	if m.File != "" {
		return r.Has(m.File) && m.content(r, m.File)
	}
	for _, f := range r.Glob(m.Glob) {
		if projectFile(f) && !m.excludes(path.Dir(f)) && m.content(r, f) {
			return true
		}
	}
	return false
}

func (m Marker) content(r *repo.Repo, p string) bool {
	if m.contains == nil && m.lacks == nil {
		return true
	}
	text, ok := r.Text(p)
	if !ok {
		return false
	}
	if m.contains != nil && !m.contains.MatchString(text) {
		return false
	}
	return m.lacks == nil || !m.lacks.MatchString(text)
}

// projectFile accepts a file at most two directories down (src/App/App.csproj)
// outside directories that hold examples, fixtures or dependencies, so a
// testdata/x.csproj does not make a repository .NET.
func projectFile(f string) bool {
	dirs := strings.Split(f, "/")
	dirs = dirs[:len(dirs)-1]
	return len(dirs) <= 2 && !slices.ContainsFunc(dirs, func(d string) bool { return NotProjects[d] || strings.HasPrefix(d, ".") })
}
