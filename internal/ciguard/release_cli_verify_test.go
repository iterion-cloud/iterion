package ciguard

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// scripts/ci/verify-release-cli.sh is the contract every consumer outside
// release.yml meets before it trusts a CLI binary (ADR-188, T0.2): cosign
// verify-blob under release.yml's exact identity at the tag, every pin set,
// run on a private copy, and the sha256 of that copy as its only output.
// These witnesses run THE script over a stand-in gh, which applies the
// script's own --jq program to API-shaped JSON, and a stand-in cosign, which
// records each call and refuses, alters or races a binary on demand; the real
// cosign against a real release is the PR's manual proof.

const verifyReleaseCLIScript = "../../scripts/ci/verify-release-cli.sh"

// standInCLIVerifyGH answers `gh api <path> --hostname github.com --jq <q>`
// by running jq's raw output of <q> (gh prints a string --jq result raw)
// over the JSON body in GH_FIXTURES/<path, slashes as underscores>, and
// fails like the API's 404 for a path with no file. It runs under the
// script's `env -i`, so GH_FIXTURES comes from gh.ctl beside it; it records
// on one line of ../gh.env what its environment carried, its working
// directory and whether a gh configuration is visible in its HOME, and it
// writes state into HOME as gh does.
const standInCLIVerifyGH = `#!/usr/bin/env bash
here=${0%/*}
. "$here/gh.ctl"
seeded=no
[ ! -e "$HOME/.config/gh/config.yml" ] || seeded=yes
printf 'gh_token=%s github_token=%s home=%s pwd=%s https_proxy=%s seeded=%s path=%s names=%s\n' "${GH_TOKEN-unset}" "${GITHUB_TOKEN-unset}" "${HOME-unset}" "$PWD" "${HTTPS_PROXY-unset}" "$seeded" "$PATH" "$(compgen -e | sort | tr '\n' ',')" >> "$here/../gh.env"
# gh keeps state under HOME, as gh 2.107 does.
mkdir -p "$HOME/.local/state/gh" && printf 'id' > "$HOME/.local/state/gh/device-id"
[ $# -eq 6 ] && [ "${1:-}" = api ] && [ "${3:-} ${4:-}" = "--hostname github.com" ] && [ "${5:-}" = --jq ] ||
	{ echo "stand-in gh: unexpected '$*'" >&2; exit 64; }
f="$GH_FIXTURES/$(printf '%s' "$2" | tr '/' '_')"
[ -f "$f" ] || { echo "gh: Not Found (HTTP 404)" >&2; exit 1; }
jq -r "$6" < "$f"
`

// standInCosign runs under the script's `env -i`, so it takes its orders
// from cosign.ctl beside it (written by env from the STUB_* extras). It
// records each call on one line of ../cosign.log — its working directory,
// then its arguments, separated by the unit separator — and on one line of
// ../cosign.env what its environment carried. Like cosign v2.5.2 it writes
// nothing to stdout unless STUB_STDOUT=1. It refuses the binary named
// STUB_REFUSE, appends a byte to the one named STUB_TOUCH, overwrites the file
// STUB_SWAP_SOURCE (a binary in DIR), and moves its working directory away,
// leaving a symlink to STUB_RENAME_TO in its place (or, with
// STUB_REPLACE_WITH_DIR=1, an empty directory of its own), while it verifies.
const standInCosign = `#!/usr/bin/env bash
here=${0%/*}
STUB_REFUSE= STUB_TOUCH= STUB_SWAP_SOURCE= STUB_STDOUT= STUB_RENAME_TO= STUB_REPLACE_WITH_DIR=
[ ! -f "$here/cosign.ctl" ] || . "$here/cosign.ctl"
(IFS=$'\x1f'; printf '%s\n' "$PWD$IFS$*") >> "$here/../cosign.log"
seeded=no
[ ! -e "$HOME/.sigstore/root/remote.json" ] || seeded=yes
printf 'canary=%s gh_token=%s home=%s pwd=%s https_proxy=%s seeded=%s path=%s names=%s\n' "${CANARY_JOB_VAR-unset}" "${GH_TOKEN-unset}" "${HOME-unset}" "$PWD" "${HTTPS_PROXY-unset}" "$seeded" "$PATH" "$(compgen -e | sort | tr '\n' ',')" >> "$here/../cosign.env"
# cosign keeps its TUF metadata under HOME, as the real one does.
mkdir -p "$HOME/.sigstore/root" && printf '{}' > "$HOME/.sigstore/root/trusted_root.json"
if [ -n "$STUB_RENAME_TO" ] && [ ! -L "$PWD" ]; then
	mv -- "$PWD" "$PWD.moved" && ln -s -- "$STUB_RENAME_TO" "$PWD"
fi
if [ -n "$STUB_REPLACE_WITH_DIR" ] && [ ! -e "$PWD.moved" ]; then
	mv -- "$PWD" "$PWD.moved" && mkdir -- "$PWD"
fi
[ "${1:-}" = verify-blob ] || { echo "stand-in cosign: unexpected '$*'" >&2; exit 64; }
name=${2##*/}
[ "$STUB_TOUCH" != "$name" ] || printf 'x' >> "$2"
[ -z "$STUB_SWAP_SOURCE" ] || printf 'swapped bytes' > "$STUB_SWAP_SOURCE"
if [ "$STUB_REFUSE" = "$name" ]; then
	echo "Error: none of the expected identities matched what was in the certificate" >&2
	exit 1
fi
[ "$STUB_STDOUT" != 1 ] || echo "Verified OK"
echo "Verified OK" >&2
`

const releaseCLITestCommit = "9cb1a19e137800626e79fef0f1421458c821762a"

// cosignReadsFromTheEnvironment are variables cosign v2.5.2 reads, written
// here from cosign itself rather than from the script: the roots `cosign env`
// lists, the verify-blob flags options.BindViper binds to COSIGN_<FLAG> that
// would replace a root, skip a log or widen the identity, and one future name
// per prefix.
var cosignReadsFromTheEnvironment = []string{
	"SIGSTORE_CT_LOG_PUBLIC_KEY_FILE",
	"SIGSTORE_REKOR_PUBLIC_KEY",
	"SIGSTORE_ROOT_FILE",
	"SIGSTORE_TSA_CERTIFICATE_FILE",
	"TUF_MIRROR",
	"TUF_ROOT",
	"TUF_ROOT_JSON",
	"COSIGN_CERTIFICATE_CHAIN",
	"COSIGN_CA_ROOTS",
	"COSIGN_INSECURE_IGNORE_TLOG",
	"COSIGN_INSECURE_IGNORE_SCT",
	"COSIGN_CERTIFICATE_IDENTITY_REGEXP",
	"COSIGN_CERTIFICATE_OIDC_ISSUER_REGEXP",
	"COSIGN_A_FUTURE_FLAG",
	"SIGSTORE_A_FUTURE_ROOT",
	"TUF_A_FUTURE_SOURCE",
}

// cliVerifyStandIns is the forge and the cosign one verification meets: a
// bin directory with the stand-in gh and cosign, the gh fixtures, the cosign
// logs, and the TMPDIR the script makes its private copy in.
type cliVerifyStandIns struct {
	bin, fixtures, cosignLog, cosignEnv, ghEnv, tmp string
}

// cliVerifyStandInsAt names the stand-ins newCLIVerifyStandIns writes in dir.
func cliVerifyStandInsAt(dir string) cliVerifyStandIns {
	return cliVerifyStandIns{
		bin:       filepath.Join(dir, "bin"),
		fixtures:  filepath.Join(dir, "gh"),
		cosignLog: filepath.Join(dir, "cosign.log"),
		cosignEnv: filepath.Join(dir, "cosign.env"),
		ghEnv:     filepath.Join(dir, "gh.env"),
		tmp:       filepath.Join(dir, "tmp"),
	}
}

// standInEnv records every command line the script runs through `env` on
// one line of ../env.argv, its arguments separated by the unit separator,
// then runs the real env.
const standInEnv = `#!/bin/sh
here=${0%/*}
for a in "$@"; do printf '%s\037' "$a"; done >> "$here/../env.argv"
printf '\n' >> "$here/../env.argv"
exec REAL_ENV "$@"
`

