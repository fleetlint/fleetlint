package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/fleetlint/fleetlint/internal/catalog/fetch"

	"github.com/goccy/go-yaml"

	"github.com/fleetlint/fleetlint/internal/catalog"
	"github.com/fleetlint/fleetlint/internal/cli"
	"github.com/fleetlint/fleetlint/internal/testutil"
)

func runCLI(t *testing.T, dir string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code, err := cli.Run(context.Background(), append([]string{"-C", dir, "--color=false"}, args...), &out, &errOut)
	if err != nil {
		errOut.WriteString(err.Error())
	}
	return code, out.String(), errOut.String()
}

func messyRepo(t *testing.T) string {
	t.Helper()
	r := testutil.GitFixture(t, map[string]string{
		"go.mod":    "module x\nrequire a.b/c v1\n",
		".DS_Store": "x",
		"README.md": "# x\n",
	})
	return r.Root
}

func TestDirectoryOfRepositoriesPointsToFleet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCLI(t, dir)
	if code != cli.ExitConfig || !strings.Contains(errOut, "fleetlint fleet --discover") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
}

func TestVersionCommands(t *testing.T) {
	t.Parallel()
	dir := messyRepo(t)
	code, out, errOut := runCLI(t, dir, "version")
	if code != cli.ExitOK || !strings.HasPrefix(out, "fleetlint version ") || !strings.Contains(out, "\ncatalog ") {
		t.Fatalf("version: code %d, out %q, stderr %q", code, out, errOut)
	}
	code, out, errOut = runCLI(t, dir, "catalog", "version")
	if code != cli.ExitOK || !strings.HasPrefix(out, "catalog ") || !strings.Contains(out, "fleetlint:recommended") || !strings.Contains(out, " preset ") {
		t.Fatalf("catalog version: code %d, out %q, stderr %q", code, out, errOut)
	}
}

func TestCheckExitCodesAndFormats(t *testing.T) {
	t.Parallel()
	dir := messyRepo(t)
	code, out, _ := runCLI(t, dir, "check")
	if code != cli.ExitFindings || !strings.Contains(out, "repo/no-tracked-junk") {
		t.Fatalf("code=%d out=%s", code, out)
	}
	code, _, _ = runCLI(t, dir, "check", "--fail-on", "never")
	if code != cli.ExitOK {
		t.Fatalf("--fail-on never should exit 0, got %d", code)
	}
	code, out, _ = runCLI(t, dir, "check", "-f", "json")
	var doc map[string]any
	if code != cli.ExitFindings || json.Unmarshal([]byte(out), &doc) != nil || doc["repo"] == nil {
		t.Fatalf("json output invalid: code=%d %s", code, out[:min(len(out), 200)])
	}
	_, out, _ = runCLI(t, dir, "check", "-f", "sarif", "--fail-on", "never")
	if !strings.Contains(out, `"version": "2.1.0"`) {
		t.Fatalf("sarif missing version: %s", out[:min(len(out), 200)])
	}
	_, out, _ = runCLI(t, dir, "check", "-f", "markdown", "--fail-on", "never")
	if !strings.Contains(out, "| FAIL | `repo/no-tracked-junk`") {
		t.Fatalf("markdown table missing: %s", out)
	}
	_, out, _ = runCLI(t, dir, "check", "-f", "agent", "--fail-on", "never")
	if !strings.Contains(out, "## 1.") || !strings.Contains(out, "Instruction:") {
		t.Fatalf("agent output missing sections: %s", out)
	}
	code, _, errOut := runCLI(t, dir, "check", "-f", "nope")
	if code != cli.ExitConfig || !strings.Contains(errOut, "unknown format") {
		t.Fatalf("bad format: code=%d err=%s", code, errOut)
	}
}

func TestDefaultCommandIsCheck(t *testing.T) {
	t.Parallel()
	dir := messyRepo(t)
	code, out, _ := runCLI(t, dir)
	if code != cli.ExitFindings || !strings.Contains(out, "passed") {
		t.Fatalf("bare invocation should run check: code=%d out=%s", code, out)
	}
}

func TestInitWritesConfigAndRefusesOverwrite(t *testing.T) {
	t.Parallel()
	dir := messyRepo(t)
	code, out, errOut := runCLI(t, dir, "init", "--tier", "2")
	if code != cli.ExitOK || !strings.Contains(out, "wrote .fleetlint.yaml") {
		t.Fatalf("init: code=%d out=%s err=%s", code, out, errOut)
	}
	b, err := os.ReadFile(filepath.Join(dir, ".fleetlint.yaml"))
	if err != nil || !strings.Contains(string(b), "tier: 2") || !strings.Contains(string(b), "scopes:") || !strings.Contains(string(b), "  - path: .\n    stacks: [go]\n") {
		t.Fatalf("config content: %s %v", b, err)
	}
	// Again: the file lists everything, so nothing happens.
	code, out, errOut = runCLI(t, dir, "init")
	if again, _ := os.ReadFile(filepath.Join(dir, ".fleetlint.yaml")); code != cli.ExitOK || !strings.Contains(out, "left as it is") || string(again) != string(b) {
		t.Fatalf("second init must change nothing: code=%d out=%s err=%s", code, out, errOut)
	}
	// Asked for something else, it refuses without --force.
	code, _, errOut = runCLI(t, dir, "init", "--tier", "1", "--preset", "minimal")
	if code != cli.ExitConfig || !strings.Contains(errOut, "already exists") || !strings.Contains(errOut, "facts.tier: 1 (the file says 2)") || !strings.Contains(errOut, "extends: fleetlint:minimal") {
		t.Fatalf("init must refuse to overwrite: code=%d err=%s", code, errOut)
	}
	if code, _, _ = runCLI(t, dir, "init", "--tier", "1", "--force"); code != cli.ExitOK {
		t.Fatalf("--force: code=%d", code)
	}
}

