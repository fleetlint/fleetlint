package facts_test

import (
	"reflect"
	"testing"
	"testing/fstest"

	data "github.com/fleetlint/catalog"

	"github.com/fleetlint/fleetlint/internal/facts"
	"github.com/fleetlint/fleetlint/internal/stacks"
	"github.com/fleetlint/fleetlint/internal/testutil"
)

func TestWorkspaceMembers(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		files map[string]string
		want  []string
	}{
		"go.work": {map[string]string{
			"go.work": "go 1.24\n\nuse (\n\t./api\n\n\t// retired: ./old\n\t./worker\n)\n", "api/go.mod": "module a\n", "worker/go.mod": "module w\n", "docs/readme.md": "x",
		}, []string{"api", "worker"}},
		"go.work with a separate repository": {map[string]string{
			"go.work": "go 1.24\n\nuse (\n\t./api\n\t./lib\n)\n", "api/go.mod": "module a\n", "lib/go.mod": "module l\n", "lib/.git": "gitdir: ../.git/modules/lib\n",
		}, []string{"api"}},
		"pnpm": {map[string]string{
			"pnpm-workspace.yaml": "packages:\n  - 'packages/*'\n  - '!packages/skip'\n", "packages/ui/package.json": "{}", "packages/core/package.json": "{}", "packages/notes/README.md": "x",
		}, []string{"packages/core", "packages/ui"}},
		"package.json workspaces": {map[string]string{
			"package.json": `{"workspaces":["apps/*"]}`, "apps/web/package.json": "{}",
		}, []string{"apps/web"}},
		"cargo": {map[string]string{
			"Cargo.toml": "[workspace]\nmembers = [\"crates/*\"]\n", "crates/a/Cargo.toml": "[package]\n", "crates/b/Cargo.toml": "[package]\n",
		}, []string{"crates/a", "crates/b"}},
		"gradle": {map[string]string{
			"settings.gradle.kts": `include(":app", ":core:data")` + "\n", "app/build.gradle.kts": "", "core/data/build.gradle.kts": "",
		}, []string{"app", "core/data"}},
		"fixtures are not members": {map[string]string{
			"pnpm-workspace.yaml": "packages:\n  - 'packages/**'\n", "packages/a/package.json": "{}", "packages/a/__tests__/fixtures/b/package.json": "{}", "packages/c/fixtures/d/package.json": "{}",
		}, []string{"packages/a"}},
		"single": {map[string]string{"go.mod": "module x\n"}, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := testutil.Fixture(t, tc.files)
			f := facts.Discover(r, facts.Overrides{})
			if !reflect.DeepEqual(f.Members, tc.want) {
				t.Fatalf("members = %v, want %v", f.Members, tc.want)
			}
			wantLayout := "single"
			if len(tc.want) > 0 {
				wantLayout = "workspace"
			}
			if f.Layout != wantLayout {
				t.Fatalf("layout = %s, want %s", f.Layout, wantLayout)
			}
		})
	}
}

func TestStacksAndTaskRunner(t *testing.T) {
	t.Parallel()
	r := testutil.Fixture(t, map[string]string{
		"package.json":   `{"scripts":{"lint":"eslint .","test":"vitest","check":"npm run lint && npm test"}}`,
		"pyproject.toml": "[project]\nname='x'\n",
	})
	f := facts.Discover(r, facts.Overrides{})
	if !reflect.DeepEqual(f.Stacks, []string{"node", "python"}) {
		t.Fatalf("stacks = %v", f.Stacks)
	}
	if f.TaskRunner.Kind != "npm-scripts" || !reflect.DeepEqual(f.TaskRunner.Targets, []string{"check", "lint", "test"}) {
		t.Fatalf("taskrunner = %+v", f.TaskRunner)
	}
	if f.Tier != 3 || f.Sources["tier"] != facts.SourceDefault {
		t.Fatalf("plain repo defaults to tier 3, got %d", f.Tier)
	}
	pinned := facts.Discover(r, facts.Overrides{Tier: 1, Visibility: facts.VisibilityPublic})
	if pinned.Tier != 1 || !pinned.Public() || pinned.Sources["tier"] != facts.SourceConfigured {
		t.Fatalf("overrides not applied: %+v", pinned)
	}
}

