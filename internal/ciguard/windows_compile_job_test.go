package ciguard

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/testfs"
	"gopkg.in/yaml.v3"
)

// TestWindowsCompileJobRemainsRequired pins the dedicated compile's route from
// its enabling environment to the required test verdict. A missing job or a
// detached result would leave a green required check without Windows vet.
func TestWindowsCompileJobRemainsRequired(t *testing.T) {
	var wf struct {
		Jobs map[string]struct {
			If             string            `yaml:"if"`
			RunsOn         string            `yaml:"runs-on"`
			TimeoutMinutes int               `yaml:"timeout-minutes"`
			Env            map[string]string `yaml:"env"`
			Needs          []string          `yaml:"needs"`
			Steps          []struct {
				Run             string            `yaml:"run"`
				If              string            `yaml:"if"`
				Env             map[string]string `yaml:"env"`
				ContinueOnError any               `yaml:"continue-on-error"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(mustRead(t, workflowPaths[0]), &wf); err != nil {
		t.Fatal(err)
	}
	job, ok := wf.Jobs["windows-test-compile"]
	if !ok {
		t.Fatal("tests.yml has no windows-test-compile job")
	}
	unit := wf.Jobs["test-unit"]
	if job.If != unit.If || job.RunsOn != unit.RunsOn {
		t.Errorf("windows-test-compile must use test-unit's if and runs-on routing")
	}
	if job.TimeoutMinutes != 40 {
		t.Errorf("windows-test-compile timeout-minutes = %d, want the measured 40-minute ceiling", job.TimeoutMinutes)
	}
	if job.Env[windowsTestCompileJobEnv] != "1" {
		t.Errorf("windows-test-compile does not enable %s=1", windowsTestCompileJobEnv)
	}
	if job.Env["CGO_ENABLED"] != "0" {
		t.Errorf("windows-test-compile does not set CGO_ENABLED=0, as `task test:windows:compile` does")
	}
	const command = "go test -mod=vendor -count=1 -timeout 1800s -run '^TestWindowsTestBinariesCompileForWindows$' ./internal/ciguard"
	compileSteps := 0
	for _, step := range job.Steps {
		if value, set := step.Env[windowsTestCompileJobEnv]; set && value != "1" {
			t.Errorf("windows-test-compile step overrides %s", windowsTestCompileJobEnv)
		}
		if value, set := step.Env["CGO_ENABLED"]; set && value != "0" {
			t.Errorf("windows-test-compile step overrides CGO_ENABLED")
		}
		if strings.Contains(step.Run, "go test") {
			compileSteps++
			if strings.TrimSpace(step.Run) != command || step.If != "" || step.ContinueOnError != nil {
				t.Errorf("windows-test-compile runs %q under if %q, want the unmasked dedicated command %q", step.Run, step.If, command)
			}
		}
	}
	if compileSteps != 1 {
		t.Errorf("windows-test-compile has %d go test steps, want one", compileSteps)
	}
	aggregate := wf.Jobs["test"]
	if !slices.Contains(aggregate.Needs, "windows-test-compile") {
		t.Error("required test job does not need windows-test-compile")
	}
	const result = "${{ needs.windows-test-compile.result }}"
	if aggregate.Env["WINDOWS_TEST_COMPILE_RESULT"] != result {
		t.Errorf("required test job does not read %s into WINDOWS_TEST_COMPILE_RESULT", result)
	}
	checked := false
	for _, step := range aggregate.Steps {
		checked = checked || strings.Contains(step.Run, `"windows-test-compile:${WINDOWS_TEST_COMPILE_RESULT}"`)
	}
	if !checked {
		t.Error("required test job does not check windows-test-compile's result")
	}
}

// TestWindowsCompileGateRunsOnlyWhenEnabled exercises the real test with a
// fake go binary. It proves that the unit shards skip and that the dedicated
// job reaches vet, without paying for the Windows compile in this guard.
func TestWindowsCompileGateRunsOnlyWhenEnabled(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "vet-calls")
	testfs.WriteExecutable(t, filepath.Join(dir, "go"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$WINDOWS_VET_MARKER\"\n"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WINDOWS_VET_MARKER", marker)
	t.Setenv(windowsTestCompileJobEnv, "")
	if !t.Run("unit-shard", TestWindowsTestBinariesCompileForWindows) {
		t.Fatal("Windows compile test failed in a unit shard")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("Windows vet ran in the unit shard: %v", err)
	}
	if !t.Run("dedicated-job", func(t *testing.T) {
		t.Setenv(windowsTestCompileJobEnv, "1")
		TestWindowsTestBinariesCompileForWindows(t)
	}) {
		t.Fatal("Windows compile test failed in the dedicated job")
	}
	calls, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("dedicated job never reached go vet: %v", err)
	}
	if !strings.Contains(string(calls), "vet -mod=vendor") {
		t.Errorf("dedicated job did not call go vet: %s", calls)
	}
}
