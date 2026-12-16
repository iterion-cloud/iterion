package ciguard

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const cliSBOMScript = "../../scripts/ci/cli-sbom.sh"

// TestSyftRunsFromItsPinnedArchiveNextToNoSigningToken holds every workflow
// to the shape _sign-image.yml and release.yml's sbom job share: no anchore
// action anywhere (anchore/sbom-action runs syft's install script from syft's
// main branch with the job's whole environment, the Actions runtime token
// included); a job that runs syft declares its permissions, read scopes
// alone and never id-token; every syft install is _sign-image.yml's step,
// word for word, so one pin and one verification of it serve every job.
//
// Mutations seen red: anchore/sbom-action put back in release.yml's
// verify-and-sign; `id-token: write` granted to release.yml's sbom job; the
// sbom job's permissions block dropped; the sha256 of the dry run's syft
// install changed.
func TestSyftRunsFromItsPinnedArchiveNextToNoSigningToken(t *testing.T) {
	signer := readCLIWorkflow(t, filepath.Join(workflowDir, signImageWorkflow))
	_, pin := cliStepWith(t, signer.Jobs["sbom"], "the syft install", func(s cliStep) bool { return s.Name == "Install syft (pinned release, sha256-checked)" })
	if !strings.Contains(pin.Run, "https://github.com/anchore/syft/releases/download/") {
		t.Fatalf("%s's syft install no longer downloads a syft release archive:\n%s", signImageWorkflow, pin.Run)
	}
	entries, err := os.ReadDir(workflowDir)
	if err != nil {
		t.Fatal(err)
	}
	var syftJobs []string
	for _, e := range entries {
		if e.IsDir() || (filepath.Ext(e.Name()) != ".yml" && filepath.Ext(e.Name()) != ".yaml") {
			continue
		}
		path := filepath.Join(workflowDir, e.Name())
		src := strings.ToLower(string(mustRead(t, path)))
		if strings.Contains(src, "anchore/sbom-action") {
			t.Errorf("%s names anchore/sbom-action: it runs syft's install script from syft's main branch with the job's whole environment", path)
		}
		if !strings.Contains(src, "syft") && !strings.Contains(src, "anchore/") {
			continue
		}
		wf := readCLIWorkflow(t, path)
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			runs := false
			for _, st := range job.Steps {
				if cliUses(st, "anchore/") {
					t.Errorf("%s job %s step %q uses an anchore action: syft comes from its pinned release archive alone", path, jobName, st.label())
				}
				if strings.Contains(st.Run, "anchore/syft/releases/download") {
					if diffs := cliStepDiff(st, pin); len(diffs) > 0 {
						t.Errorf("%s job %s installs syft by a step that is not %s's: %v", path, jobName, signImageWorkflow, diffs)
					}
				}
				runs = runs || syftRunsIn(st)
			}
			if !runs {
				continue
			}
			syftJobs = append(syftJobs, e.Name()+" "+jobName)
			if len(job.Permissions) == 0 {
				t.Errorf("%s job %s runs syft under the workflow's permissions: it declares its own, read scopes alone", path, jobName)
			}
			for scope, level := range job.Permissions {
				if scope == "id-token" || level != "read" {
					t.Errorf("%s job %s runs syft and holds %s: %s: the job that runs syft holds no id-token and writes nothing", path, jobName, scope, level)
				}
			}
		}
	}
	if want := []string{signImageWorkflow + " sbom", "release.yml sbom", "reproducibility.yml sbom"}; !slices.Equal(syftJobs, want) {
		t.Errorf("syft runs in %v, want %v", syftJobs, want)
	}
}