// A subproject added after init is named, by init and by check, and nothing
// is overwritten until --force; what the file adds by hand is no difference.
func TestInitFindsSubprojectsAddedLater(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{"api/go.mod": "module x\n", "services/billing/go.mod": "module b\n"}).Root
	if code, out, errOut := runCLI(t, dir, "init"); code != cli.ExitOK || !strings.Contains(out, "scopes:   # each directory is checked as a project of the stacks listed\n  - path: api\n    stacks: [go]\n  - path: services/billing\n    stacks: [go]\n") {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	file := filepath.Join(dir, ".fleetlint.yaml")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	byHand := string(b) + "exceptions:\n  - {rule: lint/configured, reason: later}\n"
	testutil.WriteFiles(t, dir, map[string]string{".fleetlint.yaml": byHand})
	if code, _, errOut := runCLI(t, dir, "init"); code != cli.ExitOK {
		t.Fatalf("an exception added by hand is no difference: exit %d %s", code, errOut)
	}
	testutil.WriteFiles(t, dir, map[string]string{"web/package.json": "{}"})
	testutil.Git(t, dir, "add", "web")
	if code, _, errOut := runCLI(t, dir, "init"); code != cli.ExitConfig || !strings.Contains(errOut, "\n  - scopes: web [node]\n") {
		t.Fatalf("exit %d %s", code, errOut)
	}
	if now, _ := os.ReadFile(file); string(now) != byHand {
		t.Fatal("init without --force must not touch the file")
	}
	if _, _, errOut := runCLI(t, dir, "check"); !strings.Contains(errOut, "detection also finds the subprojects web, which are not checked") {
		t.Errorf("check must note the subproject: %s", errOut)
	}
	if code, out, _ := runCLI(t, dir, "init", "--force"); code != cli.ExitOK || !strings.Contains(out, "  - path: web\n    stacks: [node]\n") {
		t.Fatalf("--force: exit %d\n%s", code, out)
	}
	if code, _, errOut := runCLI(t, dir, "init"); code != cli.ExitOK {
		t.Fatalf("after --force: exit %d %s", code, errOut)
	}
}

// In a subproject init writes a nested file the root run accepts.
func TestInitInASubproject(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{"api/go.mod": "module x\n", "notes/a.txt": "x", "testdata/a.txt": "x"}).Root
	api := filepath.Join(dir, "api")
	if code, _, errOut := runCLI(t, api, "init"); code != cli.ExitConfig || !strings.Contains(errOut, "run `fleetlint init` there first") {
		t.Fatalf("without a root file: exit %d %s", code, errOut)
	}
	if code, _, errOut := runCLI(t, dir, "init", "--tier", "2"); code != cli.ExitOK {
		t.Fatalf("root init: %s", errOut)
	}
	if code, _, errOut := runCLI(t, filepath.Join(dir, "testdata"), "init"); code != cli.ExitConfig || !strings.Contains(errOut, "would not be read") {
		t.Fatalf("a fixture directory: exit %d %s", code, errOut)
	}
	if code, out, errOut := runCLI(t, filepath.Join(dir, "notes"), "init"); code != cli.ExitOK || !strings.Contains(out, "wrote notes/.fleetlint.yaml") {
		t.Fatalf("init declares a subproject: exit %d %s", code, errOut)
	}
	if code, _, errOut := runCLI(t, api, "init", "--pr"); code != cli.ExitConfig || !strings.Contains(errOut, "whole repository") {
		t.Fatalf("--pr: exit %d %s", code, errOut)
	}
	if code, out, errOut := runCLI(t, api, "init", "--tier", "3"); code != cli.ExitOK || !strings.Contains(out, "wrote api/.fleetlint.yaml") || strings.Contains(out, "extends") || strings.Contains(out, "stacks:") {
		t.Fatalf("the file sets the tier, the root file has the stacks: exit %d\n%s\n%s", code, out, errOut)
	}
	if _, facts, errOut := runCLI(t, dir, "facts"); errOut != "" || !strings.Contains(facts, "api stacks=go") || !strings.Contains(facts, "notes stacks=") {
		t.Fatalf("the root run must accept the nested file: %s\n%s", errOut, facts)
	}
	if code, out, errOut := runCLI(t, api, "init"); code != cli.ExitOK || !strings.Contains(out, "left as it is") {
		t.Fatalf("again: exit %d %s %s", code, out, errOut)
	}
	if code, _, errOut := runCLI(t, api, "init", "--tier", "1"); code != cli.ExitConfig || !strings.Contains(errOut, "facts.tier: 1") {
		t.Fatalf("another tier: exit %d %s", code, errOut)
	}
	// The file an earlier init wrote here broke the root run; --force replaces it.
	testutil.WriteFiles(t, dir, map[string]string{"api/.fleetlint.yaml": "version: 1\nextends: [fleetlint:recommended]\n"})
	if code, _, errOut := runCLI(t, api, "init"); code != cli.ExitConfig || !strings.Contains(errOut, "api/.fleetlint.yaml") {
		t.Fatalf("a broken nested file: exit %d %s", code, errOut)
	}
	if code, _, errOut := runCLI(t, api, "init", "--force"); code != cli.ExitOK {
		t.Fatalf("--force: exit %d %s", code, errOut)
	}
}

// A mistake in a nested file is a configuration error, never dropped.
func TestNestedConfigMistakesExitTwo(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ nested, want string }{
		"extends":        {"extends: [fleetlint:strict]", "the rest belongs in the root file"},
		"tier":           {"facts: {tier: 9}", "facts.tier must be 1, 2 or 3"},
		"stack":          {"facts: {stacks: [cobol]}", `stack "cobol" is not defined`},
		"task runner":    {"facts: {taskrunner: foo}", "taskrunner must be one of"},
		"visibility":     {"facts: {visibility: public}", "facts.visibility holds for the whole repository"},
		"artifacts":      {"facts: {artifacts: []}", "facts.artifacts holds for the whole repository"},
		"forge":          {"facts: {forge: gitlab}", "facts.forge holds for the whole repository"},
		"container":      {"facts: {container: docker}", "facts.container holds for the whole repository"},
		"unknown rule":   {"overrides: {no/such: {severity: error}}", "no such rule"},
		"missing reason": {"overrides: {lint/configured: {enabled: false}}", "requires a reason"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := testutil.GitFixture(t, map[string]string{"api/go.mod": "module x\n", "api/.fleetlint.yaml": "version: 1\n" + tc.nested + "\n"}).Root
			if code, _, errOut := runCLI(t, dir, "check"); code != cli.ExitConfig || !strings.Contains(errOut, "api/.fleetlint.yaml: ") || !strings.Contains(errOut, tc.want) {
				t.Fatalf("exit %d, want %q in %s", code, tc.want, errOut)
			}
		})
	}
	dir := testutil.GitFixture(t, map[string]string{"api/go.mod": "module x\n", "lib/.fleetlint.yaml": "nonsense", "testdata/x/.fleetlint.yaml": "nonsense", ".fleetlint.yaml": "version: 1\nscopes: []\n"}).Root
	_, _, errOut := runCLI(t, dir, "check")
	if !strings.Contains(errOut, "lib/.fleetlint.yaml is not read: lib is not checked as a subproject") || strings.Contains(errOut, "testdata") {
		t.Fatalf("an unread nested file must be noted, a fixture not: %s", errOut)
	}
}

