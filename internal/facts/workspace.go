package facts

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/fleetlint/fleetlint/internal/repo"
	"github.com/fleetlint/fleetlint/internal/stacks"
)

// workspaceMembers finds the member directories of a monorepo from whatever
// workspace manifest the root carries. Globs are expanded against the tree;
// only directories that contain a stack manifest count, so a `packages/*`
// glob does not turn a README folder into a scope. A member with its own
// .git (a submodule or a separate checkout) is a repository, not a scope.
func workspaceMembers(r *repo.Repo, manifests []string) []string {
	set := map[string]bool{}
	add := func(dirs []string) {
		for _, d := range dirs {
			d = strings.Trim(strings.TrimPrefix(d, "./"), "/")
			if d != "" && d != "." && !InNotProject(d) && hasManifest(r, d, manifests) && !ownRepo(r, d) {
				set[d] = true
			}
		}
	}
	add(goWorkMembers(r))
	add(expandGlobs(r, yamlList(r, "pnpm-workspace.yaml", "packages")))
	add(expandGlobs(r, jsonWorkspaces(r)))
	add(expandGlobs(r, yamlList(r, "melos.yaml", "packages")))
	add(expandGlobs(r, cargoMembers(r)))
	add(gradleIncludes(r))
	out := make([]string, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

var addSubdirectoryRe = regexp.MustCompile(`(?mi)^\s*add_subdirectory\s*\(`)

// withoutBuiltByRoot leaves out the manifests that mark a part of the root's
// build and no project of its own: the project files under a .NET solution,
// and the CMakeLists.txt of the directories a CMake project adds.
func withoutBuiltByRoot(r *repo.Repo, manifests []string) []string {
	solution := atRoot(r, "*.sln") || atRoot(r, "*.slnx")
	cmake, _ := r.Text("CMakeLists.txt")
	adds := addSubdirectoryRe.MatchString(cmake)
	return slices.DeleteFunc(slices.Clone(manifests), func(m string) bool {
		return solution && (m == "*.csproj" || m == "*.fsproj") || adds && m == "CMakeLists.txt"
	})
}

// atRoot reports whether a file directly in the directory matches the name.
func atRoot(r *repo.Repo, name string) bool {
	return slices.ContainsFunc(r.Glob(name), func(f string) bool { return !strings.Contains(f, "/") })
}

// ownStacks leaves out the stacks the root has only through a project that
// is checked by itself: the .csproj in services/billing/ is that project's.
func ownStacks(r *repo.Repo, defs []stacks.Def, found, members []string) []string {
	return slices.DeleteFunc(found, func(id string) bool {
		d, ok := stacks.Find(defs, id)
		if !ok {
			return false
		}
		names := stacks.Manifests([]stacks.Def{d})
		return !slices.ContainsFunc(names, func(n string) bool { return r.Has(n) || atRoot(r, n) }) &&
			slices.ContainsFunc(members, func(m string) bool { return hasManifest(r, m, names) })
	})
}

// InNotProject reports a member under a test, fixture or dependency
// directory: a workspace glob that reaches a fixture's package.json does not
// make it a project.
func InNotProject(dir string) bool {
	return slices.ContainsFunc(strings.Split(dir, "/"), func(seg string) bool { return stacks.NotProjects[seg] })
}

// CanBeProject reports whether a directory may declare itself a subproject:
// not a fixture, example or build directory, not a hidden one, and not a
// repository of its own.
func CanBeProject(r *repo.Repo, dir string) bool {
	return !InNotProject(dir) && !hidden(dir) && !ownRepo(r, dir)
}

func hidden(dir string) bool {
	return slices.ContainsFunc(strings.Split(dir, "/"), func(seg string) bool { return strings.HasPrefix(seg, ".") })
}

func ownRepo(r *repo.Repo, dir string) bool {
	_, err := os.Stat(filepath.Join(r.ScopeRoot(), filepath.FromSlash(dir), ".git"))
	return err == nil
}

func hasManifest(r *repo.Repo, dir string, manifests []string) bool {
	for _, m := range manifests {
		if strings.ContainsAny(m, "*?[") {
			if len(r.Glob(dir+"/"+m)) > 0 {
				return true
			}
		} else if r.Has(dir + "/" + m) {
			return true
		}
	}
	return false
}

func goWorkMembers(r *repo.Repo) []string {
	text, ok := r.Text("go.work")
	if !ok {
		return nil
	}
	var out []string
	inBlock := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "use ("):
			inBlock = true
		case inBlock && line == ")":
			inBlock = false
		case inBlock:
			if i := strings.Index(line, "//"); i >= 0 {
				line = strings.TrimSpace(line[:i])
			}
			if fields := strings.Fields(line); len(fields) > 0 {
				out = append(out, fields[0])
			}
		case strings.HasPrefix(line, "use "):
			out = append(out, strings.TrimSpace(strings.TrimPrefix(line, "use ")))
		}
	}
	return out
}

