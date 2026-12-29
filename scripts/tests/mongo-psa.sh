#!/usr/bin/env bash
# mongo-psa.sh — the primary-secondary-arbiter harness of the password-hash
# sealing tests gated on ITERION_TEST_MONGO_PSA_* (docs/agents/ops/mongo-psa-harness.md).
#
# It builds each package's test binary (go test -c, -mod=vendor), starts a
# three-member set on its own docker network — iterion-psa-p (priority 2),
# iterion-psa-s, iterion-psa-a (arbiter), every member with
# enableTestCommands=1 — and runs the tests in a throwaway alpine container
# on that network (the members' host names resolve only there):
#   1. healthy phase: ITERION_TEST_MONGO_PSA_URI + _SECONDARY_URI — the tests
#      stop the secondary's replication themselves (failpoint stopReplProducer);
#   2. election phase: the old primary is stopped before replication
#      restarts, then rejoins after the new primary proves rollback;
#   3. degraded phase: the secondary stopped and the primary restarted into a
#      new term, so no majority read answers: ITERION_TEST_MONGO_PSA_DEGRADED_URI.
# Every name carries this run's suffix, so two runs never meet; on exit the
# run removes, by exact name, only the containers and the network it
# created, then its own work dir. Needs docker.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
image=${ITERION_PSA_MONGO_IMAGE:-mongo:8}
tmp_root=$(cd "${TMPDIR:-/tmp}" && pwd -P)
work=$(mktemp -d "$tmp_root/iterion-psa.XXXXXX")
suffix=${work##*/iterion-psa.}
suffix=$(printf '%s' "$suffix" | tr '[:upper:]' '[:lower:]')
net=iterion-psa-net-$suffix
p=iterion-psa-p-$suffix s=iterion-psa-s-$suffix a=iterion-psa-a-$suffix

created_containers=()
created_net=
cleanup() {
	local rc=$?
	if [ ${#created_containers[@]} -gt 0 ]; then
		docker rm -f "${created_containers[@]}" >/dev/null 2>&1 || true
	fi
	if [ -n "$created_net" ]; then
		docker network rm "$created_net" >/dev/null 2>&1 || true
	fi
	# The work dir is removed only when it is the one mktemp made here:
	# absolute, resolved, directly under the temp root, named by this run.
	case "$work" in
	"$tmp_root"/iterion-psa.?*)
		if [ -d "$work" ] && [ ! -L "$work" ] && [ "$(cd "$work" && pwd -P)" = "$work" ]; then
			# Only the package binaries we created can live here. Leave an
			# unexpected file and its directory for inspection.
			for pkg in "${pkgs[@]}"; do
				bin="$work/$(basename "$pkg").test"
				if [ -f "$bin" ]; then unlink "$bin"; fi
			done
			rmdir "$work" || true
		else
			echo "mongo-psa: work dir $work is not the one this run made; left in place" >&2
		fi
		;;
	*) echo "mongo-psa: work dir $work is outside $tmp_root; left in place" >&2 ;;
	esac
	exit "$rc"
}
trap cleanup EXIT

healthy_tests='^(TestPinsOnAPSASetWithoutItsSecondary|TestSchemaMigrations_ASwapNoMajorityAcknowledgesIsRefusedInTime|TestASealingApplyWithoutAMajorityArmsNoServer|TestW701RoleSnapshotMustReachAMajority|TestStepUpOnPSA|TestW2402PolicyOnPSA|TestW2403AccessRemovalsOnPSA|TestW2801RosterRemovalsOnPSA|TestW2804ScopedRoleWriteDuringAdminAct|TestW146W2600PinnedInvitationUsesTheWholeProofAndCurrentRow|TestW237W404W502W803W901W1201RolesDuringInterruptedRollout|TestW44TrustGenerationOnPSA|TestOIDCSignInOnPSA|TestVoidKeepsProtectionOnPSA)$'
degraded_tests='^(TestAPinnedBootOnADegradedPSASetAnswers|TestTheReportAnswersOnADegradedPSASet|TestAnArmedFleetArmsOnAPrimaryWithoutItsMajority|TestTrustGenerationOnADegradedPSASet)$'
pkgs=(./pkg/secrets/keyagreement ./pkg/store/mongo ./pkg/server ./pkg/auth/passwordseal ./cmd/iterion)

for pkg in "${pkgs[@]}"; do
	(cd "$root" && CGO_ENABLED=0 go test -mod=vendor -c -o "$work/$(basename "$pkg").test" "$pkg")
done

docker network create "$net" >/dev/null
created_net=$net
for m in "$p" "$s" "$a"; do
	docker run -d --ulimit nofile=64000:64000 --network "$net" --name "$m" "$image" \
		--replSet psa --bind_ip_all --setParameter enableTestCommands=1 >/dev/null
	created_containers+=("$m")
done

# primary_of waits until $1 answers PRIMARY, at most 60 s.
primary_of() {
	for _ in $(seq 1 30); do
		if [ "$(docker exec "$1" mongosh --quiet --eval 'try { rs.isMaster().ismaster } catch (e) { false }' 2>/dev/null)" = "true" ]; then
			return 0
		fi
		sleep 2
	done
	echo "mongo-psa: $1 is not PRIMARY after 60 s" >&2
	docker exec "$1" mongosh --quiet --eval 'rs.status().members.map(m => m.stateStr)' >&2 || true
	return 1
}

# rs.initiate checks a quorum of every member: wait for all three to answer.
for m in "$p" "$s" "$a"; do
	up=0
	for _ in $(seq 1 30); do
		if docker exec "$m" mongosh --quiet --eval 'db.runCommand({ping: 1})' >/dev/null 2>&1; then
			up=1
			break
		fi
		sleep 1
	done
	if [ "$up" -ne 1 ]; then
		echo "mongo-psa: $m does not answer after 30 s" >&2
		exit 1
	fi
done
docker exec "$p" mongosh --quiet --eval "rs.initiate({_id: 'psa', members: [
	{_id: 0, host: '$p:27017', priority: 2},
	{_id: 1, host: '$s:27017', priority: 1},
	{_id: 2, host: '$a:27017', arbiterOnly: true}]})" >/dev/null
