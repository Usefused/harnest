# Installation and releases

## Install the standalone CLI

Harnest releases contain a native `harnest` executable with the matching Python
SDK, official adapter wheels and native `uv` bootstrapper embedded directly inside it. The installer
supports macOS and Linux on AMD64 and ARM64 and does not require a preinstalled
Python. Normal Harnest commands use the installed managed environment
automatically.

Install the latest release from the canonical repository:

```bash
curl -fsSL \
  https://raw.githubusercontent.com/Usefused/harnest/main/install.sh |
  sh
```

The installer prints the resolved version, CLI destination, and managed-runtime
destination and requires an explicit `y` confirmation before downloading or
installing anything. It fails closed when no terminal is available. CI and
other deliberately non-interactive callers must opt in explicitly:

```bash
curl -fsSL \
  https://raw.githubusercontent.com/Usefused/harnest/main/install.sh |
  HARNEST_YES=1 sh
```

For a pinned version or a fork, set variables on the `sh` process receiving the
script:

```bash
curl -fsSL \
  https://raw.githubusercontent.com/Usefused/harnest/main/install.sh |
  HARNEST_VERSION=v0.1.18 HARNEST_REPO=Usefused/harnest sh
```

`HARNEST_VERSION` accepts a release version with or without the leading `v`.
When omitted, the installer follows the repository's latest GitHub Release.
`HARNEST_REPO` defaults to `Usefused/harnest` and accepts an
`owner/repository` override. Set `GITHUB_TOKEN` for a private fork; the installer
does not print it.

The installer downloads the platform archive and `checksums.txt` from the same
GitHub Release, requires a matching SHA-256 entry, and verifies the archive
before extracting it. The executable rejects its embedded wheel if the wheel
metadata differs from the CLI version. The installer then:

- creates or updates a dedicated virtual environment at
  `${HARNEST_RUNTIME_DIR:-$HOME/.harnest/runtime}`;
- asks the executable to install its embedded wheel and Python dependencies;
  and
- atomically installs the native executable at
  `${HARNEST_INSTALL_DIR:-$HOME/.local/bin}/harnest`.

The installer checks versioned Python commands from 3.14 down to 3.11, then
`python3` and `python`, and uses the first interpreter that actually reports
Python 3.11 or newer. This avoids selecting an older operating-system `python3`
when a supported Homebrew, pyenv, or other installation is present. If none is
compatible, embedded `uv` installs pinned CPython 3.14 under the Harnest data
directory and creates the runtime from it. Harnest does not modify the system
Python installation. `HARNEST_BOOTSTRAP_PYTHON` requires an exact host
interpreter instead of allowing the managed fallback.

