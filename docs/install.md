# 🖥️ Install

One Go core, delivered wherever you work — a scriptable CLI, a visual studio, a
native desktop app, a Docker image, a multi-tenant cloud, an autonomous
dispatcher, a cron scheduler, and a TypeScript SDK. All eight share the same
DSL, compiler, runtime, and logical run contract; only launch transport,
persistence, isolation, and process topology vary between local, container, and
cloud modes.

| Mode | Best for | Install |
|---|---|---|
| 🖥️ [**CLI**](#cli) | Scripted runs, CI/CD pipelines, quick iteration | `curl -fsSL https://iterion-cloud.github.io/iterion/install.sh \| sh` |
| 🌐 [**Web editor**](visual-editor.md) | Visual workflow design on your dev machine | Bundled with the CLI: `iterion studio` |
| 🪟 [**Desktop app**](desktop.md) | Native window with multi-project, OS keychain, auto-update | Download `iterion-desktop` from [Releases](https://github.com/iterion-cloud/iterion/releases/latest) |
| 🐳 [**Docker**](#docker) | Zero-install runs, reproducible CI, isolated environments | `docker run --rm ghcr.io/iterion-cloud/iterion:latest` |
| ☁️ [**Cloud / server**](cloud.md) | Multi-tenant deployment, shared run store, REST/WS API | `helm install iterion oci://ghcr.io/iterion-cloud/charts/iterion` |
| 🎼 [**Dispatcher**](dispatcher.md) | Autonomous loop — poll a tracker, dispatch a workflow per issue | Bundled with the CLI: `iterion dispatch iterion.dispatcher.yaml` |
| ⏰ [**Scheduler**](scheduling.md) | Cron or sub-minute keepalive runs without a resident Iterion daemon | Bundled with the CLI: `iterion schedule add … && iterion schedule install` |
| 📦 [**TypeScript SDK**](#typescript-sdk) | Programmatic invocation from Node/Deno/Bun apps | Not published to npm — build from source: `task sdk:ts:build` |

All eight use the same Go core. Pick CLI for automation, the web editor for daily editing, the desktop app for a one-click install with managed credentials, Docker for a self-contained runtime, cloud mode for a shared always-on instance, the dispatcher for an autonomous issue loop, the scheduler for recurring or keepalive runs, or the SDK, built from source, to embed Iterion in a Node/Deno/Bun application.

---

## CLI

```bash
curl -fsSL https://iterion-cloud.github.io/iterion/install.sh | sh
```

Or install to a custom directory (no sudo needed):

```bash
curl -fsSL https://iterion-cloud.github.io/iterion/install.sh | INSTALL_DIR=. sh
```

### Homebrew (macOS, Linux)

```bash
brew tap iterion-cloud/iterion https://github.com/iterion-cloud/iterion
brew install iterion
# Desktop app (macOS only):
brew install --cask iterion-desktop
```

Updates: `brew upgrade iterion` (and/or `brew upgrade --cask iterion-desktop`).

### Windows (PowerShell)

```powershell
Invoke-WebRequest -Uri "https://github.com/iterion-cloud/iterion/releases/latest/download/iterion-windows-amd64.exe" -OutFile iterion.exe
```

### Manual download

You can also download binaries from the [latest release](https://github.com/iterion-cloud/iterion/releases/latest). Builds are available for Linux, macOS (Intel + Apple Silicon), and Windows.

> **Want a native window instead of a CLI + browser?** See [Desktop App](desktop.md) — it ships an installable `.AppImage` / `.app` / `.exe` with the studio pre-wired, OS-keychain credentials and auto-update.

---

## Docker

The published image (`ghcr.io/iterion-cloud/iterion:latest`) bundles the `iterion` binary, `git`, Node 24 and the pinned `claude` / `codex` CLIs. Override the default `server` command for ad-hoc runs:

```bash
# One-off workflow run, mounting your project at /work
docker run --rm \
  -v "$PWD:/work" -w /work \
  -e ANTHROPIC_API_KEY \
  ghcr.io/iterion-cloud/iterion:latest \
  run workflow.bot --var pr_title="..."

# Editor/server on http://localhost:4891
docker run --rm -p 4891:4891 -v "$PWD:/work" -w /work \
  -e ANTHROPIC_API_KEY \
  ghcr.io/iterion-cloud/iterion:latest
```

The image is built by `.github/workflows/image.yml` on every main push and tag, and scanned by `.github/workflows/trivy.yml` post-build and weekly (non-blocking, findings land in the repo Security tab).

---

## Cloud (Helm)

```bash
helm upgrade --install iterion \
  oci://ghcr.io/iterion-cloud/charts/iterion \
  --version <semver> \
  -f values.yaml
```

Pick a `--version` from the [iterion releases](https://github.com/iterion-cloud/iterion/releases). The chart bundles server + runner Deployments, KEDA-based runner autoscaling on queue depth, and optional sandbox RBAC for per-run pods.

For the full operator runbook (secrets, NetworkPolicy, observability, resume, migration), see [cloud-deployment.md](cloud-deployment.md). For a quick architectural overview, see [cloud.md](cloud.md).

---

## TypeScript SDK

The TypeScript SDK in [`sdks/typescript/`](../sdks/typescript/) wraps the CLI with typed `run` / `resume` / `events` streaming for Node, Deno, and Bun apps. It is **not published to npm**: no registry serves `@iterion/sdk`, so it exists as source only. Build it from a checkout of this repository:

```bash
task sdk:ts:build   # emits sdks/typescript/dist/
```

Then depend on that directory by path from your application. The SDK shells out to the `iterion` binary, so install the [CLI](#cli) as well. See [`sdks/typescript/`](../sdks/typescript/) for the API reference.