primary_of "$p"

# run_phase <regex> <env...>: every package's binary, in a container on the network.
run_phase() {
	local regex=$1
	shift
	local rc=0
	for pkg in "${pkgs[@]}"; do
		local bin
		bin=$(basename "$pkg").test
		docker run --rm --network "$net" -v "$work/$bin:/t:ro" "$@" -e HOME=/tmp -e TMPDIR=/tmp \
			alpine:latest /t -test.v -test.count=1 -test.timeout=10m -test.run "$regex" || rc=1
	done
	return "$rc"
}

rc=0
run_phase "$healthy_tests" \
	-e "ITERION_TEST_MONGO_PSA_URI=mongodb://$p:27017,$s:27017/?replicaSet=psa" \
	-e "ITERION_TEST_MONGO_PSA_SECONDARY_URI=mongodb://$s:27017/?directConnection=true" || rc=1

# Only this script can elect a node: no production binary or test receives
# Docker access. The election test exchanges empty markers inside its own
# throwaway container. The markers never contain application data.
election=iterion-psa-election-$suffix
await_marker() {
	for _ in $(seq 1 90); do
		if docker exec "$election" test -f "/tmp/$1" >/dev/null 2>&1; then
			return 0
		fi
		if [ "$(docker inspect -f '{{.State.Status}}' "$election")" = "exited" ]; then
			break
		fi
		sleep 1
	done
	echo "mongo-psa: election test stopped before $1" >&2
	return 1
}
docker create --network "$net" --name "$election" -v "$work/mongo.test:/t:ro" \
	-e "ITERION_TEST_MONGO_PSA_URI=mongodb://$p:27017,$s:27017/?replicaSet=psa" \
	-e "ITERION_TEST_MONGO_PSA_SECONDARY_URI=mongodb://$s:27017/?directConnection=true" \
	-e ITERION_TEST_MONGO_PSA_ELECTION=1 -e GOMAXPROCS=8 -e HOME=/tmp -e TMPDIR=/tmp \
	alpine:latest /t -test.v -test.count=1 -test.timeout=7m -test.run '^TestW2403W2603W2801RemovalElection$' >/dev/null
created_containers+=("$election")
docker start -a "$election" &
test_pid=$!
await_marker primary-applied
docker stop --time 2 "$p" >/dev/null
docker exec "$s" mongosh --quiet --eval 'db.adminCommand({configureFailPoint:"stopReplProducer",mode:"off"})' >/dev/null
primary_of "$s"
docker exec "$election" touch /tmp/secondary-elected
await_marker rollback-confirmed
docker start "$p" >/dev/null
primary_of "$p"
docker exec "$election" touch /tmp/replication-restored
wait "$test_pid" || rc=1
if [ "$(docker wait "$election")" != 0 ]; then rc=1; fi

docker stop "$s" >/dev/null
docker restart "$p" >/dev/null
primary_of "$p"
run_phase "$degraded_tests" \
	-e "ITERION_TEST_MONGO_PSA_DEGRADED_URI=mongodb://$p:27017/?replicaSet=psa" || rc=1

echo "mongo-psa: exit=$rc"
exit "$rc"