// One setting has one place: the root's scopes entry or the nested file.
func TestNestedConfigConflictsWithScopesEntry(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ entry, nested, want string }{
		"tier":        {"facts: {tier: 2}", "facts: {tier: 2}", "facts.tier"},
		"stacks":      {"stacks: [go]", "facts: {stacks: [go]}", "stacks"},
		"task runner": {"taskrunner: make", "facts: {taskrunner: just}", "taskrunner"},
		"override":    {"overrides: {lint/configured: {severity: error}}", "overrides: {lint/configured: {severity: error}}", "overrides.lint/configured"},
		"apart":       {"stacks: [go]", "facts: {tier: 3}\noverrides: {lint/configured: {severity: error}}", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := testutil.GitFixture(t, map[string]string{
				"api/go.mod": "module x\n", "api/.fleetlint.yaml": "version: 1\n" + tc.nested + "\n",
				".fleetlint.yaml": "version: 1\nscopes:\n  - path: api/\n    " + tc.entry + "\n",
			}).Root
			code, _, errOut := runCLI(t, dir, "check")
			if conflict := strings.Contains(errOut, "api/.fleetlint.yaml: also set for this directory under scopes in .fleetlint.yaml: "+tc.want+". Keep each"); conflict != (tc.want != "") || conflict != (code == cli.ExitConfig) {
				t.Fatalf("exit %d, want conflict %q in %q", code, tc.want, errOut)
			}
		})
	}
}

// Below the root, the root's policy holds and the results are the
// subproject's part of a run at the root; elsewhere they are all of it.
func TestCheckInADirectoryUsesTheRootConfiguration(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{
		".fleetlint.yaml": "version: 1\nextends: [fleetlint:minimal]\nfacts: {tier: 1}\nrules:\n  - {id: acme/readme, kind: expr, severity: error, expr: 'file(\"README.md\")', message: no readme, fix: {human: h}}\n",
		"go.mod":          "module x\n", "docs2/a.txt": "x",
		"web/package.json": "{}", "web/src/a.js": "x", "web/.fleetlint.yaml": "version: 1\nfacts: {tier: 3}\n",
		"api/go.mod": "module y\n",
	}).Root
	type result struct {
		Scope string `json:"scope"`
		Rule  struct {
			ID string `json:"id"`
		} `json:"rule"`
		Status string `json:"status"`
	}
	results := func(at, scope string) []result {
		t.Helper()
		_, out, errOut := runCLI(t, filepath.Join(dir, at), "check", "--format", "json", "--fail-on", "never")
		var rep struct {
			Results []result `json:"results"`
		}
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("%s: %v %s", at, err, errOut)
		}
		return slices.DeleteFunc(rep.Results, func(r result) bool { return scope != "*" && r.Scope != scope })
	}
	all, web := results(".", "*"), results(".", "web")
	if len(web) == 0 || len(web) == len(all) {
		t.Fatalf("fixture: %d of %d results are web's", len(web), len(all))
	}
	for _, at := range []string{"web", "web/src"} {
		if got := results(at, "*"); !reflect.DeepEqual(got, web) {
			t.Errorf("%s: %v\nwant %v", at, got, web)
		}
	}
	if got := results("docs2", "*"); !reflect.DeepEqual(got, all) {
		t.Errorf("a directory of the root project is about the whole repository: %v", got)
	}
	code, out, errOut := runCLI(t, filepath.Join(dir, "web"), "check")
	if code != cli.ExitFindings || !strings.Contains(out, "web: acme/readme") || strings.Contains(out, "api: ") || !strings.Contains(errOut, "about web only") {
		t.Errorf("exit %d\n%s\n%s", code, out, errOut)
	}
	if _, out, _ = runCLI(t, filepath.Join(dir, "web"), "facts"); !strings.Contains(out, "/web ") || !strings.Contains(out, "node") || strings.Contains(out, "scope ") {
		t.Errorf("facts are web's: %s", out)
	}
	if code, _, errOut = runCLI(t, filepath.Join(dir, "web"), "fix", "--apply", "--pr"); code != cli.ExitConfig || !strings.Contains(errOut, "whole repository") {
		t.Errorf("fix --pr: exit %d %s", code, errOut)
	}
	if code, _, errOut = runCLI(t, filepath.Join(dir, "nope"), "check"); code != cli.ExitConfig {
		t.Errorf("a missing directory must not fall back to the root: exit %d %s", code, errOut)
	}
	// The baseline is the repository's, wherever it is written from, and a
	// run on one project does not call the others' entries paid off.
	if code, _, errOut = runCLI(t, filepath.Join(dir, "web"), "baseline"); code != cli.ExitOK {
		t.Fatalf("baseline: %s", errOut)
	}
	if code, out, _ = runCLI(t, dir, "check"); code != cli.ExitOK || !strings.Contains(out, " 0 paid off") {
		t.Errorf("the baseline must cover every project: exit %d %s", code, out)
	}
	if code, out, _ = runCLI(t, filepath.Join(dir, "web"), "check"); code != cli.ExitOK || strings.Contains(out, "paid off") {
		t.Errorf("web under the baseline: exit %d %s", code, out)
	}
}

// A nested file makes its directory a subproject, next to a scopes list too,
// and init lists it by path alone, so the two files never set one thing twice.
func TestNestedFileDeclaresASubproject(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{
		"api/go.mod": "module x\n", "tools/gen/run.sh": "x", "tools/gen/.fleetlint.yaml": "version: 1\nfacts: {tier: 3, stacks: [python]}\n",
		".fleetlint.yaml": "version: 1\nfacts: {tier: 2}\nscopes:\n  - {path: api, stacks: [go]}\n",
	}).Root
	if _, facts, errOut := runCLI(t, dir, "facts"); !strings.Contains(facts, "tools/gen stacks=python") || errOut != "" {
		t.Fatalf("%s\n%s", facts, errOut)
	}
	if code, out, errOut := runCLI(t, dir, "init"); code != cli.ExitOK || !strings.Contains(out, "left as it is") {
		t.Fatalf("a declared subproject is not missing from the root file: exit %d %s", code, errOut)
	}
	code, out, errOut := runCLI(t, dir, "init", "--force")
	if code != cli.ExitOK || !strings.Contains(out, "  - path: tools/gen\n\n") {
		t.Fatalf("exit %d %s\n%s", code, out, errOut)
	}
	if code, _, errOut = runCLI(t, dir, "check"); code == cli.ExitConfig {
		t.Fatalf("what init wrote must load: %s", errOut)
	}
	if err := os.Remove(filepath.Join(dir, "tools/gen/.fleetlint.yaml")); err != nil {
		t.Fatal(err)
	}
	testutil.WriteFiles(t, dir, map[string]string{".fleetlint.yaml": "version: 1\n"})
	if _, facts, _ := runCLI(t, dir, "facts"); strings.Contains(facts, "tools/gen") {
		t.Fatalf("a deleted file, still in the index, declares nothing: %s", facts)
	}
}