// TestTheSigningJobTakesTheSBOMsOfItsComparedBinaryAlone runs verify-cli.sh's
// two SBOM commands as the jobs do: sbom-sums in the sbom job over the
// candidate it read and the SBOMs it wrote, sbom in verify-and-sign over the
// downloaded SBOMs and the compared set. The SBOMs reach the set only when
// they are the files the sbom job hashed and that job read the compared
// binary; a refusal copies nothing.
//
// Mutations seen red: the binary's comparison dropped from `sbom` — "SBOMs of
// another binary" passed; the per-file sha256 comparison dropped — "an SBOM
// changed after the sbom job" passed; the SBOM directory's listing check
// dropped from `sbom` — "a file more beside the SBOMs" passed.
func TestTheSigningJobTakesTheSBOMsOfItsComparedBinaryAlone(t *testing.T) {
	fixture := func(t *testing.T) (dir, sums string) {
		t.Helper()
		dir = t.TempDir()
		writeFiles(t, dir, map[string]string{
			"candidate/linux-amd64/iterion-linux-amd64": "the compared binary",
			"written/iterion-sbom.spdx.json":            `{"spdxVersion":"SPDX-2.3"}`,
			"written/iterion-sbom.cdx.json":             `{"bomFormat":"CycloneDX"}`,
			"set/iterion-linux-amd64":                   "the compared binary",
		})
		out, err := runVerifyCLI(t, dir, nil, "sbom-sums", "candidate/linux-amd64", "written")
		sums, ok := strings.CutPrefix(strings.TrimSpace(out), "sums=")
		if err != nil || !ok || strings.Count(sums, ",") != 2 {
			t.Fatalf("sbom-sums printed %q (%v), want sums= and three entries", out, err)
		}
		// The download lays the artifact out in its own directory.
		if err := os.Rename(filepath.Join(dir, "written"), filepath.Join(dir, "sbom")); err != nil {
			t.Fatal(err)
		}
		return dir, sums
	}

	t.Run("the sbom job's SBOMs of the compared binary are taken", func(t *testing.T) {
		dir, sums := fixture(t)
		if out, err := runVerifyCLI(t, dir, []string{"SBOM_SUMS=" + sums}, "sbom", "sbom", "set"); err != nil {
			t.Fatalf("sbom refused the sbom job's own SBOMs: %v\n%s", err, out)
		}
		for _, f := range []string{"iterion-sbom.spdx.json", "iterion-sbom.cdx.json"} {
			if got, want := string(mustRead(t, filepath.Join(dir, "set", f))), string(mustRead(t, filepath.Join(dir, "sbom", f))); got != want {
				t.Errorf("set/%s is %q, want the sbom job's %q", f, got, want)
			}
		}
	})

	for _, tc := range []struct {
		name   string
		breach func(t *testing.T, dir string, sums *string)
		want   string
	}{
		{"SBOMs of another binary", func(t *testing.T, dir string, _ *string) {
			writeFiles(t, dir, map[string]string{"set/iterion-linux-amd64": "a binary the comparison passed, not the one syft read"})
		}, "the SBOMs describe a iterion-linux-amd64 of sha256"},
		{"an SBOM changed after the sbom job", func(t *testing.T, dir string, _ *string) {
			writeFiles(t, dir, map[string]string{"sbom/iterion-sbom.cdx.json": `{"bomFormat":"CycloneDX","components":[]}`})
		}, "iterion-sbom.cdx.json hashes to"},
		{"a file more beside the SBOMs", func(t *testing.T, dir string, _ *string) {
			writeFiles(t, dir, map[string]string{"sbom/iterion-linux-amd64": "a binary riding along"})
		}, "is not the two SBOMs alone"},
		{"an SBOM missing", func(t *testing.T, dir string, _ *string) {
			if err := os.Remove(filepath.Join(dir, "sbom", "iterion-sbom.spdx.json")); err != nil {
				t.Fatal(err)
			}
		}, "is not the two SBOMs alone"},
		{"a set already holding an SBOM", func(t *testing.T, dir string, _ *string) {
			writeFiles(t, dir, map[string]string{"set/iterion-sbom.spdx.json": "{}"})
		}, "already holds iterion-sbom.spdx.json"},
		{"sums without the binary", func(t *testing.T, _ string, sums *string) {
			_, rest, _ := strings.Cut(*sums, ",")
			*sums = rest
		}, "SBOM_SUMS names"},
		{"sums on two lines", func(t *testing.T, _ string, sums *string) {
			*sums = strings.Replace(*sums, ",", "\n", 1)
		}, "SBOM_SUMS holds a newline"},
		{"no sums", func(t *testing.T, _ string, sums *string) {
			*sums = ""
		}, "SBOM_SUMS holds an entry that is no"},
	} {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			dir, sums := fixture(t)
			tc.breach(t, dir, &sums)
			before := treeDigests(t, filepath.Join(dir, "set"))
			out, err := runVerifyCLI(t, dir, []string{"SBOM_SUMS=" + sums}, "sbom", "sbom", "set")
			if err == nil || !strings.Contains(out, tc.want) {
				t.Fatalf("sbom: %v, want a refusal naming %q:\n%s", err, tc.want, out)
			}
			if after := treeDigests(t, filepath.Join(dir, "set")); !maps.Equal(before, after) {
				t.Fatalf("a refused sbom changed the set:\nbefore %v\nafter  %v", before, after)
			}
		})
	}

	t.Run("sbom-sums refuses a candidate directory holding more than the binary", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"candidate/linux-amd64/iterion-linux-amd64":        "bin",
			"candidate/linux-amd64/iterion-linux-amd64.sha256": "x",
			"sbom/iterion-sbom.spdx.json":                      "{}",
			"sbom/iterion-sbom.cdx.json":                       "{}",
		})
		if out, err := runVerifyCLI(t, dir, nil, "sbom-sums", "candidate/linux-amd64", "sbom"); err == nil || !strings.Contains(out, "is not the linux/amd64 binary alone") || strings.Contains(out, "sums=") {
			t.Fatalf("sbom-sums: %v, want a refusal and no sums:\n%s", err, out)
		}
	})
}

