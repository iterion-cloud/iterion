#!/usr/bin/env bash
# The CLI rebuild (ADR-188): what release.yml's reproduce job runs, on its own
# runner, from a depth-1 clone of the tag. It rebuilds the studio frontend and
# every binary the release ships, and hands on only their sha256:
# verify-and-sign signs a binary of build-binaries only when it equals this
# rebuild.
#
# Usage:
#   reproduce-cli.sh OUT goos/goarch...
# reads from the environment RELEASE_VERSION, RELEASE_SHA and RELEASE_GO, as
# scripts/ci/build-cli.sh does, REPRODUCE_GOROOT: the Go it builds with,
# which the job installs from go.dev itself (scripts/ci/fetch-go.sh), and
# REPRODUCE_NODEROOT: the Node it builds the frontend with, which the job
# installs from nodejs.org itself (scripts/ci/fetch-node.sh) — neither through
# the channel the build legs use. It writes, OUT lying outside the
# checkout (a file in it would stamp the build vcs.modified):
#   OUT/SHA256SUMS       `<sha256>  iterion-<goos>-<goarch>[.exe]`, one line per target
#   OUT/frontend.sha256  the tree hash of the frontend it built
#   OUT/outputs          `sums=` (SHA256SUMS, its lines joined by commas) and
#                        `frontend=`, the job's outputs: verify-and-sign reads
#                        the rebuild from them, never from an artifact another
#                        job of the run could replace
#   OUT/bin/             the binaries, which nothing uploads
#
# It is the minimal recipe. It first re-executes itself under `env -i`,
# carrying PATH, TMPDIR (/tmp when unset) and the five variables above, with a fresh
# HOME, GIT_CONFIG_NOSYSTEM=1, GIT_CONFIG_GLOBAL=/dev/null and NODE_OPTIONS
# (the frontend build's heap) set here: no other variable of its caller —
# a git configuration, a Node, npm or corepack setting or an exported
# function — reaches git or the frontend build. The first bash still reads
# a BASH_ENV file: the workflow guards refuse BASH_ENV. The second run,
# marked by REPRODUCE_CLI_CLEAN, refuses any other entry of its environment
# (what `env -0` lists, an identifier or not) and any function. Each go
# command then runs under its own `env -i`, with only the variables written
# on its command — no GOFLAGS or GOEXPERIMENT among them, and a fresh HOME,
# so no go env -w file reaches it either. The toolchain's own go.env could
# still set them: `go env` under that same environment must say both are
# empty before anything is built.
set -euo pipefail

fail() {
	printf 'reproduce-cli: %s\n' "$1" >&2
	exit 1
}

clean_node_options=--max-old-space-size=4096
if [ -z "${REPRODUCE_CLI_CLEAN:-}" ]; then
	clean_home="$(mktemp -d)"
	exec env -i PATH="$PATH" TMPDIR="${TMPDIR:-/tmp}" RELEASE_VERSION="${RELEASE_VERSION:-}" RELEASE_SHA="${RELEASE_SHA:-}" RELEASE_GO="${RELEASE_GO:-}" REPRODUCE_GOROOT="${REPRODUCE_GOROOT:-}" REPRODUCE_NODEROOT="${REPRODUCE_NODEROOT:-}" HOME="$clean_home" GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null NODE_OPTIONS="$clean_node_options" REPRODUCE_CLI_CLEAN=1 bash "$(dirname "$0")/reproduce-cli.sh" "$@"
