#!/usr/bin/env bash
# Deploys the LLM gateway as the chart renders it (ADR-196) on a disposable kind
# cluster, and replaces every replica while a call is under way: the call ends,
# no other fails, and the budget counts what the provider billed. Then only the
# pods its network policy names reach it, and a replica that loses its database
# for good takes no more calls.
#
# Everything goes through docker: neither the operator's kube context nor a port
# of this machine is used. The provider is a fake one, so it costs nothing.
# KEEP=1 leaves the cluster up. CHART names another copy of the chart, to see the
# trial fail on a fault put in it.
set -euo pipefail
cd "$(dirname "$0")/.."

node_image=kindest/node:v1.33.1
mongo_image=mongo:8.0
for image in "$node_image" "$mongo_image"; do
    docker image inspect --format '{{.Id}}' "$image" >/dev/null || { echo "Pull $image first." >&2; exit 1; }
done

tmp=$(mktemp -d "${TMPDIR:-/tmp}/iterion-llmgw-kind-XXXXXXXX")
cluster="llmgw-$(basename "$tmp" | tail -c 9 | tr '[:upper:]' '[:lower:]')"
[[ $cluster =~ ^llmgw-[a-z0-9]{8}$ ]]
node="$cluster-control-plane"
image="localhost/$cluster/gateway:offline"
owned=false

cleanup() {
    local rc=$?
    trap - EXIT
    if "$owned" && [[ $rc != 0 ]]; then
        kube -n gateway get pods,hpa,events 2>&1 | tail -40 >&2 || true
        kube -n gateway logs -l app.kubernetes.io/component=llm-gateway --prefix --tail=20 >&2 || true
    fi
    if "$owned" && [[ ${KEEP:-} == 1 ]]; then
        echo "Left up: $cluster (kind delete cluster --name $cluster)"
        exit "$rc"
    fi
    if "$owned"; then
        kind delete cluster --name "$cluster" --kubeconfig "$tmp/config" >"$tmp/delete.log" 2>&1 || { echo "Could not delete the cluster $cluster" >&2; rc=1; }
        if docker network inspect "$cluster" >/dev/null 2>&1; then docker network rm "$cluster" >/dev/null || rc=1; fi
        if docker image inspect "$image" >/dev/null 2>&1; then docker image rm "$image" >/dev/null || rc=1; fi
    fi
    rm -rf -- "$tmp"
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

kube() { docker exec -i "$node" kubectl --kubeconfig=/etc/kubernetes/admin.conf "$@"; }
say() { printf '%s %s\n' "$(date +%T)" "$*"; }

say "Building the image and the witness"
helm=$(command -v helm)
chart=${CHART:-charts/iterion}
CGO_ENABLED=0 GOOS=linux go test -mod=vendor -tags clilive -c -o "$tmp/witness" ./cmd/iterion-llm-gateway &
witness=$!
BUILDX_CONFIG="$tmp/buildx" docker build -q -f Dockerfile.llm-gateway -t "$image" . >"$tmp/build.log" 2>&1 || { tail -20 "$tmp/build.log" >&2; exit 1; }
wait "$witness"

say "Creating $cluster"
export HOME="$tmp" DOCKER_CONFIG="$tmp/docker" KUBECONFIG="$tmp/config"
export KIND_EXPERIMENTAL_PROVIDER=docker KIND_EXPERIMENTAL_DOCKER_NETWORK="$cluster"
mkdir -p "$DOCKER_CONFIG"
owned=true
kind create cluster --name "$cluster" --image "$node_image" --kubeconfig "$KUBECONFIG" --wait 120s >"$tmp/create.log" 2>&1 || { tail -20 "$tmp/create.log" >&2; exit 1; }
kind load docker-image "$image" "$mongo_image" --name "$cluster" >"$tmp/load.log" 2>&1 || { tail -5 "$tmp/load.log" >&2; exit 1; }

say "Starting MongoDB and the witness's pod"
for namespace in gateway databases calls elsewhere; do
    kube create namespace "$namespace" >/dev/null
    # A pod is refused until its namespace has its account.
    kube -n "$namespace" wait --for=create serviceaccount/default --timeout=60s >/dev/null
done
kube label namespace gateway pod-security.kubernetes.io/enforce=restricted --overwrite >/dev/null
kube apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Service
metadata: {name: mongo, namespace: databases}
spec: {selector: {app: mongo}, publishNotReadyAddresses: true, ports: [{port: 27017}]}
---
apiVersion: v1
kind: Pod
metadata: {name: mongo, namespace: databases, labels: {app: mongo}}
spec:
  containers:
  - {name: mongo, image: $mongo_image, imagePullPolicy: Never, args: [mongod, --replSet, rs0, --bind_ip_all]}
---
apiVersion: v1
kind: Pod
metadata: {name: witness, namespace: calls}
spec:
  containers:
  - name: witness
    image: $mongo_image
    imagePullPolicy: Never
    command: [sleep, infinity]
    env:
    - {name: WITNESS_POD_IP, valueFrom: {fieldRef: {fieldPath: status.podIP}}}
---
apiVersion: v1
kind: Pod
metadata: {name: stranger, namespace: elsewhere}
spec:
  containers:
  - {name: stranger, image: $mongo_image, imagePullPolicy: Never, command: [sleep, infinity]}
YAML
kube -n databases wait --for=condition=Ready pod/mongo --timeout=120s >/dev/null
kube -n calls wait --for=condition=Ready pod/witness --timeout=120s >/dev/null
kube -n elsewhere wait --for=condition=Ready pod/stranger --timeout=120s >/dev/null
for _ in $(seq 30); do
    kube -n databases exec mongo -- mongosh --quiet --eval 'try { rs.status().ok } catch (e) { rs.initiate({_id: "rs0", members: [{_id: 0, host: "mongo.databases:27017"}]}).ok }; db.hello().isWritablePrimary' 2>/dev/null | grep -qx true && break
    sleep 1
done
kube -n calls exec -i witness -- sh -c 'cat >/witness && chmod +x /witness' <"$tmp/witness"

say "Deploying the gateway from the chart"
uri='mongodb://mongo.databases:27017/?replicaSet=rs0'
key=$(head -c 32 /dev/urandom | base64 -w0)
kube -n gateway create secret generic gateway --from-literal=ITERION_LLM_GATEWAY_MONGO_URI="$uri" --from-literal=ITERION_LLM_GATEWAY_SECRETS_KEY="$key" >/dev/null
cat >"$tmp/values.yaml" <<YAML
llmGateway:
  enabled: true
  image: {repository: ${image%:*}, tag: ${image##*:}}
  publicURL: https://llm.example.org
  timezone: Europe/Paris
  existingSecret: gateway
  admin: {existingSecret: unused}
  callTimeoutSeconds: 300
  allowPrivateProviders: true
  autoscaling: {kind: hpa}
  resources: {requests: {cpu: 10m, memory: 64Mi}, limits: {memory: 512Mi}}
  ingress: {enabled: true}
  networkPolicy:
    controllerNamespaces: [calls]
    database: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: databases}}}]
    extraEgress:
    - to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: calls}}}]
      ports: [{port: 8088}]
