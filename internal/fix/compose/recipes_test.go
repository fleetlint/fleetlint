package compose_test

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/goccy/go-yaml"

	data "github.com/fleetlint/catalog"

	"github.com/fleetlint/fleetlint/internal/catalog"
	"github.com/fleetlint/fleetlint/internal/facts"
	"github.com/fleetlint/fleetlint/internal/fix"
	"github.com/fleetlint/fleetlint/internal/fix/compose"
	"github.com/fleetlint/fleetlint/internal/repo"
)

// reader serves files as the repository a template is written for.
func reader(files map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		text, ok := files[name]
		return text, ok
	}
}

func composed(t *testing.T, name string, p fix.Project) string {
	t.Helper()
	body, ok, err := catalog.EmbeddedTemplates{}.Compose(name, p)
	if err != nil || !ok {
		t.Fatalf("%s: ok=%v err=%v", name, ok, err)
	}
	return string(body)
}

// A recipe is written into a Makefile, a justfile, a Taskfile and into
// `bash -c '...'`: what one of them would read differently may not be in it.
func TestRecipesFitEveryRunner(t *testing.T) {
	t.Parallel()
	files, err := fs.Glob(data.Templates, "templates/recipes/*.yaml")
	if err != nil || len(files) < 17 {
		t.Fatalf("recipes: %v %v", files, err)
	}
	known := map[string]bool{"tools": true, "fmt": true, "lint": true, "test": true, "cover": true, "audit": true, "build": true, "dist": true, "check-fast": true}
	for _, f := range files {
		b, err := fs.ReadFile(data.Templates, f)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Targets map[string][]string `yaml:"targets"`
		}
		if err := yaml.Unmarshal(b, &doc); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for _, target := range []string{"fmt", "lint", "test", "cover", "audit", "check-fast"} {
			if target == "cover" && strings.HasSuffix(f, "/kotlin.yaml") {
				continue // depends on the coverage plugin of the Gradle build
			}
			if _, ok := doc.Targets[target]; !ok {
				t.Errorf("%s: %s is missing; `check` would keep a TODO", f, target)
			}
		}
		for target, cmds := range doc.Targets {
			if !known[target] {
				t.Errorf("%s: %s is not a target of the runner templates", f, target)
			}
			for _, c := range cmds {
				if strings.ContainsAny(c, "'\n") || strings.Contains(c, "{{") {
					t.Errorf("%s: %s: %q has a single quote, a line break or {{", f, target, c)
				}
			}
		}
	}
}

func TestRunnerFilesHoldTheStacksCommands(t *testing.T) {
	t.Parallel()
	p := fix.Project{Stack: "go", Nested: []fix.Nested{{Path: "infra", Stack: "terraform"}}, Read: reader(map[string]string{"go.mod": "module x\n"})}
	mk := composed(t, "Makefile", p)
	for _, want := range []string{
		"GOLANGCI_VERSION ?= v", "golangci-lint@$(GOLANGCI_VERSION)\n", "\tgolangci-lint run\n", "\t(cd infra && terraform validate)\n",
		"$$(test -f .terraform.lock.hcl", "--compare-branch=origin/$(MAIN_BRANCH) --fail-under=$(COVER_MIN)", "\tgitleaks git",
	} {
		if !strings.Contains(mk, want) {
			t.Errorf("Makefile lacks %q:\n%s", want, mk)
		}
	}
	if regexp.MustCompile(`TODO: (formatter|linter|tests|coverage|install|dependency)`).MatchString(mk) {
		t.Errorf("no TODO is left where the stacks have a command:\n%s", mk)
	}
	p.Runner, p.Container = repo.RunnerJust, facts.ContainerDocker
	if just := composed(t, "justfile", p); !strings.Contains(just, "    {{run}}bash -c 'cd infra && terraform validate'\n") || strings.Contains(just, "${GOLANGCI") {
		t.Errorf("justfile:\n%s", just)
	}
	p.Runner = repo.RunnerTask
	task := composed(t, "Taskfile.yml", fix.Project{Stack: "helm", Runner: repo.RunnerTask, Read: p.Read})
	var doc struct {
		Tasks map[string]struct{ Cmds []any }
	}
	if err := yaml.Unmarshal([]byte(task), &doc); err != nil || len(doc.Tasks["cover"].Cmds) != 0 || len(doc.Tasks["lint"].Cmds) != 2 {
		t.Errorf("a target without commands has an empty list: %v\n%s", err, task)
	}
}