`HARNEST_PYTHON` is different: it overrides the interpreter used later by the
`harnest` command. The CLI normally resolves Python in this order: `--python`,
`HARNEST_PYTHON`, the managed `HARNEST_RUNTIME_DIR`, then supported versioned
interpreters (`python3.14` down to `python3.11`) and `python3` on `PATH`.
Managed agent, Studio, and pack CLI environments also prefer any compatible
system Python (`--python-preference system`, matching `>=3.11,<3.15` for Studio
and pack CLI runtimes or the agent's declared `spec.runtime.version`) before
falling back to a `uv`-managed Python 3.14 download.

Add the install directory to `PATH` if necessary, then verify both layers:

```bash
harnest --version
harnest doctor
```

The managed runtime is private implementation state. Users run the native CLI;
they do not activate the runtime or call `python -m harnest.cli`. When the
installer finds Harnest's retired Python launcher in a writable directory, it
replaces that launcher in place so `harnest` resolves correctly immediately.
An explicit `HARNEST_INSTALL_DIR` is always respected. For other collisions or
non-writable locations, the installer prints one PATH setup command before the
normal, portable `harnest ...` workflow.

That private CLI runtime is not shared with authored agents. Released
`compile`, `test`, and `serve` commands use the embedded `uv` and wheel to
synchronize each agent's `pyproject.toml` into fingerprinted production runtime,
development, and eval environments below its `.harnest/` directory. The corresponding
`harnest-runtime.lock`, `harnest-development.lock`, or `harnest-eval.lock` covers the
embedded release wheel, selected framework, authored and extension dependencies,
optional source capabilities, profile tools, and every transitive dependency.
Commit each used lock after review. CI should frozen-sync the profiles it runs
to reject a missing or stale lock before dependency installation. Commands lease the selected
environment for their complete execution lifetime. Once a replacement is
published, Harnest removes older unleased fingerprints before the command exits;
an overlapping command keeps its environment until that lease is released. An
IDE-linked environment is also retained until `harnest env sync` retargets the
link. That command writes `python.defaultInterpreterPath` to the shared
`.vscode/settings.json` used by VS Code-compatible editors, including Antigravity
IDE and Windsurf, and by the Codex IDE extension's host editor. It preserves an
explicit interpreter choice. The Python extension uses this default only before
it has selected an interpreter for that workspace; select `.venv/bin/python`
once in an already-open workspace if needed. Codex desktop, Codex CLI, and
Antigravity 2.0 are separate agent applications; their terminal commands can use
`.venv/bin/python` but do not inherit a VS Code interpreter setting.

Rerunning the installer upgrades the managed runtime from the new executable
before atomically replacing the installed executable. For a review-first
installation, download `install.sh`, inspect it, then execute the local file
with the same environment variables.

Upgrading the Harnest installation and upgrading an authored agent repository
are separate operations. After installing a newer CLI, inspect an older agent's
filesystem migration without changing it:

```bash
harnest upgrade existing-agent
```

Resolve any reported manual blockers, commit or otherwise preserve current
work, and then opt into the planned rewrites and moves:

```bash
harnest upgrade existing-agent --apply
```

The apply command prints its fresh effective plan, verifies its source hashes,
and writes recovery copies under `.harnest/upgrade-backups/<id>/` before
touching authored files. The
committed `harnest.lock` records the project schema, not the installed CLI or
framework package version. Repositories that predate lifecycle-owned storage
receive the minimal shared `MemoryStore` in `lib/storage.py` and the required
session-store and checkpointer factories in `extensions/storage.py`. Existing
partial or custom storage is reported as a manual blocker rather than guessed.
Review the resulting diff, run `harnest test`, and compile before deployment.

Harnest releases also define the supported ADK and LangGraph version ranges.
Those bounds are published in Harnest's `pyproject.toml`, installed with the
matching wheel, and deliberately omitted from scaffolded agent projects.
Environment synchronization rejects an agent declaration of a compiler-owned
framework package. Compilation checks
the installed selected framework against the release's bounds in both managed
and advanced mode. To use a newer framework, install a newer Harnest release
that declares support; do not change the agent dependency project.
Direct ADK or LangGraph imports in advanced mode do not bypass this check.

## Publish a release

Releases use GoReleaser v2.18 or newer. Each platform archive contains:

- the native `harnest` executable built from `cmd/harnest`, including its
  version-matched SDK and adapter wheels and platform-native `uv` bootstrapper;
- `THIRD_PARTY_NOTICES.md` and the redistributed `uv` license;
- `README.md`; and
- the Apache 2.0 `LICENSE`.

GoReleaser also publishes `checksums.txt` with SHA-256 checksums for every
archive and attaches the SDK and adapter wheels
(`internal/runtimewheel/assets/harnest*.whl`) to the GitHub Release and
`checksums.txt` via `extra_files`. Releases are explicitly targeted at
`Usefused/harnest`, matching the installer's default source.

Release Please derives semantic versions from Conventional Commit messages and
maintains a reviewable release PR. `fix:` produces a patch, `feat:` produces a
minor, and a `!` or `BREAKING CHANGE:` produces a major. Documentation, tests,
and maintenance commits do not release by themselves. The release PR updates
`pyproject.toml`, `src/harnest/compatibility.py`, the release manifest, and the
changelog together. `scripts/finalize_release_changelog.py` folds authored
`## Unreleased` notes into the proposed release heading and validates tags
against the active release line (stopping at upward semver restarts such as
`0.3.1 -> 2.9.0` so archived history never blocks new releases, while still
rejecting duplicate headings in the active line). Merging the release PR creates
the matching tag and GitHub Release.

GoReleaser refuses to package a tag unless both checked-in version sources match
it. It builds the embedded wheel from disposable staged inputs; this preserves
the reviewed source version for releases while allowing local snapshot versions
without modifying the checkout. Whenever framework support changes, update the
bounded framework constraints together in `pyproject.toml` and
`src/harnest/frameworks/frameworks.json`, then copy that file to
`internal/frameworks/frameworks.json`; Python and Go tests fail if they drift.
See [frameworks.md](frameworks.md). A release
machine needs Go 1.24 or newer, Python 3.11 or newer, the build dependencies
from `.[adk,quality]` and `./packages/harnest-adk` with `requirements/frameworks.txt` constraints, GoReleaser, and permission to download the pinned `uv` assets and
publish to the GitHub repository.

The embedded SDK wheel also contains `harnest_builder`, its fixed browser asset set,
and the compiled Studio assistant with the release's authoring skills. Pass
`--no-studio` to `scripts/build_runtime_wheel.py` when building a lean
standalone runtime wheel without Studio assets. The wheel
staging script compiles against staged release sources and pins the `studio`
extra to the assistant's framework version. No assistant compilation occurs on
first use. Keep Studio's environment separate from authored agent environments;
its cache key includes the release wheel contents.

CI builds a release-equivalent native CLI on Linux, macOS, and Windows, then runs
`scripts/smoke_studio_release.py --cli PATH`. That check starts Studio outside the
checkout, verifies default/current and explicit workspaces, authenticated API
access, browser assets, cache reuse, and the packaged assistant server without a
model call. Run the same check against extracted release binaries when changing
packaging or startup. The first run needs access to managed Python and dependency
downloads.

Run the full non-live checks and a local package build first:

```bash
make test
make example-test
goreleaser check
goreleaser release --snapshot --clean
```

Inspect the snapshot archives under `dist/` and run `harnest runtime install`
from an extracted binary to verify its embedded wheel. Normal publication is
performed by merging the Release Please PR; do not create release tags by hand.
To retry artifact packaging for an existing Release Please release, dispatch
the `Release` workflow with its `vX.Y.Z` tag and, optionally, its expected SHA.

The release package is the standalone compiler, test runner, and agent server.
After installation, the normal local workflow is `harnest init`, `harnest
test`, `harnest compile`, `harnest serve`, and `harnest doctor`.

The Go binary also embeds the `harnest-authoring` coding-agent skill. Run
`harnest skills install` from a project root to install it for the detected
coding agent, or select `--target agents|codex|claude|cursor|copilot`. This
project-local guidance is separate from runtime skills authored under an
agent's `skills/` directory.
An existing project-local copy is intentionally preserved across Harnest
upgrades. Review local customizations, then run `harnest skills install --force`
when the project should receive the release's updated authoring guidance.

## GitHub Actions

`.github/workflows/ci.yml` is the single validation pipeline for pull requests
and pushes to `main`; other branch pushes do not duplicate PR checks. A newer
run on the same source branch cancels the previous run and its child jobs.
The pipeline retains the quality and native-platform matrices and calls the
reusable framework-compatibility and extension checks. Compatibility checks
also retain their independent daily schedule and manual trigger.

After successful core checks on `main`, a final job calls
`.github/workflows/release-please.yml` to open or update the release PR within
the same pipeline using GitHub's built-in `GITHUB_TOKEN` (no custom PAT secret
to rotate; ensure GitHub Actions is allowed to create pull requests in repo
settings). Manual release preparation remains available.