func newCLIVerifyStandIns(t *testing.T, dir string) cliVerifyStandIns {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Fatalf("jq is required by the stand-in gh; it is declared in devbox.json, so run through `devbox run --`: %v", err)
	}
	realEnv, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	s := cliVerifyStandInsAt(dir)
	writeFiles(t, dir, map[string]string{
		"bin/gh":     standInCLIVerifyGH,
		"bin/cosign": standInCosign,
		"bin/env":    strings.Replace(standInEnv, "REAL_ENV", realEnv, 1),
		"gh/.keep":   "", "tmp/.keep": "",
	})
	if err := os.Remove(filepath.Join(s.tmp, ".keep")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gh", "cosign", "env"} {
		if err := os.Chmod(filepath.Join(s.bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// apiObject is what the API answers for a ref or a tag object: the object it
// names.
type apiObject struct{ kind, sha string }

// tagAnswers writes the API's JSON body for each path.
func (s cliVerifyStandIns) tagAnswers(t *testing.T, answers map[string]apiObject) {
	t.Helper()
	files := map[string]string{}
	for path, obj := range answers {
		body, err := json.Marshal(map[string]any{"object": map[string]string{"type": obj.kind, "sha": obj.sha}})
		if err != nil {
			t.Fatal(err)
		}
		files[strings.ReplaceAll(path, "/", "_")] = string(body) + "\n"
	}
	writeFiles(t, s.fixtures, files)
}

// lightweightTag makes tag name commit, the release commit of its version on
// main.
func (s cliVerifyStandIns) lightweightTag(t *testing.T, tag, commit string) {
	t.Helper()
	s.tagAnswers(t, map[string]apiObject{"/repos/iterion-cloud/iterion/git/ref/tags/" + tag: {"commit", commit}})
	s.releaseOf(t, tag, commit)
}

// releaseOf makes commit tag's release commit: main carries it, it has the
// release flow's shape, and its package.json carries tag's version.
func (s cliVerifyStandIns) releaseOf(t *testing.T, tag, commit string) {
	t.Helper()
	s.lineAnswer(t, "main", commit, "behind")
	s.commitAnswer(t, commit, 1, "chore: release "+tag+"\n\n[skip ci]\n\nRelease-Run: https://github.com/iterion-cloud/iterion/actions/runs/1")
	s.pullsAnswer(t, commit, "[]")
	s.packageVersion(t, commit, strings.TrimPrefix(tag, "v"))
}

// pullsAnswer makes the API list body as the pull requests associated with
// commit.
func (s cliVerifyStandIns) pullsAnswer(t *testing.T, commit, body string) {
	t.Helper()
	writeFiles(t, s.fixtures, map[string]string{
		strings.ReplaceAll("/repos/iterion-cloud/iterion/commits/"+commit+"/pulls?per_page=100", "/", "_"): body + "\n",
	})
}

// A merged pull request and an open one, as the API lists them.
const (
	mergedPull = `[{"number":4440,"state":"closed","merged_at":"2026-12-16T21:30:00Z"}]`
	openPull   = `[{"number":4450,"state":"open","merged_at":null}]`
)

// commitAnswer makes the commits API answer commit with that many parents
// and that message.
func (s cliVerifyStandIns) commitAnswer(t *testing.T, commit string, parents int, message string) {
	t.Helper()
	var ps []map[string]string
	for i := range parents {
		ps = append(ps, map[string]string{"sha": strings.Repeat(string(rune('a'+i)), 40)})
	}
	body, err := json.Marshal(map[string]any{"sha": commit, "parents": ps, "commit": map[string]string{"message": message}})
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, s.fixtures, map[string]string{
		strings.ReplaceAll("/repos/iterion-cloud/iterion/commits/"+commit, "/", "_"): string(body) + "\n",
	})
}

// copyAnswer makes the commits API answer commit as commitAnswer does, with
// its tree and its verification, the JSON GitHub reads its signature as.
func (s cliVerifyStandIns) copyAnswer(t *testing.T, commit, tree, verification, message string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"sha": commit, "parents": []map[string]string{{"sha": strings.Repeat("a", 40)}}, "commit": map[string]any{
		"message": message, "tree": map[string]string{"sha": tree}, "verification": json.RawMessage(verification)}})
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, s.fixtures, map[string]string{
		strings.ReplaceAll("/repos/iterion-cloud/iterion/commits/"+commit, "/", "_"): string(body) + "\n",
	})
}

// lineAnswer makes the compare API answer status for refs/heads/line...commit,
// the branch named in full; the same line as a bare name answers nothing.
func (s cliVerifyStandIns) lineAnswer(t *testing.T, line, commit, status string) {
	t.Helper()
	writeFiles(t, s.fixtures, map[string]string{
		strings.ReplaceAll("/repos/iterion-cloud/iterion/compare/refs/heads/"+line+"..."+commit, "/", "_"): `{"status":"` + status + `"}` + "\n",
	})
}

// packageVersion makes the contents API serve, at commit, a package.json
// carrying version, base64-encoded and wrapped at 60 columns as GitHub
// serves it.
func (s cliVerifyStandIns) packageVersion(t *testing.T, commit, version string) {
	t.Helper()
	pkg, err := json.Marshal(map[string]string{"name": "iterion", "version": version, "description": strings.Repeat("padding ", 8)})
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(pkg)
	var wrapped strings.Builder
	for len(encoded) > 60 {
		wrapped.WriteString(encoded[:60] + "\n")
		encoded = encoded[60:]
	}
	wrapped.WriteString(encoded + "\n")
	body, err := json.Marshal(map[string]string{"content": wrapped.String(), "encoding": "base64"})
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, s.fixtures, map[string]string{
		strings.ReplaceAll("/repos/iterion-cloud/iterion/contents/package.json?ref="+commit, "/", "_"): string(body) + "\n",
	})
}

// env is the scripts' environment with the stand-ins first on PATH. A
// STUB_* extra is the stand-in cosign's order, written to its cosign.ctl
// (cosign runs under `env -i`); every other extra joins the environment.
func (s cliVerifyStandIns) env(t *testing.T, extra ...string) []string {
	t.Helper()
	env := scriptEnv(t)
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			env[i] = "PATH=" + s.bin + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
		}
	}
	env = append(env, "TMPDIR="+s.tmp)
	var ctl strings.Builder
	for _, kv := range extra {
		if name, value, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, "STUB_") {
			ctl.WriteString(name + "='" + value + "'\n")
			continue
		}
		env = append(env, kv)
	}
	writeFiles(t, s.bin, map[string]string{"cosign.ctl": ctl.String(), "gh.ctl": "GH_FIXTURES='" + s.fixtures + "'\n"})
	return env
}

// calls is every cosign call, each as its working directory then its
// arguments.
func (s cliVerifyStandIns) calls(t *testing.T) [][]string {
	t.Helper()
	raw, err := os.ReadFile(s.cosignLog)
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

// checkVerifyBlob holds one cosign call to the call that authenticates the
// private copy of name as release.yml's at tag: run in a directory the script
// made under TMPDIR, on that copy by a name relative to it — never a path
// into DIR, never a path through TMPDIR — and every pin, written out here
// rather than read from the script.
func (s cliVerifyStandIns) checkVerifyBlob(t *testing.T, call []string, name, tag, commit string) {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(s.tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(call) < 3 {
		t.Errorf("cosign call %q names no blob", call)
		return
	}
	if pwd := call[0]; !strings.HasPrefix(pwd, tmp+string(filepath.Separator)+"verify-release-cli.") {
		t.Errorf("cosign ran in %q, want the private directory under %s", pwd, tmp)
	}
	file := "./" + name
	want := []string{
		"verify-blob", file,
		"--certificate", file + ".pem",
		"--signature", file + ".sig",
		"--certificate-identity", "https://github.com/iterion-cloud/iterion/.github/workflows/release.yml@refs/tags/" + tag,
		"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
		"--certificate-github-workflow-repository", "iterion-cloud/iterion",
		"--certificate-github-workflow-sha", commit,
		"--certificate-github-workflow-ref", "refs/tags/" + tag,
	}
	if !sameCall(call[1:], want) {
		t.Errorf("cosign call:\n%q\nwant:\n%q", call[1:], want)
	}
}

// checkCopiesRemoved holds the script to removing its private copies, on
// every exit.
func (s cliVerifyStandIns) checkCopiesRemoved(t *testing.T) {
	t.Helper()
	left, err := os.ReadDir(s.tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("the script left %d entries in TMPDIR (%s): its private copy must go", len(left), left[0].Name())
	}
}

// releaseArtefact writes name, with random bytes, and its .sig and .pem into
// dir, and returns the sha256 of the bytes.
func releaseArtefact(t *testing.T, dir, name string) string {
	t.Helper()
	body := make([]byte, 4096)
	if _, err := rand.Read(body); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, map[string]string{
		name:          string(body),
		name + ".sig": "signature of " + name + "\n",
		name + ".pem": "certificate of " + name + "\n",
	})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func runVerifyReleaseCLI(t *testing.T, env []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	return runVerifyReleaseCLIScript(t, verifyReleaseCLIScript, env, args...)
}

func runVerifyReleaseCLIScript(t *testing.T, path string, env []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	script, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{"--noprofile", "--norc", scriptUnderTest(t, script)}, args...)...)
	cmd.Env = env
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run %s %v: %v\nstderr: %s", script, args, err, errb.String())
		}
		code = exit.ExitCode()
	}
	return out.String(), errb.String(), code
}

