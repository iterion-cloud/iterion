#!/usr/bin/env bash
# Sourced by the scripts that qualify a sandboxed claw run on a disposable
# kind cluster: a launcher pod runs a Go witness, whose Kubernetes driver
# starts each run's pod and execs the runner in it. The model is scripted.
# Everything goes through docker: neither the operator's kube context nor a
# port of this machine is used.
#
# A script calls claw_kind_start, creates the pods of its own that the witness
# needs, then claw_kind_launcher and claw_kind_run.

claw_kind_node_image=kindest/node:v1.33.1
claw_kind_base_image=mongo:8.0

kube() { docker exec -i "$claw_kind_node" kubectl --kubeconfig=/etc/kubernetes/admin.conf "$@"; }

claw_kind_cleanup() {
    local rc=$? img
    trap - EXIT
    if "$claw_kind_owned"; then
        if ! kind delete cluster --name "$claw_kind_cluster" --kubeconfig "$tmp/config" >"$tmp/kind-delete.log" 2>&1; then
            echo "Could not delete test cluster $claw_kind_cluster" >&2
            rc=1
        fi
        if docker network inspect "$claw_kind_cluster" >/dev/null 2>&1; then
            docker network rm "$claw_kind_cluster" >/dev/null || rc=1
        fi
        for img in launcher runner old-runner; do
            if docker image inspect "$repo/$img:offline" >/dev/null 2>&1; then
                docker image rm "$repo/$img:offline" >/dev/null || rc=1
            fi
        done
        printf 'Finished cleanup for %s\n' "$claw_kind_cluster"
    fi
    rm -rf -- "$tmp"
    exit "$rc"
}

# claw_kind_start NAME PACKAGE [OLD_RUNNER] builds the runner and PACKAGE's
# clilive tests, creates the cluster, loads the images and creates the
# NAME-witness namespace. It sets tmp, repo and ref, the digest reference of
# each image: launcher, runner and, when OLD_RUNNER names a static linux
# iterion build, old-runner.
claw_kind_start() {
    local name=$1 package=$2 old_runner=${3:-} img tag digest
    [[ $(uname -s) == Linux ]] || { echo 'Requires Linux.' >&2; exit 1; }
    for img in "$claw_kind_node_image" "$claw_kind_base_image"; do
        docker image inspect --format '{{.Id}}' "$img" >/dev/null || { echo "Pull $img first." >&2; exit 1; }
    done
    tmp=$(mktemp -d "${TMPDIR:-/tmp}/iterion-$name-kind-XXXXXXXX")
    claw_kind_cluster="$name-$(basename "$tmp" | tail -c 9 | tr '[:upper:]' '[:lower:]')"
    [[ $claw_kind_cluster =~ ^$name-[a-z0-9]{8}$ ]]
    claw_kind_node="$claw_kind_cluster-control-plane"
    claw_kind_witness="$name-witness"
    repo="localhost/$claw_kind_cluster"
    claw_kind_owned=false
    trap claw_kind_cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM

    printf 'Building test binaries for %s\n' "$claw_kind_cluster"
    mkdir -p "$tmp/launcher" "$tmp/runner" "$tmp/old-runner"
    CGO_ENABLED=0 GOOS=linux go build -mod=vendor -o "$tmp/runner/iterion" ./cmd/iterion
    CGO_ENABLED=0 GOOS=linux go build -mod=vendor -o "$tmp/runner/iterion-execenv-guest" ./cmd/iterion-execenv-guest
    sh scripts/build-execenv-capsule.sh "$(go env GOARCH)" "$tmp/runner/iterion-execenv-capsule"
    CGO_ENABLED=0 GOOS=linux go test -mod=vendor -tags clilive -c -o "$tmp/launcher/witness.test" "$package"
    cp "$tmp/runner/iterion" "$tmp/launcher/iterion"
    cp "$(command -v kubectl)" "$tmp/launcher/kubectl"
    printf 'FROM %s\nCOPY --chmod=755 witness.test kubectl iterion /usr/local/bin/\n' "$claw_kind_base_image" >"$tmp/launcher/Dockerfile"
    local images=(launcher runner)
    if [[ -n $old_runner ]]; then
        cp "$old_runner" "$tmp/old-runner/iterion"
        cp "$tmp/runner/iterion-execenv-guest" "$tmp/runner/iterion-execenv-capsule" "$tmp/old-runner/"
        images+=(old-runner)
    fi
    for img in runner old-runner; do
        printf 'FROM %s\nCOPY --chmod=755 iterion /usr/local/bin/\nCOPY --chmod=555 iterion-execenv-guest iterion-execenv-capsule /usr/local/libexec/\n' "$claw_kind_base_image" >"$tmp/$img/Dockerfile"
    done

    export HOME="$tmp" DOCKER_CONFIG="$tmp/docker" KUBECONFIG="$tmp/config"
    export KIND_EXPERIMENTAL_PROVIDER=docker KIND_EXPERIMENTAL_DOCKER_NETWORK="$claw_kind_cluster"
    mkdir -p "$DOCKER_CONFIG"
    if docker container inspect "$claw_kind_node" >/dev/null 2>&1 || docker network inspect "$claw_kind_cluster" >/dev/null 2>&1; then
        echo 'Test cluster name already in use.' >&2
        exit 1
    fi
    claw_kind_owned=true
    kind create cluster --name "$claw_kind_cluster" --image "$claw_kind_node_image" --kubeconfig "$KUBECONFIG" --wait 120s >"$tmp/kind-create.log" 2>&1 || {
        tail -20 "$tmp/kind-create.log" >&2
        exit 1
    }
    declare -gA ref=()
    for img in "${images[@]}"; do
        tag="$repo/$img:offline"
        docker build --pull=false --network=none --tag "$tag" "$tmp/$img" >"$tmp/build-$img.log" 2>&1
        kind load docker-image "$tag" --name "$claw_kind_cluster" >"$tmp/load-$img.log" 2>&1
        digest=$(docker exec "$claw_kind_node" ctr -n k8s.io images ls "name==$tag" | awk 'NR==2 {print $3}')
        [[ $digest =~ ^sha256:[a-f0-9]{64}$ ]]
        ref[$img]="$repo/$img@$digest"
        docker exec "$claw_kind_node" ctr -n k8s.io images tag "$tag" "${ref[$img]}" >/dev/null
    done
    printf 'Cluster and images ready\n'

    # The launcher and the runs' pods live here. A run's pod reaches nothing.
    claw_kind_namespace "$claw_kind_witness"
    kube -n "$claw_kind_witness" create -f - <<RUNS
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
subjects: [{kind: ServiceAccount, name: launcher, namespace: $claw_kind_witness}]
RUNS
}

