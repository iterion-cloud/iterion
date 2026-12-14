package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	k8ssandbox "github.com/iterion-cloud/iterion/pkg/sandbox/kubernetes"
	"github.com/spf13/cobra"
)

// fixtureContainerDriver is a driver the factory accepts for an active
// spec: the boot check asks only WHETHER one is selectable.
type fixtureContainerDriver struct{}

func (fixtureContainerDriver) Name() string { return "docker" }
func (fixtureContainerDriver) Capabilities() sandbox.Capabilities {
	return sandbox.Capabilities{SupportsImage: true}
}
func (fixtureContainerDriver) Prepare(context.Context, sandbox.Spec) (sandbox.PreparedSpec, error) {
	return nil, errors.New("fixture: never prepared")
}
func (fixtureContainerDriver) Start(context.Context, sandbox.PreparedSpec, sandbox.RunInfo) (sandbox.Run, error) {
	return nil, errors.New("fixture: never started")
}

// TestRunnerCommandRefusesToStartWithoutSandbox drives the runner command
// itself: a cloud runner under ITERION_SANDBOX_OVERRIDE=none (the chart's
// runner.sandbox.enabled=false) stops at boot, before it dials NATS, and
// does not arm the process's cloud mode.
func TestRunnerCommandRefusesToStartWithoutSandbox(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_MODE", "cloud")
	t.Setenv("ITERION_NATS_URL", "nats://127.0.0.1:1")
	t.Setenv("ITERION_MONGO_URI", "mongodb://127.0.0.1:1")
	t.Setenv("ITERION_S3_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("ITERION_S3_BUCKET", "unused")
	t.Setenv("ITERION_JWT_SECRET", "eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHg=")
	t.Setenv("ITERION_SANDBOX_OVERRIDE", "none")
	t.Cleanup(func() { runtime.SetCloudExecution(false) })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	err := runRunner(cmd, nil)
	if !errors.Is(err, runtime.ErrCloudRunWithoutSandbox) {
		t.Fatalf("runner = %v, want the boot refusal of a configuration that refuses every run", err)
	}
	if !strings.Contains(err.Error(), "ITERION_SANDBOX_OVERRIDE=none") || !strings.Contains(err.Error(), "runner.sandbox.enabled") {
		t.Errorf("refusal %q does not name the cause and the remedy", err)
	}
	if runtime.CloudExecution() {
		t.Fatal("a refused runner armed the process's cloud mode")
	}
}

// TestArmCloudRunnerArmsEveryEngine: a runner whose sandbox resolves passes
// the boot check and arms the process-level cloud mode every engine it
// builds inherits.
func TestArmCloudRunnerArmsEveryEngine(t *testing.T) {
	t.Setenv("ITERION_MODE", "local") // pin the factory's preference order to the fixture driver
	runtime.SetCloudExecution(false)
	t.Cleanup(func() { runtime.SetCloudExecution(false) })
	drivers := map[string]sandbox.DriverConstructor{
		"docker": func() (sandbox.Driver, error) { return fixtureContainerDriver{}, nil },
	}
	if err := armCloudRunner(iterconfig.Config{}, drivers, iterlog.Nop()); err != nil {
		t.Fatalf("a runner with a selectable container driver was refused: %v", err)
	}
	if !runtime.CloudExecution() {
		t.Fatal("the runner passed its boot check without arming the cloud mode — its engines would run unsandboxed runs in the pod")
	}
}

// TestArmCloudRunnerRefusesAMalformedMountAllowlist: a cloud mount
// allowlist that cannot be read stops the runner at boot, before it arms
// the cloud mode, rather than refusing run by run.
func TestArmCloudRunnerRefusesAMalformedMountAllowlist(t *testing.T) {
	t.Setenv("ITERION_MODE", "local") // pin the factory's preference order to the fixture driver
	t.Setenv(k8ssandbox.CloudMountSourcesEnvVar, "secret:db-*")
	runtime.SetCloudExecution(false)
	t.Cleanup(func() { runtime.SetCloudExecution(false) })
	drivers := map[string]sandbox.DriverConstructor{
		"docker": func() (sandbox.Driver, error) { return fixtureContainerDriver{}, nil },
	}
	err := armCloudRunner(iterconfig.Config{}, drivers, iterlog.Nop())
	if err == nil || !strings.Contains(err.Error(), k8ssandbox.CloudMountSourcesEnvVar) {
		t.Fatalf("armCloudRunner = %v, want the malformed allowlist refused at boot with the variable named", err)
	}
	if runtime.CloudExecution() {
		t.Fatal("a refused runner armed the process's cloud mode")
	}
}