// A stack without recipes, and one whose files the commands do not fit,
// keep the placeholder; with another stack's commands next to it as well.
func TestTODOsStayWhereNothingIsKnown(t *testing.T) {
	t.Parallel()
	xcode := composed(t, "Makefile", fix.Project{Stack: "swift", Read: reader(nil)})
	if !strings.Contains(xcode, "TODO: linter") || strings.Contains(xcode, "swift build") {
		t.Errorf("an Xcode project has no swift build:\n%s", xcode)
	}
	mixed := composed(t, "Makefile", fix.Project{Stack: "go", Nested: []fix.Nested{{Path: "engine", Stack: "cpp"}}, Read: reader(map[string]string{"engine/meson.build": ""})})
	if !strings.Contains(mixed, "TODO: linter") || !strings.Contains(mixed, "\tgolangci-lint run\n") {
		t.Errorf("Meson is still to be filled in:\n%s", mixed)
	}
}

func TestRepositoryWithoutCodeGetsTheShortForm(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"Makefile", "justfile", "Taskfile.yml"} {
		body := composed(t, file, fix.Project{Read: reader(nil)})
		if strings.Contains(body, "TODO") || strings.Contains(body, "%RUN%") || !strings.Contains(body, "fleetlint check --fail-on error") {
			t.Errorf("%s:\n%s", file, body)
		}
	}
	if full := composed(t, "Makefile", fix.Project{}); !strings.Contains(full, "TODO: tests") {
		t.Error("the template on its own is the full contract")
	}
}

func TestNodeCommandsFitThePackage(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"package.json":     `{"scripts": {"test": "vitest", "lint": "biome check"}}`,
		"pnpm-lock.yaml":   "x",
		"web/package.json": `{"scripts": {"test": "echo \"Error: no test specified\" && exit 1"}}`,
		"web/yarn.lock":    "x",
	}
	mk := composed(t, "Makefile", fix.Project{Stack: "node", Runner: repo.RunnerMake, Nested: []fix.Nested{{Path: "web", Stack: "node"}}, Read: reader(files)})
	for _, want := range []string{"\tnpm run lint\n", "\tnpm test -- --run\n", "\tpnpm audit --audit-level=high\n", "(cd web && node --test)", "(cd web && yarn npm audit --severity high)", "(cd web && npx --no-install eslint"} {
		if !strings.Contains(mk, want) {
			t.Errorf("Makefile lacks %q:\n%s", want, mk)
		}
	}
}

func TestWorkflowUsesTheVersionFileThatExists(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		stack string
		files map[string]string
		want  string
	}{
		"nvmrc":             {"node", map[string]string{".nvmrc": "24"}, "node-version-file: .nvmrc\n"},
		"engines":           {"node", map[string]string{"package.json": `{"engines": {"node": ">=22"}}`}, "node-version-file: package.json\n"},
		"nothing":           {"node", map[string]string{"package.json": "{}"}, "node-version: \"26\"\n"},
		"tool-versions":     {"node", map[string]string{".tool-versions": "python 3.14\nnodejs 24.1.0\n"}, "node-version-file: .tool-versions\n"},
		"of another tool":   {"node", map[string]string{".tool-versions": "python 3.14\n"}, "node-version: \"26\"\n"},
		"elixir":            {"elixir", map[string]string{".tool-versions": "elixir 1.20.5\n"}, "version-file: .tool-versions\n"},
		"elixir without":    {"elixir", map[string]string{".tool-versions": "nodejs 24.1.0\n"}, "elixir-version: \"1.20\"\n          otp-version: \"28\"\n"},
		"go has go.mod":     {"go", map[string]string{}, "go-version-file: go.mod\n"},
		"flutter unpinned":  {"flutter", map[string]string{"pubspec.yaml": "name: a\n"}, "channel: stable\n          cache: true\n"},
		"dotnet unpinned":   {"dotnet", map[string]string{}, "dotnet-version: 10.0.x\n"},
		"php from composer": {"php", map[string]string{}, "with:\n          coverage: pcov\n"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			body := composed(t, tc.stack+"/check.yml", fix.Project{Stack: tc.stack, Read: reader(tc.files)})
			if !strings.Contains(body, tc.want) || strings.Contains(body, "; else ") {
				t.Errorf("want %q in:\n%s", tc.want, body)
			}
			var doc map[string]any
			if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
				t.Errorf("not valid YAML: %v", err)
			}
		})
	}
	nested := composed(t, "go/check.yml", fix.Project{Stack: "go", Nested: []fix.Nested{{Path: "web", Stack: "node"}, {Path: "docs-site", Stack: "node"}}, Read: reader(map[string]string{".nvmrc": "24", "web/package-lock.json": "{}", "docs-site/package-lock.json": "{}"})})
	if !strings.Contains(nested, "node-version-file: .nvmrc\n") || !strings.Contains(nested, "working-directory: web\n") || !strings.Contains(nested, "working-directory: docs-site\n") {
		t.Errorf("a project uses the root's version file and installs in its own directory:\n%s", nested)
	}
	workspace := composed(t, "node/check.yml", fix.Project{Stack: "node", Nested: []fix.Nested{{Path: "packages/a", Stack: "node"}}, Read: reader(map[string]string{"package-lock.json": "{}"})})
	if strings.Contains(workspace, "working-directory") || strings.Count(workspace, "npm ci") != 1 {
		t.Errorf("a workspace member is installed with the root:\n%s", workspace)
	}
}