// A Hugo site is recognised by its hugo.* configuration, or by a legacy
// config.toml that names the baseURL next to a content directory; a
// config.toml alone is not Hugo.
func TestHugoDetection(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]map[string]string{
		"hugo.toml":          {"hugo.toml": "baseURL = 'https://x/'\n"},
		"config dir":         {"config/_default/hugo.yaml": "baseURL: https://x/\n"},
		"legacy config.toml": {"config.toml": "baseURL = 'https://x/'\ntitle = 'x'\n", "content/_index.md": "# x\n"},
	} {
		if f := facts.Discover(testutil.Fixture(t, files), facts.Overrides{}); !reflect.DeepEqual(f.Stacks, []string{"hugo"}) {
			t.Errorf("%s: stacks = %v", name, f.Stacks)
		}
	}
	plain := facts.Discover(testutil.Fixture(t, map[string]string{"config.toml": "name = 'x'\n", "content/a.md": "a\n"}), facts.Overrides{})
	if len(plain.Stacks) != 0 {
		t.Errorf("a config.toml without baseURL is not Hugo: %v", plain.Stacks)
	}
}

func TestLargeOrgStacks(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"maven":           {map[string]string{"pom.xml": "<project/>\n"}, []string{"java"}},
		"dotnet sln":      {map[string]string{"App.sln": "\n", "src/App/App.csproj": "<Project/>\n"}, []string{"dotnet"}},
		"dotnet props":    {map[string]string{"Directory.Build.props": "<Project/>\n"}, []string{"dotnet"}},
		"fixture project": {map[string]string{"go.mod": "module x\n", "internal/x/testdata/App.csproj": "<Project/>\n", "deep/a/b/c/App.csproj": "<Project/>\n"}, []string{"go"}},
		"cmake":           {map[string]string{"CMakeLists.txt": "project(x)\n"}, []string{"cpp"}},
		"gemspec":         {map[string]string{"x.gemspec": "Gem::Specification.new\n"}, []string{"ruby"}},
		"composer":        {map[string]string{"composer.json": "{}\n"}, []string{"php"}},
		"php and node":    {map[string]string{"composer.json": "{}\n", "package.json": "{}\n"}, []string{"node", "php"}},
	} {
		if f := facts.Discover(testutil.Fixture(t, c.files), facts.Overrides{}); !reflect.DeepEqual(f.Stacks, c.want) {
			t.Errorf("%s: stacks = %v, want %v", name, f.Stacks, c.want)
		}
	}
}

func TestNestedProjectsWithoutWorkspaceFile(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"go.mod":                     "module x\n",
		"frontend/package.json":      "{}",
		"frontend/src/package.json":  "{}",
		"samples/demo/package.json":  "{}",
		"samples/package.json":       "{}",
		"docs/requirements.txt":      "mkdocs\n",
		".github/tools/package.json": "{}",
		"worker/pyproject.toml":      "[project]\nname = \"w\"\n",
	}
	f := facts.Discover(testutil.GitFixture(t, files), facts.Overrides{})
	if f.Layout != "nested" || !reflect.DeepEqual(f.Members, []string{"frontend", "worker"}) {
		t.Fatalf("layout=%s members=%v, want nested [frontend worker]", f.Layout, f.Members)
	}
	// Without git there is no way to tell a project from an installed dependency.
	if f := facts.Discover(testutil.Fixture(t, files), facts.Overrides{}); f.Layout != "single" {
		t.Fatalf("untracked tree: layout=%s members=%v", f.Layout, f.Members)
	}
}

