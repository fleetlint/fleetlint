package fix

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fleetlint/fleetlint/internal/yamlsafe"

	"github.com/BurntSushi/toml"

	"github.com/fleetlint/fleetlint/internal/repo"
)

// AppendAction adds a template's text to the end of an existing TOML or
// YAML file when nothing in the file matches Unless: the way lint
// configuration lands in pyproject.toml or Cargo.toml without a rewrite.
// The file must exist and the result must still parse.
type AppendAction struct {
	File     string `yaml:"file" json:"file"`
	Template string `yaml:"template" json:"template"`
	Unless   string `yaml:"unless" json:"unless"`
}

// MergeAction adds the keys of a JSON template that an existing JSON file
// lacks, recursively; keys the file has keep their value. For tsconfig.json
// and the like. The file must be strict JSON.
type MergeAction struct {
	File     string `yaml:"file" json:"file"`
	Template string `yaml:"template" json:"template"`
}

func decodeAppend(v any) (*AppendAction, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("append: want a map with file, template and unless")
	}
	a := &AppendAction{}
	for k, val := range m {
		s, _ := val.(string)
		switch k {
		case "file":
			a.File = s
		case "template":
			a.Template = s
		case "unless":
			a.Unless = s
		default:
			return nil, fmt.Errorf("append: unknown key %q (want file, template, unless)", k)
		}
	}
	if a.File == "" || a.Template == "" || a.Unless == "" {
		return nil, errors.New("append: file, template and unless are required")
	}
	if _, err := regexp.Compile(a.Unless); err != nil {
		return nil, fmt.Errorf("append: unless: %w", err)
	}
	return a, nil
}

func decodeMerge(v any) (*MergeAction, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("merge: want a map with file and template")
	}
	a := &MergeAction{}
	for k, val := range m {
		s, _ := val.(string)
		switch k {
		case "file":
			a.File = s
		case "template":
			a.Template = s
		default:
			return nil, fmt.Errorf("merge: unknown key %q (want file, template)", k)
		}
	}
	if a.File == "" || a.Template == "" {
		return nil, errors.New("merge: file and template are required")
	}
	return a, nil
}

// planAppend returns the change, or nil when the file is absent or already
// has what the template would add. apply reads the file again: two appends
// to one file in the same plan must both land.
func planAppend(r *repo.Repo, a AppendAction, p Project, tpl Templates) (*Change, error) {
	old, ok := r.Text(a.File)
	unless := regexp.MustCompile(a.Unless)
	if !ok || unless.MatchString(old) {
		return nil, nil
	}
	body, err := render(tpl, strings.ReplaceAll(a.Template, "{stack}", p.Stack), p)
	if err != nil {
		return nil, err
	}
	block := strings.Trim(string(body), "\n") + "\n"
	updated, err := appended(a.File, old, block)
	if err != nil {
		return nil, fmt.Errorf("%s: appending %s would not parse: %w", a.File, a.Template, err)
	}
	return &Change{
		Path: a.File, Kind: "append", Diff: renderAppend(a.File, block), Old: old, New: updated, Note: installNote(a.File, block),
		apply: func() error {
			return reapply(r, a.File, func(current string) (string, string, error) {
				if unless.MatchString(current) {
					return "", "", nil // an earlier change in this plan already added it
				}
				updated, err := appended(a.File, current, block)
				if err != nil {
					return "", "", fmt.Errorf("appending %s would not parse: %w", a.Template, err)
				}
				return updated, block, nil
			})
		},
	}, nil
}

// appended joins the file and the block with one blank line and checks the
// result parses in the file's format.
func appended(file, old, block string) (string, error) {
	sep := "\n"
	switch {
	case old == "" || strings.HasSuffix(old, "\n\n"):
		sep = ""
	case !strings.HasSuffix(old, "\n"):
		sep = "\n\n"
	}
	updated := old + sep + block
	return updated, parses(file, updated)
}

// parses checks the whole document in the file's own format.
func parses(file, text string) error {
	var doc any
	switch filepath.Ext(file) {
	case ".toml":
		return toml.Unmarshal([]byte(text), &doc)
	case ".yaml", ".yml":
		return yamlsafe.Unmarshal([]byte(text), &doc)
	case ".json":
		return json.Unmarshal([]byte(text), &doc)
	}
	return nil
}

// planMerge returns the change, or nil when the file is absent or has every
// key of the template. A file that is not strict JSON (comments, trailing
// commas) is reported, not rewritten; member order and number formatting
// are kept.
func planMerge(r *repo.Repo, a MergeAction, p Project, tpl Templates) (*Change, error) {
	return planMergeWith(r, a, p, tpl, nil)
}

// planScripts adds the contract targets a package.json does not have as
// npm scripts, with the devDependencies those scripts call. The script
// `npm init` writes for test only fails, so it counts as missing.
func planScripts(r *repo.Repo, p Project, tpl Templates) (*Change, error) {
	return planMergeWith(r, MergeAction{File: "package.json", Template: "node/scripts.json"}, p, tpl, func(doc, want *omap) {
		have, _ := doc.vals["scripts"].(*omap)
		if have == nil {
			have = &omap{}
		}
		if test, _ := have.vals["test"].(string); PlaceholderScript(test) {
			have.remove("test")
		}
		dropUncalled(want, have)
	})
}

