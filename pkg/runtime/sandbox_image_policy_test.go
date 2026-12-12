package runtime

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/sandbox/imagepolicy"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// policyDigest is a well-formed sha256 digest suffix.
const policyDigest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// policyHost pins the host kind the policy and the driver factory read, and
// answers the registry that host's factory consults: a cloud host walks
// kubernetes,noop and a local one docker,podman,noop.
func policyHost(t *testing.T, mode string, d sandbox.Driver) map[string]sandbox.DriverConstructor {
	t.Helper()
	t.Setenv("ITERION_MODE", mode)
	name := "docker"
	if mode == "cloud" {
		name = "kubernetes"
	}
	return map[string]sandbox.DriverConstructor{name: func() (sandbox.Driver, error) { return d, nil }}
}

// policyStart drives resolveAndStartSandbox on a driver whose Prepare stops:
// errCanaryStop means the policy admitted the image, a *RuntimeError coded
// SANDBOX_IMAGE_REFUSED means it refused before anything was pulled.
func policyStart(t *testing.T, mode string, wf *ir.Workflow, repoRoot, launchDefault string) (*specCapturingDriver, error) {
	t.Helper()
	d := &specCapturingDriver{hostBinds: true}
	if repoRoot == "" {
		repoRoot = t.TempDir()
	}
	_, err := resolveAndStartSandbox(context.Background(), SandboxParams{
		Workflow:      wf,
		RunID:         "run-image-policy",
		WorkspacePath: t.TempDir(),
		RepoRoot:      repoRoot,
		DefaultImage:  launchDefault,
		Drivers:       policyHost(t, mode, d),
		Logger:        iterlog.Nop(),
		EmitEvent:     func(store.EventType, map[string]any) error { return nil },
	})
	return d, err
}

func autoWorkflow() *ir.Workflow {
	return &ir.Workflow{Name: "image_policy", Sandbox: &ir.SandboxSpec{Mode: string(sandbox.ModeAuto)}}
}

func inlineWorkflow(spec ir.SandboxSpec) *ir.Workflow {
	spec.Mode = string(sandbox.ModeInline)
	return &ir.Workflow{Name: "image_policy", Sandbox: &spec}
}

// wantImageRefused asserts err is the policy's typed refusal, raised before
// the driver prepared anything, naming the field and what is wrong.
func wantImageRefused(t *testing.T, err error, d *specCapturingDriver, wants ...string) {
	t.Helper()
	if errors.Is(err, errCanaryStop) || d.captured.Image != "" || d.captured.Build != nil {
		t.Fatalf("the driver prepared %q before the image policy answered (err %v): the refusal must come before any pull", d.captured.Image, err)
	}
	var rerr *RuntimeError
	if !errors.As(err, &rerr) || rerr.Code != ErrCodeSandboxImageRefused {
		t.Fatalf("resolveAndStartSandbox = %v, want a RuntimeError coded %s", err, ErrCodeSandboxImageRefused)
	}
	var refusal *imagepolicy.Refusal
	if !errors.As(err, &refusal) {
		t.Fatalf("refusal %v does not carry the policy's *imagepolicy.Refusal", err)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %q", err.Error(), want)
		}
	}
}

func wantImageAdmitted(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, errCanaryStop) {
		t.Fatalf("resolveAndStartSandbox = %v, want the driver reached (errCanaryStop): the policy refused an image it must admit", err)
	}
}

// A platform default image stored before the write-time check existed is
// what the cloud publisher pins on the run message, and the runner hands it
// to the engine as WithSandboxDefaultImage: the engine refuses the run
// before its sandbox starts. Driven through Engine.Run, the runner's call.
//
// Mutation seen red: drop the admitSandboxImagePolicy call in
// resolveAndStartSandbox → the driver prepares the tag.
func TestStoredTagOnlyPlatformImageRefusesTheRunAtStart(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "ghcr.io/iterion-cloud")
	d := &specCapturingDriver{hostBinds: true}
	drivers := policyHost(t, "cloud", d)
	ctx := context.Background()
	s := tmpStore(t)
	run, err := s.CreateRun(ctx, "stored-tag-image", "fork_lane", nil)
	if err != nil {
		t.Fatal(err)
	}
	const stored = "ghcr.io/iterion-cloud/iterion-sandbox-slim:edge"
	eng := New(forkLaneWorkflow(), s, newStubExecutor(), WithWorkDir(t.TempDir()),
		WithSandboxDefaultImage(stored), WithSandboxDrivers(drivers))
	runErr := eng.Run(ctx, run.ID, nil)
	wantImageRefused(t, runErr, d, stored, "not pinned by digest", "sandbox default image")
	got, err := s.LoadRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.RunStatusFailed {
		t.Fatalf("run status = %s, want failed", got.Status)
	}
}

