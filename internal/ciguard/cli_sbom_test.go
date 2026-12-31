package ciguard

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

const cliSBOMScript = "../../scripts/ci/cli-sbom.sh"

// syftFiles is every tracked file outside documentation, tests, test data
// and vendored code that names syft, with what it does with it:
//   - "steps": a workflow whose steps TestSyftRunsFromItsPinnedArchive... reads;
//   - "runs": a script that runs syft: a step that names it runs syft, and
//     only a "steps" workflow may name it;
//   - "comment": the file names syft in comment lines alone.
var syftFiles = map[string]string{
	".github/workflows/_build-image.yml":    "comment",
	".github/workflows/_sign-image.yml":     "steps",
	".github/workflows/release.yml":         "steps",
	".github/workflows/reproducibility.yml": "steps",
	"scripts/ci/cli-sbom.sh":                "runs",
	"scripts/ci/verify-cli.sh":              "comment",
}

// syftWord matches syft as a word: a hash or a token that happens to hold
// the four letters is not it.
var syftWord = regexp.MustCompile(`(?i)(^|[^a-z0-9])syft([^a-z0-9]|$)`)

// syftUses matches a `uses:` naming an anchore action or image, or syft's,
// at a step, a job or a composite action, as an action or a docker:// image.
var syftUses = regexp.MustCompile(`(?i)\buses:\s*['"]?[^\s'"#]*(anchore/|syft)`)

// yamlValues decodes every document of a YAML text and returns its scalars
// as YAML decodes them (an escaped or folded string reads as GitHub reads
// it), and the values of every `uses` key; ok is false when the text is no
// YAML (a Helm template, say).
func yamlValues(src []byte) (scalars, uses []string, ok bool) {
	dec := yaml.NewDecoder(bytes.NewReader(src))
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode {
			scalars = append(scalars, n.Value)
		}
		if n.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(n.Content); i += 2 {
				if n.Content[i].Value == "uses" && n.Content[i+1].Kind == yaml.ScalarNode {
					uses = append(uses, n.Content[i+1].Value)
				}
			}
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return scalars, uses, true
		}
		if err != nil {
			return nil, nil, false
		}
		walk(&doc)
	}
}

// syftTouched reports whether decoded values name syft, an anchore action
// or a script that runs syft.
func syftTouched(values []string) bool {
	for _, v := range values {
		low := strings.ToLower(v)
		if strings.Contains(low, "syft") || strings.Contains(low, "anchore/") {
			return true
		}
		for rel, role := range syftFiles {
			if role == "runs" && strings.Contains(v, rel) {
				return true
			}
		}
	}
	return false
}

// syftRunsIn reports whether a step runs or installs syft: its own run
// script names it, it runs a script that runs syft, or it uses an anchore
// action.
func syftRunsIn(st cliStep) bool {
	if strings.Contains(strings.ToLower(st.Run), "syft") || cliUses(st, "anchore/") {
		return true
	}
	for rel, role := range syftFiles {
		if role == "runs" && strings.Contains(st.Run, rel) {
			return true
		}
	}
	return false
}

