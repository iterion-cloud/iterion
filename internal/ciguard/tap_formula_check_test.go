package ciguard

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"gopkg.in/yaml.v3"
)

// The behaviour of scripts/ci/tap-formula-check.sh, the brand step that
// proves which values a Homebrew tap update writes: the formula's four
// sha256 must be those verify-release-cli.sh prints for the release's
// binaries signed by release.yml at the tag. It runs on the formula the tap's
// own writer produces, update-brew-tap.sh over tapTree, so the reader is held
// to the writer's shape rather than to a formula written here.

const (
	tapFormulaCheckScript = "../../scripts/ci/tap-formula-check.sh"
	tapFormulaCheckRun    = "./scripts/ci/tap-formula-check.sh"
	tapFormulaTag         = "v1.1.0"
)

// standInReleaseGH plays `gh release download TAG --repo R --dir D
// --pattern NAME...` from the release directory release.ctl names: it copies
// each asset a pattern names, skips the ones the release lacks, and fails
// only when nothing matched, as gh does. It records each call on one line of
// ../release.log, its arguments separated by the unit separator.
const standInReleaseGH = `#!/usr/bin/env bash
here=${0%/*}
. "$here/release.ctl"
(IFS=$'\x1f'; printf '%s\n' "$*") >> "$here/../release.log"
[ "${1:-} ${2:-}" = "release download" ] || { echo "stand-in gh: unexpected '$*'" >&2; exit 64; }
tag=${3:-}
shift 3
repo= dir= patterns=()
while [ $# -gt 0 ]; do
	case $1 in
	--repo) repo=$2; shift ;;
	--dir) dir=$2; shift ;;
	--pattern) patterns+=("$2"); shift ;;
	*) echo "stand-in gh: unexpected flag '$1'" >&2; exit 64 ;;
	esac
	shift
done
[ "$repo" = iterion-cloud/iterion ] && [ -n "$dir" ] || { echo "stand-in gh: --repo '$repo' --dir '$dir'" >&2; exit 64; }
[ "$tag" = "$RELEASE_TAG" ] || { echo "release not found" >&2; exit 1; }
n=0
for p in ${patterns[@]+"${patterns[@]}"}; do
	[ -f "$RELEASE_DIR/$p" ] || continue
	cp -- "$RELEASE_DIR/$p" "$dir/$p" && n=$((n + 1))
done
[ "$n" -gt 0 ] || { echo "no assets match the file pattern" >&2; exit 1; }
`

// standInDispatchGH sends `gh release` to the release stand-in and every
// other call (the verifier's `gh api`) to the API stand-in.
const standInDispatchGH = `#!/usr/bin/env bash
here=${0%/*}
[ "${1:-}" != release ] || exec "$here/gh-release" "$@"
exec "$here/gh-api" "$@"
`

// tapFormulaWorld is the checkout the brand job hands the formula check, and
// the forge and cosign it meets.
type tapFormulaWorld struct {
	root    string // the test merge, checked out
	release string // the release's assets, as gh downloads them
	head    string // the pull request's head
	s       cliVerifyStandIns
	hashes  map[string]string // the sha256 of each signed binary
	cosigns int               // cosign calls the writer made, before the check
}

// formulaEdit rewrites the formula the writer produced: base and written are
// the formula before and after update-brew-tap.sh, hashes the sha256 of each
// signed binary of the release.
type formulaEdit func(base, written string, hashes map[string]string) string

