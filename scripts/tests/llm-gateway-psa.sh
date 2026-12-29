#!/usr/bin/env bash
# llm-gateway-psa.sh — the LLM gateway's ledger through the failures of a
# primary-secondary-arbiter set (ADR-196, decision 6): secondary killed,
# primary killed, primary restarted while it was trusted alone, primary isolated
# with the client beside it.
#
# It builds the package's test binary, starts a three-member set on its own
# docker network and runs three tests, each in a throwaway container. A test asks
# for a failure by writing want-<n> in a shared directory; this script, the only
# one that reaches docker, produces it and answers done-<n>.
#
# Every name carries this run's suffix, so two runs never meet; on exit the run
# removes, by exact name, only the containers, the network and the binary it
# created; the marker files stay under $TMPDIR. Needs docker.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
image=${ITERION_PSA_MONGO_IMAGE:-mongo:8}
work=$(mktemp -d "${TMPDIR:-/tmp}/iterion-llmgw-psa.XXXXXX")
suffix=$(printf '%s' "${work##*.}" | tr '[:upper:]' '[:lower:]')
net=iterion-llmgw-net-$suffix
p=iterion-llmgw-p-$suffix s=iterion-llmgw-s-$suffix a=iterion-llmgw-a-$suffix

containers=()
created_net=
cleanup() {
	local rc=$?
	if [ ${#containers[@]} -gt 0 ]; then docker rm -f "${containers[@]}" >/dev/null 2>&1 || true; fi
	if [ -n "$created_net" ]; then docker network rm "$created_net" >/dev/null 2>&1 || true; fi
	if [ -f "${work:?}/ledger.test" ]; then unlink "${work:?}/ledger.test"; fi
	exit "$rc"
}
trap cleanup EXIT

(cd "$root" && CGO_ENABLED=0 go test -mod=vendor -c -o "$work/ledger.test" ./pkg/llmgateway/ledger)

docker network create "$net" >/dev/null
created_net=$net
for m in "$p" "$s" "$a"; do
	docker run -d --ulimit nofile=64000:64000 --network "$net" --name "$m" "$image" \
		--replSet psa --bind_ip_all --wiredTigerCacheSizeGB 0.5 >/dev/null
	containers+=("$m")
done

# until_ok <seconds> <what> <command...> waits for the command to succeed.
until_ok() {
	local end=$((SECONDS + $1)) what=$2
	shift 2
	until "$@" >/dev/null 2>&1; do
		if [ "$SECONDS" -ge "$end" ]; then
			echo "llm-gateway-psa: $what" >&2
			return 1
		fi
		sleep 0.5
	done
}
is_primary() { docker exec "$1" mongosh --quiet --eval 'quit(db.hello().isWritablePrimary ? 0 : 1)'; }

for m in "$p" "$s" "$a"; do
	until_ok 60 "$m does not answer" docker exec "$m" mongosh --quiet --eval 'db.runCommand({ping: 1})'
done
docker exec "$p" mongosh --quiet --eval "rs.initiate({_id: 'psa', members: [
	{_id: 0, host: '$p:27017', priority: 2},
	{_id: 1, host: '$s:27017', priority: 1},
	{_id: 2, host: '$a:27017', arbiterOnly: true}]})" >/dev/null
until_ok 60 "$p is not primary" is_primary "$p"

act() {
	case $1 in
	kill-secondary) docker kill "$s" ;;
	start-secondary) docker start "$s" ;;
	kill-primary) docker kill "$p" ;;
	start-primary) docker start "$p" ;;
	isolate-primary) docker network disconnect "$net" "$p" ;;
	rejoin-primary) docker network connect "$net" "$p" ;;
	await-primary) until_ok 60 "$p is not primary again" is_primary "$p" ;;
	*) echo "llm-gateway-psa: unknown action $1" >&2 && return 1 ;;
	esac >/dev/null
}

# run_test <test> <network> <uri variable> <uri> runs one test and serves it.
run_test() {
	local dir=$work/$1 n=1 name
	name=iterion-llmgw-$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')-$suffix
	mkdir "$dir"
	docker create --name "$name" --network "$2" --user "$(id -u):$(id -g)" \
		-v "$work/ledger.test:/t:ro" -v "$dir:/psa" -e "$3=$4" -e ITERION_TEST_MONGO_PSA_HARNESS=/psa \
		-e GOMAXPROCS=8 -e HOME=/tmp -e TMPDIR=/tmp \
		alpine:latest /t -test.v -test.count=1 -test.timeout=6m -test.run "^$1\$" >/dev/null
	containers+=("$name")
	docker start "$name" >/dev/null
	while [ "$(docker inspect -f '{{.State.Running}}' "$name")" = true ]; do
		if [ -f "$dir/want-$n" ]; then
			act "$(cat "$dir/want-$n")"
			touch "$dir/done-$n"
			n=$((n + 1))
		fi
		sleep 0.2
	done
	docker logs "$name" 2>&1
	[ "$(docker inspect -f '{{.State.ExitCode}}' "$name")" = 0 ]
}

rc=0
run_test TestLedgerOnPSA "$net" ITERION_TEST_MONGO_PSA_URI "mongodb://$p:27017,$s:27017/?replicaSet=psa" || rc=1
run_test TestLedgerWhenThePrimaryTrustedAloneRestarts "$net" ITERION_TEST_MONGO_PSA_URI "mongodb://$p:27017,$s:27017/?replicaSet=psa" || rc=1
until_ok 60 "$p is not primary again" is_primary "$p"
run_test TestLedgerBesideAnIsolatedPrimary "container:$p" ITERION_TEST_MONGO_PSA_ISOLATED_URI \
	"mongodb://127.0.0.1:27017/?directConnection=true" || rc=1
echo "llm-gateway-psa: exit=$rc"
exit "$rc"