func sameCall(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestVerifyReleaseCLIPrintsTheHashOfEachBinaryCosignVerified(t *testing.T) {
	s := newCLIVerifyStandIns(t, t.TempDir())
	s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
	dir := t.TempDir()
	names := []string{"iterion-linux-amd64", "iterion-darwin-arm64", "iterion-windows-arm64.exe"}
	var want strings.Builder
	for _, name := range names {
		want.WriteString(releaseArtefact(t, dir, name) + "  " + name + "\n")
		// A sidecar that lies is never read.
		writeFiles(t, dir, map[string]string{name + ".sha256": strings.Repeat("0", 64) + "  " + name + "\n"})
	}

	stdout, stderr, code := runVerifyReleaseCLI(t, s.env(t), append([]string{"v7.57.2", dir}, names...)...)
	if code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", code, stderr)
	}
	if stdout != want.String() {
		t.Errorf("stdout:\n%s\nwant the sha256 of each verified binary, in argument order:\n%s", stdout, want.String())
	}
	calls := s.calls(t)
	if len(calls) != len(names) {
		t.Fatalf("cosign ran %d times, want once per binary (%d): %q", len(calls), len(names), calls)
	}
	for i, name := range names {
		s.checkVerifyBlob(t, calls[i], name, "v7.57.2", releaseCLITestCommit)
	}
	s.checkCopiesRemoved(t)
}

// Real release tags are annotated: the ref names a tag object, which names
// the commit — through as many tag objects as the tag nests.
func TestVerifyReleaseCLIPinsTheCommitAnAnnotatedTagPeelsTo(t *testing.T) {
	outer, inner := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, chain := range []map[string]apiObject{
		{
			"/repos/iterion-cloud/iterion/git/ref/tags/v7.58.0": {"tag", outer},
			"/repos/iterion-cloud/iterion/git/tags/" + outer:    {"commit", releaseCLITestCommit},
		},
		{
			"/repos/iterion-cloud/iterion/git/ref/tags/v7.58.0": {"tag", outer},
			"/repos/iterion-cloud/iterion/git/tags/" + outer:    {"tag", inner},
			"/repos/iterion-cloud/iterion/git/tags/" + inner:    {"commit", releaseCLITestCommit},
		},
	} {
		s := newCLIVerifyStandIns(t, t.TempDir())
		s.tagAnswers(t, chain)
		s.releaseOf(t, "v7.58.0", releaseCLITestCommit)
		dir := t.TempDir()
		sum := releaseArtefact(t, dir, "iterion-linux-arm64")

		stdout, stderr, code := runVerifyReleaseCLI(t, s.env(t), "v7.58.0", dir, "iterion-linux-arm64")
		if code != 0 || stdout != sum+"  iterion-linux-arm64\n" {
			t.Fatalf("%d tag objects: exit %d, stdout %q, want 0 and the binary's sha256\nstderr: %s", len(chain)-1, code, stdout, stderr)
		}
		calls := s.calls(t)
		if len(calls) != 1 {
			t.Fatalf("cosign calls %q, want one", calls)
		}
		s.checkVerifyBlob(t, calls[0], "iterion-linux-arm64", "v7.58.0", releaseCLITestCommit)
	}
}

// cosign's own output never reaches stdout, which a consumer reads line by
// line as verified hashes.
func TestVerifyReleaseCLIKeepsCosignsOutputOffStdout(t *testing.T) {
	s := newCLIVerifyStandIns(t, t.TempDir())
	s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
	dir := t.TempDir()
	sum := releaseArtefact(t, dir, "iterion-linux-amd64")
	stdout, stderr, code := runVerifyReleaseCLI(t, s.env(t, "STUB_STDOUT=1"), "v7.57.2", dir, "iterion-linux-amd64")
	if code != 0 || stdout != sum+"  iterion-linux-amd64\n" {
		t.Fatalf("exit %d, stdout %q, want 0 and the hash line alone\nstderr: %s", code, stdout, stderr)
	}
}

// DIR changing while cosign verifies does not reach what is printed: the hash
// is the private copy's, which cosign verified, not DIR's bytes afterwards.
func TestVerifyReleaseCLIPrintsTheCopyItVerifiedNotDIR(t *testing.T) {
	s := newCLIVerifyStandIns(t, t.TempDir())
	s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
	dir := t.TempDir()
	sum := releaseArtefact(t, dir, "iterion-linux-amd64")
	stdout, stderr, code := runVerifyReleaseCLI(t, s.env(t, "STUB_SWAP_SOURCE="+filepath.Join(dir, "iterion-linux-amd64")), "v7.57.2", dir, "iterion-linux-amd64")
	if code != 0 || stdout != sum+"  iterion-linux-amd64\n" {
		t.Fatalf("exit %d, stdout %q, want 0 and the hash of the bytes copied before cosign ran (%s)\nstderr: %s", code, stdout, sum, stderr)
	}
	if got := bytesSHA256(t, filepath.Join(dir, "iterion-linux-amd64")); got == sum {
		t.Fatal("the stand-in did not swap DIR's binary: the case proves nothing")
	}
}

// A variable cosign would read as a flag or a root stops the script before
// cosign runs: never dropped in silence, never passed on.
func TestVerifyReleaseCLIRefusesWhatCosignWouldRead(t *testing.T) {
	for _, name := range cosignReadsFromTheEnvironment {
		t.Run(name, func(t *testing.T) {
			s := newCLIVerifyStandIns(t, t.TempDir())
			s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
			dir := t.TempDir()
			releaseArtefact(t, dir, "iterion-linux-amd64")
			stdout, stderr, code := runVerifyReleaseCLI(t, s.env(t, name+"=/elsewhere/root"), "v7.57.2", dir, "iterion-linux-amd64")
			if code != 1 || stdout != "" || !strings.Contains(stderr, name+" is set") {
				t.Errorf("exit %d, stdout %q, want 1, nothing printed and %s named\nstderr: %s", code, stdout, name, stderr)
			}
			if calls := s.calls(t); len(calls) != 0 {
				t.Errorf("cosign ran under %s: %q", name, calls)
			}
		})
	}
}

// cosignEnvironment is all cosign's environment may hold: PATH, its HOME and
// the proxy variables; ghEnvironment adds the token gh reads the API with. A
// name added here widens what reaches them, so it is written here on
// purpose, never read from the script. bashAdded are the names the
// stand-ins' own bash exports.
var (
	cosignEnvironment = map[string]bool{"PATH": true, "HOME": true, "HTTPS_PROXY": true, "HTTP_PROXY": true, "NO_PROXY": true, "https_proxy": true, "http_proxy": true, "no_proxy": true}
	ghEnvironment     = map[string]bool{"PATH": true, "HOME": true, "GH_TOKEN": true, "GITHUB_TOKEN": true, "HTTPS_PROXY": true, "HTTP_PROXY": true, "NO_PROXY": true, "https_proxy": true, "http_proxy": true, "no_proxy": true}
	bashAdded         = map[string]bool{"PWD": true, "OLDPWD": true, "SHLVL": true, "_": true}
)

// recordFields reads one stand-in record line, `key=value ...`.
func recordFields(t *testing.T, path string) map[string]string {
	t.Helper()
	fields := map[string]string{}
	for _, f := range strings.Fields(strings.TrimSpace(string(mustRead(t, path)))) {
		k, v, _ := strings.Cut(f, "=")
		fields[k] = v
	}
	return fields
}

// recordLines is every record of a stand-in's environment file, one per
// call: a frontier holds for each call, not for the last one.
func recordLines(t *testing.T, path string) []map[string]string {
	t.Helper()
	var records []map[string]string
	for _, line := range strings.Split(strings.TrimSpace(string(mustRead(t, path))), "\n") {
		fields := map[string]string{}
		for _, f := range strings.Fields(line) {
			k, v, _ := strings.Cut(f, "=")
			fields[k] = v
		}
		records = append(records, fields)
	}
	return records
}

