#!/usr/bin/env bash
# The CLI release build (ADR-188): what release.yml's frontend and
# build-binaries jobs run, and reproducibility.yml's dry run with them.
# scripts/ci/reproduce-cli.sh rebuilds the same bytes from the tag on another
# runner, and verify-and-sign signs a binary only when both agree.
#
# Usage:
#   build-cli.sh frontend TAR
#       Builds the studio frontend once (Node from .node-version, pnpm from
#       package.json's packageManager), packs it into TAR and prints
#       `tree=<hash>`, the tree hash every binary job checks.
#   build-cli.sh binary TAR OUT
#       Builds OUT/iterion-<goos>-<goarch>[.exe], with the frontend TAR holds
#       embedded.
# TAR and OUT lie outside the checkout: a file the build leaves in it would
# stamp the next build of the same tree vcs.modified.
#
# binary reads, from the environment:
#   TARGET           goos/goarch
#   RELEASE_VERSION  X.Y.Z, the version the ref job proved
#   RELEASE_SHA      the full commit the ref job proved, checked out here
#   RELEASE_GO       X.Y.Z, the one Go of the release (the toolchain job's)
#   FRONTEND_TREE    the tree hash the frontend job printed
#
# The build runs under `env -i` with its Go environment written out:
# CGO_ENABLED=0, GOAMD64 and GOARM64 at their defaults, GOWORK off, GOENV off
# (no go env -w file reaches the build), GOTOOLCHAIN local (the Go installed
# is the Go that builds), a fresh HOME. GOFLAGS and GOEXPERIMENT are unset,
# and the toolchain's own go.env must leave them empty: `go env` says so
# under that same environment before the build. Commit is the first 12
# characters of RELEASE_SHA: `git rev-parse --short` depends on the clone's
# object count, and -trimpath keeps -ldflags out of the buildinfo, so no
# reader could recover it.
set -euo pipefail

fail() {
	printf 'build-cli: %s\n' "$1" >&2
	exit 1
}

# Whole-value patterns: [[ =~ ]] matches the value, newlines included, where
# grep -x would match any one of its lines.
target_re='^(linux|darwin|windows)/(amd64|arm64)$'
version_re='^[0-9]+\.[0-9]+\.[0-9]+$'
sha_re='^[0-9a-f]{40}$'
hash_re='^[0-9a-f]{64}$'

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$@"
	else
		shasum -a 256 "$@"
	fi
}

# tree_hash prints the hash of a directory's files: the sha256 of the sorted
# listing of each file's sha256 and relative path. reproduce-cli.sh computes
# the same hash over its own frontend build. Any failure fails the hash.
tree_hash() {
	(
		set -euo pipefail
		cd "$1" || exit 1
		find . -type f | LC_ALL=C sort | while IFS= read -r f; do
			sha256 "$f" || exit 1
		done
	) | sha256 | awk '{print $1}'
}

root="$(git rev-parse --show-toplevel)"
cd "$root"
root="$(pwd -P)"

