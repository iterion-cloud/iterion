package kubernetes

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/iterion-cloud/iterion/internal/isolationenv"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
)

// The cloud mount policy.
//
// A `type=secret`, `type=pvc` or `type=configmap` mount renders a pod
// volume naming that object in the namespace the sandbox pod is created
// in — the runner's own namespace, which holds the platform's Secrets
// (database credentials, the secrets-encryption key, auth/OIDC secrets)
// and its data PVCs (backups, NATS JetStream). The kubelet mounts a
// volume on behalf of the pod: no read right of whoever authored the
// mount line is asked. So in cloud mode, where the author is a tenant (an
// inline workflow on POST /api/runs, a team bot, a repository's
// devcontainer.json), such a mount is admitted only when the operator
// listed its exact `type:source` pair in [CloudMountSourcesEnvVar].
//
// The decision lives in [MountPolicy.admit], reached by translateMounts —
// the one function that turns a spec's mount strings into pod volumes, so
// every path that ends in a sandbox pod (workflow `sandbox: mounts:`,
// devcontainer.json `mounts`, sub-bot children, resumes, every runner
// pool) is judged there. The runtime's cloud admission asks the same
// policy earlier ([MountPolicy.Check]), for a typed refusal before any
// sandbox work starts. Mounts the driver builds itself — the workspace and
// seed emptyDirs, the per-run CA Secret, the per-run secret-files Secret —
// never pass through translateMounts and are not judged. `type=emptydir`
// names no cluster object and is admitted.

// CloudMountSourcesEnvVar is the operator's allowlist of cluster objects a
// cloud sandbox may mount: `type:source` pairs separated by commas, spaces, tabs or newlines
// (`pvc:cargo-cache,secret:db-creds,configmap:app-cfg`), matched exactly on
// type and name — no globs. Read INHERITED (isolationenv): a project `.env`
// that plants it is ignored.
const CloudMountSourcesEnvVar = isolationenv.CloudMountSources

// ErrCloudMountRefused marks the refusal of a cloud sandbox mount naming a
// cluster object the operator has not listed. errors.Is finds it through
// [MountRefusal].
var ErrCloudMountRefused = errors.New("cloud sandbox mount names a cluster object the operator has not listed")

// MountRefusal is the typed refusal of one mount line.
type MountRefusal struct {
	// Mount is the mount line as the author wrote it.
	Mount string
	// Type and Source are the parsed pair the allowlist was asked about.
	Type   MountType
	Source string
	// Planted reports that a project `.env` set the allowlist and was
	// ignored — the one case where the operator's environment did not
	// answer.
	Planted bool
}

// Pair is the allowlist entry that would admit the refused mount.
func (r *MountRefusal) Pair() string { return string(r.Type) + ":" + r.Source }

// Remedy names the way out of the refusal.
func (r *MountRefusal) Remedy() string {
	if !isObjectName(r.Source) {
		return fmt.Sprintf("drop the mount: %q is not a Kubernetes object name, so no %s entry can admit it — see docs/sandbox.md § sandbox.mounts", r.Source, CloudMountSourcesEnvVar)
	}
	return fmt.Sprintf("drop the mount, or have the operator add %q to %s in the inherited environment of the iterion process that starts the sandbox — the runner, in cloud (type:source pairs separated by commas, spaces, tabs or newlines, exact names) — see docs/sandbox.md § sandbox.mounts", r.Pair(), CloudMountSourcesEnvVar)
}

func (r *MountRefusal) Error() string {
	named := fmt.Sprintf("the cluster object %q", r.Source)
	if !isObjectName(r.Source) {
		named = fmt.Sprintf("%q, which is no Kubernetes object name,", r.Source)
	}
	msg := fmt.Sprintf("mount %q refused: in cloud mode type=%s names %s in the runner's namespace, which holds the platform's own Secrets and volumes, and the kubelet mounts it for the pod whatever the author may read — a cloud sandbox mounts a secret, pvc or configmap only when the operator lists its type:source pair; %s", r.Mount, r.Type, named, r.Remedy())
	if r.Planted {
		msg += " (" + isolationenv.PlantedWarning(CloudMountSourcesEnvVar) + ")"
	}
	return msg
}

// Unwrap lets errors.Is find [ErrCloudMountRefused].
func (r *MountRefusal) Unwrap() error { return ErrCloudMountRefused }

// MountPolicy is the operator's answer for one decision, read by
// [LoadMountPolicy].
type MountPolicy struct {
	cloud   bool
	allowed map[string]bool
	planted bool
}