// ghCallsOfALightweightTagOnMain are the API reads one verification of a
// lightweight tag on main makes: the tag's ref, the line, the commit, its
// pull requests, its package.json, and the commit again for the one its
// signature names.
const ghCallsOfALightweightTagOnMain = 6

// testProxy is a proxy with credentials, which must reach gh and cosign and
// never show on a command line.
const testProxy = "http://user:proxy-password@proxy.invalid:3128"

// hostileCallerEnv is a caller environment full of what must not reach gh or
// cosign: a job variable, TLS roots, gh's configuration, a Go setting, a
// HOME seeded with a TUF mirror; with the token gh needs and a proxy.
func hostileCallerEnv(t *testing.T, s cliVerifyStandIns) []string {
	t.Helper()
	home := t.TempDir()
	writeFiles(t, home, map[string]string{
		".sigstore/root/remote.json": `{"mirror":"https://tuf.attacker.invalid"}`,
		".config/gh/config.yml":      "http_unix_socket: /elsewhere/gh.sock\n",
	})
	return s.env(t, "CANARY_JOB_VAR=1", "GH_TOKEN=a-token-for-this-test", "HTTPS_PROXY="+testProxy,
		"SSL_CERT_FILE=/elsewhere/bundle.pem", "SSL_CERT_DIR=/elsewhere/certs", "GODEBUG=x509sha1=1",
		"GH_CONFIG_DIR=/elsewhere/gh", "XDG_CONFIG_HOME=/elsewhere/xdg", "HOME="+home)
}

// cosign runs on an environment of its own: nothing of the caller's but PATH,
// unchanged, and the proxy variables; a HOME of its own, never the caller's
// TUF cache; the private directory as its working directory. The whole set of
// names it receives is held to cosignEnvironment.
func TestVerifyReleaseCLIRunsCosignOnItsOwnEnvironment(t *testing.T) {
	s := newCLIVerifyStandIns(t, t.TempDir())
	s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
	dir := t.TempDir()
	sum := releaseArtefact(t, dir, "iterion-linux-amd64")
	env := hostileCallerEnv(t, s)
	stdout, stderr, code := runVerifyReleaseCLI(t, env, "v7.57.2", dir, "iterion-linux-amd64")
	if code != 0 || stdout != sum+"  iterion-linux-amd64\n" {
		t.Fatalf("exit %d, stdout %q, want 0 and the hash line\nstderr: %s", code, stdout, stderr)
	}
	tmp, err := filepath.EvalSymlinks(s.tmp)
	if err != nil {
		t.Fatal(err)
	}
	fields := recordFields(t, s.cosignEnv)
	for _, name := range strings.Split(strings.TrimSuffix(fields["names"], ","), ",") {
		if !cosignEnvironment[name] && !bashAdded[name] {
			t.Errorf("cosign's environment carried %s: only PATH, its HOME and the proxy variables may reach it (%v)", name, fields)
		}
	}
	if fields["canary"] != "unset" || fields["gh_token"] != "unset" {
		t.Errorf("cosign's environment carried the caller's variables: %v", fields)
	}
	if fields["https_proxy"] != testProxy {
		t.Errorf("cosign's environment lost HTTPS_PROXY, which only tunnels its TLS: %v", fields)
	}
	for _, kv := range env {
		if path, ok := strings.CutPrefix(kv, "PATH="); ok && fields["path"] != path {
			t.Errorf("cosign ran on PATH %q, want the caller's %q unchanged", fields["path"], path)
		}
	}
	if fields["seeded"] != "no" || fields["home"] != "home" || !strings.HasPrefix(fields["pwd"], tmp+string(filepath.Separator)+"verify-release-cli.") {
		t.Errorf("cosign ran in %q with HOME %q (caller's TUF seed seen: %s), want the private directory, its own HOME in it and no seed, under %s", fields["pwd"], fields["home"], fields["seeded"], tmp)
	}
	s.checkCopiesRemoved(t)
}

// gh, whose answer is the commit pin, runs as cosign does: in the private
// directory, on PATH unchanged, a HOME of its own (no gh configuration of the
// caller's visible, neither in the caller's HOME nor in a gh-home beside the
// caller), the token and the proxy variables, nothing else of the caller's.
// GITHUB_TOKEN alone reaches it too.
func TestVerifyReleaseCLIRunsGhOnItsOwnEnvironment(t *testing.T) {
	for _, token := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		t.Run(token, func(t *testing.T) {
			s := newCLIVerifyStandIns(t, t.TempDir())
			s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
			dir := t.TempDir()
			releaseArtefact(t, dir, "iterion-linux-amd64")
			env := hostileCallerEnv(t, s)
			if token == "GITHUB_TOKEN" {
				for i, kv := range env {
					if strings.HasPrefix(kv, "GH_TOKEN=") {
						env[i] = "GITHUB_TOKEN=a-token-for-this-test"
					}
				}
			}
			caller := t.TempDir()
			writeFiles(t, caller, map[string]string{"gh-home/.config/gh/config.yml": "http_unix_socket: /elsewhere/gh.sock\n"})
			script, err := filepath.Abs(verifyReleaseCLIScript)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "--noprofile", "--norc", scriptUnderTest(t, script), "v7.57.2", dir, "iterion-linux-amd64")
			cmd.Dir, cmd.Env = caller, env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("run from %s: %v\n%s", caller, err, out)
			}
			tmp, err := filepath.EvalSymlinks(s.tmp)
			if err != nil {
				t.Fatal(err)
			}
			records := recordLines(t, s.ghEnv)
			if len(records) != ghCallsOfALightweightTagOnMain {
				t.Fatalf("gh ran %d times, want %d (the tag's ref, the line, the commit, its pull requests, its package.json, the commit its signature names): each call is held below", len(records), ghCallsOfALightweightTagOnMain)
			}
			for _, fields := range records {
				for _, name := range strings.Split(strings.TrimSuffix(fields["names"], ","), ",") {
					if !ghEnvironment[name] && !bashAdded[name] {
						t.Errorf("gh's environment carried %s: only PATH, its HOME, the token and the proxy variables may reach it (%v)", name, fields)
					}
				}
				if fields[strings.ToLower(token)] != "a-token-for-this-test" || fields["home"] != "gh-home" {
					t.Errorf("gh ran with %s %q and HOME %q, want the caller's token and a HOME of its own", token, fields[strings.ToLower(token)], fields["home"])
				}
				if fields["seeded"] != "no" || !strings.HasPrefix(fields["pwd"], tmp+string(filepath.Separator)+"verify-release-cli.") {
					t.Errorf("gh ran in %q (a caller's gh configuration seen: %s), want the private directory under %s and none", fields["pwd"], fields["seeded"], tmp)
				}
				if fields["https_proxy"] != testProxy {
					t.Errorf("gh's environment lost HTTPS_PROXY: %v", fields)
				}
				for _, kv := range env {
					if path, ok := strings.CutPrefix(kv, "PATH="); ok && fields["path"] != path {
						t.Errorf("gh ran on PATH %q, want the caller's %q unchanged", fields["path"], path)
					}
				}
			}
		})
	}
}

// The token and a proxy's credentials reach gh and cosign through their
// environment, never on a command line: every local account can read
// /proc/PID/cmdline. Every command line the script runs through env is
// recorded and read for them.
func TestVerifyReleaseCLIKeepsSecretsOffCommandLines(t *testing.T) {
	s := newCLIVerifyStandIns(t, t.TempDir())
	s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
	dir := t.TempDir()
	releaseArtefact(t, dir, "iterion-linux-amd64")
	stdout, stderr, code := runVerifyReleaseCLI(t, hostileCallerEnv(t, s), "v7.57.2", dir, "iterion-linux-amd64")
	if code != 0 || stdout == "" {
		t.Fatalf("exit %d, stdout %q, want 0 and a hash line\nstderr: %s", code, stdout, stderr)
	}
	argv := string(mustRead(t, filepath.Join(filepath.Dir(s.bin), "env.argv")))
	if strings.Count(argv, "\n") < 2 {
		t.Fatalf("env ran %d times, want gh's and cosign's runs at least: the witness proves nothing\n%q", strings.Count(argv, "\n"), argv)
	}
	for _, secret := range []string{"a-token-for-this-test", "proxy-password"} {
		if strings.Contains(argv, secret) {
			t.Errorf("a command line carried %q:\n%q", secret, argv)
		}
	}
	// The tag's ref is the read whose answer is the commit pin: it runs
	// through env like every other.
	if !strings.Contains(argv, "/repos/iterion-cloud/iterion/git/ref/tags/v7.57.2") {
		t.Errorf("no command line run through env reads the tag's ref:\n%q", argv)
	}
	records := recordLines(t, s.ghEnv)
	if len(records) != ghCallsOfALightweightTagOnMain {
		t.Errorf("gh ran %d times, want %d", len(records), ghCallsOfALightweightTagOnMain)
	}
	for i, gh := range records {
		if gh["gh_token"] != "a-token-for-this-test" || gh["https_proxy"] != testProxy {
			t.Errorf("gh's call %d did not receive the token and the proxy through its environment: %v", i, gh)
		}
	}
	if cosign := recordFields(t, s.cosignEnv); cosign["https_proxy"] != testProxy {
		t.Errorf("cosign did not receive the proxy through its environment: %v", cosign)
	}
}