else
	# PWD, OLDPWD, SHLVL and _ are bash's own. env -0 lists what a child of this
	# shell inherits, in any bash build: compgen is absent from a bash built
	# without programmable completion (nixpkgs' non-interactive bash).
	while IFS= read -r -d '' entry; do
		name=${entry%%=*}
		case "$name" in
		PATH | TMPDIR | RELEASE_VERSION | RELEASE_SHA | RELEASE_GO | REPRODUCE_GOROOT | REPRODUCE_NODEROOT | HOME | GIT_CONFIG_NOSYSTEM | GIT_CONFIG_GLOBAL | NODE_OPTIONS | REPRODUCE_CLI_CLEAN | PWD | OLDPWD | SHLVL | _) ;;
		# An exported function travels as BASH_FUNC_<name>%%, imported by this shell or not.
		BASH_FUNC_*) fail "REPRODUCE_CLI_CLEAN is set and the shell holds functions it did not define: $name" ;;
		*) fail "REPRODUCE_CLI_CLEAN is set and the environment carries $name: the rebuild runs only in the environment it writes itself" ;;
		esac
	done < <(env -0)
	[ "$(declare -F)" = "declare -f fail" ] || fail "REPRODUCE_CLI_CLEAN is set and the shell holds functions it did not define: $(declare -F)"
	[ "${GIT_CONFIG_NOSYSTEM:-}" = 1 ] && [ "${GIT_CONFIG_GLOBAL:-}" = /dev/null ] && [ "${NODE_OPTIONS:-}" = "$clean_node_options" ] || fail "REPRODUCE_CLI_CLEAN is set and GIT_CONFIG_NOSYSTEM, GIT_CONFIG_GLOBAL or NODE_OPTIONS is not the value this script writes"
	[ -d "${HOME:-}" ] && [ -z "$(ls -A "$HOME")" ] || fail "REPRODUCE_CLI_CLEAN is set and HOME \"${HOME:-}\" is no empty directory"
fi

# Whole-value patterns: [[ =~ ]] matches the value, newlines included, where
# grep -x would match any one of its lines.
target_re='^(linux|darwin|windows)/(amd64|arm64)$'
version_re='^[0-9]+\.[0-9]+\.[0-9]+$'
sha_re='^[0-9a-f]{40}$'

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$@"
	else
		shasum -a 256 "$@"
	fi
}

# tree_hash is build-cli.sh's: the sha256 of the sorted listing of each
# file's sha256 and relative path. Any failure fails the hash.
tree_hash() {
	(
		set -euo pipefail
		cd "$1" || exit 1
		find . -type f | LC_ALL=C sort | while IFS= read -r f; do
			sha256 "$f" || exit 1
		done
	) | sha256 | awk '{print $1}'
}

[ "$#" -ge 2 ] || fail "usage: reproduce-cli.sh OUT goos/goarch..."
out_arg="$1"
shift
[[ ${RELEASE_VERSION:-} =~ $version_re ]] || fail "RELEASE_VERSION is \"${RELEASE_VERSION:-}\", want X.Y.Z"
[[ ${RELEASE_SHA:-} =~ $sha_re ]] || fail "RELEASE_SHA is \"${RELEASE_SHA:-}\", want a full commit SHA"
[[ ${RELEASE_GO:-} =~ $version_re ]] || fail "RELEASE_GO is \"${RELEASE_GO:-}\", want X.Y.Z"
[ -x "${REPRODUCE_GOROOT:-}/bin/go" ] || fail "REPRODUCE_GOROOT is \"${REPRODUCE_GOROOT:-}\", which holds no bin/go"
[ -x "${REPRODUCE_NODEROOT:-}/bin/node" ] || fail "REPRODUCE_NODEROOT is \"${REPRODUCE_NODEROOT:-}\", which holds no bin/node"
for target in "$@"; do
	[[ $target =~ $target_re ]] || fail "target \"$target\" is no goos/goarch"
done

