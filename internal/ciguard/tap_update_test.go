package ciguard

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The writer of the tap, scripts/update-brew-tap.sh, run on a copy of the
// repository's own formula and cask: it never moves either file to a version
// below the one it carries. A cask ahead of the formula — a desktop-only
// release dispatched into it — must survive the formula catching up with an
// older tag.

var (
	versionLine   = regexp.MustCompile(`(?m)^(\s*version ")[^"]*(")`)
	regexpVersion = regexp.MustCompile(`(?m)^\s*version "([^"]*)"`)
	// A tap value line: indentation, key, spacing, quoted value.
	regexpTapValueLine = regexp.MustCompile(`^([ \t]*)(version|sha256)([ \t]+)("[^"]*")$`)
	// The version line's value, for a rewrite that keeps everything around it.
	regexpVersionValue = regexp.MustCompile(`(?m)^([ \t]*version[ \t]+)"[0-9.]+"`)
)

// tapTree copies the script, the CLI verifier it calls (with the release line
// rule it sources) and the real tap files
// into a scratch tree, sets each file's version, and writes artefacts for the
// four CLI platforms, each with its .sig and .pem, and the desktop ZIP. The
// stand-in gh and cosign the verifier meets live in the tree's
// .tap-standins (tapStandInsOf).
func tapTree(t *testing.T, formula, cask string) (root, artefacts string) {
	t.Helper()
	root = t.TempDir()
	for rel, version := range map[string]string{"Formula/iterion.rb": formula, "Cask/iterion-desktop.rb": cask} {
		src, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			t.Fatal(err)
		}
		writeFiles(t, root, map[string]string{rel: versionLine.ReplaceAllString(string(src), "${1}"+version+"${2}")})
	}
	script, err := os.ReadFile(filepath.Join("..", "..", "scripts", "update-brew-tap.sh"))
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := os.ReadFile(verifyReleaseCLIScript)
	if err != nil {
		t.Fatal(err)
	}
	line, err := os.ReadFile(releaseTagOnLineScript)
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, root, map[string]string{
		"scripts/update-brew-tap.sh":        string(script),
		"scripts/ci/verify-release-cli.sh":  string(verifier),
		"scripts/ci/release-tag-on-line.sh": string(line),
	})
	newCLIVerifyStandIns(t, filepath.Join(root, ".tap-standins"))
	artefacts = t.TempDir()
	for _, name := range cliBinaries {
		releaseArtefact(t, artefacts, name)
	}
	writeFiles(t, artefacts, map[string]string{"iterion-desktop-darwin-universal.zip": "artefact iterion-desktop-darwin-universal.zip\n"})
	return root, artefacts
}

// tapStandInsOf is the stand-in gh and cosign of a tree tapTree wrote.
func tapStandInsOf(root string) cliVerifyStandIns {
	return cliVerifyStandInsAt(filepath.Join(root, ".tap-standins"))
}

// runUpdateTap runs the tree's update-brew-tap.sh for version, the tag
// v<version> naming releaseCLITestCommit, with extra in its environment.
func runUpdateTap(t *testing.T, root, artefacts, version string, extra ...string) (out string, code int) {
	t.Helper()
	s := tapStandInsOf(root)
	s.lightweightTag(t, "v"+version, releaseCLITestCommit)
	cmd := exec.Command("bash", scriptUnderTest(t, filepath.Join(root, "scripts", "update-brew-tap.sh")), version, artefacts)
	cmd.Dir = root
	cmd.Env = s.env(t, extra...)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("update-brew-tap.sh %s: %v\n%s", version, err, raw)
		}
		code = exit.ExitCode()
	}
	return string(raw), code
}

func updateTap(t *testing.T, root, artefacts, version string) string {
	t.Helper()
	out, code := runUpdateTap(t, root, artefacts, version)
	if code != 0 {
		t.Fatalf("update-brew-tap.sh %s: exit %d\n%s", version, code, out)
	}
	return out
}

func versionIn(t *testing.T, root, rel string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	m := regexpVersion.FindStringSubmatch(string(src))
	if m == nil {
		t.Fatalf("%s carries no version line", rel)
	}
	return m[1]
}

func TestTapUpdateMovesBothFilesForward(t *testing.T) {
	root, artefacts := tapTree(t, "1.0.0", "1.0.0")
	updateTap(t, root, artefacts, "1.1.0")
	for _, rel := range []string{"Formula/iterion.rb", "Cask/iterion-desktop.rb"} {
		if got := versionIn(t, root, rel); got != "1.1.0" {
			t.Errorf("%s carries %s after tapping 1.1.0, want 1.1.0", rel, got)
		}
	}
}