When the release PR is merged and its `main` CI run succeeds, Release Please
creates the version tag and GitHub Release, then invokes
`.github/workflows/release.yml` directly via `workflow_call` with the released
tag and commit SHA. `release.yml` verifies the tag, source versions, and
existing release before GoReleaser attaches platform archives and checksums.
A manual dispatch reruns packaging without moving the tag or replacing Release
Please's release notes.

Official Harnest Extensions publish independently through
`.github/workflows/publish-extensions.yml`. Configure a PyPI Trusted Publisher
for `harnest-extension-threadify`, using
owner `Usefused`, repository `harnest`, workflow `publish-extensions.yml`, and
GitHub environment `pypi`. The workflow uses OIDC and
therefore must not receive a PyPI API token.

Tag Threadify as `harnest-extension-threadify-v<version>`. A manual dispatch from `main` requires
selecting exactly one extension. Before building, the workflow rejects a
mismatch between that extension's tag, `pyproject.toml`, and `extension.yaml`.
The CI coordinator uses `scripts/ci_changes.py` to select checks from the push
or PR diff. Extension changes build, install-check, test, and complexity-check
the official extensions through `validate-extensions.yml`, without publishing.
Extension-only changes skip the core and compatibility matrices; mixed changes
run both sets of checks in one pipeline. Manual CI runs validate both. Branch
protection should require the corresponding extension build checks. Extension
publishing starts only on matching tags or a manual dispatch; immutable tag
publication is not cancelled by newer branch commits.