// tapFormulaPR builds a tap update as brew-update.yml prepares one: tapTree's
// real formula and cask at 1.0.0 as the base, a pull request whose head is
// update-brew-tap.sh's rewrite for v1.1.0 with its formula then passed
// through edit, and the test merge of that head into the base, checked out.
// The release the stand-in gh serves holds the very bytes the writer
// verified.
func tapFormulaPR(t *testing.T, edit formulaEdit) tapFormulaWorld {
	t.Helper()
	root, artefacts := tapTree(t, "1.0.0", "1.0.0")
	s := tapStandInsOf(root)
	writeFiles(t, s.bin, map[string]string{
		"gh":          standInDispatchGH,
		"gh-api":      standInCLIVerifyGH,
		"gh-release":  standInReleaseGH,
		"release.ctl": "RELEASE_DIR='" + artefacts + "'\nRELEASE_TAG='" + tapFormulaTag + "'\n",
	})
	for _, name := range []string{"gh", "gh-api", "gh-release"} {
		if err := os.Chmod(filepath.Join(s.bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFiles(t, root, map[string]string{".gitignore": ".tap-standins/\n"})
	gittest.InitRepo(t, root)
	base := commit(t, root, "base", nil)
	gittest.Run(t, root, "checkout", "-q", "-b", "pr")
	hashes := map[string]string{}
	for _, name := range cliBinaries {
		hashes[name] = bytesSHA256(t, filepath.Join(artefacts, name))
	}
	formula := filepath.Join(root, "Formula", "iterion.rb")
	before := string(mustRead(t, formula))
	updateTap(t, root, artefacts, strings.TrimPrefix(tapFormulaTag, "v"))
	if edit != nil {
		mustWriteFile(t, formula, edit(before, string(mustRead(t, formula)), hashes))
	}
	head := commit(t, root, "chore(brew): update tap to "+tapFormulaTag, nil)
	gittest.Run(t, root, "checkout", "-q", "--detach", base)
	gittest.Run(t, root, "merge", "-q", "--no-ff", "-m", "test merge", "pr")
	return tapFormulaWorld{root: root, release: artefacts, head: head, s: s, hashes: hashes, cosigns: len(s.calls(t))}
}

// prEnv is the step's environment on the pull request.
func (w tapFormulaWorld) prEnv() map[string]string {
	return map[string]string{"TAP_ONLY": "true", "EVENT_NAME": "pull_request", "PR_HEAD_SHA": w.head, "GH_TOKEN": "standin"}
}

// run runs the formula check in the test merge with env, and extra as the
// stand-ins' orders (STUB_*) or further variables.
func (w tapFormulaWorld) run(t *testing.T, env map[string]string, extra ...string) tapCheckResult {
	t.Helper()
	script, err := filepath.Abs(tapFormulaCheckScript)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "--noprofile", "--norc", scriptUnderTest(t, script))
	cmd.Dir = w.root
	cmd.Env = w.s.env(t, extra...)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run %s: %v", script, err)
		}
		code = exit.ExitCode()
	}
	return tapCheckResult{code: code, out: string(out)}
}

// downloads is every `gh release` call the check made.
func (w tapFormulaWorld) downloads(t *testing.T) [][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(w.root, ".tap-standins", "release.log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		calls = append(calls, strings.Split(line, "\x1f"))
	}
	return calls
}

// checkCosigns holds the check to n cosign calls of its own, after the
// writer's.
func (w tapFormulaWorld) checkCosigns(t *testing.T, n int) [][]string {
	t.Helper()
	calls := w.s.calls(t)[w.cosigns:]
	if len(calls) != n {
		t.Fatalf("the check ran cosign %d times, want %d: %q", len(calls), n, calls)
	}
	return calls
}

// The formula the tap's writer produced verifies: the check downloads the
// four binaries with their signatures from the release the formula names,
// has the CLI verifier authenticate each as release.yml's at the tag, and
// leaves nothing behind.
func TestTapFormulaCheckVerifiesTheFormulaTheWriterWrote(t *testing.T) {
	w := tapFormulaPR(t, nil)
	r := w.run(t, w.prEnv())
	expectVerified(t, r)
	if !strings.Contains(r.out, "verified Formula/iterion.rb") {
		t.Errorf("the check passed without saying it verified the formula:\n%s", r.out)
	}
	downloads := w.downloads(t)
	if len(downloads) != 1 {
		t.Fatalf("the check downloaded %d times, want once: %q", len(downloads), downloads)
	}
	want := []string{"release", "download", tapFormulaTag, "--repo", "iterion-cloud/iterion", "--dir", "."}
	for _, name := range cliBinaries {
		want = append(want, "--pattern", name, "--pattern", name+".sig", "--pattern", name+".pem")
	}
	if !sameCall(downloads[0], want) {
		t.Errorf("gh call:\n%q\nwant:\n%q", downloads[0], want)
	}
	for i, call := range w.checkCosigns(t, len(cliBinaries)) {
		w.s.checkVerifyBlob(t, call, cliBinaries[i], tapFormulaTag, releaseCLITestCommit)
	}
	w.s.checkCopiesRemoved(t)
}

