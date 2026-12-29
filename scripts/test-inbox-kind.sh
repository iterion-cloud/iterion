#!/usr/bin/env bash
# Qualify the operator inbox of a sandboxed claw runner on a disposable kind
# cluster (scripts/claw-kind-lib.sh), with the file store and a Mongo one that
# only the launcher reaches.
#
# ITERION_SANDBOX_INBOX_OLD_RUNNER may name a static linux iterion build that
# predates the inbox relay; without it, the mixed-version cases are skipped.
set -euo pipefail
umask 077
export LC_ALL=C
old_runner=${ITERION_SANDBOX_INBOX_OLD_RUNNER:-}
[[ -z $old_runner || -x $old_runner ]] || { echo 'ITERION_SANDBOX_INBOX_OLD_RUNNER is not executable.' >&2; exit 1; }
# shellcheck source=scripts/claw-kind-lib.sh
. scripts/claw-kind-lib.sh

claw_kind_start inbox ./pkg/store/mongo "$old_runner"
kind load docker-image "$claw_kind_base_image" --name "$claw_kind_cluster" >"$tmp/load-state.log" 2>&1
claw_kind_namespace inbox-state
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
    image: $claw_kind_base_image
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

claw_kind_launcher \
    "ITERION_SANDBOX_INBOX_KIND_IMAGE=${ref[runner]}" \
    "ITERION_SANDBOX_INBOX_KIND_OLD_IMAGE=${ref[old-runner]:-}" \
    "ITERION_TEST_MONGO_URI=mongodb://state.inbox-state.svc.cluster.local:27017/?replicaSet=rs0&directConnection=true"
want=4
[[ -z $old_runner ]] || want=6
claw_kind_run TestSandboxInboxKubernetes 2 "$want"
