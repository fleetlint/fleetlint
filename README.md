<img src="assets/fleetlint.svg" alt="fleetlint logo" width="96" align="right">

# fleetlint

Policy for a fleet of repositories. fleetlint checks how a repository is set up (hooks, task runner, lint configuration, CI, release pipeline) against a catalog of rules, reports how far it is from compliant, and tells you or your coding agent how to close each gap.

It does not lint code. It checks that the things which lint, test, build and release the code are present, wired together and configured the way you decided they should be, in every repository, the same way.

## Install

On Linux and macOS, the install script puts the latest release into `~/.local/bin`, after checking its checksum, and its signature when `cosign` is installed:

```sh
curl --proto '=https' --tlsv1.2 -fsSL https://fleetlint.org/install.sh | sh
```

`sh -s -- <tag> ~/bin` picks a release and a directory ([`scripts/install.sh`](scripts/install.sh)). With a package manager or a container:

```sh
brew install fleetlint/tap/fleetlint                     # macOS, Linux
scoop bucket add fleetlint https://github.com/fleetlint/scoop-bucket
scoop install fleetlint/fleetlint                        # Windows
nix profile install github:fleetlint/nur#fleetlint      # Nix
mise use github:fleetlint/fleetlint                      # mise
docker run --rm -v "$PWD:/repo" ghcr.io/fleetlint/fleetlint check
go install github.com/fleetlint/fleetlint/cmd/fleetlint@latest
```

