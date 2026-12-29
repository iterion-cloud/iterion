#!/usr/bin/env bash
# Qualify the operator inbox of a sandboxed claw runner on a disposable kind
# cluster: a launcher pod runs the public engine, whose Kubernetes driver
# starts each run's pod and execs the runner in it. The model is scripted.
# Everything goes through docker: neither the operator's kube context nor a
# port of this machine is used.
#
# ITERION_SANDBOX_INBOX_OLD_RUNNER may name a static linux iterion build that
# predates the inbox relay; without it, the mixed-version cases are skipped.
set -euo pipefail
umask 077
export LC_ALL=C
old_runner=${ITERION_SANDBOX_INBOX_OLD_RUNNER:-}
[[ $(uname -s) == Linux && ( -z $old_runner || -x $old_runner ) ]] || {
    echo 'Requires Linux, and an executable ITERION_SANDBOX_INBOX_OLD_RUNNER when set.' >&2
    exit 1
}
node_image=kindest/node:v1.33.1
base_image=mongo:8.0
for img in "$node_image" "$base_image"; do
    docker image inspect --format '{{.Id}}' "$img" >/dev/null || { echo "Pull $img first." >&2; exit 1; }
done

tmp=$(mktemp -d "${TMPDIR:-/tmp}/iterion-inbox-kind-XXXXXXXX")
cluster="inbox-$(basename "$tmp" | tail -c 9 | tr '[:upper:]' '[:lower:]')"
[[ $cluster =~ ^inbox-[a-z0-9]{8}$ ]]
node="$cluster-control-plane"
repo="localhost/$cluster"
owned=false
cleanup() {
    local rc=$? img
    trap - EXIT
    if "$owned"; then
        if ! kind delete cluster --name "$cluster" --kubeconfig "$tmp/config" >"$tmp/kind-delete.log" 2>&1; then
            echo "Could not delete test cluster $cluster" >&2
            rc=1
        fi
        if docker network inspect "$cluster" >/dev/null 2>&1; then
            docker network rm "$cluster" >/dev/null || rc=1
        fi
        for img in launcher runner old-runner; do
            if docker image inspect "$repo/$img:offline" >/dev/null 2>&1; then
                docker image rm "$repo/$img:offline" >/dev/null || rc=1
            fi
        done
        printf 'Finished cleanup for %s\n' "$cluster"
    fi
    rm -rf -- "$tmp"
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

printf 'Building test binaries for %s\n' "$cluster"
mkdir -p "$tmp/launcher" "$tmp/runner" "$tmp/old-runner"
CGO_ENABLED=0 GOOS=linux go build -mod=vendor -o "$tmp/runner/iterion" ./cmd/iterion
CGO_ENABLED=0 GOOS=linux go build -mod=vendor -o "$tmp/runner/iterion-execenv-guest" ./cmd/iterion-execenv-guest
sh scripts/build-execenv-capsule.sh "$(go env GOARCH)" "$tmp/runner/iterion-execenv-capsule"
CGO_ENABLED=0 GOOS=linux go test -mod=vendor -tags clilive -c -o "$tmp/launcher/mongo.test" ./pkg/store/mongo
cp "$tmp/runner/iterion" "$tmp/launcher/iterion"
cp "$(command -v kubectl)" "$tmp/launcher/kubectl"
printf 'FROM %s\nCOPY --chmod=755 mongo.test kubectl iterion /usr/local/bin/\n' "$base_image" >"$tmp/launcher/Dockerfile"
images=(launcher runner)
if [[ -n $old_runner ]]; then
    cp "$old_runner" "$tmp/old-runner/iterion"
    cp "$tmp/runner/iterion-execenv-guest" "$tmp/runner/iterion-execenv-capsule" "$tmp/old-runner/"
    images+=(old-runner)
fi
for img in runner old-runner; do
    printf 'FROM %s\nCOPY --chmod=755 iterion /usr/local/bin/\nCOPY --chmod=555 iterion-execenv-guest iterion-execenv-capsule /usr/local/libexec/\n' "$base_image" >"$tmp/$img/Dockerfile"
done

export HOME="$tmp" DOCKER_CONFIG="$tmp/docker" KUBECONFIG="$tmp/config"
export KIND_EXPERIMENTAL_PROVIDER=docker KIND_EXPERIMENTAL_DOCKER_NETWORK="$cluster"
mkdir -p "$DOCKER_CONFIG"
kube() { docker exec -i "$node" kubectl --kubeconfig=/etc/kubernetes/admin.conf "$@"; }
if docker container inspect "$node" >/dev/null 2>&1 || docker network inspect "$cluster" >/dev/null 2>&1; then
    echo 'Test cluster name already in use.' >&2
    exit 1
fi
owned=true
kind create cluster --name "$cluster" --image "$node_image" --kubeconfig "$KUBECONFIG" --wait 120s >"$tmp/kind-create.log" 2>&1 || {
    tail -20 "$tmp/kind-create.log" >&2
    exit 1
}
declare -A ref=()
for img in "${images[@]}"; do
    tag="$repo/$img:offline"
    docker build --pull=false --network=none --tag "$tag" "$tmp/$img" >"$tmp/build-$img.log" 2>&1
    kind load docker-image "$tag" --name "$cluster" >"$tmp/load-$img.log" 2>&1
    digest=$(docker exec "$node" ctr -n k8s.io images ls "name==$tag" | awk 'NR==2 {print $3}')
    [[ $digest =~ ^sha256:[a-f0-9]{64}$ ]]
    ref[$img]="$repo/$img@$digest"
    docker exec "$node" ctr -n k8s.io images tag "$tag" "${ref[$img]}" >/dev/null
done
kind load docker-image "$base_image" --name "$cluster" >"$tmp/load-state.log" 2>&1
printf 'Cluster and images ready\n'

for namespace in inbox-witness inbox-state; do
    kube create namespace "$namespace"
    kube label namespace "$namespace" pod-security.kubernetes.io/enforce=restricted
done
# A run's pod reaches nothing; the store answers the launcher alone.
kube -n inbox-witness create -f - <<'RUNS'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: deny-runs}
spec:
  podSelector:
    matchExpressions: [{key: iterion.io/run-id, operator: Exists}]
  policyTypes: [Ingress, Egress]
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: launcher}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: launcher}
rules:
- apiGroups: [""]
  resources: [pods]
  verbs: [get, list, watch, create, delete]
