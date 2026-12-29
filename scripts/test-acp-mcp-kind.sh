#!/usr/bin/env bash
# Qualify the MCP servers a sandboxed claw node inherits, on a disposable kind
# cluster (scripts/claw-kind-lib.sh): the launcher pod takes each run through
# the cloud runner's executeRun, with a builtin plugin its environment enables.
set -euo pipefail
umask 077
export LC_ALL=C
# shellcheck source=scripts/claw-kind-lib.sh
. scripts/claw-kind-lib.sh

claw_kind_start mcp ./pkg/runner
claw_kind_launcher ITERION_PLUGINS_ENABLE=repo-falcon "ITERION_ACP_MCP_KIND_IMAGE=${ref[runner]}"
claw_kind_run TestACPMCPInheritanceKubernetes 1 3