func TestConfigErrorsExitTwo(t *testing.T) {
	t.Parallel()
	r := testutil.Fixture(t, map[string]string{".fleetlint.yaml": "version: 1\noverrides:\n  hooks/config-present: {enabled: false}\n"})
	code, _, errOut := runCLI(t, r.Root, "check")
	if code != cli.ExitConfig || !strings.Contains(errOut, "requires a reason") {
		t.Fatalf("code=%d err=%s", code, errOut)
	}
}

func TestExplainFactsSchemaPresets(t *testing.T) {
	t.Parallel()
	dir := messyRepo(t)
	code, out, _ := runCLI(t, dir, "explain", "repo/no-tracked-junk")
	if code != cli.ExitOK || !strings.Contains(out, "Requirement") || !strings.Contains(out, "Fix") {
		t.Fatalf("explain: %d %s", code, out)
	}
	code, _, errOut := runCLI(t, dir, "explain", "nope/nope")
	if code != cli.ExitConfig || !strings.Contains(errOut, "not in the loaded catalogs") {
		t.Fatalf("explain unknown: %d %s", code, errOut)
	}
	_, out, _ = runCLI(t, dir, "facts")
	if !strings.Contains(out, "stacks") || !strings.Contains(out, "go") {
		t.Fatalf("facts: %s", out)
	}
	_, out, _ = runCLI(t, dir, "facts", "--json")
	if !strings.Contains(out, `"stacks"`) {
		t.Fatalf("facts json: %s", out)
	}
	_, out, _ = runCLI(t, dir, "schema")
	if !strings.Contains(out, `"title": ".fleetlint.yaml"`) {
		t.Fatalf("schema: %s", out[:min(len(out), 100)])
	}
	_, out, _ = runCLI(t, dir, "catalog", "presets")
	if !strings.Contains(out, "fleetlint:minimal") || !strings.Contains(out, "fleetlint:recommended") {
		t.Fatalf("presets: %s", out)
	}
}