func TestTapUpdateNeverWalksAFileBack(t *testing.T) {
	root, artefacts := tapTree(t, "1.0.0", "1.2.0")
	out := updateTap(t, root, artefacts, "1.1.0")
	if got := versionIn(t, root, "Formula/iterion.rb"); got != "1.1.0" {
		t.Errorf("the formula carries %s after tapping 1.1.0, want 1.1.0", got)
	}
	if got := versionIn(t, root, "Cask/iterion-desktop.rb"); got != "1.2.0" {
		t.Errorf("the cask, ahead at 1.2.0, carries %s after tapping 1.1.0 — walked back:\n%s", got, out)
	}
	if !strings.Contains(out, "skipped Cask/iterion-desktop.rb (it carries a version above 1.1.0") {
		t.Errorf("the refused cask write does not say why:\n%s", out)
	}
	root, artefacts = tapTree(t, "1.2.0", "1.0.0")
	out = updateTap(t, root, artefacts, "1.1.0")
	if got := versionIn(t, root, "Formula/iterion.rb"); got != "1.2.0" {
		t.Errorf("the formula, at 1.2.0, carries %s after tapping 1.1.0 — walked back", got)
	}
	if !strings.Contains(out, "skipped Formula/iterion.rb (it carries a version above 1.1.0") {
		t.Errorf("the refused formula write does not say why:\n%s", out)
	}
}

// formulaHashes reads the sha256 the formula carries under each platform's
// url line.
func formulaHashes(t *testing.T, root string) map[string]string {
	t.Helper()
	urlLine := regexp.MustCompile(`url ".*/(iterion-(?:darwin|linux)-(?:arm64|amd64))"`)
	shaLine := regexp.MustCompile(`^\s*sha256 "([^"]*)"`)
	hashes := map[string]string{}
	target := ""
	for _, line := range strings.Split(string(mustRead(t, filepath.Join(root, "Formula", "iterion.rb"))), "\n") {
		if m := urlLine.FindStringSubmatch(line); m != nil {
			target = m[1]
			continue
		}
		if m := shaLine.FindStringSubmatch(line); m != nil && target != "" {
			hashes[target] = m[1]
			target = ""
		}
	}
	return hashes
}

func bytesSHA256(t *testing.T, path string) string {
	t.Helper()
	sum := sha256.Sum256(mustRead(t, path))
	return hex.EncodeToString(sum[:])
}

// The formula's hashes are those of the bytes the signatures cover, whatever
// a .sha256 sidecar says, and cosign authenticates each binary as release.yml's
// at the tag the version names. The cask's is its ZIP's bytes, not a sidecar.
func TestTapUpdateWritesTheHashesTheSignaturesVerified(t *testing.T) {
	root, artefacts := tapTree(t, "1.0.0", "1.0.0")
	lie := strings.Repeat("0", 64)
	for _, name := range append(append([]string{}, cliBinaries...), "iterion-desktop-darwin-universal.zip") {
		writeFiles(t, artefacts, map[string]string{name + ".sha256": lie + "  " + name + "\n"})
	}
	updateTap(t, root, artefacts, "1.1.0")

	hashes := formulaHashes(t, root)
	if len(hashes) != len(cliBinaries) {
		t.Fatalf("the formula carries hashes for %v, want the four CLI platforms", hashes)
	}
	for _, name := range cliBinaries {
		if want := bytesSHA256(t, filepath.Join(artefacts, name)); hashes[name] != want {
			t.Errorf("the formula's %s sha256 is %s, want %s, the hash of the verified bytes", name, hashes[name], want)
		}
	}
	if want := bytesSHA256(t, filepath.Join(artefacts, "iterion-desktop-darwin-universal.zip")); !strings.Contains(string(mustRead(t, filepath.Join(root, "Cask", "iterion-desktop.rb"))), `sha256 "`+want+`"`) {
		t.Errorf("the cask does not carry its ZIP's sha256 %s", want)
	}
	s := tapStandInsOf(root)
	calls := s.calls(t)
	if len(calls) != len(cliBinaries) {
		t.Fatalf("cosign ran %d times, want once per CLI binary: %q", len(calls), calls)
	}
	for i, name := range cliBinaries {
		s.checkVerifyBlob(t, calls[i], name, "v1.1.0", releaseCLITestCommit)
	}
	s.checkCopiesRemoved(t)
}

// A binary its signature does not cover stops the run before either file is
// written: the tap never carries a hash it could not authenticate.
func TestTapUpdateTapsNothingWhenASignatureDoesNotVerify(t *testing.T) {
	for _, env := range []string{"STUB_REFUSE=iterion-linux-arm64", "STUB_TOUCH=iterion-darwin-amd64"} {
		t.Run(env, func(t *testing.T) {
			root, artefacts := tapTree(t, "1.0.0", "1.0.0")
			before := map[string]string{}
			for _, rel := range []string{"Formula/iterion.rb", "Cask/iterion-desktop.rb"} {
				before[rel] = string(mustRead(t, filepath.Join(root, rel)))
			}
			out, code := runUpdateTap(t, root, artefacts, "1.1.0", env)
			if code == 0 {
				t.Fatalf("update-brew-tap.sh exited 0 on a binary that does not verify:\n%s", out)
			}
			if !strings.Contains(out, "do not verify as release.yml's at v1.1.0; nothing is tapped") {
				t.Errorf("the refusal does not say why:\n%s", out)
			}
			for rel, was := range before {
				if got := string(mustRead(t, filepath.Join(root, rel))); got != was {
					t.Errorf("%s changed although a binary did not verify:\n%s", rel, got)
				}
			}
		})
	}
}

