package ciguard

import (
	"cmp"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/testfs"
)

// verifyReleaseImageScript is the script docs/cloud-deployment.md tells the
// operator to run before pinning a release image.
const verifyReleaseImageScript = "../../scripts/ci/verify-release-image.sh"

// fakeVerifyGh answers the script's gh calls from the environment and logs
// each call, one per line, in GH_LOG:
//   - `auth status` is answered only as `auth status --hostname github.com
//     --active`, and every API call only with `--hostname github.com`: any
//     other form exits 98, since gh would read another host's token;
//   - `auth status` fails when GH_UNAUTH is set, and so does every API
//     call then, with gh's exit 4; when GH_OLD is set it refuses --active
//     as a gh before 2.57 does;
//   - the tag ref answers GH_REF (`<type> <sha>`), or a 502 when GH_REF is
//     `error`; a tag object answers `commit $GH_COMMIT`;
//   - the release line, as API-shaped JSON run through the call's --jq
//     program: comparing with main answers the status GH_MAIN (default
//     `behind`, main carries the commit), with a release/vX line GH_LINE or
//     a 404 when it is unset; the commit has one parent and the subject
//     GH_SUBJECT (default the release flow's `chore: release v9.9.9`), the
//     last line GH_TAIL when set, the tree t1 and the verification
//     GH_VERIFICATION (default verified); its pull requests are GH_PULLS
//     (default none); the commit GH_ORIGINAL names has the tree
//     GH_ORIGINAL_TREE, the subject GH_ORIGINAL_SUBJECT and the pull requests
//     GH_ORIGINAL_PULLS, or is a 422 without a tree;
//     package.json carries GH_VERSION (default 9.9.9, the tests' tag);
//   - _build-image.yml answers the base64 text of GH_CONTENTS_FILE, whatever
//     the ref (an empty ref reads the default branch, as GitHub's does);
//     GH_CONTENTS `missing` answers a Not Found 404, `badref` a 404 for a
//     ref with no commit, `error` a 403 rate limit, and `null` the text
//     `null`, as --jq prints a null field.
const fakeVerifyGh = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_LOG"
if [ "$1 $2" = "auth status" ]; then
  if [ "$*" != "auth status --hostname github.com --active" ]; then
    echo "fake gh: auth status not pinned to github.com's active account: $*" >&2
    exit 98
  fi
  if [ -n "${GH_OLD:-}" ]; then
    echo "unknown flag: --active" >&2
    exit 1
  fi
  [ -z "${GH_UNAUTH:-}" ] && exit 0
  echo "You are not logged into any GitHub hosts. To log in, run: gh auth login" >&2
  exit 1
fi
case " $* " in
  *" --hostname github.com "*) ;;
  *) echo "fake gh: API call without --hostname github.com: $*" >&2; exit 98 ;;
esac
if [ -n "${GH_UNAUTH:-}" ]; then
  echo "To get started with GitHub CLI, please run:  gh auth login" >&2
  exit 4