YAML
show=()
for template in deployment scaling networkpolicy ingress; do show+=(--show-only "templates/llm-gateway-$template.yaml"); done
"$helm" template iterion "$chart" --namespace gateway -f "$chart/values-prod.yaml" -f "$tmp/values.yaml" "${show[@]}" >"$tmp/gateway.yaml"
kube -n gateway apply -f - <"$tmp/gateway.yaml" >/dev/null
for _ in $(seq 60); do
    [[ $(kube -n gateway get deployment iterion-llm-gateway -o jsonpath='{.status.readyReplicas}') == 2 ]] && break
    sleep 1
done
[[ $(kube -n gateway get deployment iterion-llm-gateway -o jsonpath='{.status.readyReplicas}') == 2 ]] || { echo "The two replicas are not ready." >&2; exit 1; }

# The replicas nobody asked to leave.
staying() {
    kube -n gateway get pods -l app.kubernetes.io/component=llm-gateway -o jsonpath='{range .items[*]}pod/{.metadata.name} {.metadata.deletionTimestamp}{"\n"}{end}' | awk 'NF == 1' | sort
}

say "Calling it, then replacing every replica"
kube -n calls exec witness -- env ITERION_LLM_GATEWAY_MONGO_URI="$uri" ITERION_LLM_GATEWAY_SECRETS_KEY="$key" ITERION_LLM_GATEWAY_TIMEZONE=Europe/Paris \
    ITERION_LLM_GATEWAY_ALLOW_PRIVATE_PROVIDERS=true WITNESS_GATEWAY_URL=http://iterion-llm-gateway.gateway.svc.cluster.local \
    /witness -test.run '^TestKind_' -test.v -test.timeout 5m >"$tmp/witness.log" 2>&1 &
calling=$!
until grep -q '^STREAMING' "$tmp/witness.log" 2>/dev/null; do
    kill -0 "$calling" 2>/dev/null || { cat "$tmp/witness.log" >&2; exit 1; }
    sleep 0.2
done
old=$(staying)
kube -n gateway rollout restart deployment/iterion-llm-gateway >/dev/null
kube -n gateway rollout status deployment/iterion-llm-gateway --timeout=60s >/dev/null
new=$(staying)
[[ $(wc -l <<<"$old") == 2 && $(wc -l <<<"$new") == 2 && -z $(comm -12 <(echo "$old") <(echo "$new")) ]] || { echo "Replicas not replaced: $old, $new" >&2; exit 1; }
# Past the 5 s a pod still takes calls after it was asked to leave: only its drain
# keeps the call alive now.
sleep 10
kill -0 "$calling" 2>/dev/null || { cat "$tmp/witness.log" >&2; echo "The call did not outlive the replicas that were replaced: it was cut, or it ended too soon to prove anything." >&2; exit 1; }
say "Every replica is replaced, and the call still runs on one that leaves"
wait "$calling" || { cat "$tmp/witness.log" >&2; exit 1; }
grep '^SERVED' "$tmp/witness.log"

say "Waiting for the last pod to leave"
for pod in $old; do kube -n gateway wait --for=delete "$pod" --timeout=60s >/dev/null; done

say "Knocking from elsewhere"
knock() { kube -n "$1" exec "$2" -- timeout 4 bash -c '</dev/tcp/iterion-llm-gateway.gateway.svc.cluster.local/80' 2>/dev/null; }
knock calls witness || { echo "The pods that may call it cannot." >&2; exit 1; }
if knock elsewhere stranger; then echo "A pod its policy does not name reaches it." >&2; exit 1; fi
say "Taking its database away"
kube -n databases delete pod mongo --grace-period=1 >/dev/null
for _ in $(seq 100); do
    ready=$(kube -n gateway get deployment iterion-llm-gateway -o jsonpath='{.status.readyReplicas}')
    [[ ${ready:-0} == 0 ]] && break
    sleep 1
done
[[ ${ready:-0} == 0 ]] || { echo "$ready replicas take calls that they can only refuse." >&2; exit 1; }
restarts=$(kube -n gateway get pods -l app.kubernetes.io/component=llm-gateway -o jsonpath='{.items[*].status.containerStatuses[0].restartCount}')
[[ $restarts == "0 0" ]] || { echo "A replica that waits for its database was restarted: $restarts" >&2; exit 1; }
say "Passed"
