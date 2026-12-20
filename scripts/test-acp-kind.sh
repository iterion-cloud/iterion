#!/usr/bin/env bash
# Free local qualification. Use only a newly created kind cluster and
# preloaded images. Do not select or modify the operator's kube context.
set -euo pipefail
umask 077
export LC_ALL=C
[[ $(uname -s) == Linux && ${ITERION_ACP_TEST_IMAGE:-} =~ ^sha256:[a-f0-9]{64}$ ]] || {
    echo 'Requires Linux and ITERION_ACP_TEST_IMAGE (local image ID).' >&2
    exit 1
}
tmp=$(mktemp -d /tmp/iterion-acp-kind-XXXXXXXX)
cluster="acp-local-$(basename "$tmp" | tail -c 9 | tr '[:upper:]' '[:lower:]')"
[[ $cluster =~ ^acp-local-[a-z0-9]{8}$ ]]
owned=false
cleanup_acp_cluster() {
    local rc=$? img
    trap - EXIT
    if "$owned"; then
        if ! kind delete cluster --name "$cluster" --kubeconfig "$KUBECONFIG" >"$tmp/kind-delete.log" 2>&1; then
            echo "Could not delete test cluster $cluster" >&2
            rc=1
        fi
        if docker network inspect --format '{{.Name}}' "$cluster" >/dev/null 2>&1; then
            docker network rm "$cluster" >/dev/null || rc=1
        fi
        for img in "localhost/$cluster/launcher:offline" "localhost/$cluster/tools:offline" "localhost/$cluster:guest"; do
            if docker image inspect --format '{{.Id}}' "$img" >/dev/null 2>&1; then
                docker image rm "$img" >/dev/null || rc=1
            fi
        done
        printf 'Finished cleanup for %s\n' "$cluster"
    fi
    rm -rf -- "$tmp"
    exit "$rc"
}
trap cleanup_acp_cluster EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
runner="$tmp/iterion"
export DOCKER_CONFIG="$tmp/docker" DOCKER_HOST=unix:///var/run/docker.sock
unset DOCKER_CONTEXT DOCKER_TLS_VERIFY DOCKER_CERT_PATH BUILDX_BUILDER
mkdir -p "$DOCKER_CONFIG"
# Keep the fixture on the same release as docker-compose.cloud.yml.
objects=chrislusf/seaweedfs:4.48
pin=$(docker image inspect --format '{{.Id}}' "$objects@sha256:4e61d15fd35994cb1e43e1e553dff106794841fd9a99ade2fc8c8bfce4d7872d")
[[ $(docker image inspect --format '{{.Id}}' "$objects") == "$pin" ]] || { echo "Wrong image for $objects" >&2; exit 1; }
for img in kindest/node:v1.33.1 node:26.15.1-trixie-slim mongo:8.0 nats:2.14.6-alpine alpine:latest "$ITERION_ACP_TEST_IMAGE"; do
    docker image inspect --format '{{.Id}}' "$img" >/dev/null
done
if [[ $(docker image inspect --format '{{len .RepoTags}}' "$ITERION_ACP_TEST_IMAGE") == 0 ]]; then
    echo 'Tag the guest image first. The test removes its own temporary tag.' >&2
    exit 1
fi
printf 'Building test binaries for %s\n' "$cluster"
CGO_ENABLED=0 GOOS=linux go build -mod=vendor -o "$runner" ./cmd/iterion
chmod 0755 "$runner"
CGO_ENABLED=0 GOOS=linux go build -mod=vendor -o "$tmp/iterion-execenv-guest" ./cmd/iterion-execenv-guest
sh scripts/build-execenv-capsule.sh "$(go env GOARCH)" "$tmp/iterion-execenv-capsule"
CGO_ENABLED=0 GOOS=linux go test -mod=vendor -tags clilive -c -o "$tmp/mongo.test" ./pkg/store/mongo
go test -mod=vendor -race -tags clilive -c -o "$tmp/worker.test" ./pkg/backend/acp/isolated