func yamlList(r *repo.Repo, file, key string) []string {
	doc, ok, err := r.Doc(repo.FormatYAML, file)
	if !ok || err != nil {
		return nil
	}
	m, _ := doc.(map[string]any)
	return anyStrings(m[key])
}

func jsonWorkspaces(r *repo.Repo) []string {
	doc, ok, err := r.Doc(repo.FormatJSON, "package.json")
	if !ok || err != nil {
		return nil
	}
	m, _ := doc.(map[string]any)
	switch ws := m["workspaces"].(type) {
	case []any:
		return anyStrings(ws)
	case map[string]any:
		return anyStrings(ws["packages"])
	}
	if doc, ok, err := r.Doc(repo.FormatJSON, "lerna.json"); ok && err == nil {
		m, _ := doc.(map[string]any)
		return anyStrings(m["packages"])
	}
	return nil
}

func cargoMembers(r *repo.Repo) []string {
	doc, ok, err := r.Doc(repo.FormatTOML, "Cargo.toml")
	if !ok || err != nil {
		return nil
	}
	m, _ := doc.(map[string]any)
	ws, _ := m["workspace"].(map[string]any)
	return anyStrings(ws["members"])
}

var gradleIncludeRe = regexp.MustCompile(`include\s*\(?\s*((?:"[^"]+"|'[^']+')(?:\s*,\s*(?:"[^"]+"|'[^']+'))*)`)

func gradleIncludes(r *repo.Repo) []string {
	text, ok := r.Text("settings.gradle.kts")
	if !ok {
		if text, ok = r.Text("settings.gradle"); !ok {
			return nil
		}
	}
	var out []string
	for _, m := range gradleIncludeRe.FindAllStringSubmatch(text, -1) {
		for _, q := range strings.Split(m[1], ",") {
			name := strings.Trim(strings.TrimSpace(q), `"'`)
			out = append(out, strings.ReplaceAll(strings.TrimPrefix(name, ":"), ":", "/"))
		}
	}
	return out
}

// expandGlobs turns patterns like packages/* into existing directories and
// removes any matched by a negated pattern (!packages/skip).
func expandGlobs(r *repo.Repo, patterns []string) []string {
	var out, negated []string
	for _, p := range patterns {
		if neg, ok := strings.CutPrefix(p, "!"); ok {
			negated = append(negated, strings.TrimSuffix(neg, "/"))
			continue
		}
		out = append(out, expandOne(r, p)...)
	}
	return slices.DeleteFunc(out, func(d string) bool {
		return slices.ContainsFunc(negated, func(n string) bool { return d == n || repo.MatchGlob(n, d) })
	})
}

// expandOne lists the directories a single positive pattern names.
func expandOne(r *repo.Repo, p string) []string {
	if !strings.ContainsAny(p, "*?[") {
		return []string{p}
	}
	var dirs []string
	seen := map[string]bool{}
	for _, f := range r.Glob(strings.TrimSuffix(p, "/") + "/*") {
		dir := f[:strings.LastIndex(f, "/")]
		if !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func anyStrings(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// nestedDepth is how many directories down an undeclared project may sit:
// `frontend/` and `services/billing/`.
const nestedDepth = 2

// nestedProjects finds projects without a workspace file declaring them,
// such as a `frontend/` with its own package.json next to a Go module, or
// `services/billing/`. Only tracked manifests up to nestedDepth down count,
// so dependencies and build output are never mistaken for projects; what
// sits inside a found project belongs to it.
func nestedProjects(r *repo.Repo, manifests []string) []string {
	if !r.HasGit() {
		return nil
	}
	set := map[string]bool{}
	for _, f := range r.TrackedInScope() {
		dir, name := path.Split(f)
		dir = strings.TrimSuffix(dir, "/")
		if dir == "" || strings.Count(dir, "/") >= nestedDepth || InNotProject(dir) || hidden(dir) {
			continue
		}
		if slices.ContainsFunc(manifests, func(m string) bool { ok, _ := path.Match(m, name); return ok }) {
			set[dir] = true
		}
	}
	out := make([]string, 0, len(set))
	for d := range set {
		if parent := path.Dir(d); parent == "." || !set[parent] {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}