func TestFixDryRunThenApply(t *testing.T) {
	t.Parallel()
	dir := messyRepo(t)
	code, out, _ := runCLI(t, dir, "fix", "repo/no-tracked-junk", "repo/editorconfig")
	if code != cli.ExitOK || !strings.Contains(out, "- tracked: .DS_Store") || !strings.Contains(out, "+++ .editorconfig") {
		t.Fatalf("dry run: %d %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".editorconfig")); err == nil {
		t.Fatal("dry run must not write")
	}
	code, out, _ = runCLI(t, dir, "fix", "--apply", "repo/no-tracked-junk", "repo/editorconfig")
	if code != cli.ExitOK || !strings.Contains(out, "applied") {
		t.Fatalf("apply: %d %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".editorconfig")); err != nil {
		t.Fatal("apply must create the file")
	}
	_, out, _ = runCLI(t, dir, "check", "--fail-on", "never", "-v")
	if !strings.Contains(out, "ok    repo/editorconfig") || !strings.Contains(out, "ok    repo/no-tracked-junk") {
		t.Fatalf("rules should pass after fix: %s", out)
	}
}

func TestDocsCheckDetectsDrift(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	code, _, _ := runCLI(t, dir, "docs", "--out", filepath.Join(dir, "docs"))
	if code != cli.ExitOK {
		t.Fatalf("docs: %d", code)
	}
	code, _, _ = runCLI(t, dir, "docs", "--out", filepath.Join(dir, "docs"), "--check")
	if code != cli.ExitOK {
		t.Fatalf("freshly generated docs must pass --check, got %d", code)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "cel-reference.md"), []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCLI(t, dir, "docs", "--out", filepath.Join(dir, "docs"), "--check")
	if code != cli.ExitConfig || !strings.Contains(errOut, "stale") {
		t.Fatalf("drift must fail: %d %s", code, errOut)
	}
}

// A page fleetlint generated but no longer generates (a removed rule's) is
// removed by `docs` and fails `docs --check`; pages written by hand stay.
func TestDocsRemovesOrphans(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out := filepath.Join(dir, "docs")
	if code, _, errOut := runCLI(t, dir, "docs", "--out", out); code != cli.ExitOK {
		t.Fatalf("docs: %d %s", code, errOut)
	}
	orphan, written := filepath.Join(out, "rules", "gone--rule.md"), filepath.Join(out, "rules", "notes.md")
	for path, body := range map[string]string{orphan: "# gone/rule\n\n---\n\nGenerated by `fleetlint docs` from catalog v0.1.0.\n", written: "# Notes\n"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	code, _, errOut := runCLI(t, dir, "docs", "--out", out, "--check")
	if code != cli.ExitConfig || !strings.Contains(errOut, "no longer generated: rules/gone--rule.md") || strings.Contains(errOut, "notes.md") {
		t.Fatalf("an orphan must fail --check: %d %s", code, errOut)
	}
	code, stdout, _ := runCLI(t, dir, "docs", "--out", out)
	if _, err := os.Stat(orphan); code != cli.ExitOK || !os.IsNotExist(err) || !strings.Contains(stdout, "removed 1 no longer generated") {
		t.Fatalf("docs must remove the orphan: %d %v %s", code, err, stdout)
	}
	if _, err := os.Stat(written); err != nil {
		t.Fatalf("a written page must stay: %v", err)
	}
	if code, _, errOut := runCLI(t, dir, "docs", "--out", out, "--check"); code != cli.ExitOK {
		t.Fatalf("--check after docs: %d %s", code, errOut)
	}
}

func TestBaselineCommandRatchets(t *testing.T) {
	t.Parallel()
	dir := messyRepo(t)
	code, out, errOut := runCLI(t, dir, "baseline")
	if code != cli.ExitOK || !strings.Contains(out, "entries") {
		t.Fatalf("baseline: %d %s %s", code, out, errOut)
	}
	code, out, _ = runCLI(t, dir, "check", "--fail-on", "error")
	if code != cli.ExitOK || !strings.Contains(out, "baselined") {
		t.Fatalf("after baseline the repo must pass with baselined findings: %d\n%s", code, out)
	}
	// a new junk file is a new finding: not covered
	if err := os.WriteFile(filepath.Join(dir, "fresh.log"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	testutil.Git(t, dir, "add", "fresh.log")
	code, out, _ = runCLI(t, dir, "check", "--fail-on", "error")
	if code != cli.ExitFindings || !strings.Contains(out, "fresh.log") {
		t.Fatalf("new finding must fail: %d\n%s", code, out)
	}
	_, out, _ = runCLI(t, dir, "baseline")
	if !strings.Contains(out, "0 added") {
		t.Fatalf("re-baselining must not add the new finding: %s", out)
	}
}

func TestFixAppliesInsideScopes(t *testing.T) {
	t.Parallel()
	r := testutil.GitFixture(t, map[string]string{
		"go.work":         "go 1.24\nuse (\n\t./api\n)\n",
		"api/go.mod":      "module a\n",
		"api/.DS_Store":   "x",
		".gitignore":      "bin/\n",
		".fleetlint.yaml": "version: 1\nextends: [fleetlint:minimal]\nfacts: {tier: 3}\n",
	})
	code, out, errOut := runCLI(t, r.Root, "fix", "--apply", "repo/no-tracked-junk")
	if code != cli.ExitOK || !strings.Contains(out, "applied") {
		t.Fatalf("apply in scope: %d %s %s", code, out, errOut)
	}
	tracked, _ := r.Git("ls-files")
	if strings.Contains(tracked, "api/.DS_Store") {
		t.Fatalf("junk inside the api scope must be untracked by its repo-relative path:\n%s", tracked)
	}
	if _, err := os.Stat(filepath.Join(r.Root, "api", ".DS_Store")); err != nil {
		t.Fatal("untrack keeps the file on disk")
	}
}

func TestBaselineDoesNotRegrowAtZero(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{
		"go.mod":          "module x\n",
		".DS_Store":       "x",
		".fleetlint.yaml": "version: 1\nextends: [fleetlint:minimal]\nfacts: {tier: 3}\nbaseline: .fleetlint-baseline.json\n",
	}).Root
	if code, out, errOut := runCLI(t, dir, "baseline"); code != cli.ExitOK {
		t.Fatalf("first baseline: %d %s %s", code, out, errOut)
	}
	if code, _, _ := runCLI(t, dir, "fix", "--apply", "repo/no-tracked-junk"); code != cli.ExitOK {
		t.Fatal("fix should apply")
	}
	if code, out, errOut := runCLI(t, dir, "baseline"); code != cli.ExitOK || !strings.Contains(out, "removed") {
		t.Fatalf("second baseline should shrink: %d %s %s", code, out, errOut)
	}
	// re-introduce the junk: a baseline at zero entries must refuse it without --reset
	testutil.WriteFiles(t, dir, map[string]string{"again.log": "x"})
	testutil.Git(t, dir, "add", "again.log")
	_, out, _ := runCLI(t, dir, "baseline")
	if strings.Contains(out, "1 added") {
		t.Fatalf("an empty baseline must not grow again:\n%s", out)
	}
	code, _, _ := runCLI(t, dir, "check")
	if code != cli.ExitFindings {
		t.Fatal("the new finding must fail the check")
	}
}

func TestRequireFlag(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{"go.mod": "module x\n", ".fleetlint.yaml": "version: 1\nextends: [fleetlint:minimal]\nfacts: {tier: 3}\n"}).Root
	if code, _, _ := runCLI(t, dir, "check", "--require", "fleetlint:minimal", "--fail-on", "never"); code != cli.ExitOK {
		t.Fatalf("satisfied requirement: exit %d", code)
	}
	code, _, errOut := runCLI(t, dir, "check", "--require", "fleetlint:minimal", "--require", "acme-baseline")
	if code != cli.ExitConfig || !strings.Contains(errOut, "acme-baseline") {
		t.Fatalf("missing requirement must be a config error naming the catalog: %d %s", code, errOut)
	}
	// --require is persistent: fix and explain refuse too, so a repo cannot be fixed under a weaker config.
	if code, _, _ := runCLI(t, dir, "explain", "repo/no-tracked-junk", "--require", "acme-baseline"); code != cli.ExitConfig {
		t.Fatalf("explain should honour --require: %d", code)
	}
}

// Unknown flags, wrong arguments and a fix --pr refused for its
// configuration are configuration errors, not internal ones.
func TestUsageErrorsAreConfigErrors(t *testing.T) {
	t.Parallel()
	dir := messyRepo(t)
	for _, args := range [][]string{{"--bogus"}, {"check", "--bogus"}, {"explain"}, {"schema", "config", "extra"}, {"fix", "--apply", "--pr"}} {
		if code, _, errOut := runCLI(t, dir, args...); code != cli.ExitConfig {
			t.Errorf("%v: exit %d, want %d (%s)", args, code, cli.ExitConfig, errOut)
		}
	}
}

// A finding is starred only when fix can repair it in this repository: a
// tracked junk file can be untracked, a Makefile that exists is not replaced.
func TestCheckMarksFixableFindings(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{
		"go.mod": "module x\n", ".DS_Store": "x", "Makefile": "build:\n\tgo build ./...\n",
		".fleetlint.yaml": "version: 1\nextends: [fleetlint:recommended]\nfacts: {tier: 1}\n",
	}).Root
	_, out, _ := runCLI(t, dir, "check")
	for _, want := range []string{"repo/no-tracked-junk *", "repo/editorconfig *", "can be fixed mechanically"} {
		if !strings.Contains(out, want) {
			t.Errorf("table lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "taskrunner/targets *") {
		t.Errorf("an existing Makefile is not replaced, so the rule is not fixable:\n%s", out)
	}
	_, js, _ := runCLI(t, dir, "check", "--format", "json")
	if !strings.Contains(js, `"fixable": true`) {
		t.Error("json results carry the fixable flag")
	}
	_, sarif, _ := runCLI(t, dir, "check", "--format", "sarif")
	if !strings.Contains(sarif, `"uri": ".editorconfig"`) || !strings.Contains(sarif, `"insertedContent"`) {
		t.Errorf("sarif carries the planned fix for a created file:\n%s", sarif)
	}
}

// A Go repository with a Node project in frontend/ gets one hook file and
// one workflow covering both, and they satisfy the rules that asked for them.
func TestFixCoversNestedProjects(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{
		"go.mod": "module x\n\ngo 1.24.0\n", "frontend/package.json": "{}",
		".fleetlint.yaml": "version: 1\nextends: [fleetlint:recommended]\nfacts: {tier: 1}\n",
	}).Root
	if code, out, errOut := runCLI(t, dir, "fix", "--apply"); code != cli.ExitOK {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	hooks, _ := os.ReadFile(filepath.Join(dir, ".pre-commit-config.yaml"))
	workflow, _ := os.ReadFile(filepath.Join(dir, ".github/workflows/check.yml"))
	if !strings.Contains(string(hooks), "id: golangci-lint") || !strings.Contains(string(hooks), "id: eslint-frontend") {
		t.Errorf("hooks must cover both stacks:\n%s", hooks)
	}
	if !strings.Contains(string(workflow), "actions/setup-go") || !strings.Contains(string(workflow), `node-version: "26"`) || !strings.Contains(string(workflow), "working-directory: frontend") {
		t.Errorf("workflow must set up both toolchains:\n%s", workflow)
	}
	_, out, _ := runCLI(t, dir, "check")
	for _, id := range []string{"hooks/config-present", "hooks/shared-hygiene", "hooks/pre-push-check", "ci/check-workflow"} {
		if strings.Contains(out, id) {
			t.Errorf("%s still reported after fix:\n%s", id, out)
		}
	}
}

// With the dev container flag set and nothing there yet, fix writes the
// container, a Makefile that runs inside it and a workflow that does too.
func TestFixFollowsTheDevcontainerFlag(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{
		"go.mod":          "module x\n\ngo 1.26.0\n",
		".fleetlint.yaml": "version: 1\nextends: [fleetlint:recommended]\nfacts: {tier: 1, container: devcontainer}\n",
	}).Root
	_, before, _ := runCLI(t, dir, "check")
	if !strings.Contains(before, "repo/dev-environment *") {
		t.Fatalf("the flag asks for a container that is not there yet:\n%s", before)
	}
	if code, out, errOut := runCLI(t, dir, "fix", "--apply"); code != cli.ExitOK {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !strings.Contains(read(".devcontainer/devcontainer.json"), `"IN_CONTAINER": "1"`) {
		t.Error("the container must mark itself for the Makefile")
	}
	if !strings.Contains(read("Makefile"), "devcontainer exec --workspace-folder . make $@") {
		t.Error("the Makefile must forward into the container")
	}
	if !strings.Contains(read(".github/workflows/check.yml"), "devcontainers/ci@") {
		t.Error("the workflow must run the check in the container")
	}
	_, after, _ := runCLI(t, dir, "check")
	for _, id := range []string{"repo/dev-environment", "taskrunner/container"} {
		if strings.Contains(after, id) {
			t.Errorf("%s still reported after fix:\n%s", id, after)
		}
	}
	// The same repository without the flag stays on the machine.
	bare := testutil.GitFixture(t, map[string]string{
		"go.mod":          "module x\n\ngo 1.26.0\n",
		".fleetlint.yaml": "version: 1\nextends: [fleetlint:recommended]\nfacts: {tier: 1}\n",
	}).Root
	runCLI(t, bare, "fix", "--apply")
	if b, _ := os.ReadFile(filepath.Join(bare, "Makefile")); strings.Contains(string(b), "devcontainer") {
		t.Errorf("without the flag the Makefile runs on the machine:\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(bare, ".devcontainer")); err == nil {
		t.Error("without the flag fix must not introduce a dev container")
	}
	if _, out, _ := runCLI(t, bare, "check"); strings.Contains(out, "taskrunner/container") || strings.Contains(out, "repo/dev-environment *") {
		t.Errorf("on the machine the container rule does not apply and the tools are the user's choice:\n%s", out)
	}
}

// The same contract with other tools: a justfile whose recipes run in a
// podman image, a workflow whose job runs in that image, hooks that call
// `just check`. And a Taskfile on the machine.
func TestFixWritesForTheConfiguredTools(t *testing.T) {
	t.Parallel()
	read := func(dir, name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	dir := testutil.GitFixture(t, map[string]string{
		"go.mod":          "module x\n\ngo 1.26.0\n",
		".fleetlint.yaml": "version: 1\nextends: [fleetlint:recommended]\nfacts: {tier: 1, taskrunner: just, container: podman}\n",
	}).Root
	if code, out, errOut := runCLI(t, dir, "fix", "--apply"); code != cli.ExitOK {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	justfile := read(dir, "justfile")
	for _, want := range []string{`podman run --rm -v "$PWD":/work`, "{{run}}fleetlint check --fail-on error", "check: lint test cover audit build"} {
		if !strings.Contains(justfile, want) {
			t.Errorf("justfile lacks %q:\n%s", want, justfile)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "Makefile")); err == nil {
		t.Error("a just repository does not get a Makefile")
	}
	if _, err := os.Stat(filepath.Join(dir, ".devcontainer")); err == nil {
		t.Error("podman mode has no devcontainer.json")
	}
	workflow := read(dir, ".github/workflows/check.yml")
	for _, want := range []string{"container: mcr.microsoft.com/devcontainers/go", "extractions/setup-just@", "run: just check"} {
		if !strings.Contains(workflow, want) {
			t.Errorf("workflow lacks %q:\n%s", want, workflow)
		}
	}
	if !strings.Contains(read(dir, ".pre-commit-config.yaml"), "entry: just check") {
		t.Error("the pre-push hook must call the configured runner")
	}
	_, after, _ := runCLI(t, dir, "check")
	for _, id := range []string{"taskrunner/container", "repo/dev-environment", "ci/check-workflow", "hooks/pre-push-check"} {
		if strings.Contains(after, id) {
			t.Errorf("%s still reported after fix:\n%s", id, after)
		}
	}

	bare := testutil.GitFixture(t, map[string]string{
		"go.mod":          "module x\n\ngo 1.26.0\n",
		".fleetlint.yaml": "version: 1\nextends: [fleetlint:recommended]\nfacts: {tier: 1, taskrunner: task}\n",
	}).Root
	runCLI(t, bare, "fix", "--apply")
	taskfile := read(bare, "Taskfile.yml")
	if strings.Contains(taskfile, "RUN") || !strings.Contains(taskfile, "- 'fleetlint check --fail-on error'") {
		t.Errorf("on the machine the Taskfile runs its commands directly:\n%s", taskfile)
	}
	if w := read(bare, ".github/workflows/check.yml"); !strings.Contains(w, "arduino/setup-task@") || !strings.Contains(w, "run: task check") {
		t.Errorf("workflow must install and call task:\n%s", w)
	}
}

// init reports everything it will act on without being told: stacks, the
// nested project, the task runner (and that there are two), the container.
// All of it is written as keys, so the file says what is checked.
func TestInitPicksUpTheSetup(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{
		"go.mod": "module x\n\ngo 1.26.0\n", "frontend/package.json": "{}",
		"justfile": "lint:\n    go vet ./...\n", "Taskfile.yml": "version: '3'\ntasks:\n  lint: go vet ./...\n",
		".devcontainer/devcontainer.json": "{}",
	}).Root
	// --tier 1 because a repository without a remote counts as an experiment,
	// and experiments are not asked for hooks or CI.
	code, out, errOut := runCLI(t, dir, "init", "--tier", "1")
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	for _, want := range []string{
		"facts:\n  tier: 1   # 1 production or public, 2 a tool you rely on, 3 an experiment\n  container: devcontainer\nscopes:",
		"  - path: .\n    stacks: [go]\n    taskrunner: just\n  - path: frontend\n    stacks: [node]\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("init output lacks %q:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "artifacts:") || strings.Contains(line, "discovered") {
			t.Errorf("an empty artifact list would say nothing is published, and observations are not written: %q", line)
		}
	}
	_, facts, _ := runCLI(t, dir, "facts")
	for _, want := range []string{"container    devcontainer", "taskrunner   just (lint)", "scope        frontend stacks=node"} {
		if !strings.Contains(facts, want) {
			t.Errorf("facts lack %q:\n%s", want, facts)
		}
	}
	// fix then writes for what was detected: no Makefile next to the justfile,
	// hooks that call just, a workflow that uses the dev container. The
	// config init wrote is untracked, which is no reason to refuse.
	if code, out, errOut := runCLI(t, dir, "fix", "--apply"); code != cli.ExitOK {
		t.Fatalf("fix: exit %d\n%s\n%s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "Makefile")); err == nil {
		t.Error("fix must not add a second task runner")
	}
	hooks, _ := os.ReadFile(filepath.Join(dir, ".pre-commit-config.yaml"))
	workflow, _ := os.ReadFile(filepath.Join(dir, ".github/workflows/check.yml"))
	if !strings.Contains(string(hooks), "entry: just check") || !strings.Contains(string(hooks), "eslint-frontend") {
		t.Errorf("hooks must call just and cover the nested project:\n%s", hooks)
	}
	if !strings.Contains(string(workflow), "devcontainers/ci@") || !strings.Contains(string(workflow), "runCmd: just check") {
		t.Errorf("the workflow must run just check in the dev container:\n%s", workflow)
	}
}

// The binary says which catalog it carries, on its own and in what it prints.
func TestVersionNamesTheCatalog(t *testing.T) {
	t.Parallel()
	_, out, _ := runCLI(t, t.TempDir(), "--version")
	if !strings.Contains(out, "fleetlint version ") || !strings.Contains(out, "\ncatalog ") || !strings.Contains(out, "github.com/fleetlint/catalog") {
		t.Errorf("--version must name the tool and the catalog:\n%s", out)
	}
	dir := testutil.GitFixture(t, map[string]string{"go.mod": "module x\n"}).Root
	if _, out, _ := runCLI(t, dir, "check"); !strings.Contains(out, ", catalog ") {
		t.Errorf("check must end with the versions:\n%s", out)
	}
}

// A repository that pins a catalog version is checked and fixed with that
// version's rules and templates, straight from the cache, and every output
// says so.
func TestPinnedCatalogFromTheCache(t *testing.T) {
	cache := t.TempDir()
	t.Setenv(fetch.CacheEnv, cache)
	entry := fetch.CachePath(filepath.Join(cache, "catalogs"), catalog.DefaultRepo, "v9.9.9")
	if err := fetch.WriteCacheEntry(entry, map[string][]byte{
		"presets/recommended.yaml": []byte("apiVersion: fleetlint.org/v1\nkind: Catalog\nmetadata: {name: pinned, version: 9.9.9}\nrules:\n  - {id: v9/only, title: t, kind: expr, severity: warning, expr: 'file(\".editorconfig\")', message: m, requirement: r, fix: {human: h, actions: [{template: editorconfig, to: .editorconfig}]}}\n"),
		"templates/editorconfig":   []byte("# from v9\n"),
	}, strings.Repeat("cd", 20)); err != nil {
		t.Fatal(err)
	}
	dir := testutil.GitFixture(t, map[string]string{
		"go.mod":          "module x\n",
		".fleetlint.yaml": "version: 1\ncatalog: {version: v9.9.9}\nextends: [fleetlint:recommended]\n",
	}).Root
	_, out, errOut := runCLI(t, dir, "check")
	if !strings.Contains(out, "v9/only *") || strings.Contains(out, "repo/") {
		t.Fatalf("only the pinned catalog's rule applies:\n%s\n%s", out, errOut)
	}
	if !strings.Contains(out, "catalog v9.9.9 (cdcdcdcdcdcd), pinned in .fleetlint.yaml") {
		t.Errorf("the report must name the pinned version:\n%s", out)
	}
	if code, out, errOut := runCLI(t, dir, "fix", "--apply"); code != cli.ExitOK {
		t.Fatalf("fix: exit %d\n%s\n%s", code, out, errOut)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ".editorconfig")); string(b) != "# from v9\n" {
		t.Errorf("the fix must write the pinned catalog's template, got %q", b)
	}
	if _, js, _ := runCLI(t, dir, "check", "--format", "json"); !strings.Contains(js, `"catalog": "v9.9.9 (cdcdcdcdcdcd), pinned in .fleetlint.yaml"`) {
		t.Errorf("json must name the pinned version:\n%s", js)
	}
}

// A repository with no programming-language stack (documentation, for one)
// still gets the shared hooks and a check workflow, without toolchain steps.
func TestFixWithoutAStack(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{
		"README.md":       "# notes\n\n## Install\n\nnothing\n",
		".fleetlint.yaml": "version: 1\nextends: [fleetlint:recommended]\nfacts: {tier: 1}\n",
	}).Root
	if code, out, errOut := runCLI(t, dir, "fix", "--apply"); code != cli.ExitOK {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	hooks, _ := os.ReadFile(filepath.Join(dir, ".pre-commit-config.yaml"))
	workflow, _ := os.ReadFile(filepath.Join(dir, ".github/workflows/check.yml"))
	if !strings.Contains(string(hooks), "gitleaks") || strings.Contains(string(hooks), "golangci") {
		t.Errorf("the shared hooks only:\n%s", hooks)
	}
	if !strings.Contains(string(workflow), "run: make check") || strings.Contains(string(workflow), "setup-go") {
		t.Errorf("a workflow without a toolchain step:\n%s", workflow)
	}
	var doc any
	for name, body := range map[string][]byte{"hooks": hooks, "workflow": workflow} {
		if err := yaml.Unmarshal(body, &doc); err != nil {
			t.Errorf("%s is not valid YAML: %v", name, err)
		}
	}
}

// init lists what the release publishes under facts.artifacts, with the
// workflows, so a reader sees what the release rules check; the list
// replaces detection, and check notes an image that appears later.
func TestInitListsArtifactsAndCheckNotesDrift(t *testing.T) {
	t.Parallel()
	build := func(image string) string {
		return "on:\n  push:\n    tags: ['v*']\njobs:\n  r:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: docker/build-push-action@v6\n        with:\n          push: true\n          tags: " + image + ":latest\n"
	}
	dir := testutil.GitFixture(t, map[string]string{
		"go.mod":                          "module x\n\ngo 1.26.0\n",
		".github/workflows/release.yml":   build("ghcr.io/x/${{ github.repository }}"),
		".github/workflows/release-2.yml": build("ghcr.io/x/b"),
	}).Root
	code, out, errOut := runCLI(t, dir, "init", "--tier", "1")
	if code != cli.ExitOK {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	want := "  artifacts:   # what the release publishes\n" +
		"    - kind: image\n      name: ghcr.io/x/b\n      workflows: [.github/workflows/release-2.yml]\n" +
		"    - kind: image\n      name: \"ghcr.io/x/${{ github.repository }}\"\n      workflows: [.github/workflows/release.yml]\n"
	if !strings.Contains(out, want) {
		t.Errorf("init output lacks\n%s\ngot:\n%s", want, out)
	}
	if _, facts, _ := runCLI(t, dir, "facts"); !strings.Contains(facts, "configured") || !strings.Contains(facts, "image ghcr.io/x/b (.github/workflows/release-2.yml)") {
		t.Errorf("facts must show the pinned artifacts:\n%s", facts)
	}
	_, _, errOut = runCLI(t, dir, "check")
	if strings.Contains(errOut, "detection also finds") {
		t.Errorf("the list init wrote matches detection; no note expected:\n%s", errOut)
	}
	if err := os.WriteFile(filepath.Join(dir, ".github/workflows/release-3.yml"), []byte(build("ghcr.io/x/c")), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, errOut = runCLI(t, dir, "check")
	if !strings.Contains(errOut, "fleetlint: .fleetlint.yaml: facts.artifacts lists image ghcr.io/x/b, image ghcr.io/x/${{ github.repository }}; detection also finds image ghcr.io/x/c (.github/workflows/release-3.yml). List it there, or leave it out on purpose") {
		t.Errorf("check must note the image the list lacks:\n%s", errOut)
	}
}

// The npm scripts are a Node project's task runner: fix adds the missing
// ones, keeps those that work and writes no Makefile that would hide them,
// and what the hook and the workflow call exists afterwards.
func TestFixKeepsNodeScripts(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{
		"package.json":      "{\n  \"name\": \"a\",\n  \"scripts\": {\n    \"test\": \"jest\",\n    \"lint\": \"eslint src && tsc\"\n  },\n  \"devDependencies\": {\"eslint\": \"^9\"}\n}\n",
		"package-lock.json": "{}", ".fleetlint.yaml": "version: 1\nextends: [fleetlint:recommended]\nfacts: {tier: 2}\n",
	}).Root
	code, out, errOut := runCLI(t, dir, "fix", "--apply")
	if code != cli.ExitOK || !strings.Contains(out, "note: package.json has new devDependencies") {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(out, "raise eslint from ^9 to ^10") {
		t.Errorf("an ESLint too old for the added plugins is named:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "Makefile")); err == nil {
		t.Error("a Makefile would take over from the scripts")
	}
	pkg, _ := os.ReadFile(filepath.Join(dir, "package.json"))
	for _, want := range []string{`"test": "jest"`, `"lint": "eslint src && tsc"`, `"check": "npm run lint && `, `"prettier": "^`} {
		if !strings.Contains(string(pkg), want) {
			t.Errorf("package.json lacks %s:\n%s", want, pkg)
		}
	}
	workflow, _ := os.ReadFile(filepath.Join(dir, ".github/workflows/check.yml"))
	hooks, _ := os.ReadFile(filepath.Join(dir, ".pre-commit-config.yaml"))
	if !strings.Contains(string(workflow), "run: npm run check") || !strings.Contains(string(hooks), "entry: npm run check") || strings.Contains(string(workflow), ".nvmrc") {
		t.Errorf("workflow and hook call the script, on a Node version that needs no missing file:\n%s", workflow)
	}
	if code, out, _ := runCLI(t, dir, "check"); code != cli.ExitOK {
		t.Errorf("no error is left:\n%s", out)
	}
}

// Every stack whose commands the catalog knows, and a repository without
// code, has no error left after fix.
func TestFixLeavesNoErrors(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]map[string]string{
		"docs":               {"README.md": "# Guide\n"},
		"go":                 {"go.mod": "module x\n\ngo 1.26.0\n"},
		"python":             {"pyproject.toml": "[project]\nname = \"x\"\nversion = \"0.1.0\"\n", "uv.lock": "version = 1\n"},
		"terraform":          {"main.tf": "variable \"a\" {}\n"},
		"helm":               {"Chart.yaml": "apiVersion: v2\nname: a\nversion: 0.1.0\n"},
		"ansible":            {"ansible.cfg": "[defaults]\n"},
		"swift":              {"Package.swift": "// swift-tools-version: 6.0\n"},
		"elixir":             {"mix.exs": "defmodule A.MixProject do\nend\n"},
		"java":               {"pom.xml": "<project/>\n"},
		"dotnet":             {"A.slnx": "<Solution/>\n", "src/App/App.csproj": "<Project/>\n", "src/App/packages.lock.json": "{}"},
		"php":                {"composer.json": "{\"name\": \"a/a\"}\n", "composer.lock": "{}"},
		"ruby":               {"Gemfile": "source 'https://rubygems.org'\n", "Gemfile.lock": "GEM\n"},
		"flutter":            {"pubspec.yaml": "name: a\n", "pubspec.lock": "packages: {}\n"},
		"cpp":                {"CMakeLists.txt": "project(a)\n"},
		"hugo":               {"hugo.toml": "title = 'a'\n"},
		"infra next to code": {"go.mod": "module x\n\ngo 1.26.0\n", "ansible.cfg": "[defaults]\n", "package.json": "{\"scripts\": {\"docs\": \"typedoc\"}}", "package-lock.json": "{}"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files[".fleetlint.yaml"] = "version: 1\nextends: [fleetlint:recommended]\nfacts: {tier: 2}\n"
			dir := testutil.GitFixture(t, files).Root
			if code, out, errOut := runCLI(t, dir, "fix", "--apply"); code != cli.ExitOK {
				t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
			}
			if code, out, _ := runCLI(t, dir, "check"); code != cli.ExitOK {
				t.Errorf("exit %d\n%s", code, out)
			}
			workflow, _ := os.ReadFile(filepath.Join(dir, ".github/workflows/check.yml"))
			if !strings.Contains(string(workflow), "run: make check") {
				t.Errorf("the workflow runs the Makefile:\n%s", workflow)
			}
			if name == "infra next to code" && !strings.Contains(string(workflow), "actions/setup-go") {
				t.Error("every stack at the root has its toolchain")
			}
		})
	}
}

// npm's placeholder test script always fails, so fix replaces it; any other
// test script is the project's own.
func TestFixReplacesThePlaceholderTestScript(t *testing.T) {
	t.Parallel()
	dir := testutil.GitFixture(t, map[string]string{
		"package.json":      `{"scripts": {"test": "echo \"Error: no test specified\" && exit 1"}}`,
		"package-lock.json": "{}", ".fleetlint.yaml": "version: 1\nextends: [fleetlint:recommended]\nfacts: {tier: 2}\n",
	}).Root
	if code, out, errOut := runCLI(t, dir, "fix", "--apply"); code != cli.ExitOK {
		t.Fatalf("exit %d\n%s\n%s", code, out, errOut)
	}
	pkg, _ := os.ReadFile(filepath.Join(dir, "package.json"))
	if strings.Contains(string(pkg), "no test specified") || !strings.Contains(string(pkg), `"test": "node --test`) {
		t.Errorf("the placeholder is replaced:\n%s", pkg)
	}
}