export HOME="$tmp" KUBECONFIG="$tmp/config"
export KIND_EXPERIMENTAL_PROVIDER=docker KIND_EXPERIMENTAL_DOCKER_NETWORK="$cluster"
kube_acp_local() {
    kubectl --kubeconfig="$KUBECONFIG" --context="kind-$cluster" --request-timeout=30s "$@"
}
existing=$(kind get clusters)
if grep -Fxq "$cluster" <<<"$existing" || docker network inspect --format '{{.Name}}' "$cluster" >/dev/null 2>&1; then
    echo 'Test cluster name already in use.' >&2
    exit 1
fi
for img in "localhost/$cluster/launcher:offline" "localhost/$cluster/tools:offline" "localhost/$cluster:guest"; do
    if docker image inspect --format '{{.Id}}' "$img" >/dev/null 2>&1; then
        echo 'Test tag already in use.' >&2
        exit 1
    fi
done
owned=true

kind create cluster --name "$cluster" --image kindest/node:v1.33.1 --kubeconfig "$KUBECONFIG" --wait 120s >"$HOME/kind-create.log" 2>&1
kube_acp_local get nodes -o 'custom-columns=NODE:.metadata.name,KUBELET:.status.nodeInfo.kubeletVersion,CRI:.status.nodeInfo.containerRuntimeVersion'
kube_acp_local -n kube-system get daemonset kindnet -o 'custom-columns=NAME:.metadata.name,READY:.status.numberReady'

repo="localhost/$cluster"
tag="$repo:guest"
docker tag "$ITERION_ACP_TEST_IMAGE" "$tag"
kind load docker-image "$tag" --name "$cluster" >"$HOME/load.log" 2>&1
manifest=$(docker exec "$cluster-control-plane" ctr -n k8s.io images ls "name==$tag" | awk 'NR==2 {print $3}')
[[ "$manifest" =~ ^sha256:[a-f0-9]{64}$ ]]
ref="$repo@$manifest"
docker exec "$cluster-control-plane" ctr -n k8s.io images tag "$tag" "$ref" >/dev/null
printf '%s\n' "$ref" | tee "$HOME/ref"
kube_acp_local create namespace acp-qualification
kube_acp_local label namespace acp-qualification pod-security.kubernetes.io/enforce=restricted
kube_acp_local -n acp-qualification create -f - <<'DENY'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: deny-all
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
DENY

ref=$(cat "$HOME/ref")
kube_acp_local create namespace acp-witness
kube_acp_local label namespace acp-witness pod-security.kubernetes.io/enforce=restricted
for namespace in acp-witness acp-qualification; do
  for pod in listener caller; do
    kube_acp_local -n "$namespace" create -f - <<POD
apiVersion: v1
kind: Pod
metadata:
  name: $pod
spec:
  restartPolicy: Never
  activeDeadlineSeconds: 240
  enableServiceLinks: false
  automountServiceAccountToken: false
  terminationGracePeriodSeconds: 1
  securityContext:
    seccompProfile:
      type: RuntimeDefault
    runAsUser: 65534
    runAsGroup: 65534
    runAsNonRoot: true
  containers:
  - name: test
    image: $ref
    imagePullPolicy: Never
    command: ["/usr/local/bin/node","-e","require('node:net').createServer(c=>c.end('test')).listen(43433,'0.0.0.0')"]
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities:
        drop: ['ALL']
POD
  done
  kube_acp_local -n "$namespace" wait --timeout=45s --for=condition=Ready pod/listener pod/caller
done
baseline=$(kube_acp_local -n acp-witness get pod/listener -o 'jsonpath={.status.podIP}')
isolated=$(kube_acp_local -n acp-qualification get pod/listener -o 'jsonpath={.status.podIP}')
test_pair_acp() {
  verdict=$(kube_acp_local -n "$1" exec pod/caller -- /usr/local/bin/node -e 'const c=require("node:net").connect(43433,process.argv[1]); c.once("data",d=>{console.log(d.toString()==="test"?"passed":"unexpected");c.destroy()});c.setTimeout(1800,()=>{console.log("timeout");c.destroy()});c.on("error",()=>console.log("refused"))' "$2")
  printf '%s %s\n' "$3" "$verdict"
  if [ "$3" = baseline ]; then [ "$verdict" = passed ]; else [ "$verdict" = timeout ] || [ "$verdict" = refused ];fi
}
test_pair_acp acp-witness "$baseline" baseline
test_pair_acp acp-qualification "$baseline" egress
test_pair_acp acp-witness "$isolated" ingress
test_pair_acp acp-witness "$baseline" baseline
for namespace in acp-witness acp-qualification; do
 kube_acp_local -n "$namespace" delete pod/listener pod/caller --wait=true --timeout=20s
