#!/usr/bin/env bash
# Is chart iterion VERSION already published on GHCR? release.yml's
# publish-chart job asks before it packages, pushes or signs: a replay of a
# tag rewrites no published artifact.
#
# The answer comes from GitHub's packages API, never from a registry error
# string: the package charts/iterion missing (HTTP 404) is "not published";
# otherwise every version is listed (all pages) and one tagged VERSION is
# "published". Any other answer — a 403, a 5xx, an unreadable listing —
# fails the step: a check that answers on a guess pushes on a guess.
#
# Environment: OWNER (the organisation owning the package), VERSION (bare
# X.Y.Z), GH_TOKEN (read by gh). Output on stdout, for $GITHUB_OUTPUT:
#   exists=true|false
# internal/ciguard/release_dispatch_test.go runs this script over a stub gh.
set -euo pipefail
export LC_ALL=C

owner="${OWNER:?OWNER is the organisation owning the chart package}"
version="${VERSION:?VERSION is the chart version to look for}"
[[ "$version" =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || {
  echo "::error::VERSION is $(printf '%q' "$version"), not a release version X.Y.Z" >&2
  exit 1
}
pkg="/orgs/${owner}/packages/container/charts%2Fiterion"
err="$(mktemp)"
trap 'rm -f -- "$err"' EXIT

if ! gh api "$pkg" --silent 2>"$err"; then
  if grep -q 'HTTP 404' "$err"; then
    echo "chart iterion has never been published" >&2
    printf 'exists=false\n'
    exit 0
  fi
  cat "$err" >&2
  echo "::error::cannot tell whether chart iterion ${version} is published: the packages API answered neither the package nor 404" >&2
  exit 1
fi
if ! tags="$(gh api --paginate "${pkg}/versions?per_page=100" --jq '.[].metadata.container.tags[]' 2>"$err")"; then
  cat "$err" >&2
  echo "::error::cannot list chart iterion's published versions" >&2
  exit 1
fi
if grep -qxF -- "$version" <<<"$tags"; then
  echo "::notice::chart iterion ${version} is already published: nothing is pushed or signed again" >&2
  printf 'exists=true\n'
else
  printf 'exists=false\n'
fi