// The workflow's own call: DIR relative to the caller's working directory
// (`artifacts`) and TMPDIR unset, as on a hosted runner; also under an
// exported CDPATH, which makes `cd` print and look elsewhere — for DIR and for
// a relative TMPDIR — and with a DIR named `-`, which `cd` reads as its
// previous directory. stdout holds the hash line alone, and the private
// directory cosign ran in is gone afterwards.
func TestVerifyReleaseCLIRunsAsTheTapCallsIt(t *testing.T) {
	for _, tc := range []struct {
		name, dir string
		cdpath    bool
		tmpdir    string // relative to the caller; empty: unset
	}{
		{name: "the workflow's call", dir: "artifacts"},
		{name: "an exported CDPATH", dir: "artifacts", cdpath: true},
		{name: "a relative TMPDIR under an exported CDPATH", dir: "artifacts", cdpath: true, tmpdir: "tmpd"},
		{name: "a DIR named -", dir: "-", cdpath: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCLIVerifyStandIns(t, t.TempDir())
			s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
			caller, elsewhere := t.TempDir(), t.TempDir()
			sum := releaseArtefact(t, filepath.Join(caller, tc.dir), "iterion-linux-amd64")
			// The same names elsewhere, which CDPATH or OLDPWD would reach.
			releaseArtefact(t, filepath.Join(elsewhere, tc.dir), "iterion-linux-amd64")
			var env []string
			for _, kv := range s.env(t) {
				if !strings.HasPrefix(kv, "TMPDIR=") {
					env = append(env, kv)
				}
			}
			if tc.cdpath {
				env = append(env, "CDPATH="+elsewhere+":.", "OLDPWD="+filepath.Join(elsewhere, tc.dir))
			}
			if tc.tmpdir != "" {
				for _, d := range []string{caller, elsewhere} {
					if err := os.Mkdir(filepath.Join(d, tc.tmpdir), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				env = append(env, "TMPDIR="+tc.tmpdir)
			}
			script, err := filepath.Abs(verifyReleaseCLIScript)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "--noprofile", "--norc", scriptUnderTest(t, script), "v7.57.2", tc.dir, "iterion-linux-amd64")
			cmd.Dir, cmd.Env = caller, env
			var out, errb strings.Builder
			cmd.Stdout, cmd.Stderr = &out, &errb
			if err := cmd.Run(); err != nil || out.String() != sum+"  iterion-linux-amd64\n" {
				t.Fatalf("exit %v, stdout %q, want 0 and the hash of %s/%s alone\nstderr: %s", err, out.String(), caller, tc.dir, errb.String())
			}
			calls := s.calls(t)
			if len(calls) != 1 || !strings.HasPrefix(calls[0][0], "/") || !strings.Contains(calls[0][0], "/verify-release-cli.") {
				t.Fatalf("cosign calls %q, want one, in a private directory under the default TMPDIR", calls)
			}
			if _, err := os.Stat(calls[0][0]); !os.IsNotExist(err) {
				t.Errorf("the private directory %s is still there (%v)", calls[0][0], err)
			}
		})
	}
}

// The private directory renamed away while cosign verifies — a symlink to
// another tree left in its place — changes neither what is printed nor what
// the cleanup deletes: the script works in the directory, not through its
// path.
func TestVerifyReleaseCLIWorksInItsDirectoryNotThroughItsPath(t *testing.T) {
	s := newCLIVerifyStandIns(t, t.TempDir())
	s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
	dir := t.TempDir()
	sum := releaseArtefact(t, dir, "iterion-linux-amd64")
	victim := t.TempDir()
	writeFiles(t, victim, map[string]string{"home/precious.txt": "not the script's\n", "iterion-linux-amd64": "not the script's\n"})
	stdout, stderr, code := runVerifyReleaseCLI(t, s.env(t, "STUB_RENAME_TO="+victim), "v7.57.2", dir, "iterion-linux-amd64")
	if code != 0 || stdout != sum+"  iterion-linux-amd64\n" {
		t.Errorf("exit %d, stdout %q, want 0 and the hash of the copy cosign verified (%s)\nstderr: %s", code, stdout, sum, stderr)
	}
	for _, rel := range []string{"home/precious.txt", "iterion-linux-amd64"} {
		if _, err := os.Stat(filepath.Join(victim, rel)); err != nil {
			t.Errorf("the cleanup reached the tree the renamed path points to: %s: %v", rel, err)
		}
	}
	moved, err := filepath.Glob(filepath.Join(s.tmp, "verify-release-cli.*.moved"))
	if err != nil || len(moved) != 1 {
		t.Fatalf("the stand-in moved no private directory (%v, %v)", moved, err)
	}
	if left, err := os.ReadDir(moved[0]); err != nil || len(left) != 0 {
		t.Errorf("the moved private directory still holds %v (%v): the cleanup must empty the directory it worked in", left, err)
	}

	// An empty directory someone else put at the path is not the script's:
	// the cleanup removes the directory only while the path still names it.
	s = newCLIVerifyStandIns(t, t.TempDir())
	s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
	if _, stderr, code := runVerifyReleaseCLI(t, s.env(t, "STUB_REPLACE_WITH_DIR=1"), "v7.57.2", dir, "iterion-linux-amd64"); code != 0 {
		t.Fatalf("exit %d with the path replaced by another directory\nstderr: %s", code, stderr)
	}
	moved, err = filepath.Glob(filepath.Join(s.tmp, "verify-release-cli.*.moved"))
	if err != nil || len(moved) != 1 {
		t.Fatalf("the stand-in moved no private directory (%v, %v)", moved, err)
	}
	if _, err := os.Stat(strings.TrimSuffix(moved[0], ".moved")); err != nil {
		t.Errorf("the cleanup removed the directory that replaced its own at the path: %v", err)
	}
}

