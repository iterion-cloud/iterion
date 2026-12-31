#!/usr/bin/env bash
# release-land.sh — the operator signs and lands the release that waits
# (docs/merge-policy.md#landing-the-cut, which gives the command).
#
# Usage: /usr/bin/env -i <variables> /bin/bash -p <main's copy> <clone> [X.Y.Z]
#   <clone> is the absolute path of a full clone of the repository, whatever it
#   has checked out: its origin, its objects and its git configuration are
#   read, never its files. The version is needed only when several releases
#   are pending.
#
# What signs with the operator's key is main's. The door is land.sh's: a copy
# a pull request carries, or a command its Taskfile defines, would run the
# pull request's code with that key, so main's copy is extracted and run on an
# environment the command sets. The script refuses to run unprivileged and on
# a PATH entry that is not absolute, leaves the caller's directory before it
# looks any command up, and checks its bytes are main's, which catches a stale
# copy, not a hostile one.
#
# It runs main's scripts/ci/releaseflow in a temporary clone at main's tip: the
# program makes its checkout's tags origin's exactly, and is built from that
# tree. That clone borrows <clone>'s objects, and takes its identity and
# signing configuration, which may be set in the repository rather than in the
# user's git configuration.
#
# Run again after an interruption, it finishes what is missing. Exit status:
# 0 released; 3 when it is not known whether the push went through (run it
# again a few minutes later: it begins with what landed); another when
# something is refused or missing, said on the last line.
#
# GH_TOKEN, or gh's own login, is the operator's: it writes the Release, the
# dispatches and the markers. git pushes with the operator's credentials for
# origin.
set -euo pipefail

# main's page, never the file of that name in the checkout the caller stands in.
page=https://github.com/iterion-cloud/iterion/blob/main/docs/merge-policy.md#landing-the-cut
refuse() { echo "release-land: $*" >&2; exit 2; }

# Builtins only until the caller's directory is left and PATH is judged.
if ! [[ -o privileged ]] || [ $# -lt 1 ] || [ $# -gt 2 ] || [[ $0 != /* || $1 != /* ]]; then
  refuse "usage: /usr/bin/env -i <variables> /bin/bash -p <main's copy of scripts/ci/release-land.sh> <clone> [X.Y.Z], both paths absolute ($page)"
fi
# The checkouts whose files another may write: the clone's, which may be named
# by a directory below its top or by a link to one, and the one the caller
# stands in, if his directory still exists.
checkouts=()
for here in "$1" "${PWD:-/}"; do
  here=$(cd -P -- "$here" 2>/dev/null && pwd -P) || continue
  while [[ $here == /?* && ! -f $here/.git && ! -e $here/.git/HEAD ]]; do here=${here%/*}; done
  if [[ $here == /?* ]]; then checkouts+=("$here"); fi
done
entries=$PATH:
while [ -n "$entries" ]; do
  [[ $entries == /* ]] || refuse "a PATH entry is not absolute: '${entries%%:*}'"
  # By file identity, along its real path and along the one it is spelled by: a
  # link a checkout holds leads where the pull request says. One that leads to
  # the nix store passes, as a devbox profile does: its checkout's devbox.json
  # says what it holds, and the page asks for the profile of a checkout of main.
  if real=$(cd -P -- "${entries%%:*}" 2>/dev/null && pwd -P) && [[ $real != /nix/store/* ]]; then
    for at in "$real" "${entries%%:*}"; do
      while [ -n "$at" ]; do
        for c in "${checkouts[@]}"; do
          if [[ $at/ -ef $c ]]; then refuse "the PATH entry '${entries%%:*}' lies in $c, whose files a pull request controls"; fi
        done
        at=${at%/*}
      done
    done
  fi
  entries=${entries#*:}
done
cd /
clone=$1 version=${2:-}
for tool in git gh gpg go; do
  command -v "$tool" >/dev/null || refuse "$tool is not on PATH"
done
# No other repository than the one named, no object under another's name, here
# or in the helper.
# shellcheck disable=SC2046 # names of variables, one a word
unset $(git rev-parse --local-env-vars)
export GIT_NO_REPLACE_OBJECTS=1

origin=$(git -C "$clone" remote get-url origin) || refuse "$clone is no clone with an origin"
[[ $origin =~ [/:]iterion-cloud/iterion(\.git)?/?$ ]] || refuse "the origin of $clone is $origin, not iterion-cloud/iterion"
[ "$(git -C "$clone" rev-parse --is-shallow-repository)" = false ] || refuse "$clone is shallow: name a full clone"
objects=$(git -C "$clone" rev-parse --path-format=absolute --git-common-dir)
dir=$(mktemp -d "${TMPDIR:-/tmp}/iterion-release-land.XXXXXX")
trap 'rm -rf -- "$dir"' EXIT
git -c core.hooksPath=/dev/null clone --quiet --template= --no-checkout --reference "$objects" -- "$origin" "$dir/main"
# main by its full name: a tag or a branch called origin/main, which any
# writer can push, comes before the short one.
git -C "$dir/main" checkout --quiet --detach refs/remotes/origin/main
[ "$(git hash-object --no-filters -- "$0")" = "$(git -C "$dir/main" rev-parse -q --verify HEAD:scripts/ci/release-land.sh)" ] ||
  refuse "$0 is not main's scripts/ci/release-land.sh: extract it again ($page)"
for key in user.name user.email user.signingkey gpg.format gpg.program; do
  if value=$(git -C "$clone" config --get "$key"); then git -C "$dir/main" config "$key" "$value"; fi
done

GH_TOKEN=${GH_TOKEN:-$(gh auth token)}
export GH_TOKEN
export GITHUB_API_URL=https://api.github.com GITHUB_GRAPHQL_URL=https://api.github.com/graphql
export GITHUB_SERVER_URL=https://github.com GITHUB_REPOSITORY=iterion-cloud/iterion
cd "$dir/main"
# No go.work of a directory above, nor its version control (-buildvcs): any
# user of $TMPDIR can write there.
export GOWORK=off
go build -mod=vendor -buildvcs=false -o "$dir/releaseflow" ./scripts/ci/releaseflow
"$dir/releaseflow" land ${version:+-version "$version"} -latest-script scripts/ci/release-line-latest.sh -hold-script scripts/ci/release-major-hold.sh