// A sha256 the release did not sign for that platform is refused, whoever
// wrote it on the tap branch: bytes of another build, or two platforms'
// digests swapped (each signed, neither for its platform).
func TestTapFormulaCheckRefusesADigestTheReleaseDidNotSign(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  formulaEdit
		wrong []string
	}{
		{"another build's digest", func(_, written string, h map[string]string) string {
			return strings.Replace(written, h["iterion-darwin-arm64"], strings.Repeat("ab", 32), 1)
		}, []string{"iterion-darwin-arm64"}},
		{"two platforms swapped", func(_, written string, h map[string]string) string {
			return strings.NewReplacer(h["iterion-linux-arm64"], h["iterion-linux-amd64"], h["iterion-linux-amd64"], h["iterion-linux-arm64"]).Replace(written)
		}, []string{"iterion-linux-arm64", "iterion-linux-amd64"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tapFormulaPR(t, tc.edit)
			r := w.run(t, w.prEnv())
			expectRefused(t, r, "that are not the signed binaries of "+tapFormulaTag)
			for _, name := range tc.wrong {
				if !strings.Contains(r.out, name+": the formula carries") {
					t.Errorf("the refusal does not name %s:\n%s", name, r.out)
				}
			}
			if strings.Count(r.out, ": the formula carries") != len(tc.wrong) {
				t.Errorf("the refusal lists other platforms than %v:\n%s", tc.wrong, r.out)
			}
			w.checkCosigns(t, len(cliBinaries))
			w.s.checkCopiesRemoved(t)
		})
	}
}

// What the CLI verifier refuses, the check refuses: a binary whose signature
// is not release.yml's at the tag, an asset the release lacks, a tag the
// forge does not know.
func TestTapFormulaCheckRefusesWhatTheVerifierRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, w tapFormulaWorld) []string
		because string
	}{
		{"a signature that does not verify", func(*testing.T, tapFormulaWorld) []string {
			return []string{"STUB_REFUSE=iterion-linux-amd64"}
		}, "do not verify as release.yml's at the tag"},
		{"an asset the release lacks", func(t *testing.T, w tapFormulaWorld) []string {
			if err := os.Remove(filepath.Join(w.release, "iterion-darwin-amd64.pem")); err != nil {
				t.Fatal(err)
			}
			return nil
		}, "do not verify as release.yml's at the tag"},
		{"a tag the forge does not know", func(t *testing.T, w tapFormulaWorld) []string {
			if err := os.Remove(filepath.Join(w.s.fixtures, strings.ReplaceAll("/repos/iterion-cloud/iterion/git/ref/tags/"+tapFormulaTag, "/", "_"))); err != nil {
				t.Fatal(err)
			}
			return nil
		}, "do not verify as release.yml's at the tag"},
		{"a release the forge does not have", func(t *testing.T, w tapFormulaWorld) []string {
			writeFiles(t, w.s.bin, map[string]string{"release.ctl": "RELEASE_DIR='" + w.release + "'\nRELEASE_TAG='v9.9.9'\n"})
			return nil
		}, "cannot download the CLI binaries of " + tapFormulaTag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tapFormulaPR(t, nil)
			extra := tc.prepare(t, w)
			r := w.run(t, w.prEnv(), extra...)
			expectRefused(t, r, tc.because)
			if strings.Contains(r.out, "verified Formula") {
				t.Errorf("the check refused and still says it verified:\n%s", r.out)
			}
			w.s.checkCopiesRemoved(t)
		})
	}
}

