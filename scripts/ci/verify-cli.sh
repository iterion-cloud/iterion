#!/usr/bin/env bash
# The comparison of ADR-188: a CLI binary ships only once a rebuild from its
# tag equals it.
#
# The trusted side never travels as an artifact, which any job of the run may
# replace: the rebuild's sums and frontend hash, and the signed set's digests,
# are job outputs, handed in through the environment.
#   REBUILD_SUMS      the reproduce job's `sums`: `<sha256>  <binary>` entries
#                     joined by commas, one per target
#   REBUILD_FRONTEND  the reproduce job's `frontend`, its frontend tree hash
#   FRONTEND_TREE     the frontend job's `tree`, the frontend every binary embeds
#   SET_DIGESTS       verify-and-sign's `set`: `<sha256>  <file>` entries joined
#                     by commas, one per file of the signed set
#
# Usage:
#   verify-cli.sh compare CANDIDATE SET
#       CANDIDATE holds one directory per target, <goos>-<goarch>, each holding
#       that target's binary alone (build-binaries' artifacts). The frontend
#       the rebuild built must be FRONTEND_TREE; each binary is copied into
#       SET, the copy hashed and compared with its REBUILD_SUMS entry; a
#       missing, extra or duplicate file or entry is a mismatch. Only when
#       everything agrees are the .sha256 sidecars written beside the copies.
#   verify-cli.sh recheck SET
#       Each binary of SET still equals its REBUILD_SUMS entry: run in the
#       signing step itself, whatever ran between the comparison and it.
#   verify-cli.sh check-set DIR
#       DIR holds exactly the release's CLI assets — each binary with its
#       .sha256, .sig and .pem, and the two SBOMs — and each sidecar names its
#       binary's sha256. Prints `digests=<entries>` on stdout, for SET_DIGESTS.
#   verify-cli.sh check-digests DIR
#       check-set, and every file of DIR has exactly its SET_DIGESTS digest.
#
# The targets are the release's six; internal/ciguard holds release.yml's
# build matrix and reproduce job to this list.
set -euo pipefail

targets="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"
hash_re='^[0-9a-f]{64}$'

fail() {
	printf 'verify-cli: %s\n' "$1" >&2
	exit 1
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$@"
	else
		shasum -a 256 "$@"
	fi
}

binary_name() {
	goos="${1%/*}"
	goarch="${1#*/}"
	if [ "$goos" = "windows" ]; then
		printf 'iterion-%s-%s.exe\n' "$goos" "$goarch"
	else
		printf 'iterion-%s-%s\n' "$goos" "$goarch"
	fi
}

# entries lists what a directory holds, every depth, sorted.
entries() {
	(cd "$1" && find . -mindepth 1 | LC_ALL=C sort)
}

# entry_lines splits a comma-joined output into its lines.
entry_lines() {
	tr ',' '\n' <<<"$1"
}

# digest_of prints the sha256 one comma-joined list gives a name, or nothing.
digest_of() {
	entry_lines "$2" | awk -v n="$1" '$2 == n {print $1}'
}

# rebuild_sums checks REBUILD_SUMS: one `<sha256>  <binary>` entry per target.
rebuild_sums() {
	want_names=""
	for target in $targets; do
		want_names="${want_names}$(binary_name "$target")
"
	done
	[[ ${REBUILD_SUMS:-} != *$'\n'* ]] || fail "REBUILD_SUMS holds a newline: one line of comma-joined entries, as the reproduce job outputs it"
	lines="$(entry_lines "${REBUILD_SUMS:-}")"
	if grep -Evx '[0-9a-f]{64}  iterion-(linux|darwin|windows)-(amd64|arm64)(\.exe)?' <<<"$lines" >/dev/null; then
		fail "REBUILD_SUMS holds an entry that is no <sha256>  <binary>: ${REBUILD_SUMS:-}"
	fi
	have_names="$(awk '{print $2}' <<<"$lines" | LC_ALL=C sort)"
	[ "$have_names" = "$(printf '%s' "$want_names" | LC_ALL=C sort)" ] || fail "REBUILD_SUMS names $have_names, want each target's binary once"
}

