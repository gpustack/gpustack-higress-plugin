# AGENTS.md

Guidance for AI coding agents (and humans) working in this repository.
CLAUDE.md points here; this file is the single source of truth.

## Project Overview

**GPUStack Higress Plugins** - A Python package that distributes Higress Proxy-Wasm plugins for GPUStack, with a FastAPI-based HTTP server for serving them.

- **Go plugins** in `extensions/` - Compiled to WebAssembly (`.wasm`) for Higress
- **Python package** `gpustack_higress_plugins/` - FastAPI server that serves the built `.wasm` files
- **Remote plugins** - Support fetching plugins from OCI registries (oras)

## Common Commands

### Setup

```bash
make venv         # Create .venv with python3 -m venv (NOT uv venv)
make install      # Install runtime deps with uv sync
make dev          # Install dev deps + pre-commit install (hooks run on git commit)
```

### Build

```bash
make build        # Build local Go plugins + fetch remote plugins (requires oras) + generate manifest + build wheel
make build-docker # Build wheel via Docker (for environments without Go toolchain or oras)
make clean        # Remove build artifacts in dist/ (uv.lock is preserved)
make clean-venv   # Remove .venv
make verify-whl   # Verify wheel contents against expected plugins (runs verify_whl.py)
```

`make build` gracefully skips remote plugins if `oras` is not installed (prints a warning).

### Go Plugins (run from repo root or via -C)

```bash
make -C extensions build PLUGIN_NAME=<name>   # Build single plugin
make -C extensions build-all                   # Build all local plugins only
make -C extensions build-all-with-remote       # Build local + fetch remote plugins (warn if oras missing)
make -C extensions watch PLUGIN_NAME=<name>    # Watch + rebuild (requires: brew install fswatch)
make -C extensions list                        # List local plugins with versions
make -C extensions list-remote                 # List remote plugins from remote_plugins.yaml
make -C extensions fetch-remote PLUGIN='oci://registry/name:tag|local-name|version'  # Fetch single remote plugin
make -C extensions fetch-all-remote               # Fetch all remote plugins from remote_plugins.yaml
```

### Testing

```bash
make test                                          # Run all Go plugin tests
make -C extensions test PLUGIN_NAME=<name>         # Test single plugin (go test -v ./...)
make -C extensions test-local PLUGIN_NAME=gpustack-ai-proxy  # Only the fork's GPUStack-local tests (~1 min vs ~5.5 min); full run before push, CI runs it
make -C extensions test-all                        # Test all plugins (stops on first failure)
```

### Lint and Format

```bash
make lint         # ruff check (rules: E, F, I, N, W; ignores E501) on gpustack_higress_plugins/ and scripts/
make format       # ruff check --fix + ruff format
make check-dirty  # Verify no uncommitted changes (used in CI)
```

### Docker

```bash
make image        # Build Docker image
GOPROXY=https://goproxy.cn,direct make image  # Build with custom Go proxy
make push         # Push to registry
```

## Architecture

### Python Package (`gpustack_higress_plugins/`)

- `main.py` - CLI entry point (`gpustack-plugins`), FastAPI app factory `create_app()`:
  - Mounts `server.py` router
  - Registers `GET /` → `{"status": "ok", "version": ...}` (health check endpoint)
  - Suppresses uvicorn access logs for `GET /` (health check noise filter)
- `server.py` - APIRouter at prefix `/wasm-plugins` with endpoints:
  - `GET /wasm-plugins/{name}/{version}/plugin.wasm`
  - `GET /wasm-plugins/{name}/{version}/metadata.txt`
- `plugins/` - Built `.wasm` + `metadata.txt` files (generated, not in git)
- `manifest.json` - Generated plugin index (not in git)

**CLI flags**: `gpustack-plugins start --port 8080 --host 0.0.0.0 --log-level [critical|error|warning|info|debug]`

**Embedding**: `from gpustack_higress_plugins import router, create_app` (embed in another FastAPI app)

**Wheel packaging**: uses `[tool.hatch.build.targets.wheel.force-include]` to include gitignored `plugins/` and `manifest.json`. Built with `uv build --wheel` (not `uv build`) to avoid the sdist→wheel path which can't find gitignored files.

### Go Plugins (`extensions/`)

Each plugin is an independent Go module with `main.go`, `go.mod`, `VERSION`. All modules are listed in `go.work`.

- **Build target**: `GOOS=wasip1 GOARCH=wasm -buildmode=c-shared`
- **Go version**: 1.24.4
- **Shared packages** live inside a plugin module and are imported by the others through a `replace` in `go.mod` (never copied): `gpustack-lb/wire` (the LB cross-binary contract, incl. the router's request context: length, body model, token estimate, image flag) and `gpustack-generic-proxy-router/tokenizer` (the BPE token estimator behind the router's own `tokenEstimation` — which feeds `gpustack-lb`'s `contextTokens` rule through the request context — and behind `gpustack-token-usage`'s `estimated_*_token` fields; `gpustack-lb` itself does not import it. The vendored tiktoken core and the embedded o200k vocabulary are under `tokenizer/tiktoken/`).