// Nothing to verify, and nothing downloaded: a pull request that is not a
// tap update, and a tap update that moves the cask alone, its formula as the
// base carries it.
func TestTapFormulaCheckHasNothingToVerify(t *testing.T) {
	t.Run("not a tap update", func(t *testing.T) {
		w := tapFormulaPR(t, nil)
		env := w.prEnv()
		env["TAP_ONLY"] = "false"
		expectVerified(t, w.run(t, env))
		if d := w.downloads(t); d != nil {
			t.Errorf("the check downloaded on a pull request that is no tap update: %q", d)
		}
		w.checkCosigns(t, 0)
	})
	t.Run("the cask alone", func(t *testing.T) {
		w := tapFormulaPR(t, func(base, _ string, _ map[string]string) string { return base })
		r := w.run(t, w.prEnv())
		expectVerified(t, r)
		if !strings.Contains(r.out, "moves the cask alone") {
			t.Errorf("the check passed a formula it did not compare:\n%s", r.out)
		}
		if d := w.downloads(t); d != nil {
			t.Errorf("the check downloaded for a formula its base carries: %q", d)
		}
		w.checkCosigns(t, 0)
	})
}

// A formula the check cannot pair, platform by platform, with the release's
// binaries is refused before anything is downloaded.
func TestTapFormulaCheckRefusesAFormulaItCannotRead(t *testing.T) {
	const darwinArm = `url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-darwin-arm64"`
	replace := func(old, repl string) formulaEdit {
		return func(_, written string, _ map[string]string) string {
			if !strings.Contains(written, old) {
				panic("the writer's formula carries no " + old)
			}
			return strings.Replace(written, old, repl, 1)
		}
	}
	shaOf := func(name string, repl func(sha string) string) formulaEdit {
		return func(_, written string, h map[string]string) string {
			old := `sha256 "` + h[name] + `"`
			if !strings.Contains(written, old) {
				panic("the writer's formula carries no " + old)
			}
			return strings.Replace(written, old, repl(h[name]), 1)
		}
	}
	for _, tc := range []struct {
		name    string
		edit    formulaEdit
		because string
	}{
		{"a url on another host", replace(darwinArm, `url "https://example.com/iterion-darwin-arm64"`), "a url this check does not know"},
		{"a url of another repository", replace(darwinArm, strings.Replace(darwinArm, "iterion-cloud/iterion", "iterion-cloud/fork", 1)), "a url this check does not know"},
		{"a url of a fixed tag", replace(darwinArm, strings.Replace(darwinArm, "v#{version}", "v1.0.0", 1)), "a url this check does not know"},
		{"a platform named twice", replace(`iterion-linux-amd64"`, `iterion-linux-arm64"`), "names iterion-linux-arm64 twice"},
		{"a url without its sha256", shaOf("iterion-darwin-amd64", func(string) string { return "" }), "the url of iterion-darwin-amd64 is not followed by its sha256"},
		{"a sha256 under no url", replace(`  on_macos do`, "  sha256 \""+strings.Repeat("0", 64)+"\"\n  on_macos do"), "a sha256 under no platform url"},
		{"a digest that is not one", shaOf("iterion-linux-arm64", func(sha string) string { return `sha256 "` + sha[:63] + `"` }), "not a 64-hex digest"},
		{"a platform the formula lacks", func(_, written string, h map[string]string) string {
			block := "      url \"https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-linux-amd64\"\n      sha256 \"" + h["iterion-linux-amd64"] + "\"\n"
			if !strings.Contains(written, block) {
				panic("the writer's formula carries no " + block)
			}
			return strings.Replace(written, block, "", 1)
		}, "carries no url and sha256 for iterion-linux-amd64"},
		{"a second version", replace(`  license "MIT"`, "  version \"1.1.0\"\n  license \"MIT\""), "two version lines"},
		{"a version that is no release", replace(`version "1.1.0"`, `version "1.1"`), "not a release X.Y.Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tapFormulaPR(t, tc.edit)
			expectRefused(t, w.run(t, w.prEnv()), tc.because)
			if d := w.downloads(t); d != nil {
				t.Errorf("the check downloaded for a formula it could not read: %q", d)
			}
			w.checkCosigns(t, 0)
		})
	}
}