// Without the four CLI binaries, each with its .sig and .pem — a
// desktop-only pass, a partial set, a signature or certificate missing — the
// formula is left alone and nothing is verified; the cask still moves.
func TestTapUpdateVerifiesNothingWithoutTheFourSignedBinaries(t *testing.T) {
	for _, drop := range [][]string{cliBinaries, {"iterion-linux-amd64"}, {"iterion-linux-amd64.pem"}, {"iterion-darwin-arm64.sig"}} {
		t.Run(strings.Join(drop, "+"), func(t *testing.T) {
			root, artefacts := tapTree(t, "1.0.0", "1.0.0")
			for _, name := range drop {
				if err := os.Remove(filepath.Join(artefacts, name)); err != nil {
					t.Fatal(err)
				}
			}
			out := updateTap(t, root, artefacts, "1.1.0")
			if got := versionIn(t, root, "Formula/iterion.rb"); got != "1.0.0" {
				t.Errorf("the formula moved to %s without its four binaries:\n%s", got, out)
			}
			if !strings.Contains(out, "skipped Formula/iterion.rb (missing or incomplete CLI artefacts") {
				t.Errorf("the skipped formula does not say why:\n%s", out)
			}
			if got := versionIn(t, root, "Cask/iterion-desktop.rb"); got != "1.1.0" {
				t.Errorf("the cask carries %s, want 1.1.0", got)
			}
			if calls := tapStandInsOf(root).calls(t); len(calls) != 0 {
				t.Errorf("cosign ran without the four binaries: %q", calls)
			}
		})
	}
}

// Each guard on what the verifier hands back, alone: a verifier that breaks
// its contract replaces the real one in the tree, so that no other guard
// stands between the case and the formula.
func TestTapUpdateReadsTheVerifierOnlyWhenItSucceeds(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	var lines []string
	for _, name := range cliBinaries {
		lines = append(lines, sum+"  "+name+"\n")
	}
	four := strings.Join(lines, "")
	cases := []struct {
		name, stdout string
		code         int
		want         string
	}{
		{name: "it fails after printing four hashes", stdout: four, code: 1, want: "nothing is tapped"},
		{name: "it succeeds with three hashes", stdout: strings.Join(lines[:3], ""), code: 0, want: "exited 0 without a sha256 for each of the four CLI binaries"},
		{name: "it succeeds with a binary it was not asked for", stdout: four + sum + "  iterion-windows-amd64.exe\n", code: 0, want: "printed a line for 'iterion-windows-amd64.exe'"},
		{name: "it succeeds with a binary printed twice", stdout: four + strings.Repeat("cd", 32) + "  iterion-darwin-arm64\n", code: 0, want: "printed two lines for iterion-darwin-arm64"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, artefacts := tapTree(t, "1.0.0", "1.0.0")
			writeFiles(t, root, map[string]string{"scripts/ci/verify-release-cli.sh": "printf '%s' '" + tc.stdout + "'\nexit " + strconv.Itoa(tc.code) + "\n"})
			before := string(mustRead(t, filepath.Join(root, "Formula", "iterion.rb")))
			out, code := runUpdateTap(t, root, artefacts, "1.1.0")
			if code == 0 {
				t.Fatalf("update-brew-tap.sh exited 0:\n%s", out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("the refusal does not say %q:\n%s", tc.want, out)
			}
			if got := string(mustRead(t, filepath.Join(root, "Formula", "iterion.rb"))); got != before {
				t.Errorf("the formula changed:\n%s", got)
			}
		})
	}
}

// The formula carries what the verifier printed, the hashes of the bytes it
// verified, not a hash taken again afterwards: a stand-in verifier prints
// hashes that differ from the artefacts' bytes, and those are the ones
// written.
func TestTapUpdateWritesWhatTheVerifierPrinted(t *testing.T) {
	root, artefacts := tapTree(t, "1.0.0", "1.0.0")
	printed := map[string]string{}
	var stdout strings.Builder
	for i, name := range cliBinaries {
		printed[name] = strings.Repeat(strconv.Itoa(i+1), 64)
		stdout.WriteString(printed[name] + "  " + name + "\n")
	}
	writeFiles(t, root, map[string]string{"scripts/ci/verify-release-cli.sh": "printf '%s' '" + stdout.String() + "'\n"})
	updateTap(t, root, artefacts, "1.1.0")
	hashes := formulaHashes(t, root)
	for _, name := range cliBinaries {
		if hashes[name] != printed[name] {
			t.Errorf("the formula's %s sha256 is %s, want %s, the verifier's line", name, hashes[name], printed[name])
		}
	}
}