func TestBrokenRecipesAreReported(t *testing.T) {
	t.Parallel()
	tpl := compose.Templates{FS: fstest.MapFS{
		"templates/Makefile":        {Data: []byte("lint:\n\t@echo \"TODO: linter\"\n")},
		"templates/recipes/go.yaml": {Data: []byte("target: {}\n")},
	}}
	if _, _, err := tpl.Compose("Makefile", fix.Project{Stack: "go"}); err == nil || !strings.Contains(err.Error(), "recipes/go.yaml") {
		t.Errorf("an unknown key names the file: %v", err)
	}
}

// The catalog a release ships names the fleetlint release before it, which
// does not know the stacks that came with the new one.
func TestWorkflowInstallsTheRunningRelease(t *testing.T) {
	t.Parallel()
	installed := regexp.MustCompile(`(?m)^          FLEETLINT_VERSION: (.*)$`)
	version := func(name, running string) string {
		t.Helper()
		m := installed.FindStringSubmatch(composed(t, name, fix.Project{Stack: "go", Version: running, Read: reader(nil)}))
		if m == nil {
			t.Fatalf("%s installs no fleetlint", name)
		}
		return m[1]
	}
	template := version("go/check.yml", "")
	for running, want := range map[string]string{
		"v99.1.0": "v99.1.0", "99.1.0": "v99.1.0", // the release build has no v
		"v0.1.0": template, "dev": template, "v99.1.1-0.20261231072155-651f3510b563": template, "v99.1.0+dirty": template,
	} {
		for _, name := range []string{"go/check.yml", "go/release.yml"} {
			if got := version(name, running); got != want {
				t.Errorf("%s written by %s installs %s, want %s", name, running, got, want)
			}
		}
	}
}

// The root's commands build a workspace's members, so they are not repeated
// in each; a nested project outside a workspace has its own.
func TestRootCommandsCoverWorkspaceMembers(t *testing.T) {
	t.Parallel()
	for stack, tc := range map[string]struct{ file, workspace, single, cmd string }{
		"java":   {"pom.xml", "<modules><module>core</module></modules>", "<project/>", "test"},
		"kotlin": {"settings.gradle.kts", `include(":core")`, "", "./gradlew check"},
		"rust":   {"Cargo.toml", "[workspace]\nmembers = [\"core\"]\n", "[package]\n", "cargo test"},
		"elixir": {"mix.exs", `apps_path: "apps"`, "", "mix test"},
		"cpp":    {"CMakeLists.txt", "add_subdirectory(core)", "", "ctest"},
	} {
		p := fix.Project{Stack: stack, Nested: []fix.Nested{{Path: "core", Stack: stack}}}
		files := map[string]string{tc.file: tc.workspace, "gradlew": "", "core/gradlew": "", "core/" + tc.file: ""}
		p.Read = reader(files)
		if mk := composed(t, "Makefile", p); strings.Contains(mk, "(cd core") || !strings.Contains(mk, tc.cmd) {
			t.Errorf("%s: the root covers its members:\n%s", stack, mk)
		}
		files[tc.file] = tc.single
		if mk := composed(t, "Makefile", p); !strings.Contains(mk, "(cd core") {
			t.Errorf("%s: a project outside the workspace has its own commands", stack)
		}
	}
	bad := compose.Templates{FS: fstest.MapFS{
		"templates/Makefile":        {Data: []byte("lint:\n\t@echo \"TODO: linter\"\n")},
		"templates/recipes/go.yaml": {Data: []byte("members: {files: [go.mod], contains: '('}\ntargets: {lint: [x]}\n")},
	}}
	if _, _, err := bad.Compose("Makefile", fix.Project{Stack: "go", Read: reader(nil)}); err == nil || !strings.Contains(err.Error(), "members") {
		t.Errorf("a broken expression is reported: %v", err)
	}
}