# claw_kind_namespace NAME creates a namespace of restricted pods.
claw_kind_namespace() {
    kube create namespace "$1"
    kube label namespace "$1" pod-security.kubernetes.io/enforce=restricted
}

# claw_kind_launcher NAME=VALUE... starts the launcher pod with those
# variables beside its own.
claw_kind_launcher() {
    local env="" pair
    for pair in "$@"; do
        env+="
    - {name: ${pair%%=*}, value: \"${pair#*=}\"}"
    done
    kube -n "$claw_kind_witness" create -f - <<LAUNCHER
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
    - {name: ITERION_SANDBOX_IMAGE_ALLOW, value: "$repo/runner,$repo/old-runner"}$env
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities: {drop: ["ALL"]}
    volumeMounts: [{name: scratch, mountPath: /tmp}]
LAUNCHER
    kube -n "$claw_kind_witness" wait --timeout=60s --for=condition=Ready pod/launcher
}

# claw_kind_run TEST DEPTH WANT runs TEST in the launcher pod. WANT of its
# subtests at DEPTH must pass, and no run's pod may outlive its run.
claw_kind_run() {
    local test=$1 depth=$2 want=$3 rc=0 passed left indent
    kube -n "$claw_kind_witness" exec pod/launcher -- /usr/local/bin/witness.test -test.v -test.timeout=12m -test.run="^$test\$" >"$tmp/launcher.log" 2>&1 || rc=$?
    grep -E '^ *--- |_test\.go:[0-9]+:|^(PASS|FAIL|panic:)' "$tmp/launcher.log" || true
    [[ $rc == 0 ]] || { echo "The launcher pod failed (exit $rc)" >&2; exit 1; }
    indent=$(printf '%*s' "$((4 * depth))" '')
    passed=$(grep -cE "^$indent--- PASS: $test/" "$tmp/launcher.log" || true)
    [[ $passed == "$want" ]] || { echo "$passed cases passed, want $want" >&2; exit 1; }
    left=pending
    for _ in {1..60}; do
        left=$(kube -n "$claw_kind_witness" get pods -l iterion.io/run-id -o name)
        [[ -z $left ]] && break
        sleep 1
    done
    [[ -z $left ]] || { echo "Run pods outlived their runs: $left" >&2; exit 1; }
    printf '%s cases passed, no run pod left\n' "$passed"
}