// Planted reports that a project `.env` set the allowlist and the value was
// ignored.
func (p MountPolicy) Planted() bool { return p.planted }

// LoadMountPolicy reads the allowlist for a process whose mode is cloud.
// Outside cloud the policy admits every mount and the variable is not read.
// The kubernetes driver is selected on a cloud host only, so in practice the
// policy is armed wherever that driver runs; the unarmed form serves callers
// that build a pod manifest outside a cloud process (scripts/ci/sandboxbenchpod). A malformed allowlist is an error: an entry
// that can never match reads like a configured guard and is not one.
func LoadMountPolicy(cloud bool) (MountPolicy, error) {
	if !cloud {
		return MountPolicy{}, nil
	}
	raw, planted := isolationenv.Value(CloudMountSourcesEnvVar)
	allowed, err := parseCloudMountSources(raw)
	if err != nil {
		return MountPolicy{}, err
	}
	return MountPolicy{cloud: true, allowed: allowed, planted: planted}, nil
}

// processMountPolicy is the policy the driver renders under: cloud is the
// process's one reading of "is this a cloud process" that driver selection
// and the sandbox image policy share (sandbox.DetectHost).
func processMountPolicy() (MountPolicy, error) {
	return LoadMountPolicy(sandbox.DetectHost() == sandbox.HostCloud)
}

// CheckCloudMountSources is the runner's boot reading of the allowlist: a
// malformed value stops the runner at rollout instead of failing run by
// run, and a planted one is said through warn.
func CheckCloudMountSources(warn func(format string, args ...any)) error {
	policy, err := LoadMountPolicy(true)
	if err != nil {
		return err
	}
	if policy.planted && warn != nil {
		warn("%s", isolationenv.PlantedWarning(CloudMountSourcesEnvVar))
	}
	return nil
}

// Check judges a spec's mount lines without rendering them — the cloud
// admission's reading of the same rule translateMounts enforces. A line
// that does not parse is not this policy's question: translateMounts
// refuses it with its own error when the pod is built.
func (p MountPolicy) Check(mounts []string) error {
	for _, raw := range mounts {
		m, err := parseMount(raw)
		if err != nil {
			continue
		}
		if err := p.admit(raw, m); err != nil {
			return err
		}
	}
	return nil
}

// admit is the ONE predicate: a mount naming a cluster object is admitted
// in cloud mode only when its exact type:source pair is listed.
func (p MountPolicy) admit(raw string, m parsedMount) error {
	if !p.cloud || !namesClusterObject(m.Type) {
		return nil
	}
	if p.allowed[string(m.Type)+":"+m.Source] {
		return nil
	}
	return &MountRefusal{Mount: raw, Type: m.Type, Source: m.Source, Planted: p.planted}
}

// namesClusterObject reports whether a mount type renders a volume that
// names an object of the pod's namespace.
func namesClusterObject(t MountType) bool {
	switch t {
	case MountTypeSecret, MountTypePVC, MountTypeConfigMap:
		return true
	}
	return false
}

// dns1123Subdomain is the name grammar of a Secret, ConfigMap or
// PersistentVolumeClaim. A name outside it can never match a mount the API
// server admits, and a `*` in it is a glob the allowlist does not have.
var dns1123Subdomain = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// isObjectName reports whether s is a valid Kubernetes object name (a
// DNS-1123 subdomain): the only names an allowlist entry can carry.
func isObjectName(s string) bool {
	return len(s) <= 253 && dns1123Subdomain.MatchString(s)
}

// parseCloudMountSources parses the allowlist. Empty elements (a trailing
// comma) are skipped; every other element must be `type:name` with type one
// of secret, pvc, configmap and name a valid object name.
func parseCloudMountSources(raw string) (map[string]bool, error) {
	allowed := map[string]bool{}
	var bad []string
	// Commas, spaces, tabs or newlines separate entries, as in ITERION_SANDBOX_IMAGE_ALLOW.
	for _, entry := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		typ, name, ok := strings.Cut(entry, ":")
		if !ok || !namesClusterObject(MountType(typ)) || !isObjectName(name) {
			bad = append(bad, entry)
			continue
		}
		allowed[typ+":"+name] = true
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%s: malformed entries %q — each entry is type:name, type one of secret, pvc, configmap, name an exact Kubernetes object name (no globs), entries separated by commas, spaces, tabs or newlines", CloudMountSourcesEnvVar, bad)
	}
	return allowed, nil
}
