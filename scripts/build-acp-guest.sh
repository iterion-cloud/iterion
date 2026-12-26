#!/usr/bin/env bash
# Stage only release files from two dedicated, reviewed adapter trees.
# No install, shell profile, build-time secret or repository Docker context.
set -euo pipefail
umask 077
export LC_ALL=C
: "${ITERION_ACP_CLAUDE_ADAPTER:?absolute path to Claude dist/index.js}"
: "${ITERION_ACP_CODEX_ADAPTER:?absolute path to Codex dist/index.js}"
: "${ITERION_ACP_CLAUDE_CLI:?absolute path to the standalone Claude executable}"
: "${ITERION_ACP_CODEX_CLI:?absolute path to the standalone Codex executable}"
[[ "$ITERION_ACP_CLAUDE_ADAPTER" == /*/dist/index.js && "$ITERION_ACP_CODEX_ADAPTER" == /*/node_modules/@agentclientprotocol/codex-acp/dist/index.js ]] || {
    echo 'Prepare separate adapter directories as described in docs/acp-runner.md.' >&2
    exit 1
}
for adapter in "$ITERION_ACP_CLAUDE_ADAPTER" "$ITERION_ACP_CODEX_ADAPTER"; do
    [[ -f "$adapter" && ! -L "$adapter" ]]
done
for executable in "$ITERION_ACP_CLAUDE_CLI" "$ITERION_ACP_CODEX_CLI"; do
    [[ "$executable" == /* && -x "$executable" && -f "$executable" && ! -L "$executable" ]]
done

tmp=$(mktemp -d /tmp/iterion-acp-build-XXXXXXXX)
trap 'rm -rf -- "$tmp"' EXIT
export DOCKER_CONFIG="$tmp/docker" DOCKER_HOST=unix:///var/run/docker.sock
unset DOCKER_CONTEXT DOCKER_TLS_VERIFY DOCKER_CERT_PATH BUILDX_BUILDER
src="$tmp/context"
mkdir -p "$src"/{claude,codex}/bin "$DOCKER_CONFIG"
node=node:26.15.1-trixie-slim
docker image inspect --format '{{.Id}}' "$node" >/dev/null
claude=${ITERION_ACP_CLAUDE_ADAPTER%/dist/index.js}
codex=${ITERION_ACP_CODEX_ADAPTER%/dist/index.js}
for app in claude codex; do
    root=${!app}
    [[ -d "$root/dist" && ! -L "$root/dist" && -f "$root/package.json" && ! -L "$root/package.json" ]]
    cp -R "$root/dist" "$root/package.json" "$src/$app/"
done
[[ -d "$claude/node_modules" && ! -L "$claude/node_modules" ]]
cp -R "$claude/node_modules" "$src/claude/"
mkdir "$src/codex/node_modules"
modules=${codex%/@agentclientprotocol/codex-acp}
# The scratch npm installation has hoisted direct dependencies. Skip
# top-level hidden entries such as .bin, caches and lock metadata.
cp -R "$modules"/[a-zA-Z@]* "$src/codex/node_modules/"
if [[ -n $(find "$src" \( -name '.env' -o -name '.env.*' -o -name '.npmrc' -o -name '.git' -o -name '.ssh' -o -name '.aws' -o -name '.kube' -o -name 'auth.json' \) -print -quit) ]]; then
    echo 'Unexpected local configuration in the release tree.' >&2
    exit 1
fi
install -m 0555 "$ITERION_ACP_CLAUDE_CLI" "$src/claude/bin/claude"
install -m 0555 "$ITERION_ACP_CODEX_CLI" "$src/codex/bin/codex"
cp docker/acp/Dockerfile "$src/"
CGO_ENABLED=0 GOOS=linux go build -mod=vendor -trimpath -o "$src/iterion-acp-guest" ./cmd/iterion-acp-guest
chmod -R a+rX "$src"
docker build --network=none --pull=false --build-arg NODE_IMAGE="$node" --iidfile "$tmp/image" -q "$src" >/dev/null
id=$(cat "$tmp/image")
[[ "$id" =~ ^sha256:[0-9a-f]{64}$ ]]
tag=iterion-acp-guest:${id#sha256:}
if docker image inspect --format '{{.Id}}' "$tag" >"$tmp/existing" 2>/dev/null; then
    [[ $(cat "$tmp/existing") == "$id" ]] || { echo 'Guest tag already used by another image.' >&2; exit 1; }
else
    docker image tag "$id" "$tag"
fi
printf '%s\n' "$id"