// A marker's not_in names directories where its file marks no project: the
// environments of a Hugo site's configuration. Everything else is found.
func TestNotInLeavesDirectoriesOut(t *testing.T) {
	t.Parallel()
	defs, err := stacks.Load(fstest.MapFS{
		"stacks/hugo.yaml": {Data: []byte("id: hugo\ntitle: Hugo\ndetect: [{file: hugo.toml, not_in: [\"config/*\"]}, {file: config/_default/hugo.toml}]\n")},
		"stacks/node.yaml": {Data: []byte("id: node\ntitle: Node\ndetect: [{file: package.json}]\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"one site":  {map[string]string{"config/_default/hugo.toml": "", "config/production/hugo.toml": ""}, nil},
		"sites":     {map[string]string{"hugo.toml": "", "config/production/hugo.toml": "", "site/hugo.toml": "", "sites/blog/hugo.toml": ""}, []string{"site", "sites/blog"}},
		"others":    {map[string]string{"hugo.toml": "", "config/tool/hugo.toml": "", "config/tool/package.json": "{}"}, []string{"config/tool"}},
		"workspace": {map[string]string{"pnpm-workspace.yaml": "packages: [\"config/*\", web]\n", "config/production/hugo.toml": "", "web/package.json": "{}"}, []string{"web"}},
	} {
		f := facts.Discover(testutil.GitFixture(t, tc.files), facts.Overrides{StackDefs: defs})
		if !reflect.DeepEqual(f.Members, tc.want) {
			t.Errorf("%s: members %v, want %v", name, f.Members, tc.want)
		}
		if name == "one site" && !reflect.DeepEqual(f.Stacks, []string{"hugo"}) {
			t.Errorf("one site: stacks %v, want [hugo]", f.Stacks)
		}
	}
}

// A directory the root's build compiles is a part of it, not a subproject:
// by the marker's unless_root, and as well for a catalog that predates it.
func TestPartsOfTheRootsBuildAreNoSubprojects(t *testing.T) {
	t.Parallel()
	old, err := stacks.Load(fstest.MapFS{
		"stacks/cpp.yaml":    {Data: []byte("id: cpp\ntitle: C\ndetect: [{file: CMakeLists.txt}]\n")},
		"stacks/dotnet.yaml": {Data: []byte("id: dotnet\ntitle: N\ndetect: [{glob: \"*.slnx\"}, {glob: \"*.csproj\"}]\n")},
		"stacks/go.yaml":     {Data: []byte("id: go\ntitle: G\ndetect: [{file: go.mod}]\n")},
		"stacks/node.yaml":   {Data: []byte("id: node\ntitle: J\ndetect: [{file: package.json}]\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"solution":          {map[string]string{"A.slnx": "", "src/App/App.csproj": "", "src/web/package.json": "{}"}, []string{"src/web"}},
		"no solution":       {map[string]string{"src/App/App.csproj": ""}, []string{"src/App"}},
		"cmake":             {map[string]string{"CMakeLists.txt": "add_subdirectory(src)\n", "src/CMakeLists.txt": "", "lib/go.mod": "module x\n"}, []string{"lib"}},
		"cmake, one target": {map[string]string{"CMakeLists.txt": "# add_subdirectory(src)\n", "tool/CMakeLists.txt": ""}, []string{"tool"}},
	} {
		for set, defs := range map[string][]stacks.Def{"legacy": nil, "a catalog before level 8": old} {
			if f := facts.Discover(testutil.GitFixture(t, tc.files), facts.Overrides{StackDefs: defs}); !reflect.DeepEqual(f.Members, tc.want) {
				t.Errorf("%s, %s: members %v, want %v", name, set, f.Members, tc.want)
			}
		}
	}
}

// A stack that lies in a subproject only is that subproject's.
func TestRootLeavesASubprojectsStackToIt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"in the subproject":    {map[string]string{"go.mod": "module x\n", "svc/A.csproj": "", "app/build.gradle.kts": ""}, []string{"go"}},
		"in both":              {map[string]string{"A.csproj": "", "svc/B.csproj": ""}, []string{"dotnet"}},
		"part of the solution": {map[string]string{"A.sln": "", "src/A/A.csproj": "", "web/package.json": "{}"}, []string{"dotnet"}},
		"gradle workspace":     {map[string]string{"settings.gradle.kts": "include(\":app\")\n", "app/build.gradle.kts": ""}, []string{"kotlin"}},
	} {
		if f := facts.Discover(testutil.GitFixture(t, tc.files), facts.Overrides{}); !reflect.DeepEqual(f.Stacks, tc.want) {
			t.Errorf("%s: root stacks %v, want %v", name, f.Stacks, tc.want)
		}
	}
}

func TestContainerFact(t *testing.T) {
	t.Parallel()
	with := map[string]string{"go.mod": "module x\n", ".devcontainer/devcontainer.json": "{}"}
	without := map[string]string{"go.mod": "module x\n"}
	cases := map[string]struct {
		files map[string]string
		pin   string
		want  string
		src   facts.Source
	}{
		"dev container present": {with, "", facts.ContainerDevcontainer, facts.SourceDetected},
		"nothing":               {without, "", facts.ContainerNone, facts.SourceDetected},
		"wanted, not there":     {without, facts.ContainerDevcontainer, facts.ContainerDevcontainer, facts.SourceConfigured},
		"there, not used":       {with, facts.ContainerNone, facts.ContainerNone, facts.SourceConfigured},
		"podman":                {without, facts.ContainerPodman, facts.ContainerPodman, facts.SourceConfigured},
		"named configuration":   {map[string]string{".devcontainer/api/devcontainer.json": "{}"}, "", facts.ContainerDevcontainer, facts.SourceDetected},
	}
	for name, tc := range cases {
		f := facts.Discover(testutil.Fixture(t, tc.files), facts.Overrides{Container: tc.pin})
		if f.Container != tc.want || f.Sources["container"] != tc.src {
			t.Errorf("%s: container=%s (%s), want %s (%s)", name, f.Container, f.Sources["container"], tc.want, tc.src)
		}
	}
}

func TestTaskRunnerKinds(t *testing.T) {
	t.Parallel()
	justfile := "set shell := [\"bash\", \"-c\"]\nimage := \"x\"\n\n# lint it\nlint:\n    golangci-lint run\n\n@test *args: lint\n    go test {{args}} ./...\n\ncheck: lint (test \"-race\") && build\n\nbuild:\n    go build ./...\n"
	taskfile := "version: '3'\ntasks:\n  lint:\n    cmds: [golangci-lint run]\n  test:\n    deps: [lint]\n    cmds:\n      - cmd: go test ./...\n  check:\n    cmds:\n      - task: lint\n      - task: test\n      - fleetlint check\n  build: go build ./...\n"
	cases := map[string]struct {
		files      map[string]string
		want       string
		kind, cmd  string
		targets    []string
		checkDeps  []string
		lintRecipe string
	}{
		"make":           {map[string]string{"Makefile": "lint:\n\tgolangci-lint run\ncheck: lint test\ntest:\n\tgo test ./...\n"}, "", "make", "make", []string{"check", "lint", "test"}, []string{"lint", "test"}, "golangci-lint run"},
		"just":           {map[string]string{"justfile": justfile}, "", "just", "just", []string{"build", "check", "lint", "test"}, []string{"lint", "test", "build"}, "golangci-lint run"},
		"task":           {map[string]string{"Taskfile.yml": taskfile}, "", "task", "task", []string{"build", "check", "lint", "test"}, []string{"lint", "test"}, "golangci-lint run"},
		"configured":     {map[string]string{"Makefile": "x:\n\ttrue\n", "justfile": justfile}, "just", "just", "just", []string{"build", "check", "lint", "test"}, []string{"lint", "test", "build"}, "golangci-lint run"},
		"wanted, absent": {map[string]string{"go.mod": "module x\n"}, "task", "task", "task", nil, nil, ""},
		"none":           {map[string]string{"go.mod": "module x\n"}, "", "none", "make", nil, nil, ""},
	}
	for name, tc := range cases {
		tr := facts.Discover(testutil.Fixture(t, tc.files), facts.Overrides{TaskRunner: tc.want}).TaskRunner
		if tr.Kind != tc.kind || tr.Cmd != tc.cmd || !reflect.DeepEqual(tr.Targets, tc.targets) {
			t.Errorf("%s: kind=%s cmd=%s targets=%v", name, tr.Kind, tr.Cmd, tr.Targets)
		}
		if !reflect.DeepEqual(tr.Deps["check"], tc.checkDeps) {
			t.Errorf("%s: check depends on %v, want %v", name, tr.Deps["check"], tc.checkDeps)
		}
		if tc.lintRecipe != "" && (len(tr.Recipes["lint"]) != 1 || tr.Recipes["lint"][0] != tc.lintRecipe) {
			t.Errorf("%s: lint recipe %v", name, tr.Recipes["lint"])
		}
	}
}

func TestGoSourcesDoNotMakeNestedProjects(t *testing.T) {
	t.Parallel()
	defs, err := stacks.Load(data.Stacks)
	if err != nil {
		t.Fatal(err)
	}
	r := testutil.GitFixture(t, map[string]string{"go.mod": "module x\n", "main.go": "package main\n", "pkg/a.go": "package pkg\n", "web/package.json": "{}"})
	f := facts.Discover(r, facts.Overrides{StackDefs: defs})
	if !reflect.DeepEqual(f.Members, []string{"web"}) {
		t.Fatalf("a directory of Go files is a package, not a project: %v", f.Members)
	}
}

// Visibility the forge reported is labelled as such, not as detected.
func TestForgeVisibilityIsLabelled(t *testing.T) {
	t.Parallel()
	r := testutil.Fixture(t, map[string]string{"go.mod": "module x\n"})
	f := facts.Discover(r, facts.Overrides{DetectedVisibility: facts.VisibilityPrivate})
	if f.Visibility != facts.VisibilityPrivate || f.Sources["visibility"] != facts.SourceForge {
		t.Errorf("visibility %s from %s", f.Visibility, f.Sources["visibility"])
	}
	if f := facts.Discover(r, facts.Overrides{}); f.Sources["visibility"] != facts.SourceDetected {
		t.Errorf("without the forge it is detected: %s", f.Sources["visibility"])
	}
}

// The forge is read from the remote's host: github.com or a host named for
// GitHub, a host named for GitLab, any other host Gitea; no remote, unknown.
func TestForgeOf(t *testing.T) {
	t.Parallel()
	for remote, want := range map[string]string{
		"https://github.com/acme/app.git":        "github",
		"git@github.com:acme/app.git":            "github",
		"https://github.acme.example/acme/app":   "github",
		"git@GitHub.Acme.Example:acme/app.git":   "github",
		"https://gitlab.com/acme/app.git":        "gitlab",
		"ssh://git@gitlab.acme.example/acme/app": "gitlab",
		"https://codeberg.org/acme/app.git":      "gitea",
		"https://git.acme.example/acme/app.git":  "gitea",
		"":                                       "unknown",
	} {
		if got, _ := facts.ForgeOf(remote); got != want {
			t.Errorf("%q: %s, want %s", remote, got, want)
		}
	}
}