// TestTheSBOMRecipeHandsSyftNoVariableOfTheJob runs cli-sbom.sh with a stub
// syft that records its environment and arguments, under a job environment
// holding the Actions runtime token and a GitHub token: syft sees PATH, its
// own HOME and its update check off, nothing else, and is asked for the two
// SBOMs of the binary named. A syft that writes nothing, and an output
// directory that already exists, are refused.
//
// Mutations seen red: `env -i` dropped from cli-sbom.sh — the stub saw
// ACTIONS_RUNTIME_TOKEN; the CycloneDX output dropped from syft's arguments —
// "syft wrote no iterion-sbom.cdx.json".
func TestTheSBOMRecipeHandsSyftNoVariableOfTheJob(t *testing.T) {
	script, err := filepath.Abs(cliSBOMScript)
	if err != nil {
		t.Fatal(err)
	}
	stub := func(t *testing.T, writes bool) (syft, record string) {
		t.Helper()
		record = t.TempDir()
		write := ""
		if writes {
			write = `for a in "$@"; do case "$a" in spdx-json=*) printf '{"spdx":1}' > "${a#spdx-json=}" ;; cyclonedx-json=*) printf '{"cdx":1}' > "${a#cyclonedx-json=}" ;; esac; done` + "\n"
		}
		syft = filepath.Join(t.TempDir(), "syft")
		body := "#!/bin/sh\nenv > '" + filepath.Join(record, "env") + "'\nprintf '%s\\n' \"$@\" > '" + filepath.Join(record, "args") + "'\n" + write
		if err := os.WriteFile(syft, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return syft, record
	}
	run := func(t *testing.T, syft, dir string) (string, error) {
		t.Helper()
		cmd := exec.Command("bash", script, syft, "candidate/iterion-linux-amd64", "sbom")
		cmd.Dir = dir
		cmd.Env = append(scriptEnv(t), "TMPDIR="+t.TempDir(), "ACTIONS_RUNTIME_TOKEN=runtime-token-sentinel", "GITHUB_TOKEN=github-token-sentinel", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=oidc-sentinel")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	t.Run("syft sees its own environment and the two outputs", func(t *testing.T) {
		syft, record := stub(t, true)
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"candidate/iterion-linux-amd64": "bin"})
		if out, err := run(t, syft, dir); err != nil {
			t.Fatalf("cli-sbom.sh: %v\n%s", err, out)
		}
		var names []string
		for _, line := range strings.Split(strings.TrimSpace(string(mustRead(t, filepath.Join(record, "env")))), "\n") {
			name, value, _ := strings.Cut(line, "=")
			switch name {
			case "PWD", "OLDPWD", "SHLVL", "_":
				continue
			case "HOME":
				if !strings.HasPrefix(value, "/") {
					t.Errorf("syft's HOME is %q, want an absolute directory of its own", value)
				}
			}
			names = append(names, name)
			if strings.Contains(value, "sentinel") {
				t.Errorf("syft saw %s, a variable of the job", line)
			}
		}
		slices.Sort(names)
		if want := []string{"HOME", "PATH", "SYFT_CHECK_FOR_APP_UPDATE"}; !slices.Equal(names, want) {
			t.Errorf("syft's environment holds %v, want %v", names, want)
		}
		if got, want := strings.TrimSpace(string(mustRead(t, filepath.Join(record, "args")))), "scan\n--output\nspdx-json=sbom/iterion-sbom.spdx.json\n--output\ncyclonedx-json=sbom/iterion-sbom.cdx.json\nfile:candidate/iterion-linux-amd64"; got != want {
			t.Errorf("syft ran with\n%s\nwant\n%s", got, want)
		}
		if entries, err := os.ReadDir(filepath.Join(dir, "sbom")); err != nil || len(entries) != 2 {
			t.Errorf("sbom/ holds %v (%v), want the two SBOMs alone", entries, err)
		}
	})

	t.Run("a syft that writes nothing is refused", func(t *testing.T) {
		syft, _ := stub(t, false)
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"candidate/iterion-linux-amd64": "bin"})
		if out, err := run(t, syft, dir); err == nil || !strings.Contains(out, "syft wrote no iterion-sbom.spdx.json") {
			t.Fatalf("cli-sbom.sh: %v, want a refusal:\n%s", err, out)
		}
	})

	t.Run("an output directory that already exists is refused", func(t *testing.T) {
		syft, record := stub(t, true)
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"candidate/iterion-linux-amd64": "bin", "sbom/iterion-sbom.spdx.json": "planted"})
		if out, err := run(t, syft, dir); err == nil || !strings.Contains(out, "sbom already exists") {
			t.Fatalf("cli-sbom.sh: %v, want a refusal:\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(record, "args")); err == nil {
			t.Fatal("syft ran over an output directory that already existed")
		}
	})
}