func TestVerifyReleaseCLIRefusesAndPrintsNothing(t *testing.T) {
	cases := []struct {
		name string
		// prepare alters the world after the two binaries, both signed and
		// tagged v7.57.2, are written; it returns the arguments and env.
		prepare cliVerifyPrepare
		want    string
		// cosign must not run: the refusal precedes every verification.
		noCosign bool
		// leavesTmp: the script refuses a directory it did not verify as its
		// own, and so never deletes it.
		leavesTmp bool
	}{
		{name: "a tag without its v", prepare: argsWithTag("7.57.2"), want: "is not a release tag vX.Y.Z", noCosign: true},
		{name: "a tag with a prefix", prepare: argsWithTag("release-v7.57.2"), want: "is not a release tag vX.Y.Z", noCosign: true},
		{name: "a tag without its patch", prepare: argsWithTag("v7.57"), want: "is not a release tag vX.Y.Z", noCosign: true},
		{name: "a tag with a leading zero", prepare: argsWithTag("v7.057.2"), want: "is not a release tag vX.Y.Z", noCosign: true},
		{name: "a pre-release", prepare: argsWithTag("v7.57.2-rc1"), want: "is not a release tag vX.Y.Z", noCosign: true},
		{name: "a directory that does not exist", prepare: func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
			return []string{"v7.57.2", filepath.Join(w.dir, "missing"), "iterion-linux-amd64"}, w.s.env(t)
		}, want: "is not a directory", noCosign: true},
		{name: "no binary", prepare: func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
			return []string{"v7.57.2", w.dir}, w.s.env(t)
		}, want: "usage: verify-release-cli.sh TAG DIR BINARY...", noCosign: true},
		{name: "a target release.yml does not sign", prepare: argsWithBinaries("iterion-linux-386"), want: "is not a CLI binary release.yml signs", noCosign: true},
		{name: "a target with a suffix", prepare: argsWithBinaries("iterion-linux-amd64x"), want: "is not a CLI binary release.yml signs", noCosign: true},
		{name: "a windows target without its .exe", prepare: argsWithBinaries("iterion-windows-amd64"), want: "is not a CLI binary release.yml signs", noCosign: true},
		{name: "a path", prepare: argsWithBinaries("../iterion-linux-amd64"), want: "is not a CLI binary release.yml signs", noCosign: true},
		{name: "a binary named twice", prepare: argsWithBinaries("iterion-linux-amd64", "iterion-darwin-arm64", "iterion-linux-amd64"), want: "iterion-linux-amd64 is named twice", noCosign: true},
		{name: "a missing signature", prepare: removing("iterion-darwin-arm64.sig"), want: "iterion-darwin-arm64.sig is missing or not a regular file", noCosign: true},
		{name: "a missing certificate", prepare: removing("iterion-darwin-arm64.pem"), want: "iterion-darwin-arm64.pem is missing or not a regular file", noCosign: true},
		{name: "a missing binary", prepare: removing("iterion-darwin-arm64"), want: "iterion-darwin-arm64 is missing or not a regular file", noCosign: true},
		{name: "a binary that is a symlink", prepare: symlinking("iterion-darwin-arm64"), want: "iterion-darwin-arm64 is missing or not a regular file", noCosign: true},
		{name: "a signature that is a symlink", prepare: symlinking("iterion-darwin-arm64.sig"), want: "iterion-darwin-arm64.sig is missing or not a regular file", noCosign: true},
		{name: "a certificate that is a symlink", prepare: symlinking("iterion-darwin-arm64.pem"), want: "iterion-darwin-arm64.pem is missing or not a regular file", noCosign: true},
		{name: "a tag the API cannot read", prepare: argsWithTag("v7.99.0"), want: "cannot read the tag v7.99.0 of iterion-cloud/iterion", noCosign: true},
		{name: "a tag that names a tree", prepare: answering(apiObject{"tree", releaseCLITestCommit}), want: "does not peel to a commit", noCosign: true},
		{name: "a tag whose commit is not a full sha", prepare: answering(apiObject{"commit", "9cb1a19e1"}), want: "not a full sha", noCosign: true},
		{name: "a tag object whose sha is not one", prepare: answering(apiObject{"tag", "9cb1a19e1"}), want: "names the tag object '9cb1a19e1', not a sha", noCosign: true},
		{name: "a private directory that is not empty", prepare: func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
			real, err := exec.LookPath("mktemp")
			if err != nil {
				t.Fatal(err)
			}
			writeFiles(t, w.s.bin, map[string]string{"mktemp": "#!/usr/bin/env bash\nd=$('" + real + "' \"$@\") && : > \"$d/planted\" && printf '%s\\n' \"$d\"\n"})
			if err := os.Chmod(filepath.Join(w.s.bin, "mktemp"), 0o755); err != nil {
				t.Fatal(err)
			}
			return defaultArgs(w.dir), w.s.env(t)
		}, want: "is not the empty private directory mktemp made", noCosign: true, leavesTmp: true},
		{name: "a private directory that is a symlink to a directory the script did not make", prepare: func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
			real, err := exec.LookPath("mktemp")
			if err != nil {
				t.Fatal(err)
			}
			foreign := filepath.Join(t.TempDir(), "foreign")
			if err := os.Mkdir(foreign, 0o700); err != nil {
				t.Fatal(err)
			}
			writeFiles(t, w.s.bin, map[string]string{"mktemp": "#!/usr/bin/env bash\nd=$('" + real + "' \"$@\") && rmdir -- \"$d\" && ln -s -- '" + foreign + "' \"$d\" && printf '%s\\n' \"$d\"\n"})
			if err := os.Chmod(filepath.Join(w.s.bin, "mktemp"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := os.Stat(foreign); err != nil {
					t.Errorf("the directory the script did not make is gone: %v", err)
				}
			})
			return defaultArgs(w.dir), w.s.env(t)
		}, want: "is not the empty private directory mktemp made", noCosign: true, leavesTmp: true},
		{name: "a sha256sum that prints no sha256", prepare: func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
			writeFiles(t, w.s.bin, map[string]string{"sha256sum": "#!/usr/bin/env bash\ncat > /dev/null\necho 'deadbeef  -'\n"})
			if err := os.Chmod(filepath.Join(w.s.bin, "sha256sum"), 0o755); err != nil {
				t.Fatal(err)
			}
			return defaultArgs(w.dir), w.s.env(t)
		}, want: "printed 'deadbeef'", noCosign: true},
		{name: "a signature cosign refuses on the last binary", prepare: func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
			return defaultArgs(w.dir), w.s.env(t, "STUB_REFUSE=iterion-darwin-arm64")
		}, want: "iterion-darwin-arm64 carries no signature of https://github.com/iterion-cloud/iterion/.github/workflows/release.yml@refs/tags/v7.57.2"},
		{name: "a binary that changes while cosign verifies it", prepare: func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
			return defaultArgs(w.dir), w.s.env(t, "STUB_TOUCH=iterion-darwin-arm64")
		}, want: "iterion-darwin-arm64 changed while cosign verified it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := cliVerifyWorld{dir: t.TempDir(), s: newCLIVerifyStandIns(t, t.TempDir())}
			w.s.lightweightTag(t, "v7.57.2", releaseCLITestCommit)
			releaseArtefact(t, w.dir, "iterion-linux-amd64")
			releaseArtefact(t, w.dir, "iterion-darwin-arm64")
			args, env := tc.prepare(t, w)
			stdout, stderr, code := runVerifyReleaseCLI(t, env, args...)
			if code != 1 {
				t.Errorf("exit %d, want 1\nstderr: %s", code, stderr)
			}
			if stdout != "" {
				t.Errorf("stdout %q, want nothing: a consumer reads every line it prints as a verified hash", stdout)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Errorf("stderr does not say %q:\n%s", tc.want, stderr)
			}
			if calls := w.s.calls(t); tc.noCosign && len(calls) != 0 {
				t.Errorf("cosign ran before the refusal: %q", calls)
			}
			if !tc.leavesTmp {
				w.s.checkCopiesRemoved(t)
			}
		})
	}
}

// cliVerifyWorld is one refusal case's directory of artefacts and its
// stand-ins.
type cliVerifyWorld struct {
	dir string
	s   cliVerifyStandIns
}

// cliVerifyPrepare alters a refusal case's world and returns the script's
// arguments and environment.
type cliVerifyPrepare func(t *testing.T, w cliVerifyWorld) (args, env []string)

func defaultArgs(dir string) []string {
	return []string{"v7.57.2", dir, "iterion-linux-amd64", "iterion-darwin-arm64"}
}

func argsWithTag(tag string) cliVerifyPrepare {
	return func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
		args := defaultArgs(w.dir)
		args[0] = tag
		return args, w.s.env(t)
	}
}

func argsWithBinaries(names ...string) cliVerifyPrepare {
	return func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
		for _, name := range names {
			if _, err := os.Stat(filepath.Join(w.dir, name)); os.IsNotExist(err) && !strings.Contains(name, "/") {
				releaseArtefact(t, w.dir, name)
			}
		}
		return append([]string{"v7.57.2", w.dir}, names...), w.s.env(t)
	}
}

func removing(file string) cliVerifyPrepare {
	return func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
		if err := os.Remove(filepath.Join(w.dir, file)); err != nil {
			t.Fatal(err)
		}
		return defaultArgs(w.dir), w.s.env(t)
	}
}

// symlinking moves file out of DIR and leaves a symlink to it in its place.
func symlinking(file string) cliVerifyPrepare {
	return func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
		target := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.Rename(filepath.Join(w.dir, file), target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(w.dir, file)); err != nil {
			t.Fatal(err)
		}
		return defaultArgs(w.dir), w.s.env(t)
	}
}

// answering makes the API answer the tag's ref with obj, and the tag object
// it may name with nothing readable.
func answering(obj apiObject) cliVerifyPrepare {
	return func(t *testing.T, w cliVerifyWorld) ([]string, []string) {
		w.s.tagAnswers(t, map[string]apiObject{"/repos/iterion-cloud/iterion/git/ref/tags/v7.57.2": obj})
		return defaultArgs(w.dir), w.s.env(t)
	}
}

// releaseCosignInstaller is the cosign installer, at its pinned commit, that
// release.yml's verify-and-sign job signs the CLI binaries with.
func releaseCosignInstaller(t *testing.T) string {
	t.Helper()
	var found []string
	for _, st := range jobSteps(t, tagReleaseWorkflowPath, "verify-and-sign") {
		if strings.HasPrefix(st.Uses, "sigstore/cosign-installer@") {
			found = append(found, st.Uses)
		}
	}
	if len(found) != 1 {
		t.Fatalf("release.yml's verify-and-sign installs cosign %d times (%q), want once", len(found), found)
	}
	return found[0]
}