**Body copies.** Four plugins read a request body: `gpustack-generic-proxy-router` (model lookup + measurement, always for body-driven requests; also the MCP hub `tools/call`, to strip the provider namespace), `gpustack-lb`'s finisher (model rewrite, skipped when the router-published `bodyModel`/`bodyModelKey` already equal the chosen candidate's), `gpustack-mcp-provider` (its own copy: the JSON-RPC method and tool name, always for a POST on an MCP route) and `gpustack-token-usage` (its own copy: model, stream options and the request text for its estimate; for MCP, method and tool name). Anything else that needs something from the body takes it from what the router already publishes (the filter state `gpustack_request_context`: length, body model, token estimate, image flag) -- a `GetHttpRequestBody` is a copy per worker VM per in-flight request, and multimodal OOMs are made of those. Folding token-usage's text extraction onto the published measurement would drop one copy, and publishing method/tool from the router would drop the MCP copies; neither is done yet, so budget for them (see gpustack-lb's README and mcp-provider's).

The `metadata.txt` (Higress standard) is generated by `scripts/generate_metadata.py` with name, size, timestamps, and MD5.

**`PYTHON=true` trick**: `extensions/Makefile` defines `PYTHON ?= ...` (conditional assignment). Passing `PYTHON=true` on the command line overrides it so metadata calls become `true /path/to/generate_metadata.py ...` — the Unix `true` command ignores all arguments and exits 0. Used in the Docker go-builder stage so Python is not required there.

**Metadata generation context**:

- Local dev (`make build`): generated during `extensions/Makefile build-all` by calling `generate_metadata.py` via the local Python
- Docker build: go-builder runs `make build-all PYTHON=true` (metadata skipped); whl-builder then generates metadata with a `find ... | while read` loop after copying plugins from go-builder

### Scripts (`scripts/`)

- `generate_metadata.py` - Creates `metadata.txt` per plugin
- `generate_manifest.py` - Scans `plugins/` + `remote_plugins.yaml` → `manifest.json`; version sorting via `_version_sort_key()`; reads package version via `tomllib` (Python 3.11+) or `tomli` (3.10)
- `fetch_remote_plugins.py` - Pulls OCI plugins via oras; supports two modes:
  - Config-file mode: `--config remote_plugins.yaml` (fetches all configured plugins)
  - Single-plugin mode: `--source oci://... --name <name> --version <ver>`

### Version Management

- **Package version**: `pyproject.toml` holds placeholder `0.0.0`; CI (`release.yaml`) overwrites it from the git tag before building
- **Plugin version**: `extensions/<name>/VERSION` file (individual version string, e.g., `1.0.0`)
- Runtime version read via `importlib.metadata.version()` with fallback to pyproject.toml parsing (development without install)
- **Python requirement**: `>=3.10`; `tomli>=2.0` installed as dev dep on Python 3.10 (not needed on 3.11+)

## Plugin Details

Plugin-specific design notes, hazards and non-obvious behaviors live in each
plugin's own `extensions/<name>/README.md` under **Implementation Notes** —
not here. Descriptive plugin content belongs next to the code it describes;
this file carries only repo-wide guidance.

## Remote Plugins

Configured in `extensions/remote_plugins.yaml`. Require `oras` (`brew install oras`).

```yaml
default_registry: higress-registry.cn-hangzhou.cr.aliyuncs.com/plugins
remote_plugins:
  - source: ai-statistics:2.0.0    # uses default_registry
    name: ai-statistics
    version: 2.0.0
    digest: sha256:...         # optional, for pinning
  - source: oci://ghcr.io/higress-extensions/jwt-auth:1.1.0  # full OCI URL
    name: jwt-auth
    version: 1.1.0
```

`make build` fetches remote plugins automatically when `oras` is available; silently skips with a warning if not. Docker build always fetches them.

## Adding a New Plugin

1. Create `extensions/new-plugin/` with `main.go`, `go.mod`, `VERSION`
2. Add to `go.work` under the `use ()` directive
3. `make build`

## Excluding a Plugin from the Wheel (`.nopackage`)

Dropping a `.nopackage` file into a plugin directory keeps the source in the
repo but keeps its wasm out of the distribution. Currently used by
`gpustack-model-mapper` (6.0 MB raw / 1.7 MB deflated), which `gpustack-lb` in
`mode: context` replaces in place.

| Consumer | Behaviour |
| --- | --- |
| `extensions/Makefile` `build-all` | skips the directory |
| `extensions/Makefile` `list` | shows it tagged `[not packaged]` |
| `extensions/Makefile` `build PLUGIN_NAME=<name>` | **ignores the marker** — naming a plugin explicitly is the escape hatch |
| `extensions/Makefile` `test-all` | still runs its tests — the code is kept, so it must keep compiling |
| `scripts/verify_whl.py` | drops it from the expected set, and **fails** if it appears in the wheel anyway |

