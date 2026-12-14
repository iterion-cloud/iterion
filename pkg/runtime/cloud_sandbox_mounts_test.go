package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/sandbox/kubernetes"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The cloud mount admission: a sandboxed cloud run whose resolved spec
// mounts a secret, pvc or configmap the operator has not listed is refused
// before its sandbox starts — whether the line came from the workflow's
// `sandbox: mounts:` or the repository's devcontainer.json. The driver's
// own refusal at pod render is covered in pkg/sandbox/kubernetes.

const platformSecretMount = "type=secret,source=iterion-secrets,target=/s"

// mountRunEngine builds a cloud engine on the real tool executor over a
// fixture container driver, and the run it will execute.
func mountRunEngine(t *testing.T, sb *ir.SandboxSpec, repoRoot string, cloud bool) (*Engine, *store.Run, string, *podDriver, store.RunStore) {
	t.Helper()
	t.Setenv("ITERION_MODE", "local") // pin the factory's preference order to the fixture driver
	ctx := context.Background()
	s := tmpStore(t)
	run, err := s.CreateRun(ctx, "cloud-mount", "cloud_marker", nil)
	if err != nil {
		t.Fatal(err)
	}
	if repoRoot != "" {
		run.RepoRoot = repoRoot
		if err := s.SaveRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(t.TempDir(), "ran")
	d := &podDriver{root: t.TempDir()}
	eng := realToolEngine(t, cloudMarkerWorkflow(marker, sb), s,
		WithCloudExecution(cloud),
		WithSandboxDrivers(map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return d, nil }}))
	return eng, run, marker, d, s
}

func inlineMountSpec(mounts ...string) *ir.SandboxSpec {
	return &ir.SandboxSpec{Mode: string(sandbox.ModeInline), Image: "img", Mounts: mounts}
}

// assertCloudMountRefusal asserts the typed, durable refusal, and that
// neither the sandbox nor any node started.
func assertCloudMountRefusal(t *testing.T, s store.RunStore, runID string, err error, marker string, d *podDriver) {
	t.Helper()
	var rtErr *RuntimeError
	if !errors.As(err, &rtErr) || rtErr.Code != store.FailureLaunchFailed {
		t.Fatalf("run = %v, want the typed launch refusal", err)
	}
	if !errors.Is(err, kubernetes.ErrCloudMountRefused) {
		t.Fatalf("run = %v, want kubernetes.ErrCloudMountRefused in the chain", err)
	}
	var r *kubernetes.MountRefusal
	if !errors.As(err, &r) || r.Mount != platformSecretMount {
		t.Fatalf("run = %v, want the refusal to name the mount line %q", err, platformSecretMount)
	}
	if rtErr.Hint != r.Remedy() {
		t.Errorf("hint %q, want the refusal's remedy %q", rtErr.Hint, r.Remedy())
	}
	got := mustLoadRun(t, s, runID)
	if got.Admission == nil || got.Admission.Decision != "denied" || got.Admission.Code != "cloud_mount_refused" {
		t.Fatalf("admission = %+v, want a durable cloud_mount_refused denial", got.Admission)
	}
	if len(d.pods) != 0 {
		t.Fatalf("the sandbox started %d pod(s) for a refused run", len(d.pods))
	}
	mustNotExist(t, marker, "refused mount")
}

// A workflow's own `sandbox: mounts:` naming a platform Secret: refused at
// admission, through Engine.Run — the runner's call.
func TestCloudRunRefusesAWorkflowSecretMount(t *testing.T) {
	eng, run, marker, d, s := mountRunEngine(t, inlineMountSpec(platformSecretMount), "", true)
	assertCloudMountRefusal(t, s, run.ID, eng.Run(context.Background(), run.ID, nil), marker, d)
}

// The repository's devcontainer.json `mounts`, merged by `sandbox: auto`:
// the same refusal.
func TestCloudRunRefusesADevcontainerSecretMount(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	dc := `{"image": "img", "mounts": ["` + platformSecretMount + `"]}`
	if err := os.WriteFile(filepath.Join(repo, ".devcontainer", "devcontainer.json"), []byte(dc), 0o644); err != nil {
		t.Fatal(err)
	}
	eng, run, marker, d, s := mountRunEngine(t, &ir.SandboxSpec{Mode: string(sandbox.ModeAuto)}, repo, true)
	assertCloudMountRefusal(t, s, run.ID, eng.Run(context.Background(), run.ID, nil), marker, d)
}

// The listed pair passes admission.
func TestCloudAdmissionAdmitsTheListedPair(t *testing.T) {
	t.Setenv(kubernetes.CloudMountSourcesEnvVar, "secret:iterion-secrets")
	eng, run, _, _, _ := mountRunEngine(t, inlineMountSpec(platformSecretMount), "", true)
	if _, err := eng.computeCloudAdmission(run.ID, run); err != nil {
		t.Fatalf("admission = %v, want the listed pair admitted", err)
	}
}

// A planted allowlist is ignored at admission too.
func TestCloudAdmissionIgnoresAPlantedAllowlist(t *testing.T) {
	t.Setenv(kubernetes.CloudMountSourcesEnvVar, "secret:iterion-secrets")
	envtrust.MarkPlantedForTest(t, kubernetes.CloudMountSourcesEnvVar)
	eng, run, marker, d, s := mountRunEngine(t, inlineMountSpec(platformSecretMount), "", true)
	assertCloudMountRefusal(t, s, run.ID, eng.Run(context.Background(), run.ID, nil), marker, d)
}

// Outside cloud the admission does not judge mounts.
func TestLocalAdmissionDoesNotJudgeMounts(t *testing.T) {
	eng, run, _, _, _ := mountRunEngine(t, inlineMountSpec(platformSecretMount), "", false)
	if _, err := eng.computeCloudAdmission(run.ID, run); err != nil {
		t.Fatalf("local admission = %v, want mounts left to the driver", err)
	}
}
