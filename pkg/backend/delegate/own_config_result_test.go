package delegate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/testfs"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
)

// TestOwnConfigCLIResultCarriesSpendOnSuccessAndError checks the actual CLI
// result on both exits, including the wrapper OpenCode registers.
func TestOwnConfigCLIResultCarriesSpendOnSuccessAndError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake CLI uses a POSIX shell script")
	}
	isolateUserHome(t)
	t.Setenv("KIMI_CODE_HOME", t.TempDir())
	for _, tc := range []struct {
		name    string
		model   string
		success string
		new     func(string) Backend
	}{
		{BackendKimi, "moonshot/kimi", `{"role":"assistant","content":"done"}`, func(bin string) Backend { return NewKimiBackend(testLogger(), bin) }},
		{BackendGrok, "xai/grok", `{"text":"done"}`, func(bin string) Backend { return NewGrokBackend(testLogger(), bin) }},
		{BackendOpenCode, "openai/gpt", `{"type":"text","part":{"text":"done"}}`, func(bin string) Backend { return NewOpenCodeBackend(testLogger(), bin) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := credroute.Resolve(context.Background(), credroute.Call{Backend: tc.name, Spec: tc.model})
			if err != nil || want != (credroute.Spend{Channel: credroute.ChannelOwnConfig}) {
				t.Fatalf("resolver spend = %+v, %v; want unslotted own config", want, err)
			}
			outcomes := []string{"success", "error"}
			if tc.name == BackendOpenCode {
				outcomes = append(outcomes, "stream error")
			}
			for _, outcome := range outcomes {
				t.Run(outcome, func(t *testing.T) {
					body := "#!/bin/sh\n"
					if outcome == "success" {
						body += "printf '%s\\n' '" + tc.success + "'\n"
					} else {
						body += "printf '%s\\n' '{\"type\":\"error\",\"error\":{\"type\":\"provider.auth\",\"message\":\"invalid api key\"}}'\n"
						if outcome == "error" {
							body += "exit 1\n"
						}
					}
					bin := filepath.Join(t.TempDir(), "fake-agent")
					testfs.WriteExecutable(t, bin, []byte(body))
					result, execErr := tc.new(bin).Execute(context.Background(), Task{NodeID: "work", WorkDir: t.TempDir(), UserPrompt: "hi", Model: tc.model})
					if (execErr != nil) != (outcome != "success") {
						t.Fatalf("Execute error = %v; outcome = %s", execErr, outcome)
					}
					if result.Credential != want {
						t.Fatalf("%s result credential = %+v; want %+v", outcome, result.Credential, want)
					}
				})
			}
		})
	}
}

func TestOwnConfigCLIResultCarriesSpendOnLaunchFailure(t *testing.T) {
	isolateUserHome(t)
	bin := filepath.Join(t.TempDir(), "missing-agent")
	for _, tc := range []struct {
		name string
		new  func(string) Backend
	}{
		{BackendKimi, func(bin string) Backend { return NewKimiBackend(testLogger(), bin) }},
		{BackendGrok, func(bin string) Backend { return NewGrokBackend(testLogger(), bin) }},
		{BackendOpenCode, func(bin string) Backend { return NewOpenCodeBackend(testLogger(), bin) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := tc.new(bin).Execute(context.Background(), Task{NodeID: "work", WorkDir: t.TempDir(), UserPrompt: "hi", Model: "openai/gpt"})
			if err == nil {
				t.Fatal("missing CLI returned no error")
			}
			if result.Credential != (credroute.Spend{Channel: credroute.ChannelOwnConfig}) {
				t.Fatalf("launch failure credential = %+v; want unslotted own config", result.Credential)
			}
		})
	}
}

func TestOpenCodeWrapperRefusalCarriesOwnConfigSpend(t *testing.T) {
	isolateUserHome(t)
	workdir := t.TempDir()
	if err := os.Mkdir(filepath.Join(workdir, ".opencode"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, ".opencode", "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := NewOpenCodeBackend(testLogger(), filepath.Join(t.TempDir(), "missing-agent")).Execute(
		context.Background(), Task{NodeID: "work", WorkDir: workdir, UserPrompt: "hi", Model: "openai/gpt"})
	if err == nil || !strings.Contains(err.Error(), ".opencode/") {
		t.Fatalf("OpenCode project screen error = %v; want .opencode/ refusal", err)
	}
	if result.Credential != (credroute.Spend{Channel: credroute.ChannelOwnConfig}) {
		t.Fatalf("wrapper refusal credential = %+v; want unslotted own config", result.Credential)
	}
}

func TestOwnConfigCLIResultCarriesSpendOnDeadline(t *testing.T) {
	isolateUserHome(t)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		new  func(string) Backend
	}{
		{BackendKimi, func(bin string) Backend { return NewKimiBackend(testLogger(), bin) }},
		{BackendGrok, func(bin string) Backend { return NewGrokBackend(testLogger(), bin) }},
		{BackendOpenCode, func(bin string) Backend { return NewOpenCodeBackend(testLogger(), bin) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			result, err := tc.new(bin).Execute(ctx, Task{NodeID: "work", WorkDir: t.TempDir(), UserPrompt: "hi", Model: "openai/gpt"})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline error = %v; want context deadline exceeded", err)
			}
			if result.Credential != (credroute.Spend{Channel: credroute.ChannelOwnConfig}) {
				t.Fatalf("deadline result credential = %+v; want unslotted own config", result.Credential)
			}
		})
	}
}

var registerInnerArm sync.Once

// The OpenCode wrapper stamps only the returns it owns: a credential its inner
// CLI recorded is relayed unchanged.
func TestTheOpenCodeWrapperKeepsTheInnerCredential(t *testing.T) {
	isolateUserHome(t)
	const innerName = "opencode_wrapper_inner_arm"
	want := credroute.Spend{Channel: credroute.ChannelRunKey, Slot: "openai", Fingerprint: "inner-fingerprint"}
	// The registry is process-wide and refuses a second arm: register once
	// per test binary, -count runs included.
	registerInnerArm.Do(func() {
		credroute.Register(innerName, func(context.Context, credroute.Call) (credroute.Spend, error) {
			return want, nil
		})
	})
	bin := filepath.Join(t.TempDir(), "fake-opencode")
	testfs.WriteExecutable(t, bin, []byte("#!/bin/sh\nprintf '%s\\n' '{\"type\":\"text\",\"part\":{\"text\":\"done\"}}'\n"))
	b := NewOpenCodeBackend(testLogger(), bin)
	b.cli.Protocol.Name = innerName
	result, err := b.Execute(context.Background(), Task{WorkDir: t.TempDir(), Model: "openai/gpt", UserPrompt: "hello"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Credential != want {
		t.Fatalf("wrapper credential = %+v, want the inner CLI's %+v", result.Credential, want)
	}
}