done

# First exercise both adapters from outside the cluster. Only this test
# binary accepts an explicit kind kubeconfig. The handoff runs in-cluster.
if ! ITERION_ACP_TEST_KIND="$cluster" ITERION_ACP_TEST_KUBECONFIG="$KUBECONFIG" \
     ITERION_ACP_TEST_KUBE_IMAGE="$ref" ITERION_ACP_RUNNER="$runner" \
     "$tmp/worker.test" -test.v -test.run='^TestACPKubernetesWorker$' -test.timeout=10m >"$tmp/worker.log" 2>&1; then
    grep -E '^(--- FAIL|    --- FAIL|=== RUN|FAIL)' "$tmp/worker.log" || true
    exit 1
fi
grep -E '^    --- PASS: TestACPKubernetesWorker/' "$tmp/worker.log"
[[ $(grep -cE '^    --- PASS: TestACPKubernetesWorker/.*(/direct|/relay) ' "$tmp/worker.log") == 4 ]]

repo="localhost/$cluster"
build_acp_image(){
 local label="$1" dir="$HOME/$1" tag="$repo/$1:offline" manifest ref
 docker build --pull=false --network=none --tag "$tag" "$dir" >"$HOME/build-$label.log" 2>&1
 kind load docker-image "$tag" --name "$cluster" >"$HOME/load-$label.log" 2>&1
 manifest=$(docker exec "$cluster-control-plane" ctr -n k8s.io images ls "name==$tag" | awk 'NR==2 {print $3}')
 [[ "$manifest" =~ ^sha256:[a-f0-9]{64}$ ]]
 ref="$repo/$label@$manifest"
 docker exec "$cluster-control-plane" ctr -n k8s.io images tag "$tag" "$ref" >/dev/null
 printf '%s\n' "$ref" >"$HOME/$label-ref"
}
mkdir -p "$HOME/tools" "$HOME/launcher"
cp "$HOME/mongo.test" "$HOME/launcher/mongo.test"
install -m 0755 "$(command -v kubectl)" "$HOME/launcher/kubectl"
cp "$runner" "$HOME/tools/iterion"
cp "$runner" "$HOME/launcher/iterion"
install -m 0555 "$HOME/iterion-execenv-guest" "$HOME/iterion-execenv-capsule" "$HOME/tools/"
for label in launcher tools; do
 printf '%s\n' 'FROM node:26.15.1-trixie-slim' > "$HOME/$label/Dockerfile"
done
printf '%s\n' 'COPY --chmod=755 mongo.test kubectl iterion /usr/local/bin/' >>"$HOME/launcher/Dockerfile"
printf '%s\n' 'COPY --chmod=755 iterion /usr/local/bin/' 'COPY --chmod=555 iterion-execenv-guest iterion-execenv-capsule /usr/local/libexec/' >>"$HOME/tools/Dockerfile"
build_acp_image launcher
build_acp_image tools
kind load docker-image mongo:8.0 nats:2.14.6-alpine "$objects" --name "$cluster" >"$HOME/load-state.log" 2>&1
printf 'local fixtures loaded\n'

kube_acp_local -n acp-witness create serviceaccount acp-test
kube_acp_local -n acp-witness create -f - <<'TOOLS'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: deny-tools}
spec:
  podSelector:
    matchExpressions: [{key: iterion.io/run-id, operator: Exists}]
  policyTypes: [Ingress, Egress]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: acp-tools}
rules:
- apiGroups: [""]
  resources: [pods]
  verbs: [get, list, watch, create, delete]