// The step's inputs: anything but the predicate's true or false, an event
// other than a pull request, or a checkout that is not the test merge of the
// head the run tests.
func TestTapFormulaCheckRefusesItsInputs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     func(w tapFormulaWorld) map[string]string
		because string
	}{
		{"no predicate", func(w tapFormulaWorld) map[string]string {
			env := w.prEnv()
			delete(env, "TAP_ONLY")
			return env
		}, "expected true or false"},
		{"a push", func(w tapFormulaWorld) map[string]string {
			env := w.prEnv()
			env["EVENT_NAME"] = "push"
			return env
		}, "on a 'push' event"},
		{"no head", func(w tapFormulaWorld) map[string]string {
			env := w.prEnv()
			env["PR_HEAD_SHA"] = ""
			return env
		}, "PR_HEAD_SHA is empty"},
		{"another head", func(w tapFormulaWorld) map[string]string {
			env := w.prEnv()
			env["PR_HEAD_SHA"] = strings.Repeat("1", 40)
			return env
		}, "is not the test merge of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := tapFormulaPR(t, nil)
			expectRefused(t, w.run(t, tc.env(w)), tc.because)
			w.checkCosigns(t, 0)
		})
	}
	t.Run("the head checked out, not the test merge", func(t *testing.T) {
		w := tapFormulaPR(t, nil)
		gittest.Run(t, w.root, "checkout", "-q", "--detach", w.head)
		expectRefused(t, w.run(t, w.prEnv()), "is not the test merge of")
		w.checkCosigns(t, 0)
	})
}

// The brand job wires the check where nothing skips it: right after the shape
// check, behind only the cosign installer release.yml signs with, at the same
// commit and on the same predicate; the step itself unconditional, never
// forgiven, fed the same predicate, the event, the head and the job's token.
// The installer's condition may only be the predicate: one that drifted
// stricter fails closed (the check finds no cosign), but nothing else may
// stand between the two checks and write the PATH the check runs on.
func TestTheTapFormulaIsVerifiedWhereNothingSkipsIt(t *testing.T) {
	var wf tapWorkflow
	if err := yaml.Unmarshal(mustRead(t, workflowPaths[0]), &wf); err != nil {
		t.Fatalf("parse %s: %v", workflowPaths[0], err)
	}
	steps := wf.Jobs[tapVerifierJob].Steps
	check := -1
	for i, s := range steps {
		if strings.TrimSpace(s.Run) == tapFormulaCheckRun {
			if check >= 0 {
				t.Errorf("%q runs %s twice", tapVerifierJob, tapFormulaCheckRun)
			}
			check = i
		}
	}
	if check != 3 {
		t.Fatalf("%q runs %s at step %d, want step 3: after the checkout, the shape check and the cosign installer", tapVerifierJob, tapFormulaCheckRun, check)
	}
	installer := steps[2]
	if want := releaseCosignInstaller(t); installer.Uses != want {
		t.Errorf("step 2 of %q uses %q, want %q, the installer release.yml signs with", tapVerifierJob, installer.Uses, want)
	}
	if want := "${{ " + tapUpdate + " }}"; !sameExpression(installer.If, want) {
		t.Errorf("the cosign installer runs on `if: %s`, want `if: %s`", installer.If, want)
	}
	if installer.With != nil || installer.Env != nil || installer.ContinueOnError != nil {
		t.Errorf("the cosign installer sets with %v, env %v, continue-on-error %v: it installs release.yml's cosign as is", installer.With, installer.Env, installer.ContinueOnError)
	}
	step := steps[check]
	if strings.TrimSpace(step.If) != "" || step.ContinueOnError != nil || step.Shell != "" || step.WorkingDirectory != "" {
		t.Errorf("the formula check sets if %q, continue-on-error %v, shell %q, working-directory %q: it must run, and fail %q, whenever its job does", step.If, step.ContinueOnError, step.Shell, step.WorkingDirectory, tapVerifierJob)
	}
	want := map[string]string{
		"TAP_ONLY":    "${{ " + tapUpdate + " }}",
		"EVENT_NAME":  "${{ github.event_name }}",
		"PR_HEAD_SHA": "${{ github.event.pull_request.head.sha }}",
		"GH_TOKEN":    "${{ github.token }}",
		"BASH_ENV":    "",
	}
	for k, v := range want {
		if got, ok := step.Env[k]; !ok || !sameExpression(got, v) {
			t.Errorf("the formula check's %s is %q, want %q", k, got, v)
		}
	}
	for k := range step.Env {
		if _, ok := want[k]; !ok {
			t.Errorf("the formula check sets %s, which this guard does not know — add it to the expected inputs or drop it", k)
		}
	}
}
