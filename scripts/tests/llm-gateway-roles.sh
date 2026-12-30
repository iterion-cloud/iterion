#!/usr/bin/env bash
# llm-gateway-roles.sh — the two MongoDB users of the LLM gateway, with the
# rights of scripts/llm-gateway-roles.js and no other (ADR-196, decision 9), on
# a one-member replica set that asks who is there. Needs docker.
#
# Every name carries this run's suffix. On exit the run removes, by exact name,
# only the containers, the network and the binary it created.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
image=${ITERION_ROLES_MONGO_IMAGE:-mongo:8}
work=$(mktemp -d "${TMPDIR:-/tmp}/iterion-llmgw-roles.XXXXXX")
suffix=$(printf '%s' "${work##*.}" | tr '[:upper:]' '[:lower:]')
net=iterion-llmgw-roles-net-$suffix
db=iterion-llmgw-roles-db-$suffix run=iterion-llmgw-roles-run-$suffix

created_net=
cleanup() {
	local rc=$?
	docker rm -f "$run" "$db" >/dev/null 2>&1 || true
	if [ -n "$created_net" ]; then docker network rm "$created_net" >/dev/null 2>&1 || true; fi
	if [ -f "${work:?}/admin.test" ]; then unlink "${work:?}/admin.test"; fi
	exit "$rc"
}
trap cleanup EXIT

(cd "$root" && CGO_ENABLED=0 go test -mod=vendor -c -o "$work/admin.test" ./pkg/llmgateway/admin)

docker network create "$net" >/dev/null
created_net=$net
# Members of a set that asks for a password share a key.
docker run -d --user mongodb --ulimit nofile=64000:64000 --network "$net" --name "$db" --entrypoint bash "$image" -c \
	'head -c 48 /dev/urandom | base64 -w0 >/tmp/key && chmod 400 /tmp/key && exec mongod --replSet roles --bind_ip_all --keyFile /tmp/key --wiredTigerCacheSizeGB 0.5' >/dev/null

# as_root <mongosh arguments...> runs mongosh under the user created first.
password=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
as_root() { docker exec -i "$db" mongosh --quiet -u root -p "$password" --authenticationDatabase admin "$@"; }
until_ok() {
	local end=$((SECONDS + 60)) what=$1
	shift
	until "$@" >/dev/null 2>&1; do
		if [ "$SECONDS" -ge "$end" ]; then
			echo "llm-gateway-roles: $what" >&2
			return 1
		fi
		sleep 0.5
	done
}
until_ok "the database does not answer" docker exec "$db" mongosh --quiet --eval 'db.runCommand({ping: 1})'
docker exec "$db" mongosh --quiet --eval "rs.initiate({_id: 'roles', members: [{_id: 0, host: '$db:27017'}]})" >/dev/null
until_ok "no primary" docker exec "$db" mongosh --quiet --eval 'quit(db.hello().isWritablePrimary ? 0 : 1)'
docker exec "$db" mongosh --quiet admin --eval "db.createUser({user: 'root', pwd: '$password', roles: ['root']})" >/dev/null

docker cp "$root/scripts/llm-gateway-roles.js" "$db:/tmp/roles.js" >/dev/null
for _ in 1 2; do # the second time updates them
	as_root --eval 'const gatewayDb = "iterion_llm_gateway"' /tmp/roles.js
done
as_root admin --eval "
	db.createUser({user: 'gateway', pwd: '$password', roles: ['iterionLlmGateway']});
	db.createUser({user: 'administration', pwd: '$password', roles: ['iterionLlmGatewayAdmin']})" >/dev/null

uri() { printf 'mongodb://%s:%s@%s:27017/?replicaSet=roles&authSource=admin' "$1" "$password" "$db"; }
docker run --name "$run" --network "$net" --read-only --tmpfs /tmp --user "$(id -u):$(id -g)" -v "$work/admin.test:/t:ro" \
	-e HOME=/tmp -e TMPDIR=/tmp -e ITERION_TEST_LLM_GATEWAY_MONGO_URI="$(uri gateway)" -e ITERION_TEST_LLM_GATEWAY_ADMIN_MONGO_URI="$(uri administration)" \
	alpine:latest /t -test.v -test.count=1 -test.timeout=2m -test.run '^TestEachMongoRoleIsEnoughAndNoMore$' | tee "$work/log"
grep -q '^--- PASS: TestEachMongoRoleIsEnoughAndNoMore' "$work/log"