// The witness of the launch-default arm: the same path with an allowed
// digest reaches the driver.
func TestAllowedDigestPlatformImageReachesTheDriver(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "ghcr.io/iterion-cloud")
	d, err := policyStart(t, "cloud", autoWorkflow(), "", "ghcr.io/iterion-cloud/iterion-sandbox-slim"+policyDigest)
	wantImageAdmitted(t, err)
	if d.captured.Image != "ghcr.io/iterion-cloud/iterion-sandbox-slim"+policyDigest {
		t.Fatalf("driver prepared %q, want the admitted digest", d.captured.Image)
	}
}

// The deployment's own default (no launch override: the env, else the
// built-in at the binary's release tag) is not a writable source: a cloud
// deployment with no allow-list still starts its runs on it.
//
// Mutation seen red: imageField answers a field for imageFromDefault with no
// launch override → this run is refused.
func TestTheDeploymentsOwnDefaultImageIsNotJudged(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "")
	t.Setenv(EnvSandboxDefaultImage, "")
	_, err := policyStart(t, "cloud", autoWorkflow(), "", "")
	wantImageAdmitted(t, err)
}

// A cloud deployment that sets no allow-list refuses every image a writable
// source names — an unset list never means "anything".
func TestCloudWithoutAllowListRefusesALaunchOverride(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "")
	d, err := policyStart(t, "cloud", autoWorkflow(), "", "ghcr.io/iterion-cloud/x"+policyDigest)
	wantImageRefused(t, err, d, imagepolicy.EnvAllow, "admits no custom sandbox image")
}

// `*` is the operator's deliberate hatch: every repository, by digest.
func TestStarAdmitsAnyRepositoryByDigestOnly(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "*")
	_, err := policyStart(t, "cloud", autoWorkflow(), "", "quay.io/anyone/x"+policyDigest)
	wantImageAdmitted(t, err)
	d, err := policyStart(t, "cloud", autoWorkflow(), "", "quay.io/anyone/x:1")
	wantImageRefused(t, err, d, "not pinned by digest")
}

// A workflow's inline `sandbox: { image: … }` is judged (local mode, armed by
// the allow-list).
//
// Mutation seen red: imageField answers "" for imageFromWorkflow → the tag
// reaches the driver.
func TestWorkflowInlineImageIsJudged(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "ghcr.io/iterion-cloud")
	d, err := policyStart(t, "local", inlineWorkflow(ir.SandboxSpec{Image: "ghcr.io/iterion-cloud/x:edge"}), "", "")
	wantImageRefused(t, err, d, "the workflow's sandbox.image", "ghcr.io/iterion-cloud/x:edge")
}

// A stock class (`image: sec`) is the binary's own release: not judged.
func TestWorkflowStockClassIsNotJudged(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "ghcr.io/iterion-cloud")
	_, err := policyStart(t, "local", inlineWorkflow(ir.SandboxSpec{Image: "sec"}), "", "")
	wantImageAdmitted(t, err)
}

// A workflow `build:` is refused while the policy is armed.
//
// Mutation seen red: drop the CheckBuild branch of admitSandboxImagePolicy →
// the build reaches the driver.
func TestWorkflowBuildIsRefusedWhenArmed(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "ghcr.io/iterion-cloud")
	wf := inlineWorkflow(ir.SandboxSpec{Build: &ir.SandboxBuild{Dockerfile: "Dockerfile"}})
	d, err := policyStart(t, "local", wf, "", "")
	wantImageRefused(t, err, d, "the workflow's sandbox.build")
}

// The repository's devcontainer image is a writable source too — anyone who
// can push to the target repository writes it.
//
// Mutation seen red: imageField answers "" for imageFromDevcontainer → the
// devcontainer's tag reaches the driver.
func TestDevcontainerImageIsJudged(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "ghcr.io/iterion-cloud")
	repo := writeRepoDevcontainer(t, `{"image": "ghcr.io/iterion-cloud-evil/x`+policyDigest+`"}`)
	d, err := policyStart(t, "local", autoWorkflow(), repo, "")
	wantImageRefused(t, err, d, "devcontainer.json image", "ghcr.io/iterion-cloud-evil/x")
}

// Local mode with no allow-list stays permissive.
func TestLocalWithoutAllowListIsUnchecked(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "")
	_, err := policyStart(t, "local", inlineWorkflow(ir.SandboxSpec{Image: "ghcr.io/anyone/x:edge"}), "", "")
	wantImageAdmitted(t, err)
}

// A malformed allow-list refuses the start rather than reading as a guard.
func TestMalformedAllowListRefusesTheStart(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "ghcr.io/iterion-cloud/x:edge")
	d, err := policyStart(t, "local", inlineWorkflow(ir.SandboxSpec{Image: "ghcr.io/iterion-cloud/x" + policyDigest}), "", "")
	if errors.Is(err, errCanaryStop) || d.captured.Image != "" {
		t.Fatalf("a malformed allow-list let the sandbox start: %v", err)
	}
	var rerr *RuntimeError
	if !errors.As(err, &rerr) || rerr.Code != ErrCodeSandboxImageRefused || !strings.Contains(err.Error(), "carries a tag") {
		t.Fatalf("resolveAndStartSandbox = %v, want the typed refusal naming the malformed entry", err)
	}
}