// TestNothingButTheListedFilesNamesSyft reads every tracked file outside
// documentation, tests, test data and vendored code: a file that names syft
// is in syftFiles, a "comment" file names it in comment lines alone, a
// "runs" script is named by a "steps" workflow alone, no line `uses:` an
// anchore or syft action or image, no path shaped as a syft configuration
// (.syft.*, .syft/, a symlink included) is tracked, and no listed file has
// stopped
// naming syft. A script or a task that runs syft out of a workflow's sight is
// refused here, before the step that calls it.
//
// Mutations seen red: a `syft scan` line added to scripts/ci/build-cli.sh,
// a file syftFiles does not list; a syft call in verify-cli.sh outside a
// comment; a Taskfile task calling
// scripts/ci/cli-sbom.sh; `uses: docker://anchore/syft:v1.57.2` in
// release.yml; a tracked .syft.yaml at the root; a YAML-escaped `run:`
// naming cli-sbom.sh in docs.yml, an escaped `uses:` of sbom-action in
// release.yml and a folded Taskfile command naming cli-sbom.sh (read as
// YAML decodes them); a tracked .syft.json and a .syft.yaml symlink.
func TestNothingButTheListedFilesNamesSyft(t *testing.T) {
	const root = "../.."
	for rel, role := range syftFiles {
		if role == "steps" && !strings.HasPrefix(rel, ".github/workflows/") {
			t.Errorf("syftFiles lists %s as a workflow whose steps are read: only a file under .github/workflows/ is one", rel)
		}
	}
	listed := gittest.Run(t, root, "-c", "core.quotepath=off", "ls-files", "--", ".", ":!vendor/**", ":!docs/**", ":!*.md", ":!*_test.go", ":!**/testdata/**", ":!pnpm-lock.yaml")
	seen := map[string]bool{}
	files := 0
	for rel := range strings.SplitSeq(listed, "\n") {
		if rel == "" {
			continue
		}
		// syft merges every configuration it finds where it runs:
		// .syft.<ext> and .syft/config.<ext>, symlinks followed. A tracked
		// path of that shape is refused, whatever it is, before the
		// symlink skip below.
		if base := path.Base(rel); strings.HasPrefix(base, ".syft.") || base == ".syft" || strings.HasPrefix(rel, ".syft/") || strings.Contains(rel, "/.syft/") {
			t.Errorf("%s is shaped as a syft configuration: syft reads one from the directory it runs in and changes what it writes", rel)
		}
		// A symlink or a submodule is no code of its own: what it points at
		// is listed by its own path, or is another repository's.
		if info, err := os.Lstat(filepath.Join(root, rel)); errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the worktree: it runs nowhere
		} else if err != nil {
			t.Fatalf("stat %s: %v", rel, err)
		} else if !info.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		files++
		// A YAML text is read as YAML decodes it too: an escaped or folded
		// string carries no literal line for the scan below.
		if ext := path.Ext(rel); ext == ".yml" || ext == ".yaml" {
			if scalars, uses, ok := yamlValues(b); ok {
				for _, u := range uses {
					if syftUses.MatchString("uses: " + u) {
						t.Errorf("%s uses %q, an anchore or syft action or image: syft comes from its pinned release archive alone", rel, u)
					}
				}
				for _, v := range scalars {
					for runs, role := range syftFiles {
						if role == "runs" && rel != runs && strings.Contains(v, runs) && syftFiles[rel] != "steps" {
							t.Errorf("%s holds a value naming %s, which runs syft: only a workflow whose steps are read may run it", rel, runs)
						}
					}
					if !syftWord.MatchString(v) {
						continue
					}
					seen[rel] = true
					if role, listed := syftFiles[rel]; !listed || role == "comment" {
						t.Errorf("%s holds a value naming syft (%q) and syftFiles does not list it as a workflow whose steps are read", rel, strings.TrimSpace(v))
					}
				}
			}
		}
		for i, line := range strings.Split(string(b), "\n") {
			if syftUses.MatchString(line) {
				t.Errorf("%s:%d uses an anchore or syft action or image: syft comes from its pinned release archive alone: %s", rel, i+1, strings.TrimSpace(line))
			}
			for runs, role := range syftFiles {
				if role == "runs" && rel != runs && strings.Contains(line, runs) && syftFiles[rel] != "steps" {
					t.Errorf("%s:%d names %s, which runs syft: only a workflow whose steps are read may run it", rel, i+1, runs)
				}
			}
			if !syftWord.MatchString(line) {
				continue
			}
			seen[rel] = true
			switch role, ok := syftFiles[rel]; {
			case !ok:
				t.Errorf("%s:%d names syft and is not in syftFiles: a file that runs syft is read by this guard or refused: %s", rel, i+1, strings.TrimSpace(line))
			case role == "comment" && !strings.HasPrefix(strings.TrimSpace(line), "#"):
				t.Errorf("%s:%d names syft outside a comment, and syftFiles holds it to comments: %s", rel, i+1, strings.TrimSpace(line))
			}
		}
	}
	if files < 1000 {
		t.Fatalf("read %d tracked files: the listing is not this tree's", files)
	}
	for _, rel := range slices.Sorted(maps.Keys(syftFiles)) {
		if !seen[rel] {
			t.Errorf("syftFiles lists %s, which names syft nowhere: drop it", rel)
		}
	}
}