compare() {
	candidate="$1"
	set_dir="$2"
	[[ ${FRONTEND_TREE:-} =~ $hash_re ]] || fail "FRONTEND_TREE is \"${FRONTEND_TREE:-}\", want a sha256"
	[ ! -e "$set_dir" ] || fail "$set_dir already exists: the set holds only what this comparison writes"

	want_candidate=""
	for target in $targets; do
		name="$(binary_name "$target")"
		dir="${target%/*}-${target#*/}"
		want_candidate="${want_candidate}./${dir}
./${dir}/${name}
"
	done
	want_candidate="$(printf '%s' "$want_candidate" | LC_ALL=C sort)"
	have_candidate="$(entries "$candidate")"
	[ "$have_candidate" = "$want_candidate" ] || fail "the candidate set is not one binary per target:
$have_candidate
want:
$want_candidate"

	[ "${REBUILD_FRONTEND:-}" = "$FRONTEND_TREE" ] || fail "the frontend rebuilt from the tag hashes to \"${REBUILD_FRONTEND:-}\", the binaries embed $FRONTEND_TREE"
	rebuild_sums

	mkdir -p "$set_dir"
	status=0
	for target in $targets; do
		name="$(binary_name "$target")"
		dir="${target%/*}-${target#*/}"
		cp "$candidate/$dir/$name" "$set_dir/$name"
		have="$(sha256 "$set_dir/$name" | awk '{print $1}')"
		want="$(digest_of "$name" "$REBUILD_SUMS")"
		if [ "$have" = "$want" ]; then
			printf 'verify-cli: %s equals its rebuild (%s)\n' "$name" "$have"
		else
			printf 'verify-cli: %s is %s, its rebuild from the tag is %s\n' "$name" "$have" "$want" >&2
			go version -m "$set_dir/$name" >&2 || printf 'verify-cli: go version -m %s failed\n' "$name" >&2
			status=1
		fi
	done
	[ "$status" -eq 0 ] || fail "a binary differs from its rebuild: nothing is signed"
	for target in $targets; do
		name="$(binary_name "$target")"
		(cd "$set_dir" && sha256 "$name" > "$name.sha256")
	done
}

recheck() {
	set_dir="$1"
	rebuild_sums
	for target in $targets; do
		name="$(binary_name "$target")"
		have="$(sha256 "$set_dir/$name" | awk '{print $1}')" || fail "hashing $name failed"
		want="$(digest_of "$name" "$REBUILD_SUMS")"
		[ "$have" = "$want" ] || fail "$name is $have before signing, its rebuild from the tag is $want: nothing is signed"
	done
	printf 'verify-cli: every binary of %s still equals its rebuild\n' "$set_dir" >&2
}

check_set() {
	set_dir="$1"
	want=""
	for target in $targets; do
		name="$(binary_name "$target")"
		want="${want}./${name}
./${name}.pem
./${name}.sha256
./${name}.sig
"
	done
	want="$(printf '%s./iterion-sbom.cdx.json\n./iterion-sbom.spdx.json\n' "$want" | LC_ALL=C sort)"
	have="$(entries "$set_dir")"
	[ "$have" = "$want" ] || fail "$set_dir is not the release's CLI set:
$have
want:
$want"
	for target in $targets; do
		name="$(binary_name "$target")"
		sidecar="$(cat "$set_dir/$name.sha256")"
		actual="$(cd "$set_dir" && sha256 "$name")"
		[ "$sidecar" = "$actual" ] || fail "$name.sha256 says \"$sidecar\", the binary is \"$actual\""
	done
	printf 'verify-cli: %s holds the release CLI set\n' "$set_dir" >&2
}

# set_digests prints the comma-joined `<sha256>  <file>` entries of DIR.
set_digests() {
	(cd "$1" && find . -type f | LC_ALL=C sort | sed 's|^\./||' | while IFS= read -r f; do
		sha256 "$f" || exit 1
	done) | paste -sd, -
}

case "${1:-}" in
compare)
	[ "$#" -eq 3 ] || fail "usage: verify-cli.sh compare CANDIDATE SET"
	compare "$2" "$3"
	;;
recheck)
	[ "$#" -eq 2 ] || fail "usage: verify-cli.sh recheck SET"
	recheck "$2"
	;;
check-set)
	[ "$#" -eq 2 ] || fail "usage: verify-cli.sh check-set DIR"
	check_set "$2"
	digests="$(set_digests "$2")" || fail "hashing $2 failed"
	printf 'digests=%s\n' "$digests"
	;;
check-digests)
	[ "$#" -eq 2 ] || fail "usage: verify-cli.sh check-digests DIR"
	[ -n "${SET_DIGESTS:-}" ] || fail "SET_DIGESTS is empty: the release checks its set against verify-and-sign's output"
	[[ $SET_DIGESTS != *$'\n'* ]] || fail "SET_DIGESTS holds a newline: one line of comma-joined entries, as verify-and-sign outputs it"
	check_set "$2"
	have="$(set_digests "$2")" || fail "hashing $2 failed"
	[ "$have" = "$SET_DIGESTS" ] || fail "$2 is not the set verify-and-sign signed:
$(entry_lines "$have")
want:
$(entry_lines "$SET_DIGESTS")"
	printf 'verify-cli: every file of %s is the one verify-and-sign signed\n' "$2" >&2
	;;
*)
	fail "usage: verify-cli.sh compare CANDIDATE SET | recheck SET | check-set DIR | check-digests DIR"
	;;
esac
