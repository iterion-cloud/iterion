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
# create_acp_launcher starts one launcher pod. With "owned", the pod gets
# the runner's downward-API identity, as the chart wires it: the engine's
# tool pod is then owned by the launcher and goes with it.
create_acp_launcher(){
 local phase="$1" pod="acp-$1" identity=""
 if [[ ${2:-} == owned ]]; then
  identity='
    - {name: ITERION_RUNNER_POD_NAME, valueFrom: {fieldRef: {fieldPath: metadata.name}}}
    - {name: ITERION_RUNNER_POD_UID, valueFrom: {fieldRef: {fieldPath: metadata.uid}}}'
 fi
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
    - {name: ITERION_ACP_TEST_TOOL_IMAGE, value: $tool}$identity
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities: {drop: ["ALL"]}
    volumeMounts: [{name: scratch, mountPath: /tmp}]
POD
 kube_acp_local -n acp-witness wait --timeout=45s --for=condition=Ready "pod/$pod"
}
acp_failure_summary(){
 grep -E '^(--- FAIL|    --- FAIL|=== RUN|FAIL)|acp_kubernetes_clilive_test.go:[0-9]+: (bucket status [0-9]+|bucket unavailable: [*a-zA-Z0-9.]+|create test bucket: [*a-zA-Z0-9.]+)$' "$1" || true
 # Only test locations and known failure categories, never full pod output.
 grep -Eo '[a-z_0-9]+_test\.go:[0-9]+:|context deadline exceeded|context canceled|connection refused|not enough free volumes|StatusCode: [0-9]+|operation error S3: [A-Za-z]+|no space left on device|timed out|expected a human pause|resume on fresh runner|access denied|JetStream lease did not expire|did not read the previous pod|missing durable ask_user checkpoint|failed to [a-z]+|missing persisted question and answer|missing resumed output|expected the killed decision still reserved|promote orphan|was not parked as an ambiguous effect|park lost the reservation|must refuse replay|the successor reached the vendor|missing model reservation' "$1" | tail -20 || true
}
launch_acp_phase(){
 local phase="$1" pod="acp-$1"
 create_acp_launcher "$phase"
 if ! kube_acp_local --request-timeout=270s -n acp-witness exec "pod/$pod" -- /usr/local/bin/mongo.test -test.v -test.timeout=4m -test.run='^TestACPKubernetesHandoff$' >"$HOME/$phase.log" 2>&1; then
  acp_failure_summary "$HOME/$phase.log"
  return 1
 fi
 grep -E '^    --- PASS: TestACPKubernetesHandoff/(gpt-5.4|claude-sonnet-4-6) ' "$HOME/$phase.log"
 [ "$(grep -c -E '^    --- PASS: TestACPKubernetesHandoff/' "$HOME/$phase.log")" = 2 ]
 kube_acp_local -n acp-witness delete "pod/$pod" --wait=true --timeout=30s
}
# kill_acp_launcher force-stops a launcher while both decisions are in
# flight: their reservations are armed and each guest waits on a vendor
# answer the launcher holds. Nothing releases the guests afterwards: each
# Job's deadline (TestACPKubernetesHandoff's Lifetime, 2 minutes) and its
# zero TTL alone must remove it, and each model's tool pod must follow
# its owner.
guest_lifetime=120
stop_acp_exec(){
 kill "$1" 2>/dev/null || true
 wait "$1" 2>/dev/null || true
}
kill_acp_launcher(){
 local pod=acp-kill held=false tools_gone=false exec_pid jobs tools remaining=pending current job start now before after deadline poll
 local -A started=() seen=()
 create_acp_launcher kill owned
 : >"$HOME/kill.log"
 # exec replaces the subshell: $! is kubectl itself, and kill reaches it.
 ( exec kubectl --kubeconfig="$KUBECONFIG" --context="kind-$cluster" --request-timeout=270s -n acp-witness exec "pod/$pod" -- /usr/local/bin/mongo.test -test.v -test.timeout=4m -test.parallel=2 -test.run='^TestACPKubernetesHandoff$' ) >>"$HOME/kill.log" 2>&1 &
 exec_pid=$!
 for _ in {1..90}; do
  grep -Eq -- '--- FAIL|_test\.go:[0-9]+:' "$HOME/kill.log" && break
  if kube_acp_local -n acp-witness exec "pod/$pod" -- /bin/sh -c 'test -f /tmp/acp-inflight-gpt-5.4 && test -f /tmp/acp-inflight-claude-sonnet-4-6'; then
   held=true
   break
  fi
  kill -0 "$exec_pid" 2>/dev/null || break
  sleep 1
 done
 if ! "$held"; then
  stop_acp_exec "$exec_pid"
  acp_failure_summary "$HOME/kill.log"
  echo 'No decision held in flight' >&2
  return 1
 fi
 jobs=$(kube_acp_local -n acp-qualification get jobs -o name | sort) || { stop_acp_exec "$exec_pid"; echo 'Could not list the guest Jobs in flight' >&2; return 1; }
 # Only the killed launcher's tool pods: an earlier phase's may still be
 # terminating under the same label.
 current=$(kube_acp_local -n acp-witness get pods -l iterion.io/run-id -o name) || { stop_acp_exec "$exec_pid"; echo 'Could not list the tool pods in flight' >&2; return 1; }
 tools=$(grep '^pod/iterion-run-acp-kill-' <<<"$current" | sort || true)
 [[ $(grep -c '^job.batch/iterion-acp-' <<<"$jobs") == 2 ]] || { stop_acp_exec "$exec_pid"; echo "Want two guest Jobs in flight, got: $jobs" >&2; return 1; }
 [[ $(grep -c '^pod/iterion-run-acp-kill-' <<<"$tools") == 2 ]] || { stop_acp_exec "$exec_pid"; echo "Want two engine-owned tool pods in flight, got: $tools" >&2; return 1; }
 current=$(kube_acp_local -n acp-qualification get jobs -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.startTime}{"\n"}{end}') || { stop_acp_exec "$exec_pid"; echo 'Could not read the guest Job start times' >&2; return 1; }
 while read -r job start; do
  [[ -n $job && -n $start ]] || { stop_acp_exec "$exec_pid"; echo "Guest Job without a start time: $job" >&2; return 1; }
  started[$job]=$(date -d "$start" +%s)
 done <<<"$current"
 [[ ${#started[@]} == 2 ]] || { stop_acp_exec "$exec_pid"; echo 'Want a start time for both guest Jobs' >&2; return 1; }
 now=$(date +%s)
 for job in "${!started[@]}"; do
  # Leave room to see the Jobs survive the kill before any deadline.
  (( now + 15 < ${started[$job]} + guest_lifetime )) || { stop_acp_exec "$exec_pid"; echo "Decisions held too late for guest $job's deadline" >&2; return 1; }
 done
 kube_acp_local -n acp-witness delete "pod/$pod" --grace-period=0 --force --wait=true --timeout=30s
 stop_acp_exec "$exec_pid"
 if grep -Eq -- '--- FAIL|_test\.go:[0-9]+:' "$HOME/kill.log"; then
  acp_failure_summary "$HOME/kill.log"
  echo 'The killed launcher reported a failure' >&2
  return 1
 fi
 sleep 5
 before=$(date +%s)
 current=$(kube_acp_local -n acp-qualification get jobs -o name | sort) || { echo 'Could not list the guest Jobs after the kill' >&2; return 1; }
 [[ $current == "$jobs" ]] || { echo 'A guest Job went away right after the kill' >&2; return 1; }
 for job in "${!started[@]}"; do seen[$job]=$before; done
 # One loop observes both: the tool pods must leave with their owner
 # within 60 polls, and each Job may leave only at its own deadline. A
 # Job counts as seen from just before a listing that shows it, and as
 # gone from just after one that does not; between the two, the deadline
 # must not fall, or the removal time is unknown and the run says so.
 for (( poll = 1; poll <= 180; poll++ )); do
  if ! "$tools_gone" && current=$(kube_acp_local -n acp-witness get pods -l iterion.io/run-id -o name); then
   [[ -z $(grep -Fxf <(printf '%s\n' "$tools") <<<"$current" || true) ]] && tools_gone=true
  fi
  "$tools_gone" || (( poll < 60 )) || { echo "Tool pods outlived their launcher: $tools" >&2; return 1; }
  if (( ${#started[@]} )); then
   before=$(date +%s)
   if current=$(kube_acp_local -n acp-qualification get jobs -o name); then
    after=$(date +%s)
    for job in "${!started[@]}"; do
     if grep -Fxq "job.batch/$job" <<<"$current"; then
      seen[$job]=$before
      continue
     fi
     deadline=$(( ${started[$job]} + guest_lifetime - 2 ))
     (( after >= deadline )) || { echo "Guest $job went away before its deadline" >&2; return 1; }
     (( ${seen[$job]} >= deadline )) || { echo "Guest $job left unobserved across its deadline (last seen $(( deadline - ${seen[$job]} )) s before it)" >&2; return 1; }
     unset 'started[$job]'
    done
   fi
  fi
  if "$tools_gone" && (( ${#started[@]} == 0 )); then
   remaining=$(kube_acp_local -n acp-qualification get jobs,pods -o name) || remaining=pending
   [[ -z "$remaining" ]] && break
  fi
  sleep 1
 done
 "$tools_gone" || { echo "Tool pods outlived their launcher: $tools" >&2; return 1; }
 [[ -z "$remaining" ]] || { echo "Orphaned guest outlived its deadline: ${!started[*]} $remaining" >&2; return 1; }
 printf 'Forced stop: %s guest Jobs and %s tool pods gone without a launcher\n' "$(wc -l <<<"$jobs")" "$(wc -l <<<"$tools")"
}
launch_acp_phase pause
launch_acp_phase resume
kill_acp_launcher
launch_acp_phase successor

for namespace in acp-qualification acp-witness; do
    for _ in {1..30}; do
        remaining=$(kube_acp_local -n "$namespace" get pods,jobs -o name)
        [[ -z "$remaining" ]] && break
        sleep 1
    done
    [[ -z "$remaining" ]] || { echo "Guest or launcher still present in $namespace" >&2; exit 1; }
done
printf 'Both handoffs and the forced stop passed, no remaining guests or launchers\n'