# outside_root refuses a path inside the checkout, before anything is written
# there. Its parent directory must exist.
outside_root() {
	parent="$(cd "$(dirname "$1")" && pwd -P)" || fail "the parent of $1 does not exist"
	case "$parent/$(basename "$1")/" in
	"$root"/*) fail "$1 lies inside the checkout $root: write it outside" ;;
	esac
}

# A build reads the tree it was handed, in a clone: Go stamps a worktree
# (a .git file) with its parent checkout's revision, and anything beside the
# tracked files — ignored ones, every untracked file, an index entry marked
# skip-worktree or assume-unchanged — could enter the build unseen.
pristine() {
	[ -d .git ] || fail "$root is no clone (its .git is not a directory): Go would stamp another checkout's revision"
	dirty="$(git -c status.showUntrackedFiles=all status --porcelain --ignored)" || fail "git status failed"
	[ -z "$dirty" ] || fail "the tree holds files beyond its commit: $dirty"
	entries="$(git ls-files -v)" || fail "git ls-files failed"
	hidden="$(awk '/^([a-z]|S) /' <<<"$entries")"
	[ -z "$hidden" ] || fail "the index hides changes (skip-worktree or assume-unchanged): $hidden"
}

frontend() {
	tar_out="$1"
	outside_root "$tar_out"
	pristine
	want_node="v$(cat .node-version)"
	have_node="$(node -p process.version)"
	[ "$have_node" = "$want_node" ] || fail "node is $have_node, .node-version says $want_node"
	# stdout carries the tree line alone (the job appends it to
	# GITHUB_OUTPUT): the build's own output goes to stderr.
	(
		cd studio
		corepack pnpm install --frozen-lockfile --prefer-offline
		corepack pnpm exec vite build
	) >&2
	tree="$(tree_hash studio/dist)" || fail "hashing studio/dist failed"
	tar -cf "$tar_out" -C studio/dist .
	printf 'tree=%s\n' "$tree"
}

binary() {
	tar_in="$1"
	out_dir="$2"
	[[ ${TARGET:-} =~ $target_re ]] || fail "TARGET is \"${TARGET:-}\", want goos/goarch"
	[[ ${RELEASE_VERSION:-} =~ $version_re ]] || fail "RELEASE_VERSION is \"${RELEASE_VERSION:-}\", want X.Y.Z"
	[[ ${RELEASE_SHA:-} =~ $sha_re ]] || fail "RELEASE_SHA is \"${RELEASE_SHA:-}\", want a full commit SHA"
	[[ ${RELEASE_GO:-} =~ $version_re ]] || fail "RELEASE_GO is \"${RELEASE_GO:-}\", want X.Y.Z"
	[[ ${FRONTEND_TREE:-} =~ $hash_re ]] || fail "FRONTEND_TREE is \"${FRONTEND_TREE:-}\", want a sha256"
	goos="${TARGET%/*}"
	goarch="${TARGET#*/}"
	ext=""
	if [ "$goos" = "windows" ]; then ext=".exe"; fi
	name="iterion-${goos}-${goarch}${ext}"

	outside_root "$out_dir"
	pristine
	head="$(git rev-parse HEAD)"
	[ "$head" = "$RELEASE_SHA" ] || fail "HEAD is $head, the release is $RELEASE_SHA"

	tool_path="$(dirname "$(command -v go)"):$(dirname "$(command -v git)")"
	build_home="$(mktemp -d)"
	goenv="$(env -i PATH="$tool_path" HOME="$build_home" GOENV=off GOTOOLCHAIN=local go env GOVERSION GOFLAGS GOEXPERIMENT)" || fail "go env failed"
	[ "$goenv" = "go$RELEASE_GO" ] || fail "go env under the build's environment says \"$goenv\", want go$RELEASE_GO with GOFLAGS and GOEXPERIMENT empty"

	stage="$(mktemp -d)"
	tar -xf "$tar_in" -C "$stage"
	tree="$(tree_hash "$stage")" || fail "hashing the frontend handed in failed"
	[ "$tree" = "$FRONTEND_TREE" ] || fail "the frontend handed in hashes to $tree, the frontend job built $FRONTEND_TREE"
	cp -R "$stage/." pkg/server/static/

	mkdir -p "$out_dir"
	bin="$(cd "$out_dir" && pwd -P)/$name"
	commit="${RELEASE_SHA:0:12}"
	ldflags="-s -w -X github.com/iterion-cloud/iterion/pkg/internal/appinfo.Version=v${RELEASE_VERSION} -X github.com/iterion-cloud/iterion/pkg/internal/appinfo.Commit=${commit}"
	env -i PATH="$tool_path" HOME="$build_home" CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" GOAMD64=v1 GOARM64=v8.0 GOWORK=off GOENV=off GOTOOLCHAIN=local go build -mod=vendor -trimpath -ldflags="$ldflags" -o "$bin" ./cmd/iterion

	# The binary records the release's Go, commit and target, built from an
	# unmodified tree.
	info="$(env -i PATH="$tool_path" HOME="$build_home" GOENV=off GOTOOLCHAIN=local go version -m "$bin")" || fail "go version -m $name failed"
	printf '%s\n' "$info"
	[ "${info%%$'\n'*}" = "$bin: go$RELEASE_GO" ] || fail "$name records another Go than go$RELEASE_GO"
	for setting in CGO_ENABLED=0 "GOOS=$goos" "GOARCH=$goarch" "vcs.revision=$RELEASE_SHA" vcs.modified=false; do
		grep -Eq "^[[:space:]]+build[[:space:]]+${setting}\$" <<<"$info" || fail "$name does not record $setting"
	done
	(cd "$out_dir" && sha256 "$name")
}

case "${1:-}" in
frontend)
	[ "$#" -eq 2 ] || fail "usage: build-cli.sh frontend TAR"
	frontend "$2"
	;;
binary)
	[ "$#" -eq 3 ] || fail "usage: build-cli.sh binary TAR OUT"
	binary "$2" "$3"
	;;
*)
	fail "usage: build-cli.sh frontend TAR | binary TAR OUT"
	;;
esac