**Why a marker file rather than a list in the Makefile or a shared YAML**: the
Dockerfile's go-builder stage runs `make build-all PYTHON=true` with no Python
available (that is the point of the `PYTHON=true` trick), so it cannot parse a
YAML config; and `verify_whl.py` is invoked directly by the Dockerfile
(bypassing the Makefile), so it cannot receive a Makefile variable either. A
plain file next to the code is the only representation both sides read without
duplicating the fact. It survives go-builder's `rm -rf */*.go */go.mod */go.sum`.

The `verify_whl.py` failure on a present-but-excluded plugin is not defensive
padding: the wheel's `force-include` packages whatever sits in
`gpustack_higress_plugins/plugins/`, so a local `make build` over a stale
directory (from before the exclusion, or from a deleted plugin) silently ships
it again. `make clean` is the fix.

## CI

- **ci.yaml**: runs on push to main/develop and PRs — Go 1.24 + Python 3.11, `make test` → `make lint` → `make check-dirty` → Docker `whl-output` build (same Dockerfile as push/release: compiles Go, fetches remote plugins via oras, runs full `verify_whl.py`)
- **push.yaml**: runs on push to main — builds `whl-output` via Dockerfile (includes remote plugins via oras), uploads `.whl` as GitHub artifact `gpustack-higress-plugins-dist` (7 days), then builds and pushes `linux/amd64,linux/arm64` Docker image with tags `:latest`/`:main`; override registry with `vars.DOCKER_REPO`
- **release.yaml**: triggered by version tags (`v*.*.*` or `*.*.*`) — syncs `pyproject.toml` version from tag, builds whl + image via Dockerfile; uploads `.whl` as release asset; RC tags (`*rc*`) → TestPyPI + Docker without `:latest`; stable tags → PyPI + Docker with `:latest`

## Commit Messages

Conventional-commit style: `type(scope): summary`, then a blank line, then an optional body.

- **Summary**: imperative, no trailing period, **≤ 50 characters** (72 is the hard ceiling, not the target). `scope` is the plugin short name (`ai-proxy`, `lb`, `ext-auth`); omit it for repo-wide changes (`ci:`, `docs:`, `chore:`).
- **Body**: one paragraph per concern, **hard-wrapped at ≤ 72 characters per line**. Never leave a long line for the reader's terminal to wrap — GitHub renders body text pre-wrapped. Explain *why*; the diff already says *what*.
- **Issue references**: default to `refs #N` (or `refs gpustack/gpustack#N` across repos). Closing keywords (`Closes #N`, `Fixes #N`, `Resolves #N`) auto-close the issue on merge into the default branch and are used **only when a maintainer explicitly asks for it** — a merged PR is not automatically "issue resolved" (release pending, follow-ups, etc.).
- **Amend only unpushed commits.** Fixing message/format problems on a commit that was already pushed requires a new commit, not history rewrite.
- Check before committing: `git log -1 --format=%B | awk '{ print length($0) }'` — no line over 72.

## Pre-commit

`.pre-commit-config.yaml` runs `ruff` (lint + fix) and `ruff-format` on `gpustack_higress_plugins/` and `scripts/` before each commit. Installed automatically by `make dev`.

## Plugin Versioning Policy

Every plugin under `extensions/<name>/VERSION` follows one rule:

**Between two consecutive repository tags, each plugin bumps its version at
most once.**

- A change set that touches a plugin lands as a single version bump,
  sized to the change (patch for fixes, minor for features). Do NOT walk
  the version up in small steps while iterating — intermediate versions
  are a review-iteration artifact, not releases.
- Local / test-cluster iterations MUST NOT bump the version at all:
  rebuild and re-push the SAME tag (the registry distinguishes images by
  digest; `wasmplugin` picks up the new digest). If a running gateway
  has the old manifest cached, reference the image by digest to force
  the refresh.
- CI (the version-guard job in `.github/workflows/ci.yaml`) enforces
  this with release-window semantics, identical for PR and push events:
  attribution runs against the merge-base (a PR is judged only on its
  own commits), and the release window is the latest tag on the base
  branch. A plugin whose sources changed (README edits do not count —
  documentation is not behavior) must carry exactly one upward bump —
  OR may RETAIN a version already bumped earlier in the same window
  (a follow-up fix PR does not pay a second bump). A plugin whose
  sources are identical must keep its version. Fixing a violation
  means rewriting history to a single bump, not adding another one.
  Genuine exceptions go in `scripts/version-guard.exempt` in one of two
  forms: a plain `name` is a full skip (for plugins whose versioning
  genuinely cannot follow the policy, e.g. a vendored fork tracking an
  upstream scheme); `name @ <ref>` is a grandfather that ignores
  pre-policy history before `<ref>` for attribution and the bump count
  while keeping every other check active — it AUTO-LAPSES once the
  comparison base descends from `<ref>`, printing a note and never
  failing, so no manual cleanup is ever required. Every bypass stays
  visible in the log.