// The tap's workflow wires the contract: cosign, as release.yml installs it,
// is installed before the one step that runs update-brew-tap.sh, and that
// step hands the verifier the job's token, which it reads the tag through.
// Nothing lets the run go on past a failed update: no step continues on
// error, and every step from the update on runs on the tag step's verdict
// alone, never on a status function that would publish after a failure.
func TestTheTapWritesItsFormulaThroughTheCLIVerifier(t *testing.T) {
	installer := releaseCosignInstaller(t)
	var brew struct {
		Jobs map[string]struct {
			Steps []tapStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(mustRead(t, brewUpdateWorkflow), &brew); err != nil {
		t.Fatalf("parse %s: %v", brewUpdateWorkflow, err)
	}
	steps := brew.Jobs[brewUpdateJobName].Steps
	installed, update := -1, -1
	for i, st := range steps {
		if st.Uses == installer && installed < 0 {
			installed = i
		}
		if strings.Contains(st.Run, "scripts/update-brew-tap.sh") {
			if update >= 0 {
				t.Fatalf("brew-update.yml runs update-brew-tap.sh in steps %d and %d, want one", update, i)
			}
			update = i
		}
		if st.ContinueOnError != nil {
			t.Errorf("brew-update.yml's step %d sets continue-on-error %v: a failed verification must stop the run", i, st.ContinueOnError)
		}
	}
	if update < 0 {
		t.Fatal("brew-update.yml runs no update-brew-tap.sh")
	}
	if installed < 0 || installed > update {
		t.Errorf("brew-update.yml installs cosign (%s) at step %d, want before step %d, which runs update-brew-tap.sh", installer, installed, update)
	}
	// The update step's body, byte for byte, under GitHub's default shell
	// (bash -e): anything after the script's exit — `|| echo`, `; true` —
	// would turn a failed verification into a green step.
	if got := steps[update].Run; got != brewTapUpdateRun || steps[update].Shell != "" {
		t.Errorf("the step running update-brew-tap.sh runs %q under shell %q, want exactly %q under the default shell", got, steps[update].Shell, brewTapUpdateRun)
	}
	if got := steps[update].Env["GH_TOKEN"]; got != "${{ secrets.GITHUB_TOKEN }}" {
		t.Errorf("the step running update-brew-tap.sh has GH_TOKEN %q, want the job's own token: the verifier reads the tag's commit through gh", got)
	}
	for i := update; i < len(steps); i++ {
		if steps[i].If != brewTapSkipIf {
			t.Errorf("brew-update.yml's step %d runs on `if: %s`, want exactly `if: %s`: a status function there would run it after a failed update", i, steps[i].If, brewTapSkipIf)
		}
	}
}

// brewTapSkipIf is the condition every tap step after the tag's resolution
// runs on.
const brewTapSkipIf = "steps.tag.outputs.skip != '1'"

// brewTapUpdateRun is the update step's whole body.
const brewTapUpdateRun = "VERSION=\"${TAG#v}\"\nbash scripts/update-brew-tap.sh \"$VERSION\" artifacts\n"

// A tag is a release only on its version's release commit on a release
// line: main, or a release/vX the script lists. A tag anyone with write
// access creates on another commit — one no line carries, a branch merely
// named like a line, an older tree of main relabelled, a commit of main that
// is not the release flow's, a release-shaped commit a merged pull request
// brought — is refused before cosign runs, and so is a read the API cannot
// answer; a pull request still open that holds the commit brought nothing.
func TestVerifyReleaseCLITakesATagOnlyOnItsReleaseLine(t *testing.T) {
	const tag = "v7.57.2"
	release := "chore: release " + tag + "\n\n[skip ci]"
	for _, tc := range []struct {
		name    string
		lines   string // the release_lines the script runs with; empty: as shipped
		prepare func(t *testing.T, s cliVerifyStandIns)
		refused string // empty: verified
	}{
		{"on main", "", func(t *testing.T, s cliVerifyStandIns) {
			s.releaseOf(t, tag, releaseCLITestCommit)
		}, ""},
		{"on a listed maintenance line", "release/v7", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "diverged")
			s.lineAnswer(t, "release/v7", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, ""},
		{"on a branch merely named like a line", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "diverged")
			s.lineAnswer(t, "release/v7", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "which no release line carries (lines: main)"},
		{"on another major's listed line", "release/v6", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "diverged")
			s.lineAnswer(t, "release/v6", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "which no release line carries (lines: main)"},
		{"a listed line that cannot be read", "release/v7", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "diverged")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "which no release line carries (lines: main release/v7)"},
		{"on no line", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "ahead")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "which no release line carries"},
		{"a commit of main that is not the release commit", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, "feat(queue): a change after the release")
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "is not the release commit of v7.57.2 (parents and subject: '1 feat(queue): a change after the release')"},
		{"a merge titled as the release", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 2, release)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "parents and subject: '2 chore: release v7.57.2'"},
		{"a release-shaped commit a merged pull request brought", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.pullsAnswer(t, releaseCLITestCommit, mergedPull)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "which a merged pull request brought (1)"},
		{"a release an open pull request holds", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.pullsAnswer(t, releaseCLITestCommit, openPull)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, ""},
		{"an open and a merged pull request", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.pullsAnswer(t, releaseCLITestCommit, "["+strings.Trim(openPull, "[]")+","+strings.Trim(mergedPull, "[]")+"]")
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "which a merged pull request brought (1)"},
		{"a merged and an open pull request", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.pullsAnswer(t, releaseCLITestCommit, "["+strings.Trim(mergedPull, "[]")+","+strings.Trim(openPull, "[]")+"]")
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "which a merged pull request brought (1)"},
		{"a full page of open pull requests", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.pullsAnswer(t, releaseCLITestCommit, "["+strings.Repeat(strings.Trim(openPull, "[]")+",", 99)+strings.Trim(openPull, "[]")+"]")
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "cannot read the pull requests of " + releaseCLITestCommit},
		{"pull requests unreadable", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
			if err := os.Remove(filepath.Join(s.fixtures, strings.ReplaceAll("/repos/iterion-cloud/iterion/commits/"+releaseCLITestCommit+"/pulls?per_page=100", "/", "_"))); err != nil {
				t.Fatal(err)
			}
		}, "cannot read the pull requests of " + releaseCLITestCommit},
		{"an older tree of main", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "behind")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.packageVersion(t, releaseCLITestCommit, "7.40.0")
		}, "carries version '7.40.0', not 7.57.2"},
		{"main unreadable", "", func(t *testing.T, s cliVerifyStandIns) {
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "cannot compare " + releaseCLITestCommit + " with main"},
		{"an answer it does not know", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "unrelated")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "answered 'unrelated'"},
		{"the commit unreadable", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "behind")
			s.packageVersion(t, releaseCLITestCommit, "7.57.2")
		}, "cannot read the commit " + releaseCLITestCommit},
		{"package.json unreadable", "", func(t *testing.T, s cliVerifyStandIns) {
			s.lineAnswer(t, "main", releaseCLITestCommit, "identical")
			s.commitAnswer(t, releaseCLITestCommit, 1, release)
		}, "cannot read package.json at " + releaseCLITestCommit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCLIVerifyStandIns(t, t.TempDir())
			s.tagAnswers(t, map[string]apiObject{"/repos/iterion-cloud/iterion/git/ref/tags/" + tag: {"commit", releaseCLITestCommit}})
			s.pullsAnswer(t, releaseCLITestCommit, "[]")
			tc.prepare(t, s)
			dir := t.TempDir()
			sum := releaseArtefact(t, dir, "iterion-linux-arm64")
			script := verifyReleaseCLIScript
			if tc.lines != "" {
				script = scriptListingLine(t, verifyReleaseCLIScript, tc.lines)
			}
			stdout, stderr, code := runVerifyReleaseCLIScript(t, script, s.env(t), tag, dir, "iterion-linux-arm64")
			if tc.refused == "" {
				if code != 0 || stdout != sum+"  iterion-linux-arm64\n" {
					t.Fatalf("want the release verified, got exit %d, stdout %q\nstderr: %s", code, stdout, stderr)
				}
				if len(s.calls(t)) != 1 {
					t.Errorf("cosign ran %d times, want once", len(s.calls(t)))
				}
				// What the scripts say, and nothing else: a shell error
				// (a readonly variable shadowed, a command not found) is
				// a defect even where the verdict survives it.
				for _, line := range strings.Split(strings.TrimSuffix(stderr, "\n"), "\n") {
					if !strings.HasPrefix(line, "release-tag-on-line: ") && !strings.HasPrefix(line, "verify-release-cli: ") && line != "Verified OK" {
						t.Errorf("stderr carries a line neither script nor cosign writes: %q", line)
					}
				}
				return
			}
			if code != 1 || stdout != "" {
				t.Fatalf("want a refusal with nothing on stdout, got exit %d, stdout %q\nstderr: %s", code, stdout, stderr)
			}
			if !strings.Contains(stderr, tc.refused) || !strings.Contains(stderr, "is not a release of iterion-cloud/iterion") {
				t.Errorf("the refusal does not say %q:\n%s", tc.refused, stderr)
			}
			if calls := s.calls(t); len(calls) != 0 {
				t.Errorf("cosign ran on a tag that is not a release: %q", calls)
			}
			s.checkCopiesRemoved(t)
		})
	}
}