fi
case "$2" in
  */git/ref/tags/*)
    if [ "$GH_REF" = error ]; then echo "gh: Server Error (HTTP 502)" >&2; exit 1; fi
    echo "$GH_REF" ;;
  */git/tags/*) echo "commit $GH_COMMIT" ;;
  /repos/iterion-cloud/iterion/compare/refs/heads/main...*)
    jq -n --arg s "${GH_MAIN:-behind}" '{status: $s}' | jq -r "$6" ;;
  /repos/iterion-cloud/iterion/compare/refs/heads/release/*)
    [ -n "${GH_LINE:-}" ] || { echo "gh: Not Found (HTTP 404)" >&2; exit 1; }
    jq -n --arg s "$GH_LINE" '{status: $s}' | jq -r "$6" ;;
  "/repos/iterion-cloud/iterion/commits/${GH_ORIGINAL:-none}/pulls?per_page=100")
    printf '%s\n' "${GH_ORIGINAL_PULLS:-[]}" | jq -r "$6" ;;
  "/repos/iterion-cloud/iterion/commits/"*"/pulls?per_page=100")
    printf '%s\n' "${GH_PULLS:-[]}" | jq -r "$6" ;;
  "/repos/iterion-cloud/iterion/commits/${GH_ORIGINAL:-none}")
    [ -n "${GH_ORIGINAL_TREE:-}" ] || { echo "gh: No commit found for SHA (HTTP 422)" >&2; exit 1; }
    jq -n --arg m "${GH_ORIGINAL_SUBJECT:-chore: release v9.9.9}" --arg t "$GH_ORIGINAL_TREE" '{commit: {message: ($m + "\n\n[skip ci]"), tree: {sha: $t}, verification: {verified: true}}}' | jq -r "$6" ;;
  /repos/iterion-cloud/iterion/commits/*)
    v="${GH_VERIFICATION:-}"; [ -n "$v" ] || v='{"verified":true}'
    jq -n --arg m "${GH_SUBJECT:-chore: release v9.9.9}" --arg tail "${GH_TAIL:-}" --argjson v "$v" \
      '{parents: [{sha: "p"}], commit: {message: ($m + "\n\n[skip ci]" + (if $tail == "" then "" else "\n\n" + $tail + "\n" end)), tree: {sha: "t1"}, verification: $v}}' | jq -r "$6" ;;
  "/repos/iterion-cloud/iterion/contents/package.json?ref="*)
    jq -n --arg v "${GH_VERSION:-9.9.9}" '{content: ({name: "iterion", version: $v} | tojson | @base64), encoding: "base64"}' | jq -r "$6" ;;
  "/repos/iterion-cloud/iterion/contents/.github/workflows/_build-image.yml?ref="*)
    case "${GH_CONTENTS:-}" in
      missing) echo "gh: Not Found (HTTP 404)" >&2; exit 1 ;;
      badref) echo "gh: No commit found for the ref 0123456789abcdef0123456789abcdef01234567 (HTTP 404)" >&2; exit 1 ;;
      error) echo "gh: API rate limit exceeded for 203.0.113.7. (HTTP 403)" >&2; exit 1 ;;
      null) echo null; exit 0 ;;
    esac
    cat "$GH_CONTENTS_FILE" ;;
  *) echo "fake gh: unexpected call $*" >&2; exit 99 ;;
esac
`

// fakeVerifyBase64 decodes with the real base64, or, when BASE64_FAIL is
// set, prints the start of a decoding and fails as base64 does on a bad
// byte, or, when BASE64_LAX is set, skips every byte outside the alphabet
// and decodes the rest, as BusyBox's base64 -d does.
const fakeVerifyBase64 = `#!/bin/sh
if [ -n "${BASE64_FAIL:-}" ]; then
  printf 'name: build\n'
  echo "base64: invalid input" >&2
  exit 1
fi
if [ -n "${BASE64_LAX:-}" ]; then
  tr -cd 'A-Za-z0-9+/=\n' | "$REAL_BASE64" "$@"
  exit
fi
exec "$REAL_BASE64" "$@"
`

// fakeVerifyDocker logs its arguments in DOCKER_LOG and resolves the first
// reference it is asked for to DOCKER_DIGEST, every later one to
// DOCKER_DIGEST_AGAIN: the registry moved the tag, so a script that
// resolves twice prints a digest it never verified.
const fakeVerifyDocker = `#!/bin/sh
if [ -s "$DOCKER_LOG" ]; then
  printf '%s\n' "$*" >> "$DOCKER_LOG"
  echo "$DOCKER_DIGEST_AGAIN"
  exit 0
fi
printf '%s\n' "$*" >> "$DOCKER_LOG"
echo "$DOCKER_DIGEST"
`

// fakeVerifyCosign logs every call in COSIGN_LOG as fakeVerdictCosign does
// and verifies, or, when COSIGN_FAIL is set, fails as cosign does on a
// digest with no matching signature: nothing on stdout, exit 1. The script
// runs cosign under ` + "`env -i`" + `, so both come from cosign.ctl beside
// the fake, which also records on one line of ../cosign.env the names its
// environment carried, its HOME and its working directory.
const fakeVerifyCosign = `#!/bin/sh
COSIGN_FAIL=
. "${0%/*}/cosign.ctl"
printf 'home=%s pwd=%s https_proxy=%s names=%s\n' "${HOME-unset}" "$(pwd -P)" "${HTTPS_PROXY-unset}" "$(env | sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' | sort | tr '\n' ',')" >> "${0%/*}/../cosign.env"
mkdir -p "$HOME/.sigstore/root" && printf '{}' > "$HOME/.sigstore/root/trusted_root.json"
for a in "$@"; do printf '%s\n' "$a"; done >> "$COSIGN_LOG"
printf '%s\n' '` + cosignCallEnd + `' >> "$COSIGN_LOG"
if [ -n "${COSIGN_FAIL:-}" ]; then
  echo "Error: no matching signatures: none of the expected identities matched what was in the certificate" >&2
  exit 1
fi
echo '[{"critical":{}}]'
`

// verifyRun is one run of the script: its exit code, stdout, stderr and
// the cosign calls it made.
type verifyRun struct {
	code           int
	stdout, stderr string
	cosign         [][]string
	gh             string
	docker         []string
	// cosignEnv is the fake cosign's record of its environment, one line per
	// call.
	cosignEnv string
}

// runVerifyReleaseImage runs the script with args over the fakes, env
// setting their answers.
func runVerifyReleaseImage(t *testing.T, env map[string]string, args ...string) verifyRun {
	t.Helper()
	return runVerifyScript(t, verifyReleaseImageScript, env, args...)
}

// runVerifyScript runs script, the verify script or a copy of it, as
// runVerifyReleaseImage does.
func runVerifyScript(t *testing.T, script string, env map[string]string, args ...string) verifyRun {
	t.Helper()
	realBase64, err := exec.LookPath("base64")
	if err != nil {
		t.Fatalf("base64: %v", err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"gh": fakeVerifyGh, "base64": fakeVerifyBase64, "docker": fakeVerifyDocker, "cosign": fakeVerifyCosign} {
		testfs.WriteExecutable(t, filepath.Join(bin, name), []byte(body))
	}
	cosignLog := filepath.Join(dir, "cosign.log")
	ghLog := filepath.Join(dir, "gh.log")
	dockerLog := filepath.Join(dir, "docker.log")
	cmd := exec.Command("bash", append([]string{"--noprofile", "--norc", script}, args...)...)
	cmd.Env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
		"LC_ALL=C",
		"REAL_BASE64=" + realBase64,
		"GH_LOG=" + ghLog,
		"DOCKER_LOG=" + dockerLog,
	}
	ctl := "COSIGN_LOG='" + cosignLog + "'\n"
	for k, v := range env {
		if k == "COSIGN_FAIL" {
			ctl += k + "='" + v + "'\n"
			continue
		}
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	testfs.WriteExecutable(t, filepath.Join(bin, "cosign.ctl"), []byte(ctl))
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	r := verifyRun{}
	if err := cmd.Run(); err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run %s: %v", script, err)
		}
		r.code = exit.ExitCode()
	}
	r.stdout, r.stderr = stdout.String(), stderr.String()
	r.cosign = readCosignCalls(t, cosignLog)
	if raw, err := os.ReadFile(ghLog); err == nil {
		r.gh = string(raw)
	}
	if raw, err := os.ReadFile(dockerLog); err == nil {
		r.docker = strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "cosign.env")); err == nil {
		r.cosignEnv = string(raw)
	}
	return r
}

// buildFileAnswer writes body as the contents API's base64 field, wrapped
// at 60 columns as GitHub wraps it, and returns its path.
func buildFileAnswer(t *testing.T, body string) string {
	t.Helper()
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	var wrapped strings.Builder
	for len(enc) > 60 {
		wrapped.WriteString(enc[:60] + "\n")
		enc = enc[60:]
	}
	wrapped.WriteString(enc)
	path := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(path, []byte(wrapped.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// verifyScriptBackReference is a back-reference in the script's code: POSIX
// ERE has none, and only glibc's regcomp reads one, so on musl or macOS a
// `\2` is a literal 2 and the signer's call line never matches.
var verifyScriptBackReference = regexp.MustCompile(`\\[1-9]`)

// preSignerBuildFixture is _build-image.yml as released in v7.56.3, the last
// form before the signer: a workflow that never names _sign-image.
const preSignerBuildFixture = "testdata/release_image_verify/build-image-v7.56.3.txt"

// TestTheReleaseImageVerifyScriptDecidesFromTheTagsTree runs
// scripts/ci/verify-release-image.sh over fake gh, docker, cosign and
// base64. A tag whose _build-image.yml calls the signer (this tree's, read
// through an annotated tag, or its call quoted either way) is verified under
// the signer's identity alone. The _build-image.yml identity needs positive
// evidence: a workflow with a top-level `jobs:` key that never names
// _sign-image and runs `cosign sign ` itself (v7.56.3's file). A file that
// names the signer without a call the script reads, calls it in a form YAML
// decodes but the script does not read (`\x5f`) without signing itself, has
// no `jobs:` key, or whose content is `null` or not base64 (also under a
// base64 that skips bytes outside the alphabet, as BusyBox's does) is
// refused. Each verify is one cosign call whose arguments are
// exactly the digest the registry served, the identity and the issuer,
// repository, commit and tag-ref pins (cosignVerifyArgFindings); the
// registry is asked once, and the script prints that digest alone on stdout.
// A cosign that refuses is one call and a refusal. A missing
// _build-image.yml, any other 404, an unauthenticated gh, an API error, a
// base64 error, an empty commit, a malformed digest, tag or package are each
// refused before any cosign call: no failed read is taken as an answer. An
// unauthenticated or older gh is refused with what `gh auth status` said.
// Every gh call names github.com, auth status its active account. The
// script's code holds no regex back-reference, and checks its regex engine
// at startup.
//
// Mutations seen red (scripts/ci/verify-release-image.sh): `set -euo
// pipefail` without pipefail; the decision taken on the exit status of
// `printf … | base64 -d | grep -q _sign-image.yml`; the commit's sha check
// dropped; the `uses:` match replaced by `grep -q '_sign-image.yml'`; the
// `\2` back-reference put back; the mention refusal dropped; the jobs:
// refusal dropped; the `null` check dropped; `|| echo warning` in place of
// the die after cosign verify; a second imagetools inspect after the verify,
// its digest printed; `--hostname github.com` dropped from an API call;
// `--active` dropped; the 404 branch matching any `HTTP 404`; the
// self-signing requirement dropped; the self-signing match reading a
// commented line; the base64 alphabet check dropped; `auth status`'s stderr
// sent to /dev/null.
func TestTheReleaseImageVerifyScriptDecidesFromTheTagsTree(t *testing.T) {
	script := string(mustRead(t, verifyReleaseImageScript))
	code := exactCode(script)
	if len(code) == 0 || code[0] != "set -euo pipefail" {
		t.Errorf("%s does not start with `set -euo pipefail`: a failed read in a pipeline would be taken as an answer", verifyReleaseImageScript)
	}
	for _, line := range code {
		if m := verifyScriptBackReference.FindString(line); m != "" {
			t.Errorf("%s holds the back-reference %s: only glibc reads one, and on musl or macOS a call of the signer would not match (%q)", verifyReleaseImageScript, m, line)
		}
	}

	const (
		tag    = "v9.9.9"
		commit = "0123456789abcdef0123456789abcdef01234567"
		object = "fedcba9876543210fedcba9876543210fedcba98"
	)
	digest := "sha256:" + strings.Repeat("ab", 32)
	workflows := "https://github.com/iterion-cloud/iterion/.github/workflows/"
	signerBuild := string(mustRead(t, filepath.Join(workflowDir, "_build-image.yml")))
	callLine := "    uses: ./.github/workflows/_sign-image.yml\n"
	if !strings.Contains(signerBuild, callLine) {
		t.Fatalf("_build-image.yml has no line %q: the fixture of a tag that calls the signer is this tree's file", callLine)
	}
	quoted := func(q string) string {
		return strings.Replace(signerBuild, callLine, "    uses: "+q+"./.github/workflows/_sign-image.yml"+q+" # the signer\n", 1)
	}
	callGone := strings.Replace(signerBuild, callLine, "    uses: ./.github/workflows/_promote.yml\n", 1)
	preSigner := string(mustRead(t, preSignerBuildFixture))
	if strings.Contains(preSigner, "_sign-image") || !strings.Contains(preSigner, "\njobs:\n") {
		t.Fatalf("%s is not a pre-signer workflow (no _sign-image, a top-level jobs: key)", preSignerBuildFixture)
	}
	commentOnly := "name: build\n# the sign job calls ./.github/workflows/_sign-image.yml\n" +
		"jobs:\n  merge:\n    runs-on: ubuntu-latest\n    # uses: ./.github/workflows/_sign-image.yml\n" +
		"    steps:\n      - run: echo 'uses: ./.github/workflows/_sign-image.yml'\n"
	mismatched := strings.Replace(signerBuild, callLine, "    uses: './.github/workflows/_sign-image.yml\"\n", 1)
	noJobs := strings.Replace(preSigner, "\njobs:\n", "\n  jobs:\n", 1)
	// escaped calls the signer through a path YAML decodes (`\x5f` is `_` in
	// a double-quoted scalar) and never spells _sign-image: this tree's file,
	// which does not sign itself.
	escaped := strings.ReplaceAll(strings.Replace(signerBuild, callLine, `    uses: "./.github/workflows/\x5fsign-image.yml"`+"\n", 1), "_sign-image", `\x5fsign-image`)
	if strings.Contains(escaped, "_sign-image") || strings.Contains(escaped, "cosign sign ") || !strings.Contains(escaped, "\njobs:\n") {
		t.Fatalf("the escaped fixture spells _sign-image, runs cosign sign, or has no top-level jobs: key")
	}
	commentedSign := escaped + "# cosign sign --yes \"${IMAGE_REF}@${DIGEST}\"\n"
	// laxBase64 is v7.56.3's file in base64 with a byte outside the
	// alphabet on every line: a base64 that skips it decodes the file.
	laxLines := strings.Split(string(mustRead(t, buildFileAnswer(t, preSigner))), "\n")
	for i := range laxLines {
		laxLines[i] = "!" + laxLines[i]
	}
	laxBase64 := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(laxBase64, []byte(strings.Join(laxLines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}

	ok := func(body string) map[string]string {
		return map[string]string{
			"GH_REF":              "commit " + commit,
			"GH_COMMIT":           commit,
			"GH_CONTENTS_FILE":    buildFileAnswer(t, body),
			"DOCKER_DIGEST":       digest,
			"DOCKER_DIGEST_AGAIN": "sha256:" + strings.Repeat("cd", 32),
		}
	}
	with := func(env map[string]string, kv ...string) map[string]string {
		for i := 0; i < len(kv); i += 2 {
			env[kv[i]] = kv[i+1]
		}
		return env
	}
	notBase64 := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(notBase64, []byte("bmFtZTogYnVpbGQK!!!\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		env      map[string]string
		args     []string
		identity string // the one identity verified; empty: refused
		stderr   string
		cosign   int // cosign calls of a refusal
	}{
		{name: "a tag that calls the signer, annotated", env: with(ok(signerBuild), "GH_REF", "tag "+object), identity: "_sign-image.yml"},
		{name: "a call of the signer double-quoted", env: ok(quoted(`"`)), identity: "_sign-image.yml"},
		{name: "a call of the signer single-quoted", env: ok(quoted(`'`)), identity: "_sign-image.yml"},
		{name: "a tag that predates the signer (v7.56.3)", env: ok(preSigner), identity: "_build-image.yml"},
		{name: "a signer named but its call gone", env: ok(callGone), stderr: "names _sign-image without a uses: line this script reads as a call"},
		{name: "a mention of the signer outside a uses line", env: ok(commentOnly), stderr: "names _sign-image without a uses: line this script reads as a call"},
		{name: "a call of the signer with mismatched quotes", env: ok(mismatched), stderr: "names _sign-image without a uses: line this script reads as a call"},
		{name: "a file without a top-level jobs key", env: ok(noJobs), stderr: "has no top-level jobs: key"},
		{name: "an escaped call of the signer, the build not signing itself", env: ok(escaped), stderr: "neither calls the signer in a uses: line this script reads nor signs its images itself"},
		{name: "a cosign sign in a comment only", env: ok(commentedSign), stderr: "neither calls the signer in a uses: line this script reads nor signs its images itself"},
		{name: "a content outside the base64 alphabet, under a lenient base64", env: with(ok(signerBuild), "GH_CONTENTS_FILE", laxBase64, "BASE64_LAX", "1"), stderr: "outside the base64 alphabet"},
		{name: "a null content", env: with(ok(signerBuild), "GH_CONTENTS", "null"), stderr: "the API returned no content"},
		{name: "a content that is not base64", env: with(ok(signerBuild), "GH_CONTENTS_FILE", notBase64), stderr: "cannot decode"},
		{name: "a signature cosign refuses", env: with(ok(signerBuild), "COSIGN_FAIL", "1"), stderr: "carries no signature of " + workflows + "_sign-image.yml", cosign: 1},
		{name: "a tag without _build-image.yml", env: with(ok(signerBuild), "GH_CONTENTS", "missing"), stderr: "signed in image.yml, and this script does not verify those releases"},
		{name: "a 404 that is not a missing file", env: with(ok(signerBuild), "GH_CONTENTS", "badref"), stderr: "cannot read .github/workflows/_build-image.yml at v9.9.9"},
		{name: "an unauthenticated gh", env: with(ok(signerBuild), "GH_UNAUTH", "1"), stderr: "gh is not authenticated to github.com (You are not logged into any GitHub hosts"},
		{name: "a gh older than 2.57", env: with(ok(signerBuild), "GH_OLD", "1"), stderr: "(unknown flag: --active): run 'gh auth login' first; this script needs gh 2.57 or later"},
		{name: "an API error on the build file", env: with(ok(signerBuild), "GH_CONTENTS", "error"), stderr: "HTTP 403"},
		{name: "an API error on the tag", env: with(ok(signerBuild), "GH_REF", "error"), stderr: "cannot read the tag"},
		{name: "a base64 error", env: with(ok(signerBuild), "BASE64_FAIL", "1"), stderr: "cannot decode"},
		{name: "an empty commit", env: with(ok(signerBuild), "GH_REF", "commit "), stderr: "not a full sha"},
		{name: "a peel to no commit", env: with(ok(signerBuild), "GH_REF", "tree "+commit), stderr: "does not peel to a commit"},
		{name: "a malformed digest", env: with(ok(signerBuild), "DOCKER_DIGEST", "sha256:abc"), stderr: "not a sha256 digest"},
		{name: "a malformed tag", env: ok(signerBuild), args: []string{"v9.9.9-rc.1", "iterion"}, stderr: "is not a release tag"},
		{name: "a tag carrying a second word", env: ok(signerBuild), args: []string{"v9.9.9\nv1.0.0", "iterion"}, stderr: "is not a release tag"},
		{name: "a malformed package", env: ok(signerBuild), args: []string{tag, "iterion-sandbox-full-base"}, stderr: "is not a release package"},
		{name: "a package outside the namespace", env: ok(signerBuild), args: []string{tag, "../other/iterion"}, stderr: "is not a release package"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.args
			if args == nil {
				args = []string{tag, "iterion-runner-devbox"}
			}
			r := runVerifyReleaseImage(t, tc.env, args...)
			if strings.Contains(r.stderr, "fake gh:") {
				t.Errorf("the script made a gh call the fake refuses:\n%s", r.stderr)
			}
			if len(r.docker) > 1 {
				t.Errorf("the script resolved the tag %d times, want once: a second resolve can name a digest it never verified\n%q", len(r.docker), r.docker)
			}
			if tc.identity == "" {
				if r.code == 0 || len(r.cosign) != tc.cosign || r.stdout != "" || !strings.Contains(r.stderr, tc.stderr) {
					t.Fatalf("exit %d, %d cosign calls, stdout %q: want a refusal naming %q after %d cosign calls\nstderr:\n%s", r.code, len(r.cosign), r.stdout, tc.stderr, tc.cosign, r.stderr)
				}
				return
			}
			ref := "ghcr.io/iterion-cloud/iterion-runner-devbox@" + digest
			if r.code != 0 || r.stdout != ref+"\n" {
				t.Fatalf("exit %d, stdout %q: want 0 and exactly the verified %s\nstderr:\n%s", r.code, r.stdout, ref, r.stderr)
			}
			if len(r.docker) != 1 {
				t.Errorf("docker calls %q, want one imagetools inspect", r.docker)
			}
			if len(r.cosign) != 1 || len(r.cosign[0]) == 0 || r.cosign[0][0] != "verify" {
				t.Fatalf("cosign calls %q, want one cosign verify", r.cosign)
			}
			want := map[string]string{
				"--certificate-identity":                   workflows + tc.identity + "@refs/tags/" + tag,
				"--certificate-oidc-issuer":                "https://token.actions.githubusercontent.com",
				"--certificate-github-workflow-repository": "iterion-cloud/iterion",
				"--certificate-github-workflow-sha":        commit,
				"--certificate-github-workflow-ref":        "refs/tags/" + tag,
			}
			for _, f := range cosignVerifyArgFindings("the script's cosign call", r.cosign[0][1:], ref, want) {
				t.Error(f)
			}
			if !strings.Contains(r.gh, "contents/.github/workflows/_build-image.yml?ref="+commit) {
				t.Errorf("the script read _build-image.yml at another ref than the tag's commit %s:\n%s", commit, r.gh)
			}
		})
	}
}

// TestTheReleaseImageVerifyScriptChecksItsRegexEngine runs a copy of
// scripts/ci/verify-release-image.sh whose signer_call cannot match any
// line: the startup self-test refuses, naming the regex engine, before any
// gh, docker or cosign call, so a regex engine that cannot read the call is
// never taken as "no call".
//
// Mutation seen red (scripts/ci/verify-release-image.sh): the self-test's
// `|| die` on the signer's call forms replaced by `|| true`.
func TestTheReleaseImageVerifyScriptChecksItsRegexEngine(t *testing.T) {
	script := string(mustRead(t, verifyReleaseImageScript))
	def := regexp.MustCompile(`(?m)^readonly signer_call=.*$`)
	if n := len(def.FindAllString(script, -1)); n != 1 {
		t.Fatalf("%s defines signer_call on %d lines, want 1", verifyReleaseImageScript, n)
	}
	broken := def.ReplaceAllLiteralString(script, "readonly signer_call='^a line no call matches$'")
	copyPath := filepath.Join(t.TempDir(), "verify-release-image.sh")
	if err := os.WriteFile(copyPath, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	commit := "0123456789abcdef0123456789abcdef01234567"
	r := runVerifyScript(t, copyPath, map[string]string{
		"GH_REF":              "commit " + commit,
		"GH_COMMIT":           commit,
		"GH_CONTENTS_FILE":    buildFileAnswer(t, string(mustRead(t, filepath.Join(workflowDir, "_build-image.yml")))),
		"DOCKER_DIGEST":       "sha256:" + strings.Repeat("ab", 32),
		"DOCKER_DIGEST_AGAIN": "sha256:" + strings.Repeat("cd", 32),
	}, "v9.9.9", "iterion")
	if r.code != 1 || !strings.Contains(r.stderr, "regex engine") || r.stdout != "" {
		t.Fatalf("exit %d, stdout %q: want 1 and a refusal naming the regex engine\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	if r.gh != "" || len(r.docker) != 0 || len(r.cosign) != 0 {
		t.Errorf("the script ran gh %q, docker %q, cosign %q before its self-test refused: want no call", r.gh, r.docker, r.cosign)
	}
}

// imageTestProxy is a proxy with credentials, which must reach cosign.
const imageTestProxy = "http://user:proxy-password@proxy.invalid:3128"

// imageVerifyOKEnv answers as a release whose tag's _build-image.yml (this
// tree's file) calls the signer and whose image cosign verifies.
func imageVerifyOKEnv(t *testing.T) map[string]string {
	t.Helper()
	commit := "0123456789abcdef0123456789abcdef01234567"
	return map[string]string{
		"GH_REF":              "commit " + commit,
		"GH_COMMIT":           commit,
		"GH_CONTENTS_FILE":    buildFileAnswer(t, string(mustRead(t, filepath.Join(workflowDir, "_build-image.yml")))),
		"DOCKER_DIGEST":       "sha256:" + strings.Repeat("ab", 32),
		"DOCKER_DIGEST_AGAIN": "sha256:" + strings.Repeat("cd", 32),
	}
}

// A variable cosign would read as a flag or a root stops the script before
// cosign runs, as it stops verify-release-cli.sh.
func TestTheReleaseImageVerifyScriptRefusesWhatCosignWouldRead(t *testing.T) {
	for _, name := range cosignReadsFromTheEnvironment {
		t.Run(name, func(t *testing.T) {
			env := imageVerifyOKEnv(t)
			env[name] = "/elsewhere/root"
			r := runVerifyReleaseImage(t, env, "v9.9.9", "iterion")
			if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, name+" is set") {
				t.Errorf("exit %d, stdout %q, want 1, nothing printed and %s named\nstderr: %s", r.code, r.stdout, name, r.stderr)
			}
			if len(r.cosign) != 0 {
				t.Errorf("cosign ran under %s: %q", name, r.cosign)
			}
		})
	}
}

// cosign runs on an environment of its own: nothing of the caller's but PATH
// and the proxy variables, a HOME of its own, the private directory as its
// working directory, which is gone afterwards. A job variable, a token, a TLS
// root and a Go setting never reach it.
func TestTheReleaseImageVerifyScriptRunsCosignOnItsOwnEnvironment(t *testing.T) {
	env := imageVerifyOKEnv(t)
	for k, v := range map[string]string{"CANARY_JOB_VAR": "1", "GH_TOKEN": "a-token-for-this-test", "HTTPS_PROXY": imageTestProxy, "SSL_CERT_FILE": "/elsewhere/bundle.pem", "SSL_CERT_DIR": "/elsewhere/certs", "GODEBUG": "x509sha1=1"} {
		env[k] = v
	}
	r := runVerifyReleaseImage(t, env, "v9.9.9", "iterion")
	if r.code != 0 || r.stdout != "ghcr.io/iterion-cloud/iterion@sha256:"+strings.Repeat("ab", 32)+"\n" {
		t.Fatalf("exit %d, stdout %q, want 0 and the verified digest\nstderr: %s", r.code, r.stdout, r.stderr)
	}
	fields := map[string]string{}
	for _, f := range strings.Fields(strings.TrimSpace(r.cosignEnv)) {
		k, v, _ := strings.Cut(f, "=")
		fields[k] = v
	}
	if fields["names"] == "" {
		t.Fatalf("the fake cosign recorded no environment: %q", r.cosignEnv)
	}
	for _, name := range strings.Split(strings.TrimSuffix(fields["names"], ","), ",") {
		if !cosignEnvironment[name] && !bashAdded[name] {
			t.Errorf("cosign's environment carried %s: only PATH, its HOME and the proxy variables may reach it (%v)", name, fields)
		}
	}
	if fields["https_proxy"] != imageTestProxy || fields["home"] != "home" || !strings.Contains(fields["pwd"], "/verify-release-image.") {
		t.Errorf("cosign ran in %q with HOME %q and HTTPS_PROXY %q, want the private directory, its own HOME and the caller's proxy", fields["pwd"], fields["home"], fields["https_proxy"])
	}
	if _, err := os.Stat(fields["pwd"]); !os.IsNotExist(err) {
		t.Errorf("the private directory %s is still there (%v)", fields["pwd"], err)
	}
}

// The image verifier takes a tag only on its version's release commit on a
// release line, as the CLI verifier does (the rule both carry): a tag on a
// commit no line carries, on a branch merely named like a line, on a commit
// that is not the release flow's or on an older tree of main is refused
// before cosign runs; a tag on a listed maintenance line verifies.
func TestTheReleaseImageVerifyScriptTakesATagOnlyOnItsReleaseLine(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lines   string // the release_lines the script runs with; empty: as shipped
		extra   map[string]string
		refused string // empty: verified
	}{
		{"on main", "", nil, ""},
		{"on a listed maintenance line", "release/v9", map[string]string{"GH_MAIN": "diverged", "GH_LINE": "behind"}, ""},
		{"on a branch merely named like a line", "", map[string]string{"GH_MAIN": "diverged", "GH_LINE": "behind"}, "which no release line carries (lines: main)"},
		{"on no line", "", map[string]string{"GH_MAIN": "ahead"}, "which no release line carries"},
		{"a commit of main that is not the release commit", "", map[string]string{"GH_SUBJECT": "feat: after the release"}, "is not the release commit of v9.9.9"},
		{"a release-shaped commit a merged pull request brought", "", map[string]string{"GH_PULLS": `[{"number":2,"merged_at":null},{"number":1,"merged_at":"2026-12-16T21:30:00Z"}]`}, "which a merged pull request brought (1)"},
		{"an older tree of main", "", map[string]string{"GH_VERSION": "9.0.0"}, "carries version '9.0.0', not 9.9.9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := imageVerifyOKEnv(t)
			for k, v := range tc.extra {
				env[k] = v
			}
			script := verifyReleaseImageScript
			if tc.lines != "" {
				script = scriptListingLine(t, verifyReleaseImageScript, tc.lines)
			}
			r := runVerifyScript(t, script, env, "v9.9.9", "iterion")
			if tc.refused == "" {
				if r.code != 0 || len(r.cosign) != 1 {
					t.Fatalf("want the image verified, got exit %d, cosign %q\nstderr:\n%s", r.code, r.cosign, r.stderr)
				}
				// The rule reads the commit the tag peels to, not another:
				// the fake answers any commit alike, so the calls are read.
				commit := env["GH_COMMIT"]
				for _, read := range []string{"compare/refs/heads/main..." + commit + " ", "/commits/" + commit + " ", "/commits/" + commit + "/pulls?per_page=100 ", "package.json?ref=" + commit + " "} {
					if !strings.Contains(r.gh, read) {
						t.Errorf("gh never read %q: the rule judged another commit than the tag's\n%s", read, r.gh)
					}
				}
				return
			}
			if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, tc.refused) || !strings.Contains(r.stderr, "is not a release of iterion-cloud/iterion") {
				t.Fatalf("exit %d, stdout %q: want 1 and a refusal saying %q\nstderr:\n%s", r.code, r.stdout, tc.refused, r.stderr)
			}
			if len(r.cosign) != 0 {
				t.Errorf("cosign ran on a tag that is not a release: %q", r.cosign)
			}
		})
	}
}

// TestTheReleaseImageVerifyScriptPinsTheCommitAReSignedCopyNames: as the CLI
// verifier does (reSignedCases), for the image's certificate.
func TestTheReleaseImageVerifyScriptPinsTheCommitAReSignedCopyNames(t *testing.T) {
	for _, tc := range reSignedCases {
		t.Run(tc.name, func(t *testing.T) {
			env := imageVerifyOKEnv(t)
			env["GH_TAIL"], env["GH_VERIFICATION"] = tc.tail, cmp.Or(tc.verification, verifiedCommit)
			env["GH_ORIGINAL"], env["GH_ORIGINAL_TREE"], env["GH_ORIGINAL_SUBJECT"], env["GH_ORIGINAL_PULLS"] = reSignedOriginal, tc.original, tc.subject, tc.pulls
			r := runVerifyReleaseImage(t, env, "v9.9.9", "iterion")
			if tc.refused != "" {
				if r.code != 1 || r.stdout != "" || len(r.cosign) != 0 || !strings.Contains(r.stderr, tc.refused) || !strings.Contains(r.stderr, "cannot tell which commit") {
					t.Fatalf("want a refusal saying %q before cosign, got exit %d, stdout %q, cosign %q\n%s", tc.refused, r.code, r.stdout, r.cosign, r.stderr)
				}
				return
			}
			if r.code != 0 || len(r.cosign) != 1 {
				t.Fatalf("want the image verified, got exit %d, cosign %q\n%s", r.code, r.cosign, r.stderr)
			}
			want := map[string]string{"copy": env["GH_COMMIT"], "original": reSignedOriginal}[tc.signed]
			if i := slices.Index(r.cosign[0], "--certificate-github-workflow-sha"); i < 0 || r.cosign[0][i+1] != want {
				t.Errorf("cosign pins %q, want the workflow sha %s", r.cosign[0], want)
			}
		})
	}
}

// Both verifiers carry the release line rule, byte for byte: the rule is the
// one thing they must agree on, and a copy that drifts would make the tap and
// the image runbook disagree about what a release is.
func TestTheReleaseVerifiersCarryTheSameReleaseLineRule(t *testing.T) {
	const start, end = "# --- release line rule:", "# --- end of the release line rule ---"
	var rules []string
	for _, script := range []string{verifyReleaseCLIScript, verifyReleaseImageScript} {
		src := string(mustRead(t, script))
		if strings.Count(src, start) != 1 || strings.Count(src, end) != 1 {
			t.Fatalf("%s carries %d rule starts and %d ends, want one each", script, strings.Count(src, start), strings.Count(src, end))
		}
		rule := src[strings.Index(src, start) : strings.Index(src, end)+len(end)]
		if !strings.Contains(rule, releaseLinesShipped) {
			t.Errorf("%s's rule does not ship %q: a line enters it by a reviewed change, never by default", script, releaseLinesShipped)
		}
		rules = append(rules, rule)
	}
	if rules[0] != rules[1] {
		t.Errorf("the release line rules of %s and %s differ: keep them byte for byte", verifyReleaseCLIScript, verifyReleaseImageScript)
	}
}
