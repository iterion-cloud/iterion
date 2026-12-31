package operatormcp

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/internal/proc"
)

// The PATH fallback of runnerBinary answers which iterion binary the
// operator MCP server spawns a detached run with — an authority question. A
// PATH a project .env planted is the repository under review answering it:
// under one, the fallback resolves nothing, loudly — #2809 closed the class
// at the LookPath seam, #2876 at this site. Red when runnerBinary returns to
// exec.LookPath: the fake iterion then resolves under the planted PATH and
// the refusal case fails on its own assertion.
func TestOperatorMCPRunnerBinaryRefusesAPlantedPATH(t *testing.T) {
	// Pin every LocateIterionBinary tier above the PATH fallback to absent:
	// no fixed install path, no ITERION_BIN (the test binary itself lives on
	// a volatile go-build path, so the sibling tier skips on its own).
	restore := proc.SetInstallPathCandidates(func() []string { return nil })
	t.Cleanup(restore)
	t.Setenv("ITERION_BIN", "")

	dir := t.TempDir()
	fake := filepath.Join(dir, "iterion")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	envtrust.ResetForTest()
	t.Cleanup(envtrust.ResetForTest)
	t.Setenv(envtrust.EnvPlantedNames, "")
	t.Setenv("PATH", dir)

	// The operator's own PATH resolves, as exec.LookPath always did.
	if got, err := runnerBinary(); err != nil || got != fake {
		t.Fatalf("an unplanted PATH must resolve: runnerBinary = %q, %v", got, err)
	}

	// The repository's does not.
	envtrust.MarkPlanted("PATH")
	if got, err := runnerBinary(); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("under a planted PATH runnerBinary = %q, %v, want a loud ErrNotFound — the repository does not choose the spawned iterion", got, err)
	}
}

// On Windows the PATH fallback of runnerBinary spawns only a binary image:
// os/exec's LookPath also answers a .bat or .cmd (both in the default
// PATHEXT), which runs through cmd.exe and re-parses the MCP client's run
// arguments by its own quoting rules. The refusal names the resolved path.
// Red when resolveRunnerBinary drops its IsWindowsBinaryImage guard: the
// script resolves and is returned as the runner binary.
func TestOperatorMCPRunnerBinaryRefusesAWindowsScriptOnPATH(t *testing.T) {
	restore := proc.SetInstallPathCandidates(func() []string { return nil })
	t.Cleanup(restore)
	t.Setenv("ITERION_BIN", "")
	envtrust.ResetForTest()
	t.Cleanup(envtrust.ResetForTest)
	t.Setenv(envtrust.EnvPlantedNames, "")

	// The host's own LookPath must find the script: an extensionless
	// "iterion" with an execute bit off Windows, "iterion.cmd" through
	// PATHEXT on it. Neither is a Windows binary image.
	dir := t.TempDir()
	name := "iterion"
	if goruntime.GOOS == "windows" {
		name = "iterion.cmd"
	}
	script := filepath.Join(dir, name)
	if err := os.WriteFile(script, []byte("@echo off\r\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	got, err := resolveRunnerBinary("windows")
	if err == nil {
		t.Fatalf("resolveRunnerBinary(windows) = %q, want a refusal: a script runs through cmd.exe, which re-parses the run's arguments", got)
	}
	if !strings.Contains(err.Error(), script) || !strings.Contains(err.Error(), ".exe or .com") {
		t.Errorf("refusal %q must name the resolved path %s and the accepted extensions", err, script)
	}
	if goruntime.GOOS != "windows" {
		// The same resolution is accepted where the execute bit decides.
		if got, err := resolveRunnerBinary("linux"); err != nil || got != script {
			t.Errorf("resolveRunnerBinary(linux) = %q, %v, want %s", got, err, script)
		}
	}
}