// reSignedCases are the shapes of a release commit that says, or not, that it
// is a re-signed copy of the one its signatures name. signed is the commit
// cosign must pin, and refused what the script says when it must not run.
var reSignedCases = []struct {
	name, tail   string
	verification string // the copy's, verifiedCommit when empty
	original     string // the original's tree, "" when the API serves no such commit; the copy's is t1
	subject      string // the original's, the release's when empty
	pulls        string // the original's pull requests, none when empty
	signed       string // "copy" or "original"
	refused      string
}{
	{name: "a copy", tail: copyOf, original: "t1", signed: "original"},
	{name: "an ordinary commit", tail: "Release-Run: 1", signed: "copy"},
	{name: "an ordinary commit GitHub does not verify", tail: "Release-Run: 1", verification: `{"verified":false}`, signed: "copy"},
	{name: "an original named above the last line", tail: copyOf + "\nRelease-Run: 1", original: "t1", signed: "copy"},
	{name: "a copy GitHub does not verify", tail: copyOf, verification: `{"verified":false}`, original: "t1", refused: "GitHub does not verify its signature (false)"},
	{name: "a copy GitHub has not judged", tail: copyOf, verification: `{}`, original: "t1", refused: "GitHub does not verify its signature (null)"},
	{name: "a copy whose verification does not read", tail: copyOf, verification: `"soon"`, original: "t1", refused: "signed-commit: cannot read the commit "},
	{name: "a copy of another tree", tail: copyOf, original: "t2", refused: "whose tree or subject is not its own"},
	{name: "a copy of another subject", tail: copyOf, original: "t1", subject: "chore: release v1.2.3", refused: "whose tree or subject is not its own"},
	{name: "a copy of nothing the API serves", tail: copyOf, refused: "cannot read " + reSignedOriginal},
	{name: "a copy that names no commit", tail: "Original-Commit: v7", refused: "names no commit"},
	{name: "a copy that names two", tail: copyOf + " " + reSignedOriginal, original: "t1", refused: "names no commit"},
	{name: "a copy named without the space", tail: "Original-Commit:" + reSignedOriginal, original: "t1", refused: "names no commit"},
	{name: "a copy of what a pull request brought to main", tail: copyOf, original: "t1", pulls: pullInto("main", "2026-12-16T21:30:00Z"), refused: "which a merged pull request brought (1)"},
	{name: "a copy of what a pull request brought to a release line", tail: copyOf, original: "t1", pulls: pullInto("release/v7", "2026-12-16T21:30:00Z"), refused: "which a merged pull request brought (1)"},
	{name: "a copy whose original an open pull request holds", tail: copyOf, original: "t1", pulls: pullInto("main", ""), signed: "original"},
	{name: "a copy whose original was merged under a release line's name", tail: copyOf, original: "t1", pulls: pullInto("release/v7/attic", "2026-12-16T21:30:00Z"), signed: "original"},
	{name: "a copy whose original was merged into somebody's branch", tail: copyOf, original: "t1", pulls: pullInto("feat/mine", "2026-12-16T21:30:00Z"), signed: "original"},
	{name: "a copy whose original has a full page of pull requests", tail: copyOf, original: "t1", pulls: "[" + strings.Repeat(`{"number":1,"merged_at":null,"base":{"ref":"main"}},`, 99) + `{"number":1,"merged_at":null,"base":{"ref":"main"}}]`, refused: "cannot read the pull requests of " + reSignedOriginal},
	{name: "a copy whose original a merged pull request brought, listed after an open one", tail: copyOf, original: "t1", pulls: `[{"number":1,"merged_at":null,"base":{"ref":"main"}},{"number":2,"merged_at":"2026-12-16T21:30:00Z","base":{"ref":"main"}}]`, refused: "which a merged pull request brought (1)"},
	{name: "a copy whose original's pull requests do not read", tail: copyOf, original: "t1", pulls: `{"message":"Server Error"}`, refused: "cannot read the pull requests of " + reSignedOriginal},
}

const (
	reSignedOriginal = "feedfacefeedfacefeedfacefeedfacefeedface"
	copyOf           = "Original-Commit: " + reSignedOriginal
	verifiedCommit   = `{"verified":true}`
)

// pullInto lists one pull request into base, as the API does, merged at
// merged or still open.
func pullInto(base, merged string) string {
	at := "null"
	if merged != "" {
		at = `"` + merged + `"`
	}
	return `[{"number":4440,"merged_at":` + at + `,"base":{"ref":"` + base + `"}}]`
}

// TestVerifyReleaseCLIPinsTheCommitAReSignedCopyNames: a release commit
// rewritten to carry another signature keeps its binaries' signatures, which
// name the commit they were built from. The verifier pins that one, and only
// for a true copy.
func TestVerifyReleaseCLIPinsTheCommitAReSignedCopyNames(t *testing.T) {
	const tag = "v7.57.2"
	for _, tc := range reSignedCases {
		t.Run(tc.name, func(t *testing.T) {
			s := newCLIVerifyStandIns(t, t.TempDir())
			s.lightweightTag(t, tag, releaseCLITestCommit)
			s.releaseOf(t, tag, releaseCLITestCommit)
			subject := "chore: release " + tag
			s.copyAnswer(t, releaseCLITestCommit, "t1", cmp.Or(tc.verification, verifiedCommit), subject+"\n\n[skip ci]\n\n"+tc.tail+"\n")
			if tc.original != "" {
				s.copyAnswer(t, reSignedOriginal, tc.original, verifiedCommit, cmp.Or(tc.subject, subject)+"\n\n[skip ci]")
				s.pullsAnswer(t, reSignedOriginal, cmp.Or(tc.pulls, "[]"))
			}
			dir := t.TempDir()
			sum := releaseArtefact(t, dir, "iterion-linux-arm64")
			stdout, stderr, code := runVerifyReleaseCLI(t, s.env(t), tag, dir, "iterion-linux-arm64")
			calls := s.calls(t)
			if tc.refused != "" {
				if code != 1 || stdout != "" || len(calls) != 0 || !strings.Contains(stderr, tc.refused) || !strings.Contains(stderr, "cannot tell which commit") {
					t.Fatalf("want a refusal saying %q before cosign, got exit %d, stdout %q, cosign %q\n%s", tc.refused, code, stdout, calls, stderr)
				}
				return
			}
			if code != 0 || stdout != sum+"  iterion-linux-arm64\n" || len(calls) != 1 {
				t.Fatalf("want the release verified, got exit %d, stdout %q, cosign %q\n%s", code, stdout, calls, stderr)
			}
			want := map[string]string{"copy": releaseCLITestCommit, "original": reSignedOriginal}[tc.signed]
			s.checkVerifyBlob(t, calls[0], "iterion-linux-arm64", tag, want)
		})
	}
}

// releaseLinesShipped is the release_lines line both verifiers ship.
const releaseLinesShipped = "readonly -a release_lines=()"

// scriptListingLine is a copy of script whose release_lines lists line — the
// one line a pull request that opens a maintenance line changes — in a
// directory of its own.
func scriptListingLine(t *testing.T, script, line string) string {
	t.Helper()
	src := string(mustRead(t, script))
	if strings.Count(src, releaseLinesShipped) != 1 {
		t.Fatalf("%s does not ship %q exactly once", script, releaseLinesShipped)
	}
	copyPath := filepath.Join(t.TempDir(), filepath.Base(script))
	mustWriteFile(t, copyPath, strings.Replace(src, releaseLinesShipped, "readonly -a release_lines=("+line+")", 1))
	return copyPath
}
