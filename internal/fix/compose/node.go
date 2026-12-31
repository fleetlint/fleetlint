package compose

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"

	"github.com/fleetlint/fleetlint/internal/fix"
	"github.com/fleetlint/fleetlint/internal/repo"
)

// scriptsTemplate holds the npm scripts for the contract targets.
const scriptsTemplate = "node/scripts.json"

// npm's own commands, as the recipes and scripts spell them.
const (
	npmAudit   = "npm audit --audit-level=high"
	npmInstall = "npm ci"
)

// packageManager is how a package manager other than npm spells them.
type packageManager struct{ lock, audit, install string }

var packageManagers = []packageManager{
	{"pnpm-lock.yaml", "pnpm audit --audit-level=high", "pnpm install --frozen-lockfile"},
	{"yarn.lock", "yarn npm audit --severity high", "yarn install --immutable"},
	{"bun.lock", "bun audit --audit-level=high", "bun install --frozen-lockfile"},
	{"bun.lockb", "bun audit --audit-level=high", "bun install --frozen-lockfile"},
}

// managerOf is the package manager whose lockfile lies in the package's
// directory, else at the root; ok is false for npm.
func managerOf(p fix.Project, dir string) (packageManager, bool) {
	for _, d := range []string{dir, ""} {
		if p.Has(path.Join(d, "package-lock.json")) {
			break
		}
		for _, m := range packageManagers {
			if p.Has(path.Join(d, m.lock)) {
				return m, true
			}
		}
	}
	return packageManager{}, false
}

// nodeLocked reports a lockfile of any package manager in dir.
func nodeLocked(p fix.Project, dir string) bool {
	if p.Has(path.Join(dir, "package-lock.json")) {
		return true
	}
	for _, a := range packageManagers {
		if p.Has(path.Join(dir, a.lock)) {
			return true
		}
	}
	return false
}

// watchRe matches a test script that keeps watching on a terminal.
var watchRe = regexp.MustCompile(`^vitest(\s+--?[a-z].*)?$`)

// nodeCommand fits a command to the package: its package manager, and a
// test script that would wait for changes instead of finishing.
func nodeCommand(cmd string, p fix.Project, dir string) string {
	if m, ok := managerOf(p, dir); ok {
		cmd = strings.NewReplacer(npmAudit, m.audit, npmInstall, m.install).Replace(cmd)
	}
	if test := scripts(p, dir)["test"]; p.Read != nil && p.Runner != repo.RunnerNPM && (test == "" || fix.PlaceholderScript(test)) {
		cmd = strings.ReplaceAll(cmd, "npm test", "node --test")
	}
	if watchRe.MatchString(scripts(p, dir)["test"]) {
		cmd = strings.ReplaceAll(cmd, "npm test", "npm test -- --run")
	}
	return cmd
}

// nodeTargets runs the package's own script where it has one of the
// target's name, and the template's command elsewhere.
func nodeTargets(targets map[string][]string, p fix.Project, dir string) map[string][]string {
	own := scripts(p, dir)
	out := make(map[string][]string, len(targets))
	for target, cmds := range targets {
		if s := own[target]; s != "" && !fix.PlaceholderScript(s) {
			if target == "test" {
				cmds = []string{"npm test"}
			} else {
				cmds = []string{"npm run " + target}
			}
		}
		fitted := make([]string, 0, len(cmds))
		for _, c := range cmds {
			fitted = append(fitted, nodeCommand(c, p, dir))
		}
		out[target] = fitted
	}
	return out
}

func scripts(p fix.Project, dir string) map[string]string {
	if p.Read == nil {
		return nil
	}
	text, _ := p.Read(path.Join(dir, "package.json"))
	var doc struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal([]byte(text), &doc) != nil {
		return nil
	}
	return doc.Scripts
}

// composeScripts returns the npm scripts template fitted to the package.
func (t Templates) composeScripts(p fix.Project) ([]byte, error) {
	plain, err := t.fragment(scriptsTemplate)
	return []byte(nodeCommand(plain, p, "")), err
}
