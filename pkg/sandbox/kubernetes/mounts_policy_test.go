package kubernetes

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/sandbox/devcontainer"
)

// The cloud mount policy, driven through Driver.Start — the one entry every
// run's sandbox pod goes through — with a kubectl shim that records the pod
// Start applies. Each guard has its own scenario.

// nonCloudMountPolicy is the policy a non-cloud process renders under: the
// translation tests that are not about the policy pin it, so a test host
// inside a pod (KUBERNETES_SERVICE_HOST reads as cloud) does not change
// what they render.
var nonCloudMountPolicy = MountPolicy{}

// startWithMounts pins the host mode and the allowlist, then starts a pod
// whose spec carries mounts. It returns the applied pod (nil when nothing
// was applied) and Start's error.
func startWithMounts(t *testing.T, mode, allow string, spec sandbox.Spec, info sandbox.RunInfo) (map[string]any, error) {
	t.Helper()
	capture := kubectlCaptureShim(t)
	t.Setenv("ITERION_MODE", mode)
	t.Setenv(CloudMountSourcesEnvVar, allow)
	if spec.Image == "" {
		spec.Image = "img"
	}
	if spec.User == "" {
		spec.User = "1000:1000"
	}
	if info.RunID == "" {
		info.RunID = "01a0-run"
	}
	sched, err := schedulingFromEnv(envOf(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{namespace: "ns", kubectl: "kubectl", logger: iterlog.New(iterlog.LevelInfo, io.Discard), sched: sched}
	_, err = d.Start(context.Background(), &Prepared{spec: spec, workspace: "/workspace"}, info)
	raw, readErr := os.ReadFile(capture)
	if readErr != nil || !strings.Contains(string(raw), `"kind": "Pod"`) {
		return nil, err
	}
	return appliedPod(t, capture), err
}

// podVolumes returns the applied pod's volumes keyed by name.
func podVolumes(t *testing.T, pod map[string]any) map[string]map[string]any {
	t.Helper()
	spec, _ := pod["spec"].(map[string]any)
	vols, _ := spec["volumes"].([]any)
	out := map[string]map[string]any{}
	for _, v := range vols {
		m, _ := v.(map[string]any)
		name, _ := m["name"].(string)
		out[name] = m
	}
	return out
}

// wantMountRefused asserts Start refused the mount line with the typed
// refusal, before any pod was applied.
func wantMountRefused(t *testing.T, pod map[string]any, err error, line string, typ MountType, source string) *MountRefusal {
	t.Helper()
	if pod != nil {
		t.Fatalf("a pod was applied with volumes %v — the mount %q must be refused before the pod exists", podVolumes(t, pod), line)
	}
	var r *MountRefusal
	if !errors.As(err, &r) {
		t.Fatalf("Start = %v, want a *MountRefusal", err)
	}
	if !errors.Is(err, ErrCloudMountRefused) {
		t.Fatalf("Start = %v, want ErrCloudMountRefused in the chain", err)
	}
	if r.Mount != line || r.Type != typ || r.Source != source {
		t.Fatalf("refusal = {%q %s %q}, want {%q %s %q}", r.Mount, r.Type, r.Source, line, typ, source)
	}
	if !strings.Contains(err.Error(), CloudMountSourcesEnvVar) || !strings.Contains(err.Error(), string(typ)+":"+source) {
		t.Errorf("refusal %q does not name the remedy (%s with %s:%s)", err, CloudMountSourcesEnvVar, typ, source)
	}
	return r
}

// A tenant's mount line naming one of the platform's own objects never
// becomes a pod volume in cloud mode — one scenario per type.
func TestCloudStartRefusesAnUnlistedSecretMount(t *testing.T) {
	const line = "type=secret,source=iterion-secrets,target=/s"
	pod, err := startWithMounts(t, "cloud", "", sandbox.Spec{Mounts: []string{line}}, sandbox.RunInfo{})
	wantMountRefused(t, pod, err, line, MountTypeSecret, "iterion-secrets")
}

func TestCloudStartRefusesAnUnlistedPVCMount(t *testing.T) {
	const line = "type=pvc,source=data-nats-0,target=/d"
	pod, err := startWithMounts(t, "cloud", "", sandbox.Spec{Mounts: []string{line}}, sandbox.RunInfo{})
	wantMountRefused(t, pod, err, line, MountTypePVC, "data-nats-0")
}

func TestCloudStartRefusesAnUnlistedConfigMapMount(t *testing.T) {
	const line = "type=configmap,source=iterion-config,target=/c"
	pod, err := startWithMounts(t, "cloud", "", sandbox.Spec{Mounts: []string{line}}, sandbox.RunInfo{})
	wantMountRefused(t, pod, err, line, MountTypeConfigMap, "iterion-config")
}

// The devcontainer.json `mounts` of the repository under review is the
// same door: parsed by the devcontainer reader, carried into the spec,
// refused at the pod.
func TestCloudStartRefusesADevcontainerSecretMount(t *testing.T) {
	f, err := devcontainer.Parse([]byte(`{"image": "img", "mounts": ["type=secret,source=iterion-secrets,target=/s"]}`))
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := devcontainer.ToSandboxSpec(f)
	pod, startErr := startWithMounts(t, "cloud", "", spec, sandbox.RunInfo{})
	wantMountRefused(t, pod, startErr, "type=secret,source=iterion-secrets,target=/s", MountTypeSecret, "iterion-secrets")
}

// The operator's allowlist admits exactly the listed pair: the volume is
// rendered, naming the listed object.
func TestCloudStartAdmitsTheListedPair(t *testing.T) {
	pod, err := startWithMounts(t, "cloud", "pvc:cargo-cache, secret:db-creds",
		sandbox.Spec{Mounts: []string{"type=secret,source=db-creds,target=/s"}}, sandbox.RunInfo{})
	if err != nil {
		t.Fatalf("Start = %v, want the listed pair admitted", err)
	}
	vol := podVolumes(t, pod)["mount-0-db-creds"]
	sec, _ := vol["secret"].(map[string]any)
	if sec["secretName"] != "db-creds" {
		t.Fatalf("listed secret not rendered: volumes = %v", podVolumes(t, pod))
	}
}

// Only that pair: the same name under another type is refused.
func TestCloudStartRefusesTheListedNameUnderAnotherType(t *testing.T) {
	const line = "type=pvc,source=db-creds,target=/d"
	pod, err := startWithMounts(t, "cloud", "secret:db-creds", sandbox.Spec{Mounts: []string{line}}, sandbox.RunInfo{})
	wantMountRefused(t, pod, err, line, MountTypePVC, "db-creds")
}

// Only that pair: another name under the listed type is refused, including
// one the listed name is a prefix of.
func TestCloudStartRefusesAnotherNameUnderTheListedType(t *testing.T) {
	const line = "type=secret,source=db-creds-admin,target=/s"
	pod, err := startWithMounts(t, "cloud", "secret:db-creds", sandbox.Spec{Mounts: []string{line}}, sandbox.RunInfo{})
	wantMountRefused(t, pod, err, line, MountTypeSecret, "db-creds-admin")
}

// emptydir names no cluster object: admitted with no allowlist.
func TestCloudStartAdmitsAnEmptyDirMount(t *testing.T) {
	pod, err := startWithMounts(t, "cloud", "", sandbox.Spec{Mounts: []string{"type=emptydir,target=/scratch,size=1Gi"}}, sandbox.RunInfo{})
	if err != nil {
		t.Fatalf("Start = %v, want an emptydir admitted in cloud", err)
	}
	if _, ok := podVolumes(t, pod)["mount-0-emptydir"]["emptyDir"]; !ok {
		t.Fatalf("emptydir not rendered: volumes = %v", podVolumes(t, pod))
	}
}

// The driver's own per-run Secrets — the egress CA and the secret files —
// are mounted with no allowlist: they never pass through the policy.
func TestCloudStartKeepsTheDriversOwnSecrets(t *testing.T) {
	spec := sandbox.Spec{SecretFiles: []sandbox.SecretFileMount{{Name: "tok", MountPath: "/run/tok", Value: []byte("x")}}}
	pod, err := startWithMounts(t, "cloud", "", spec, sandbox.RunInfo{ProxyCACert: testCAPEM(t)})
	if err != nil {
		t.Fatalf("Start = %v, want the driver's own Secrets mounted in cloud", err)
	}
	vols := podVolumes(t, pod)
	ca, _ := vols["iterion-egress-ca"]["secret"].(map[string]any)
	if ca["secretName"] != podNameFor("01a0-run")+"-ca" {
		t.Errorf("per-run CA Secret not mounted: volumes = %v", vols)
	}
	files, _ := vols[secretFilesVolumeName]["secret"].(map[string]any)
	if files["secretName"] != podNameFor("01a0-run")+"-secret-files" {
		t.Errorf("per-run secret-files Secret not mounted: volumes = %v", vols)
	}
}

// Outside cloud the driver renders every mount its author declared, the
// allowlist unset.
func TestNonCloudStartRendersClusterObjectMounts(t *testing.T) {
	pod, err := startWithMounts(t, "local", "", sandbox.Spec{Mounts: []string{
		"type=secret,source=iterion-secrets,target=/s",
		"type=pvc,source=data,target=/d",
		"type=configmap,source=cfg,target=/c",
	}}, sandbox.RunInfo{})
	if err != nil {
		t.Fatalf("Start = %v, want a non-cloud driver to render every mount", err)
	}
	vols := podVolumes(t, pod)
	for _, name := range []string{"mount-0-iterion-secrets", "mount-1-data", "mount-2-cfg"} {
		if vols[name] == nil {
			t.Errorf("non-cloud pod lacks %s: volumes = %v", name, vols)
		}
	}
}

// A project `.env` cannot list a pair: the planted value is ignored, and
// the refusal says so.
func TestCloudStartIgnoresAPlantedAllowlist(t *testing.T) {
	const line = "type=secret,source=iterion-secrets,target=/s"
	envtrust.MarkPlantedForTest(t, CloudMountSourcesEnvVar)
	pod, err := startWithMounts(t, "cloud", "secret:iterion-secrets", sandbox.Spec{Mounts: []string{line}}, sandbox.RunInfo{})
	r := wantMountRefused(t, pod, err, line, MountTypeSecret, "iterion-secrets")
	if !r.Planted || !strings.Contains(err.Error(), "IGNORED") {
		t.Errorf("refusal %q does not say the planted allowlist was ignored", err)
	}
}

// A malformed allowlist refuses the pod with the variable named, rather
// than reading as a configured guard.
func TestCloudStartRefusesAMalformedAllowlist(t *testing.T) {
	pod, err := startWithMounts(t, "cloud", "secret:db-creds,secret:db-*",
		sandbox.Spec{Mounts: []string{"type=secret,source=db-creds,target=/s"}}, sandbox.RunInfo{})
	if pod != nil {
		t.Fatal("a pod was applied under a malformed allowlist")
	}
	if err == nil || !strings.Contains(err.Error(), CloudMountSourcesEnvVar) || !strings.Contains(err.Error(), "secret:db-*") {
		t.Fatalf("Start = %v, want the malformed entry refused with the variable named", err)
	}
}

func TestParseCloudMountSources(t *testing.T) {
	good, err := parseCloudMountSources(" pvc:cargo-cache , secret:db-creds,configmap:app.cfg,")
	if err != nil {
		t.Fatalf("well-formed allowlist refused: %v", err)
	}
	for _, k := range []string{"pvc:cargo-cache", "secret:db-creds", "configmap:app.cfg"} {
		if !good[k] {
			t.Errorf("%s not admitted: %v", k, good)
		}
	}
	// Whitespace separates entries too, as in ITERION_SANDBOX_IMAGE_ALLOW.
	spaced, err := parseCloudMountSources("pvc:cargo-cache secret:db-creds\n\tconfigmap:app-cfg")
	if err != nil {
		t.Fatalf("whitespace-separated allowlist refused: %v", err)
	}
	for _, k := range []string{"pvc:cargo-cache", "secret:db-creds", "configmap:app-cfg"} {
		if !spaced[k] {
			t.Errorf("whitespace-separated %s not admitted: %v", k, spaced)
		}
	}
	for _, bad := range []string{
		"pvc: cargo-cache",   // a space after the colon leaves a bare "pvc:"
		"db-creds",           // no type
		"secret:",            // no name
		"emptydir:x",         // emptydir names no object
		"bind:/etc",          // not a cluster object
		"secret:*",           // glob
		"secret:db-*",        // glob
		"Secret:db",          // type is exact
		"secret:DB",          // object names are lowercase
		"secret:db creds",    // space inside a name
		"secret:db;pvc:data", // wrong separator
	} {
		if _, err := parseCloudMountSources(bad); err == nil {
			t.Errorf("parseCloudMountSources(%q) = nil, want it refused", bad)
		}
	}
}

// The runner's boot reading: a malformed value is an error, a planted one
// is warned about and not an error.
func TestCheckCloudMountSources(t *testing.T) {
	t.Setenv(CloudMountSourcesEnvVar, "secret")
	if err := CheckCloudMountSources(nil); err == nil {
		t.Fatal("malformed allowlist passed the boot check")
	}
	t.Setenv(CloudMountSourcesEnvVar, "secret")
	envtrust.MarkPlantedForTest(t, CloudMountSourcesEnvVar)
	var warned string
	if err := CheckCloudMountSources(func(f string, a ...any) { warned = f }); err != nil {
		t.Fatalf("a planted (ignored) value failed the boot check: %v", err)
	}
	if warned == "" {
		t.Error("a planted allowlist was not said out loud at boot")
	}
}

// A refusal's remedy names a pair to list only when that pair can be
// listed: a source that is no Kubernetes object name gets "drop the mount".
func TestMountRefusalRemedyNamesOnlyAListablePair(t *testing.T) {
	listable := (&MountRefusal{Mount: "type=secret,source=db-creds,target=/s", Type: MountTypeSecret, Source: "db-creds"}).Remedy()
	if !strings.Contains(listable, `"secret:db-creds"`) {
		t.Errorf("remedy for a valid name does not name its pair: %s", listable)
	}
	for _, src := range []string{"Db_Creds", "iterion-secrets=", "db creds"} {
		r := (&MountRefusal{Mount: "type=secret,source=" + src + ",target=/s", Type: MountTypeSecret, Source: src}).Remedy()
		if strings.Contains(r, "secret:"+src) || !strings.HasPrefix(r, "drop the mount: ") {
			t.Errorf("remedy for the unlistable source %q suggests listing it: %s", src, r)
		}
		if _, err := parseCloudMountSources("secret:" + src); err == nil {
			t.Fatalf("fixture %q is listable after all — the test no longer separates the two remedies", src)
		}
	}
}

// A refusal for a source that is no Kubernetes object name does not call it
// a cluster object: the message and its remedy agree that no listing can
// admit it.
func TestMountRefusalErrorDoesNotCallAnInvalidSourceAnObject(t *testing.T) {
	bad := (&MountRefusal{Mount: "type=secret,source=Db_Creds,target=/s", Type: MountTypeSecret, Source: "Db_Creds"}).Error()
	if strings.Contains(bad, "the cluster object") || !strings.Contains(bad, `"Db_Creds", which is no Kubernetes object name`) {
		t.Errorf("refusal for an invalid source: %s", bad)
	}
	good := (&MountRefusal{Mount: "type=secret,source=db-creds,target=/s", Type: MountTypeSecret, Source: "db-creds"}).Error()
	if !strings.Contains(good, `the cluster object "db-creds"`) {
		t.Errorf("refusal for a valid source no longer names the object: %s", good)
	}
}