- apiGroups: [""]
  resources: [pods/exec]
  verbs: [create, get]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: launcher}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: launcher}
subjects: [{kind: ServiceAccount, name: launcher, namespace: inbox-witness}]
RUNS
kube -n inbox-state create -f - <<STATE
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: launcher-only}
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
  ingress:
  - from:
    - namespaceSelector:
        matchLabels: {kubernetes.io/metadata.name: inbox-witness}
      podSelector:
        matchLabels: {role: launcher}
    ports: [{port: 27017}]
---
apiVersion: v1
kind: Service
metadata: {name: state}
spec:
  selector: {role: state}
  ports: [{port: 27017}]
---
apiVersion: v1
kind: Pod
metadata: {name: state, labels: {role: state}}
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
  volumes: [{name: db, emptyDir: {}}, {name: tmp, emptyDir: {}}]
  containers:
  - name: mongo
    image: $base_image
    imagePullPolicy: Never
    command: [mongod, --replSet, rs0, --bind_ip_all]
    env: [{name: HOME, value: /tmp}]
    volumeMounts: [{name: db, mountPath: /data/db}, {name: tmp, mountPath: /tmp}]
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities: {drop: ["ALL"]}
STATE
kube -n inbox-state wait --timeout=60s --for=condition=Ready pod/state
primary=false
for _ in {1..60}; do
    state=$(kube -n inbox-state exec pod/state -- mongosh --quiet --eval '
      try { rs.status() } catch (e) { rs.initiate({ _id: "rs0", members: [{ _id: 0, host: "localhost:27017" }] }) }
      print(db.hello().isWritablePrimary)' 2>/dev/null | tail -1) || state=unreachable
    if [[ $state == true ]]; then
        primary=true
        break
    fi
    sleep 1
done
"$primary" || { echo 'The replica set has no primary' >&2; exit 1; }

kube -n inbox-witness create -f - <<LAUNCHER
apiVersion: v1
kind: Pod
metadata: {name: launcher, labels: {role: launcher}}
spec:
  restartPolicy: Never
  activeDeadlineSeconds: 1200
  terminationGracePeriodSeconds: 1
  serviceAccountName: launcher
  enableServiceLinks: false
  securityContext:
    seccompProfile: {type: RuntimeDefault}
    runAsUser: 1000
    runAsGroup: 1000
    runAsNonRoot: true
  volumes: [{name: scratch, emptyDir: {}}]
  containers:
  - name: test
    image: ${ref[launcher]}
    imagePullPolicy: Never
    command: [/bin/sleep, infinity]
    env:
    - {name: HOME, value: /tmp}
    - {name: ITERION_SANDBOX_IMAGE_ALLOW, value: "$repo/runner,$repo/old-runner"}
    - {name: ITERION_SANDBOX_INBOX_KIND_IMAGE, value: "${ref[runner]}"}
    - {name: ITERION_SANDBOX_INBOX_KIND_OLD_IMAGE, value: "${ref[old-runner]:-}"}
    - {name: ITERION_TEST_MONGO_URI, value: "mongodb://state.inbox-state.svc.cluster.local:27017/?replicaSet=rs0&directConnection=true"}
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities: {drop: ["ALL"]}
    volumeMounts: [{name: scratch, mountPath: /tmp}]
LAUNCHER
kube -n inbox-witness wait --timeout=60s --for=condition=Ready pod/launcher
rc=0
kube -n inbox-witness exec pod/launcher -- /usr/local/bin/mongo.test -test.v -test.timeout=12m -test.run='^TestSandboxInboxKubernetes$' >"$tmp/launcher.log" 2>&1 || rc=$?
grep -E '^ *--- |_test\.go:[0-9]+:|^(PASS|FAIL|panic:)' "$tmp/launcher.log" || true
[[ $rc == 0 ]] || { echo "The launcher pod failed (exit $rc)" >&2; exit 1; }
want=4
[[ -z $old_runner ]] || want=6
passed=$(grep -cE '^        --- PASS: TestSandboxInboxKubernetes/' "$tmp/launcher.log" || true)
[[ $passed == "$want" ]] || { echo "$passed cases passed, want $want" >&2; exit 1; }
left=pending
for _ in {1..60}; do
    left=$(kube -n inbox-witness get pods -l iterion.io/run-id -o name)
    [[ -z $left ]] && break
    sleep 1
done
[[ -z $left ]] || { echo "Run pods outlived their runs: $left" >&2; exit 1; }
printf '%s cases passed, no run pod left\n' "$passed"
