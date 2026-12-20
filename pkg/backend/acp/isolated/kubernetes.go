package isolated

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/internal/acpbridge"
	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/internal/proc"
	"github.com/iterion-cloud/iterion/pkg/sandbox/kubernetes"
)

// Kubernetes uses a dedicated namespace whose only policy is default
// deny in both directions. Operators must verify CNI enforcement and
// node isolation on their placement before granting the runner access.
// Each decision gets a new Job. Neither pod logs nor manifests carry
// prompts, replies, the tool workspace, or the model credential.
type Kubernetes struct {
	Image, Namespace         string
	MaxRequestBytes          int64
	ControlTimeout, Lifetime time.Duration
}

var (
	clusterImage  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(:[0-9]+)?(/[a-z0-9][a-z0-9_.-]*)+@sha256:[0-9a-f]{64}$`)
	namespaceName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	jobName       = regexp.MustCompile(`^iterion-acp-[a-z0-9]{5}$`)
	jobUID        = regexp.MustCompile(`^[a-f0-9]{8}-([a-f0-9]{4}-){3}[a-f0-9]{12}$`)
	errCluster    = errors.New("acp: Kubernetes guest control failed")
	errPolicy     = errors.New("acp: require a dedicated namespace with one default-deny network policy for ingress and egress")
)

func (k Kubernetes) validate(runnerNamespace string) error {
	if !clusterImage.MatchString(k.Image) || !namespaceName.MatchString(k.Namespace) || k.Namespace == "default" ||
		strings.HasPrefix(k.Namespace, "kube-") || k.Namespace == runnerNamespace || k.ControlTimeout < 0 || k.Lifetime < time.Second ||
		k.Lifetime%time.Second != 0 || k.MaxRequestBytes < 0 {
		return errors.New("acp: Kubernetes requires a repository image pinned by digest, a separate namespace and a positive lifetime in whole seconds")
	}
	return nil
}

// Provisioner is in-cluster only. Resolve the same operator kubectl as
// the sandbox driver, without loading a profile, kubeconfig or proxy
// from the workspace. The service-account mount belongs to the runner.
func (k Kubernetes) Provisioner(ctx context.Context) (acp.Provision, error) {
	bin, ns, err := kubernetes.Detect()
	if err != nil || !filepath.IsAbs(string(bin)) {
		return nil, errCluster
	}
	if err := k.validate(ns); err != nil {
		return nil, err
	}
	c := cluster{Kubernetes: k, path: string(bin)}
	for _, name := range []string{"KUBERNETES_SERVICE_HOST", "KUBERNETES_SERVICE_PORT"} {
		v := envtrust.Inherited(name)
		if v == "" {
			return nil, errCluster
		}
		c.env = append(c.env, name+"="+v)
	}
	return c.provisioner(ctx)
}

type cluster struct {
	Kubernetes
	path         string
	env, options []string
}

func (c cluster) command(home string, args ...string) acp.Command {
	base := append(slices.Clone(c.options), "--namespace="+c.Namespace)
	return acp.Command{Path: c.path, Dir: home, Args: append(base, args...), Env: append(slices.Clone(c.env), "HOME="+home, "LC_ALL=C")}
}

func (c cluster) control(parent context.Context, home string, stdin []byte, args ...string) (string, error) {
	ctx := parent
	if c.ControlTimeout > 0 {
		bounded, cancel := context.WithTimeout(ctx, c.ControlTimeout)
		defer cancel()
		ctx = bounded
	}
	program := c.command(home, args...)
	cmd := exec.CommandContext(ctx, program.Path, program.Args...)
	cmd.Env, cmd.Dir = program.Env, program.Dir
	proc.TerminateGroupOnCancel(cmd)
	proc.SetWaitDelay(cmd, 2*time.Second)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	// Do not surface stderr or include the submitted object on failure.
	out, err := cmd.Output()
	if err != nil {
		return "", errCluster
	}
	return strings.TrimSpace(string(out)), nil
}

// Permissions are additive. A second policy, a partial selector, an
// allow rule or a policy being deleted invalidates this placement.
const policyFields = `{{range .items}}policy {{if or .metadata.deletionTimestamp .spec.podSelector .spec.ingress .spec.egress}}invalid{{else}}{{range .spec.policyTypes}}{{.}} {{end}}{{end}}{{"\n"}}{{end}}`

func validPolicy(got string) bool {
	return got == "policy Ingress Egress" || got == "policy Egress Ingress"
}

func (c cluster) policy(ctx context.Context, home string) error {
	got, err := c.control(ctx, home, nil, "get", "networkpolicies.networking.k8s.io", "-o", "go-template="+policyFields)
	if err != nil || !validPolicy(got) {
		return errPolicy
	}
	return nil
}

func (c cluster) provisioner(ctx context.Context) (acp.Provision, error) {
	home, err := os.MkdirTemp("", "iterion-acp-check-")
	if err != nil {
		return nil, errCluster
	}
	defer os.RemoveAll(home)
	if err := c.policy(ctx, home); err != nil {
		return nil, err
	}
	return c.provision, nil
}

// The long-lived command never handles data. Only the guest launched over
// exec -i exchanges bytes with the host. A lost host leaves no retrying
// job, and the deadline plus TTL cover a lost create acknowledgement.
type object = map[string]any

func (k Kubernetes) job() ([]byte, error) {
	guest := object{
		"name": "guest", "image": k.Image, "imagePullPolicy": "IfNotPresent",
		"command":         []string{"/bin/sleep", "infinity"},
		"securityContext": object{"readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false, "capabilities": object{"drop": []string{"ALL"}}},
		"volumeMounts":    []object{{"name": "scratch", "mountPath": "/tmp"}},
	}
	pod := object{
		"restartPolicy": "Never", "activeDeadlineSeconds": int64(k.Lifetime / time.Second), "terminationGracePeriodSeconds": 1,
		"automountServiceAccountToken": false, "enableServiceLinks": false,
		"securityContext": object{"runAsUser": 65534, "runAsGroup": 65534, "runAsNonRoot": true, "seccompProfile": object{"type": "RuntimeDefault"}},
		"containers":      []object{guest}, "volumes": []object{{"name": "scratch", "emptyDir": object{"medium": "Memory"}}},
	}
	return json.Marshal(object{
		"apiVersion": "batch/v1", "kind": "Job", "metadata": object{"generateName": "iterion-acp-"},
		"spec": object{"backoffLimit": 0, "activeDeadlineSeconds": int64(k.Lifetime / time.Second), "ttlSecondsAfterFinished": 0,
			"template": object{"spec": pod}},
	})
}

// Check the admitted Pod, including its owner, before sending a prompt.
// Ask kubectl for names, an immutable image reference and assertions.
// Never print an object, the container environment or admission errors.
const podFields = `{{if gt (len .items) 1}}invalid{{else}}{{range .items -}}
{{if or .metadata.deletionTimestamp (ne (len .metadata.ownerReferences) 1) -}}
 invalid
{{else -}}
{{with index .metadata.ownerReferences 0}}{{if and .controller (eq .kind "Job")}}{{.uid}} {{.name}} {{end}}{{end -}}
{{.metadata.name}} {{.status.phase}}
{{with .spec -}}
{{if or .hostNetwork .hostPID .hostIPC .shareProcessNamespace .initContainers .ephemeralContainers .hostAliases
 (ne .enableServiceLinks false) (ne .automountServiceAccountToken false)
 (ne .restartPolicy "Never") (ne (len .containers) 1) (ne (len .volumes) 1) -}}
 invalid
{{else -}}
 {{.activeDeadlineSeconds}}{{with .securityContext}} {{.runAsUser}} {{.runAsGroup}} {{.runAsNonRoot}} {{.seccompProfile.type}}{{end -}}
{{with index .volumes 0}} {{.name}} {{.emptyDir.medium}}{{end -}}
{{with index .containers 0 -}}
{{if or (ne .imagePullPolicy "IfNotPresent") .args .env .envFrom .ports .lifecycle .livenessProbe .startupProbe .readinessProbe .volumeDevices
 (ne (len .volumeMounts) 1) (ne (len .command) 2) -}}
 invalid
{{else}} {{.name}} {{.image}} {{index .command 0}} {{index .command 1}}
{{with index .volumeMounts 0}} {{.name}} {{.mountPath}}{{if or .subPath .subPathExpr .mountPropagation}} invalid{{end}}{{end -}}
{{with .securityContext -}}
{{if or .privileged (ne (index . "runAsUser") nil) (ne (index . "runAsGroup") nil) (ne (index . "runAsNonRoot") nil) .seccompProfile .capabilities.add .procMount (ne (len .capabilities.drop) 1) -}}
 invalid
{{else}} {{.readOnlyRootFilesystem}} {{.allowPrivilegeEscalation}} {{index .capabilities.drop 0}}{{end -}}
{{end}}{{end}}{{end}}{{end}}{{end -}}
{{range .status.containerStatuses}} {{.ready}} {{.restartCount}}{{end -}}
{{end}}{{"\n"}}{{end}}{{end}}`

// An empty result means the one expected guest is not ready yet.
func (k Kubernetes) readyPod(out, name, uid string) (string, error) {
	if out == "" {
		return "", nil
	}
	fields := strings.Fields(out)
	if len(fields) < 4 || fields[0] != uid || fields[1] != name || !strings.HasPrefix(fields[2], name+"-") || !namespaceName.MatchString(fields[2]) {
		return "", errCluster
	}
	expected := fmt.Sprintf("%d 65534 65534 true RuntimeDefault scratch Memory guest %s /bin/sleep infinity scratch /tmp true false ALL", int64(k.Lifetime/time.Second), k.Image)
	switch fields[3] {
	case "Pending":
		return "", nil
	case "Running":
		switch strings.Join(fields[4:], " ") {
		case expected + " true 0":
			return fields[2], nil
		case expected, expected + " false 0":
			return "", nil
		}
	}
	return "", errCluster
}

func (c cluster) pod(ctx context.Context, home, name, uid string) (string, error) {
	check, cancel := context.WithTimeout(ctx, c.Lifetime)
	defer cancel()
	selector := "--selector=batch.kubernetes.io/controller-uid=" + uid
	for {
		out, err := c.control(check, home, nil, "get", "pods", selector, "-o", "go-template="+podFields)
		if err != nil {
			return "", err
		}
		if ready, err := c.readyPod(out, name, uid); err != nil || ready != "" {
			return ready, err
		}
		select {
		case <-check.Done():
			return "", check.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (c cluster) provision(ctx context.Context, pair acp.Pair, _ acp.Limits) (acp.Sandbox, error) {
	if err := ctx.Err(); err != nil {
		return acp.Sandbox{}, err
	}
	spec, err := c.job()
	if err != nil {
		return acp.Sandbox{}, errCluster
	}
	home, err := os.MkdirTemp("", "iterion-acp-worker-")
	if err != nil {
		return acp.Sandbox{}, errCluster
	}
	if err := c.policy(ctx, home); err != nil {
		_ = os.RemoveAll(home)
		return acp.Sandbox{}, err
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.Lifetime)
	out, err := c.control(cleanup, home, spec, "create", "-f", "-", "-o", "go-template={{.metadata.name}} {{.metadata.uid}}")
	cancel()
	name, uid, ok := strings.Cut(out, " ")
	if err != nil || !ok || !jobName.MatchString(name) || !jobUID.MatchString(uid) {
		_ = os.RemoveAll(home)
		return acp.Sandbox{}, errCluster
	}
	release := sync.OnceFunc(func() {
		defer os.RemoveAll(home)
		bound, stop := context.WithTimeout(context.WithoutCancel(ctx), c.Lifetime)
		defer stop()
		current, err := c.control(bound, home, nil, "get", "job.batch", name, "-o", "go-template={{.metadata.uid}}")
		if err == nil && current == uid {
			_, _ = c.control(bound, home, nil, "delete", "job.batch", name, "--wait=false", "--cascade=background")
		}
	})
	pod, err := c.pod(ctx, home, name, uid)
	if err != nil {
		release()
		return acp.Sandbox{}, fmt.Errorf("acp: admitted guest unavailable: %w", err)
	}
	return sandbox(pair, c.MaxRequestBytes, func(turn context.Context) (io.ReadWriteCloser, error) {
		if err := c.policy(turn, home); err != nil {
			return nil, err
		}
		return acp.StartStdio(turn, c.command(home, "exec", "-i", "pod/"+pod, "--container=guest", "--", acpbridge.Guest))
	}, release), nil
}