- apiGroups: [""]
  resources: [pods/exec]
  verbs: [create, get]
TOOLS
kube_acp_local -n acp-qualification create -f - <<'GUEST'
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: acp-guests}
rules:
- apiGroups: [batch]
  resources: [jobs]
  verbs: [get, create, delete]
- apiGroups: [""]
  resources: [pods]
  verbs: [get, list]
- apiGroups: [""]
  resources: [pods/exec]
  verbs: [get, create]
- apiGroups: [networking.k8s.io]
  resources: [networkpolicies]
  verbs: [list]
GUEST
kube_acp_local -n acp-qualification create rolebinding acp-guests --role=acp-guests --serviceaccount=acp-witness:acp-test
kube_acp_local -n acp-witness create rolebinding acp-tools --role=acp-tools --serviceaccount=acp-witness:acp-test

kube_acp_local create namespace acp-state
kube_acp_local label namespace acp-state pod-security.kubernetes.io/enforce=restricted
kube_acp_local -n acp-state create -f - <<'STATE'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: local-state}
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
  ingress:
  - from:
    - namespaceSelector:
        matchLabels: {kubernetes.io/metadata.name: acp-witness}
      podSelector:
        matchLabels: {role: acp-test}
    ports: [{port: 27017}, {port: 4222}, {port: 8333}]
---
apiVersion: v1
kind: Service
metadata: {name: acp-state}
spec:
  selector: {role: acp-state}
  ports:
  - {name: mongo, port: 27017}
  - {name: nats, port: 4222}
  - {name: s3, port: 8333}
---
apiVersion: v1
kind: Pod
metadata: {name: acp-state, labels: {role: acp-state}}
spec:
  restartPolicy: Never
  activeDeadlineSeconds: 1200
  terminationGracePeriodSeconds: 2
  enableServiceLinks: false
  automountServiceAccountToken: false
  securityContext:
    seccompProfile: {type: RuntimeDefault}
    runAsNonRoot: true
    runAsUser: 999
    runAsGroup: 999
    fsGroup: 999
  volumes:
  - {name: db, emptyDir: {}}
  - {name: tmp, emptyDir: {}}
  - {name: js, emptyDir: {}}
  - {name: objects, emptyDir: {}}
  - {name: objecttmp, emptyDir: {}}
  containers:
  # Separate per-model buckets need independent writable volumes.
  # The default 30 GiB size and automatic cap can leave a local
  # cluster with only enough capacity for the first collection.
  - name: s3
    image: chrislusf/seaweedfs:4.48
    imagePullPolicy: Never
    command: ["/usr/bin/weed", "server", "-dir=/data", "-s3", "-s3.autoCreateBucket=false", "-s3.port=8333", "-ip=127.0.0.1", "-ip.bind=0.0.0.0", "-master.volumeSizeLimitMB=64", "-volume.max=32"]
    readinessProbe:
      tcpSocket: {port: 8333}
      periodSeconds: 1
    volumeMounts: [{name: objects, mountPath: /data}, {name: objecttmp, mountPath: /tmp}]
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities: {drop: ["ALL"]}
  - name: mongo
    image: mongo:8.0
    imagePullPolicy: Never
    command: [mongod, --replSet, rs0, --bind_ip_all]
    env: [{name: HOME, value: /tmp}]
    volumeMounts:
    - {name: db, mountPath: /data/db}
    - {name: tmp, mountPath: /tmp}
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities: {drop: ["ALL"]}
  - name: nats
    image: nats:2.14.6-alpine
    imagePullPolicy: Never
    command: [nats-server, -js, -sd, /tmp]
    volumeMounts: [{name: js, mountPath: /tmp}]
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities: {drop: ["ALL"]}
STATE
kube_acp_local -n acp-state wait --timeout=45s --for=condition=Ready pod/acp-state
mongo_acp_local(){
 kube_acp_local -n acp-state exec pod/acp-state -c mongo -- mongosh --quiet --eval "$1"
}
mongo_acp_local 'rs.initiate({ _id: "rs0", members: [{ _id: 0, host: "localhost:27017" }] })' >/dev/null
for _ in {1..30}; do
  st=$(mongo_acp_local 'try { print(rs.status().members[0].stateStr) } catch (e) { print("NOTREADY") }' | tail -1)
  [ "$st" = "PRIMARY" ] && break
  sleep 1
