package tools

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/claw/internal/permissions"
)

// Branch-only Windows qualification for #4655. Re-run the exact test in
// this binary, then prove a slow shell can exceed the old threshold even
// when os/exec cuts the drain with the right WaitDelay.
func TestQualifyBashDrainOnWindows(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const target = "TestExecuteBashWaitDelayOverrideNamesTheKnob"
	out, err := exec.Command(bin, "-test.run=^"+target+"$", "-test.count=50", "-test.v", "-test.timeout=5m").Output()
	if err != nil {
		t.Fatalf("repeated drain test failed: %v", err)
	}
	if n := bytes.Count(out, []byte("--- PASS: "+target+" (")); n != 50 {
		t.Fatalf("expected 50 passing repetitions, got %d", n)
	}
	t.Setenv("CLAW_BASH_TIMEOUT", "")
	t.Setenv("CLAW_PROC_WAIT_DELAY", "100ms")
	start := time.Now()
	data, err := ExecuteBash(t.Context(), map[string]any{"command": "sleep 1; echo early; sleep 5 &"}, permissions.ModeAllow, "")
	if time.Since(start) <= time.Second || !errors.Is(err, exec.ErrWaitDelay) ||
		!strings.Contains(err.Error(), "cut 100ms after") || !strings.Contains(data, "early") {
		t.Fatal("expected a call longer than one second with the 100ms drain and the early output preserved")
	}
}