The [releases](https://github.com/fleetlint/fleetlint/releases) also carry archives for Linux, macOS and Windows and `.deb`, `.rpm`, `.apk` and Arch packages. Each release has `checksums.txt`, a signature bundle for it and one SBOM per archive and package; the release notes show the `cosign verify-blob` command. The container image is signed with cosign as well. In CI, use the [GitHub Action](https://github.com/fleetlint/action) (also on Gitea and Forgejo) or the [GitLab components](https://github.com/fleetlint/gitlab-components).

## Quickstart

```sh
cd your-repo
fleetlint                 # zero config: discovers stack, forge, tier; applies fleetlint:recommended
fleetlint init            # writes a .fleetlint.yaml with the detected tier, subprojects, stacks and published artifacts
fleetlint explain taskrunner/targets
fleetlint                 # findings marked * are the ones `fix` can repair
fleetlint fix             # dry run: files it would create, patterns it would add, files it would untrack
fleetlint fix --apply     # write them; existing files are never overwritten
fleetlint check -f agent  # task list for a coding agent, one commit per rule
fleetlint facts           # what was discovered, and where each value came from
fleetlint fleet a/ b/ c/  # many repositories: one HTML/Markdown/JSON report plus per-repo task lists
fleetlint fleet --from github:your-org   # or every repository of an owner
fleetlint fleet --discover ~/src         # or every repository below a directory
fleetlint fleet --discover ~/src --fix --apply --rule hooks/config-present   # one fix, everywhere
fleetlint baseline        # grandfather today's findings; from now on only new ones fail
```

Exit codes: 0 clean, 1 findings at or above `--fail-on` (default `error`), 2 configuration or usage error, 3 internal error.

Documentation: **[fleetlint.org](https://fleetlint.org/)** (source: [fleetlint/docs](https://github.com/fleetlint/docs)). The presets and the templates live in their own repository, [fleetlint/catalog](https://github.com/fleetlint/catalog); every binary embeds one version of it, and `fleetlint version` and every report say which; `fleetlint catalog version` shows the one a repository runs with. What the presets check and why is in [the baseline](https://fleetlint.org/baseline/), the tools per stack in [the stack profiles](https://fleetlint.org/stacks/), and the catalog behind the `slop/*` rules in [the slop catalog](https://fleetlint.org/slop/).

Organizations: a baseline catalog builds on the presets and adjusts them with `overrides:` (lock a rule, set a `min_severity` floor, forbid exceptions and disabling with `exceptions: false`, change severity or parameters) without restating them; CI and fleet runs pass `--require <catalog>` so a repository cannot drop the baseline unnoticed. A sources file gives catalogs names such as `org` and `team/<name>`; catalogs apply in the order they are listed, and reports name the catalog, by its label, that defined or weakened each rule. See [organisations](https://fleetlint.org/organisations/) and [fleet mode](https://fleetlint.org/fleet/). Hooks, CI and editors: [integrations](https://fleetlint.org/integrations/).

## Configuration

`.fleetlint.yaml` at the repository root (`fleetlint.yaml` is also accepted). Only `version: 1` is required; everything else is optional, and an unknown key is a configuration error (exit 2). The presets and rules of a repository are in this one file. Monorepos need nothing extra: workspace members from `go.work`, `pnpm-workspace.yaml`, `package.json` workspaces, Cargo `[workspace]`, `melos.yaml` and Gradle `settings.gradle` are discovered and evaluated as scopes, and so is a top-level directory with its own tracked manifest (a `frontend/` with a `package.json` next to a Go module); `scopes:` overrides the list, `scopes: []` disables it. A directory with a `.fleetlint.yaml` of its own is a scope too; run inside a scope, `fleetlint` reports on that scope under the root's policy.

```yaml
version: 1
extends:
  - fleetlint:recommended          # built-in preset
facts:
  tier: 1                          # 1 production or public, 2 a tool you rely on, 3 experiment
  visibility: public
scopes:                            # each path is checked as a project of its stacks
  - { path: ., stacks: [go], taskrunner: just }
  - { path: web, stacks: [node] }
overrides:                         # adjust rules the catalogs brought in
  hooks/pre-push-check: { enabled: false, reason: "CI runs the full check" }
  taskrunner/targets: { params: { required: [fmt, lint, test, check] } }
rules:                             # the repository's own rules
  - id: repo/arch-doc
    kind: expr
    severity: warning
    expr: file("docs/ARCHITECTURE.md")
    message: "architecture doc missing"
    fix: { human: "write docs/ARCHITECTURE.md" }
exceptions:
  - rule: ci/actions-pinned
    match: ".github/workflows/android.yml"
    reason: "flutter-action has no stable SHA"
    until: 2027-03-31
```

`extends` also takes your own catalogs (https with a digest, git, oci), and `catalog: { version: v0.7.0 }` runs another version of the catalog than the built-in one. Disabling a rule or lowering its severity requires a `reason`; both appear in the report. Exceptions cover individual findings, keep the rule running, and expire. Rule predicates are [CEL](https://cel.dev) over discovered facts and file accessors; see [writing rules](https://fleetlint.org/writing-rules/). The full reference for this file is [configuration](https://fleetlint.org/configuration/).

## Development

| Target | Purpose |
|---|---|
| `make check-fast` | before every commit: format, lint on new code, short tests, self-check |
| `make check` | definition of green: lint, race tests, coverage, audit, build, self-check |
| `make lint` / `make test` / `make cover` / `make audit` / `make build` | the individual gates |
| `make tools` | installs the pinned golangci-lint, govulncheck and gocover-cobertura |
| `make release` | checks, bumps the version from conventional commits, tags |

Requires Go 1.26 or newer (the build uses the toolchain named in `go.mod` and downloads it if needed) and, for `audit`, gitleaks; `make tools` installs the rest. Hooks: `prek install`. `make <target> CONTAINER=1` runs any target inside the dev container (`.devcontainer/`, needs Docker and the devcontainer CLI); the default is this machine. See `CONTRIBUTING.md`.

## Status

Releases before 1.0 may still change the configuration, catalog and JSON formats; `CHANGELOG.md` lists every change with a compatibility note. What is next and what is still unverified is in `docs/ROADMAP.md`.

## License

MIT, see `LICENSE`.

Files that fleetlint writes into your repository (`.fleetlint.yaml`, hook configuration, workflows, Makefile, linter configuration, dev container and the other templates) belong to that repository. Use, change and distribute them under whatever terms you like; no attribution or license notice is required for them.