done
[ "$st" = "PRIMARY" ]
printf 'Replica set ready\n'

guest=$(cat "$HOME/ref")
tool=$(cat "$HOME/tools-ref")
launcher=$(cat "$HOME/launcher-ref")
launch_acp_phase(){
 local phase="$1" pod="acp-$1"
 kube_acp_local -n acp-witness create -f - <<POD
apiVersion: v1
kind: Pod
metadata: {name: $pod, labels: {role: acp-test}}
spec:
  restartPolicy: Never
  activeDeadlineSeconds: 300
  terminationGracePeriodSeconds: 1
  serviceAccountName: acp-test
  enableServiceLinks: false
  securityContext:
    seccompProfile: {type: RuntimeDefault}
    runAsUser: 1000
    runAsGroup: 1000
    runAsNonRoot: true
  volumes: [{name: scratch, emptyDir: {}}]
  containers:
  - name: test
    image: $launcher
    imagePullPolicy: Never
    command: ["/bin/sleep","infinity"]
    env:
    - {name: HOME, value: /tmp}
    - {name: ITERION_SANDBOX_IMAGE_ALLOW, value: localhost/$cluster/tools}
    - {name: ITERION_ACP_TEST_KIND_PHASE, value: $phase}
    - {name: ITERION_ACP_TEST_KUBE_IMAGE, value: $guest}
    - {name: ITERION_ACP_TEST_TOOL_IMAGE, value: $tool}
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities: {drop: ["ALL"]}
    volumeMounts: [{name: scratch, mountPath: /tmp}]
POD
 kube_acp_local -n acp-witness wait --timeout=45s --for=condition=Ready "pod/$pod"
 if ! kube_acp_local --request-timeout=270s -n acp-witness exec "pod/$pod" -- /usr/local/bin/mongo.test -test.v -test.timeout=4m -test.run='^TestACPKubernetesHandoff$' >"$HOME/$phase.log" 2>&1; then
  grep -E '^(--- FAIL|    --- FAIL|=== RUN|FAIL)|acp_kubernetes_clilive_test.go:[0-9]+: (bucket status [0-9]+|bucket unavailable: [*a-zA-Z0-9.]+|create test bucket: [*a-zA-Z0-9.]+)$' "$HOME/$phase.log" || true
  # Only test locations and known failure categories, never full pod output.
  grep -Eo '[a-z_0-9]+_test\.go:[0-9]+:|context deadline exceeded|context canceled|connection refused|not enough free volumes|StatusCode: [0-9]+|operation error S3: [A-Za-z]+|no space left on device|timed out|expected a human pause|resume on fresh runner|access denied|JetStream lease did not expire|did not read the previous pod|missing durable ask_user checkpoint|failed to [a-z]+|missing persisted question and answer|missing resumed output' "$HOME/$phase.log" | tail -20 || true
  return 1
 fi
 grep -E '^    --- PASS: TestACPKubernetesHandoff/(gpt-5.4|claude-sonnet-4-6) ' "$HOME/$phase.log"
 [ "$(grep -c -E '^    --- PASS: TestACPKubernetesHandoff/' "$HOME/$phase.log")" = 2 ]
 kube_acp_local -n acp-witness delete "pod/$pod" --wait=true --timeout=30s
}
launch_acp_phase pause
launch_acp_phase resume

for namespace in acp-qualification acp-witness; do
    for _ in {1..30}; do
        remaining=$(kube_acp_local -n "$namespace" get pods,jobs -o name)
        [[ -z "$remaining" ]] && break
        sleep 1
    done
    [[ -z "$remaining" ]] || { echo "Guest or launcher still present in $namespace" >&2; exit 1; }
done
printf 'Both handoffs passed, no remaining guests or launchers\n'