// dropUncalled removes the devDependencies from want that none of the
// scripts it adds to have calls.
func dropUncalled(want, have *omap) {
	add, _ := want.vals["scripts"].(*omap)
	deps, _ := want.vals["devDependencies"].(*omap)
	if add == nil || deps == nil {
		return
	}
	called := map[string]bool{}
	for _, name := range add.keys {
		if cmd, _ := add.vals[name].(string); have.vals[name] == nil {
			tool, _, _ := strings.Cut(cmd, " ")
			called[tool] = true
		}
	}
	for _, dep := range slices.Clone(deps.keys) {
		if !called[dep] {
			deps.remove(dep)
		}
	}
	if len(deps.keys) == 0 {
		want.remove("devDependencies")
	}
}

// PlaceholderScript reports the test script `npm init` writes.
func PlaceholderScript(script string) bool {
	return strings.Contains(script, "no test specified")
}

// planMergeWith is planMerge with an edit of the document before the merge.
func planMergeWith(r *repo.Repo, a MergeAction, p Project, tpl Templates, before func(doc, want *omap)) (*Change, error) {
	old, ok := r.Text(a.File)
	if !ok {
		return nil, nil
	}
	var probe omap
	if err := json.Unmarshal([]byte(old), &probe); err != nil {
		return nil, fmt.Errorf("%s is not strict JSON (comments or trailing commas?); add the keys of template %s by hand", a.File, a.Template)
	}
	body, err := render(tpl, strings.ReplaceAll(a.Template, "{stack}", p.Stack), p)
	if err != nil {
		return nil, err
	}
	note := ""
	edit := func(text string) (string, string, error) {
		var doc, want omap
		if err := json.Unmarshal(body, &want); err != nil {
			return "", "", fmt.Errorf("template %s: %w", a.Template, err)
		}
		if err := json.Unmarshal([]byte(text), &doc); err != nil {
			return "", "", fmt.Errorf("%s is no longer strict JSON: %w", a.File, err)
		}
		if before != nil {
			before(&doc, &want)
		}
		note = tooOld(&doc, &want)
		added := mergeMissing(&doc, &want, "")
		if len(added) == 0 {
			return "", "", nil
		}
		out, err := marshalJSON(&doc, indentOf(text))
		return out, strings.Join(added, "\n+ "), err
	}
	updated, added, err := edit(old)
	if err != nil || updated == "" {
		return nil, err
	}
	return &Change{
		Path: a.File, Kind: "edit", Diff: fmt.Sprintf("~~~ %s (insert)\n+ %s\n", a.File, added), Old: old, New: updated, Note: note + installNote(a.File, added),
		apply: func() error { return reapply(r, a.File, edit) },
	}, nil
}

var majorRe = regexp.MustCompile(`^[\^~>=v ]*(\d+)`)

// tooOld names the devDependencies the file has in an older major version
// than the template, whose other packages expect the newer one.
func tooOld(doc, want *omap) string {
	have, _ := doc.vals["devDependencies"].(*omap)
	need, _ := want.vals["devDependencies"].(*omap)
	if have == nil || need == nil {
		return ""
	}
	var out strings.Builder
	for _, dep := range need.keys {
		h, _ := have.vals[dep].(string)
		w, _ := need.vals[dep].(string)
		hm, wm := majorRe.FindStringSubmatch(h), majorRe.FindStringSubmatch(w)
		if hm == nil || wm == nil {
			continue
		}
		hv, _ := strconv.Atoi(hm[1])
		if wv, _ := strconv.Atoi(wm[1]); hv < wv {
			fmt.Fprintf(&out, "raise %s from %s to %s, which the packages added with it need; ", dep, h, w)
		}
	}
	return out.String()
}

// installNote reminds of the lockfile when a manifest gained dependencies:
// an install in locked mode refuses the manifest until it is updated.
func installNote(file, added string) string {
	switch base := path.Base(file); {
	case base == "package.json" && strings.Contains(added, "ependencies"):
		return file + " has new devDependencies: run the package manager's install and commit the lockfile with it"
	case base == "composer.json" && strings.Contains(added, "require"):
		return file + " has new packages: run `composer update` for them and commit composer.lock with it"
	case base == "pyproject.toml" && strings.Contains(added, "[dependency-groups]"):
		return file + " has a new dependency group: run `uv sync` and commit uv.lock with it"
	case base == "Gemfile":
		return file + " has new gems: run `bundle install` and commit Gemfile.lock with it"
	}
	return ""
}

// marshalJSON indents like the file and leaves <, > and & as they are, so
// a script such as `a && b` is not rewritten to \u0026\u0026.
func marshalJSON(v any, indent string) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return b.String(), nil
}

// mergeMissing adds want's members that dst lacks, in the template's order,
// and returns their dotted paths with values; nested objects recurse,
// anything else is left as is.
func mergeMissing(dst, want *omap, prefix string) []string {
	var added []string
	for _, k := range want.keys {
		v := want.vals[k]
		cur, ok := dst.vals[k]
		if !ok {
			dst.set(k, v)
			b, _ := json.Marshal(v)
			added = append(added, prefix+k+": "+string(b))
			continue
		}
		sub, isMap := v.(*omap)
		curMap, curIsMap := cur.(*omap)
		if isMap && curIsMap {
			added = append(added, mergeMissing(curMap, sub, prefix+k+".")...)
		}
	}
	return added
}

var jsonIndentRe = regexp.MustCompile(`\n([ \t]+)"`)

func indentOf(doc string) string {
	if m := jsonIndentRe.FindStringSubmatch(doc); m != nil {
		return m[1]
	}
	return "  "
}
