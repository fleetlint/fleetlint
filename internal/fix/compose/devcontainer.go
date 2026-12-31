package compose

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/fleetlint/fleetlint/internal/fix"
	"github.com/fleetlint/fleetlint/internal/repo"
)

const devcontainerTemplate = "devcontainer.json"

const (
	devcontainerBase = "mcr.microsoft.com/devcontainers/base:ubuntu"
	// The environment is a second layer over the task runner: it provides
	// the toolchains and then asks the Makefile for the project's tools.
	devcontainerHooks = "if command -v prek >/dev/null 2>&1; then prek install; fi"
)

type devcontainer struct {
	Name              string                    `json:"name"`
	Image             string                    `json:"image"`
	Features          map[string]map[string]any `json:"features,omitempty"`
	ContainerEnv      map[string]string         `json:"containerEnv"`
	PostCreateCommand string                    `json:"postCreateCommand"`
}

// composeDevcontainer writes .devcontainer/devcontainer.json for the root
// stack and every further stack in the repository.
// devcontainerSetup hands over to the task runner after the container is
// created: its `tools` target when there is one, then the git hooks.
func devcontainerSetup(p fix.Project) string {
	probe := map[string]string{
		repo.RunnerJust: "just --summary 2>/dev/null | tr ' ' '\\n' | grep -qx tools",
		repo.RunnerTask: "task --list-all 2>/dev/null | grep -q '^\\* tools:'",
	}[p.Runner]
	if probe == "" {
		probe = "make -n tools >/dev/null 2>&1"
	}
	return "if " + probe + "; then " + runnerCmd(p) + " tools; fi; " + devcontainerHooks
}

func (t Templates) composeDevcontainer(stack string, p fix.Project) ([]byte, error) {
	nested := p.Nested
	dc := devcontainer{
		Name: "dev", Image: devcontainerBase, Features: map[string]map[string]any{},
		// A runner file with the container switch runs its commands directly when it sees this.
		ContainerEnv:      map[string]string{"IN_CONTAINER": "1"},
		PostCreateCommand: devcontainerSetup(p),
	}
	stacks := make([]string, 0, 1+len(nested))
	stacks = append(stacks, stack)
	for _, n := range nested {
		stacks = append(stacks, n.Stack)
	}
	for _, s := range stacks {
		if s == "" {
			continue // no stack: the base image is enough
		}
		d, _ := t.stack(s)
		env := d.Devcontainer
		if env.Feature == "" && env.Image == "" {
			return nil, fmt.Errorf("no dev container template for stack %q", s)
		}
		if env.Image != "" {
			dc.Image = env.Image
		}
		if env.Feature != "" {
			opts := map[string]any{}
			for k, v := range env.Options {
				opts[k] = v
			}
			dc.Features[env.Feature] = opts
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(dc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
