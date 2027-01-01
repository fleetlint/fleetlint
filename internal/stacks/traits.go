package stacks

import (
	_ "embed"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/goccy/go-yaml"

	"github.com/fleetlint/fleetlint/internal/yamlsafe"
)

// What a stack says about itself beyond how it is detected, since engine
// level 8. Older catalogs get what was built in then.

var (
	extRe     = regexp.MustCompile(`^\.[A-Za-z0-9]+$`)
	releaseRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
)

func (d *Def) validateTraits() error {
	for _, e := range d.Source {
		if !extRe.MatchString(e) {
			return fmt.Errorf("source: %q is not a file extension such as .go", e)
		}
	}
	if d.Release != "" && !releaseRe.MatchString(d.Release) {
		return fmt.Errorf("release: %q is not the name of a template in templates/release", d.Release)
	}
	for i := range d.LockfileNotes {
		n := &d.LockfileNotes[i]
		if n.File == "" || strings.Contains(n.File, "/") || n.Note == "" {
			return fmt.Errorf("lockfile_notes[%d] needs the name of a file and a note", i)
		}
		var err error
		if n.contains, err = compileOptional(n.Contains); err != nil {
			return fmt.Errorf("lockfile_notes[%d]: %w", i, err)
		}
	}
	return nil
}

// level8 reports whether the definition uses a key of engine level 8.
func (d *Def) level8() bool {
	return len(d.Source)+len(d.PostUpdateOptions)+len(d.LockfileNotes) > 0 || d.Infrastructure || d.Release != "" ||
		slices.ContainsFunc(d.Detect, func(m Marker) bool { return len(m.NotIn)+len(m.UnlessRoot) > 0 })
}

//go:embed level7.yaml
var level7YAML []byte

var level7 = sync.OnceValue(func() []Def {
	var defs []Def
	if err := yamlsafe.Unmarshal(level7YAML, &defs, yaml.Strict()); err != nil {
		panic("stacks: level7.yaml: " + err.Error())
	}
	for i := range defs {
		d := &defs[i]
		err := d.validateTraits()
		for j := range d.Detect {
			if err == nil {
				err = d.Detect[j].validate()
			}
		}
		if err != nil {
			panic("stacks: level7.yaml: " + d.ID + ": " + err.Error())
		}
	}
	return defs
})

// completeOld gives the stacks of a catalog that uses no key of engine
// level 8 what fleetlint had built in, so its results stay the same. One
// that uses any is taken at its word.
func completeOld(defs []Def) {
	if slices.ContainsFunc(defs, func(d Def) bool { return d.level8() }) {
		return
	}
	for i := range defs {
		d := &defs[i]
		old, ok := Find(level7(), d.ID)
		if !ok {
			continue
		}
		d.Infrastructure, d.Release = old.Infrastructure, old.Release
		d.PostUpdateOptions, d.LockfileNotes = old.PostUpdateOptions, old.LockfileNotes
		for j := range d.Detect {
			m := &d.Detect[j]
			for _, o := range old.Detect {
				if o.File == m.File && o.Glob == m.Glob {
					m.UnlessRoot = o.UnlessRoot
				}
			}
		}
	}
}

// Source files of no stack, and those fleetlint knew before level 8.
var (
	stacklessSource = []string{".sh", ".scala"}
	level7Source    = []string{
		".go", ".py", ".rs", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".kt", ".kts", ".java", ".dart", ".swift",
		".rb", ".php", ".cs", ".fs", ".c", ".cc", ".cpp", ".h", ".hpp", ".vue", ".svelte",
	}
)

// SourceExts are the extensions of source files: those of every stack, as
// a repository has scripts in languages that are not its stack.
func SourceExts(defs []Def) map[string]bool {
	out := map[string]bool{}
	for _, d := range defs {
		for _, e := range d.Source {
			out[e] = true
		}
	}
	if len(out) == 0 {
		for _, e := range level7Source {
			out[e] = true
		}
	}
	for _, e := range stacklessSource {
		out[e] = true
	}
	return out
}

// NoteFor is what to do by hand after a fix added text to a file; empty
// when no stack has a note for it. No definitions is the legacy set.
func NoteFor(defs []Def, file, added string) string {
	if defs == nil {
		defs = Legacy()
	}
	for _, d := range defs {
		for _, n := range d.LockfileNotes {
			if path.Base(file) == n.File && (n.contains == nil || n.contains.MatchString(added)) {
				return file + " " + n.Note
			}
		}
	}
	return ""
}

// Names reports whether a file of that name marks the stack by its name
// alone, whatever its text.
func (m Marker) Names(name string) bool {
	ok, _ := path.Match(m.File+m.Glob, name)
	return ok && m.contains == nil
}