root="$(git rev-parse --show-toplevel)"
cd "$root"
root="$(pwd -P)"
# OUT is refused inside the checkout before anything is written there. Its
# parent directory must exist.
out_parent="$(cd "$(dirname "$out_arg")" 2>/dev/null && pwd -P)" || fail "the parent of $out_arg does not exist"
out_dir="$out_parent/$(basename "$out_arg")"
case "$out_dir/" in
"$root"/*) fail "$out_arg lies inside the checkout $root: write it outside" ;;
esac
[ ! -e "$out_dir" ] || fail "$out_dir already exists: it holds only what this rebuild writes"

# A build reads the tree it was handed, in a clone: Go stamps a worktree
# (a .git file) with its parent checkout's revision, and anything beside the
# tracked files — ignored ones, every untracked file, an index entry marked
# skip-worktree or assume-unchanged — could enter the build unseen.
[ -d .git ] || fail "$root is no clone (its .git is not a directory): Go would stamp another checkout's revision"
dirty="$(git -c status.showUntrackedFiles=all status --porcelain --ignored)" || fail "git status failed"
[ -z "$dirty" ] || fail "the tree holds files beyond its commit: $dirty"
entries="$(git ls-files -v)" || fail "git ls-files failed"
hidden="$(awk '/^([a-z]|S) /' <<<"$entries")"
[ -z "$hidden" ] || fail "the index hides changes (skip-worktree or assume-unchanged): $hidden"
head="$(git rev-parse HEAD)"
[ "$head" = "$RELEASE_SHA" ] || fail "HEAD is $head, the release is $RELEASE_SHA"

# The build's PATH holds the Go of REPRODUCE_GOROOT and the git it stamps the
# revision with, nothing else.
tool_path="$REPRODUCE_GOROOT/bin:$(dirname "$(command -v git)")"
build_home="$(mktemp -d)"
goenv="$(env -i PATH="$tool_path" HOME="$build_home" GOENV=off GOTOOLCHAIN=local go env GOVERSION GOFLAGS GOEXPERIMENT)" || fail "go env failed"
[ "$goenv" = "go$RELEASE_GO" ] || fail "go env under the build's environment says \"$goenv\", want go$RELEASE_GO with GOFLAGS and GOEXPERIMENT empty"

# The frontend builds with REPRODUCE_NODEROOT's node and corepack: its bin
# directory comes first on the build's PATH. NODE_OPTIONS is this script's.
want_node="v$(cat .node-version)"
have_node="$("$REPRODUCE_NODEROOT/bin/node" -p process.version)"
[ "$have_node" = "$want_node" ] || fail "node is $have_node, .node-version says $want_node"
(
	PATH="$REPRODUCE_NODEROOT/bin:$PATH"
	cd studio
	corepack pnpm install --frozen-lockfile --prefer-offline
	corepack pnpm exec vite build
)
frontend="$(tree_hash studio/dist)" || fail "hashing studio/dist failed"
cp -R studio/dist/. pkg/server/static/

mkdir -p "$out_dir/bin"
commit="${RELEASE_SHA:0:12}"
ldflags="-s -w -X github.com/iterion-cloud/iterion/pkg/internal/appinfo.Version=v${RELEASE_VERSION} -X github.com/iterion-cloud/iterion/pkg/internal/appinfo.Commit=${commit}"
for target in "$@"; do
	goos="${target%/*}"
	goarch="${target#*/}"
	ext=""
	if [ "$goos" = "windows" ]; then ext=".exe"; fi
	name="iterion-${goos}-${goarch}${ext}"
	bin="$out_dir/bin/$name"
	env -i PATH="$tool_path" HOME="$build_home" CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" GOAMD64=v1 GOARM64=v8.0 GOWORK=off GOENV=off GOTOOLCHAIN=local go build -mod=vendor -trimpath -ldflags="$ldflags" -o "$bin" ./cmd/iterion
	info="$(env -i PATH="$tool_path" HOME="$build_home" GOENV=off GOTOOLCHAIN=local go version -m "$bin")" || fail "go version -m $name failed"
	printf '%s\n' "$info"
	[ "${info%%$'\n'*}" = "$bin: go$RELEASE_GO" ] || fail "$name records another Go than go$RELEASE_GO"
	for setting in CGO_ENABLED=0 "GOOS=$goos" "GOARCH=$goarch" "vcs.revision=$RELEASE_SHA" vcs.modified=false; do
		grep -Eq "^[[:space:]]+build[[:space:]]+${setting}\$" <<<"$info" || fail "$name does not record $setting"
	done
	(cd "$out_dir/bin" && sha256 "$name") >> "$out_dir/SHA256SUMS"
done
printf '%s\n' "$frontend" > "$out_dir/frontend.sha256"
sums="$(paste -sd, "$out_dir/SHA256SUMS")"
printf 'sums=%s\nfrontend=%s\n' "$sums" "$frontend" > "$out_dir/outputs"
cat "$out_dir/SHA256SUMS" "$out_dir/frontend.sha256"