// TestSyftRunsFromItsPinnedArchiveNextToNoSigningToken holds every workflow
// to the shape _sign-image.yml and release.yml's sbom job share: no anchore
// action anywhere (anchore/sbom-action runs syft's install script from syft's
// main branch with the job's whole environment, the Actions runtime token
// included); a job that runs syft, itself or through a "runs" script,
// declares its permissions, read scopes alone (or none) and never id-token;
// every syft install is _sign-image.yml's step, word for word, so one pin
// and one verification of it serve every job.
//
// It reads the workflows whose values, as YAML decodes them, name syft, an
// anchore action or a "runs" script: an unrelated workflow at the scalar
// `permissions: read-all` stays out of its parser.
//
// Mutations seen red: anchore/sbom-action put back in release.yml's
// verify-and-sign; `id-token: write` granted to release.yml's sbom job; the
// sbom job's permissions block dropped; the sha256 of the dry run's syft
// install changed; a YAML-escaped `run:` calling cli-sbom.sh from docs.yml's
// deploy job.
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
		src := mustRead(t, path)
		if strings.Contains(strings.ToLower(string(src)), "anchore/sbom-action") {
			t.Errorf("%s names anchore/sbom-action: it runs syft's install script from syft's main branch with the job's whole environment", path)
		}
		// Read as YAML decodes it, the way GitHub runs it: a workflow none of
		// whose values names syft, an anchore action or a script that runs
		// syft cannot run it, and stays out of this parser, whose
		// permissions are maps, not the scalar read-all.
		scalars, _, ok := yamlValues(src)
		if !ok {
			t.Fatalf("%s is no YAML: GitHub would not run it either", path)
		}
		if !syftTouched(scalars) {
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
			if job.Permissions == nil {
				t.Errorf("%s job %s runs syft under the workflow's permissions: it declares its own, read scopes alone", path, jobName)
			}
			for scope, level := range job.Permissions {
				if scope == "id-token" || (level != "read" && level != "none") {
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
// binary, and each is shaped as JSON text: the probes after the step pick an
// unpacker by a file's leading bytes, in the job that holds the signing
// token, so a hostile sbom job's archive never reaches one. A refusal copies
// nothing.
//
// Mutations seen red: the binary's comparison dropped from `sbom` — "SBOMs of
// another binary" passed; the per-file sha256 comparison dropped — "an SBOM
// changed after the sbom job" passed; the SBOM directory's listing check
// dropped from `sbom` — "a file more beside the SBOMs" passed; each of the
// three shape checks dropped — its hostile shape passed; the NUL check's grep
// given -q — a 128 KiB SBOM with a NUL passed (under pipefail, the early exit
// kills od and the negated pipeline succeeds); the SBOM directory's listing
// check dropped from `sbom-sums` — "sbom-sums refuses an SBOM directory"
// passed.
func TestTheSigningJobTakesTheSBOMsOfItsComparedBinaryAlone(t *testing.T) {
	// fixture lays out what the sbom job wrote (the SBOMs, by default two
	// small JSON documents, overridden by written) and hashed, then what
	// verify-and-sign downloads it as.
	fixture := func(t *testing.T, written ...string) (dir, sums string) {
		t.Helper()
		dir = t.TempDir()
		spdx, cdx := `{"spdxVersion":"SPDX-2.3"}`, `{"bomFormat":"CycloneDX"}`
		if len(written) == 2 {
			spdx, cdx = written[0], written[1]
		}
		writeFiles(t, dir, map[string]string{
			"candidate/linux-amd64/iterion-linux-amd64": "the compared binary",
			"written/iterion-sbom.spdx.json":            spdx,
			"written/iterion-sbom.cdx.json":             cdx,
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

	// A hostile sbom job hashes what it wrote: the sums match, the shape
	// alone refuses it.
	for _, tc := range []struct {
		name, cdx, want string
	}{
		{"a zip", "PK\x03\x04 an archive the probe would unzip", "iterion-sbom.cdx.json does not open with {"},
		{"a NUL byte", "{\"bomFormat\":\"\x00" + strings.Repeat("x", 1<<17) + "\"}", "iterion-sbom.cdx.json holds a NUL byte"},
		{"a tar header", "{" + strings.Repeat(" ", 256) + "ustar  }", "iterion-sbom.cdx.json carries a tar header"},
	} {
		t.Run("refused: an SBOM shaped as "+tc.name, func(t *testing.T) {
			dir, sums := fixture(t, `{"spdxVersion":"SPDX-2.3"}`, tc.cdx)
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

	t.Run("sbom-sums refuses an SBOM directory holding more than the two SBOMs", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"candidate/linux-amd64/iterion-linux-amd64": "bin",
			"sbom/iterion-sbom.spdx.json":               "{}",
			"sbom/iterion-sbom.cdx.json":                "{}",
			"sbom/iterion-sbom.spdx.json.bak":           "{}",
		})
		if out, err := runVerifyCLI(t, dir, nil, "sbom-sums", "candidate/linux-amd64", "sbom"); err == nil || !strings.Contains(out, "is not the two SBOMs alone") || strings.Contains(out, "sums=") {
			t.Fatalf("sbom-sums: %v, want a refusal and no sums:\n%s", err, out)
		}
	})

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
// syft that records its environment and arguments, one record per call,
// under a job environment holding the Actions runtime token and a GitHub
// token: syft runs once, from an empty directory of its own, sees PATH, a
// HOME of its own under the script's TMPDIR (not the job's) and its update
// check off, nothing else, and is asked, by absolute paths, for the two
// SBOMs of the binary named. A syft that writes nothing,
// and an output directory that already exists, are refused.
//
// Mutations seen red: `env -i` dropped from cli-sbom.sh — the stub saw
// ACTIONS_RUNTIME_TOKEN; a second `"$syft" version` call outside `env -i` —
// two calls; syft's HOME made the job's; the CycloneDX output dropped from
// syft's arguments — "syft wrote no iterion-sbom.cdx.json"; the `cd` into
// the empty directory dropped — syft ran inside the checkout.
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
		body := "#!/bin/sh\nd=$(mktemp -d '" + filepath.Join(record, "call.XXXXXX") + "') || exit 9\nenv > \"$d/env\"\nprintf '%s\\n' \"$@\" > \"$d/args\"\npwd -P > \"$d/cwd\"\nls -A > \"$d/ls\"\n" + write
		if err := os.WriteFile(syft, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return syft, record
	}
	calls := func(t *testing.T, record string) []string {
		t.Helper()
		got, err := filepath.Glob(filepath.Join(record, "call.*"))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	type job struct{ home, tmp string }
	run := func(t *testing.T, syft, dir string) (job, string, error) {
		t.Helper()
		j := job{home: t.TempDir(), tmp: t.TempDir()}
		cmd := exec.Command("bash", script, syft, "candidate/iterion-linux-amd64", "sbom")
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + j.home, "TMPDIR=" + j.tmp, "LC_ALL=C", "ACTIONS_RUNTIME_TOKEN=runtime-token-sentinel", "GITHUB_TOKEN=github-token-sentinel", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=oidc-sentinel"}
		out, err := cmd.CombinedOutput()
		return j, string(out), err
	}

	t.Run("syft runs once, with its own environment and the two outputs", func(t *testing.T) {
		syft, record := stub(t, true)
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"candidate/iterion-linux-amd64": "bin"})
		j, out, err := run(t, syft, dir)
		if err != nil {
			t.Fatalf("cli-sbom.sh: %v\n%s", err, out)
		}
		got := calls(t, record)
		if len(got) != 1 {
			t.Fatalf("syft ran %d times (%v), want once: every call is one the environment check reads", len(got), got)
		}
		var names []string
		for _, line := range strings.Split(strings.TrimSpace(string(mustRead(t, filepath.Join(got[0], "env")))), "\n") {
			name, value, _ := strings.Cut(line, "=")
			switch name {
			case "PWD", "OLDPWD", "SHLVL", "_":
				continue
			case "HOME":
				if value == j.home || !strings.HasPrefix(value, j.tmp+string(filepath.Separator)) {
					t.Errorf("syft's HOME is %q, want a directory of its own under the script's TMPDIR %s, not the job's HOME %s", value, j.tmp, j.home)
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
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := strings.TrimSpace(string(mustRead(t, filepath.Join(got[0], "args")))), "scan\n--output\nspdx-json="+real+"/sbom/iterion-sbom.spdx.json\n--output\ncyclonedx-json="+real+"/sbom/iterion-sbom.cdx.json\nfile:"+real+"/candidate/iterion-linux-amd64"; got != want {
			t.Errorf("syft ran with\n%s\nwant\n%s", got, want)
		}
		// syft merges every configuration it finds where it runs: it runs
		// from an empty directory of its own, not the checkout.
		if cwd := strings.TrimSpace(string(mustRead(t, filepath.Join(got[0], "cwd")))); cwd == real || strings.HasPrefix(cwd, real+string(filepath.Separator)) {
			t.Errorf("syft ran in %s, inside the checkout %s: a tracked .syft.yaml there would configure it", cwd, real)
		}
		if ls := strings.TrimSpace(string(mustRead(t, filepath.Join(got[0], "ls")))); ls != "" {
			t.Errorf("syft ran in a directory holding %q, want an empty one", ls)
		}
		if entries, err := os.ReadDir(filepath.Join(dir, "sbom")); err != nil || len(entries) != 2 {
			t.Errorf("sbom/ holds %v (%v), want the two SBOMs alone", entries, err)
		}
	})

	t.Run("a syft that writes nothing is refused", func(t *testing.T) {
		syft, _ := stub(t, false)
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"candidate/iterion-linux-amd64": "bin"})
		if _, out, err := run(t, syft, dir); err == nil || !strings.Contains(out, "syft wrote no iterion-sbom.spdx.json") {
			t.Fatalf("cli-sbom.sh: %v, want a refusal:\n%s", err, out)
		}
	})

	t.Run("an output directory that already exists is refused", func(t *testing.T) {
		syft, record := stub(t, true)
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{"candidate/iterion-linux-amd64": "bin", "sbom/iterion-sbom.spdx.json": "planted"})
		if _, out, err := run(t, syft, dir); err == nil || !strings.Contains(out, "sbom already exists") {
			t.Fatalf("cli-sbom.sh: %v, want a refusal:\n%s", err, out)
		}
		if got := calls(t, record); len(got) != 0 {
			t.Fatalf("syft ran over an output directory that already existed: %v", got)
		}
	})
}
