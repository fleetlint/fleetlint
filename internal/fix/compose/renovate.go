package compose

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/fleetlint/fleetlint/internal/fix"
)

const renovateTemplate = "renovate.json"

// renovateConfig is the Renovate configuration fix writes. Only the settings
// the repository's stacks need are in it: a setting for a package manager the
// repository does not have is noise at best and a surprise at worst.
type renovateConfig struct {
	Schema              string          `json:"$schema"`
	Extends             []string        `json:"extends"`
	PostUpdateOptions   []string        `json:"postUpdateOptions,omitempty"`
	LockFileMaintenance map[string]any  `json:"lockFileMaintenance,omitempty"`
	PreCommit           map[string]bool `json:"pre-commit"`
	MinimumReleaseAge   string          `json:"minimumReleaseAge"`
}

// composeRenovate writes renovate.json for the project's stacks.
func (t Templates) composeRenovate(stack string, p fix.Project) ([]byte, error) {
	cfg := renovateConfig{
		Schema: "https://docs.renovatebot.com/renovate-schema.json",
		// The two customManagers presets update versions in Makefiles and in
		// workflow run steps that carry a `# renovate:` comment.
		Extends: []string{"config:recommended", "helpers:pinGitHubActionDigests", ":semanticCommits", "customManagers:makefileVersions", "customManagers:githubActionsVersions"},
		// The hook revisions fix writes are kept current too.
		PreCommit: map[string]bool{"enabled": true},
		// A release that is pulled within days never reaches the repository.
		MinimumReleaseAge: "3 days",
	}
	ids := make([]string, 0, 1+len(p.Nested))
	ids = append(ids, stack)
	for _, n := range p.Nested {
		ids = append(ids, n.Stack)
	}
	for _, id := range ids {
		d, ok := t.stack(id)
		if !ok {
			continue
		}
		for _, o := range d.PostUpdateOptions {
			if !slices.Contains(cfg.PostUpdateOptions, o) {
				cfg.PostUpdateOptions = append(cfg.PostUpdateOptions, o)
			}
		}
		// A package manager whose lockfile Renovate can refresh; Go's go.sum is not one.
		if d.LockfileMaintenance {
			cfg.LockFileMaintenance = map[string]any{"enabled": true, "schedule": []string{"before 6am on monday"}}
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
