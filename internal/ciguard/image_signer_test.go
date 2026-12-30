package ciguard

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/iterion-cloud/iterion/internal/testfs"
)

// ADR-188 tranche 0 for the images (T0.1, T0.3): one workflow signs an
// image, `_sign-image.yml`, and an image reaches its final tags only once
// that workflow has signed, verified and promoted the candidate digest.
// These tests hold the signer step for step, run its shell over fixture
// registries, and hold every workflow around it to that route
// (docs/agents/workflow/release-images.md).

const (
	signImageWorkflow = "_sign-image.yml"
	// sigstoreQualification signs a scratch blob of its own run, under its own
	// identity, which every release verifier refuses (#4361, S1a).
	sigstoreQualification = "sigstore-qualification.yml"
	qualifyImageWorkflow  = "_qualify-image.yml"
	qualificationWorkflow = "release-qualification.yml"
	// signerIdentityLine is how every verifier in a workflow spells the
	// signer's certificate identity: the run's repository and ref.
	signerIdentityLine = `identity="https://github.com/${GITHUB_REPOSITORY}/.github/workflows/_sign-image.yml@${GITHUB_REF}"`
	// qualificationPackage is the one package the qualification pushes to.
	qualificationPackage = "iterion-qualification"
)

// The signer's run steps, byte for byte. A change to one is a change to
// what signs every released image: it lands here and in the workflow alike.
const (
	// signerGateRun is the first step of every job of the signer: the run's
	// repository is this one, by name and by id (the id survives a rename
	// and refuses a name squatter). Defence in depth: the repository pin of
	// every verifier is what stops a foreign caller's signature.
	signerGateRun = `set -euo pipefail
[[ $GITHUB_REPOSITORY == iterion-cloud/iterion && $GITHUB_REPOSITORY_ID == 1187131318 ]] || { echo "::error::this workflow runs for iterion-cloud/iterion (id 1187131318) only, not for ${GITHUB_REPOSITORY} (id ${GITHUB_REPOSITORY_ID})"; exit 1; }
`
	// qualifyGateRun is the first step of every step job of the
	// qualification leg: the signer's gate, and no v* tag, where the scratch
	// image would be signed under a release's identity and commit.
	qualifyGateRun = signerGateRun + `[[ $GITHUB_REF != refs/tags/v* ]] || { echo "::error::the qualification does not run at ${GITHUB_REF}: at a v* tag it would sign iterion-qualification under a release's identity and commit"; exit 1; }
`
	signerCheckRun = `set -euo pipefail
owner="$(printf '%s' "$GITHUB_REPOSITORY_OWNER" | tr '[:upper:]' '[:lower:]')"
image_re="^ghcr\\.io/${owner}/[a-z0-9]+([._-][a-z0-9]+)*\$"
[[ $IMAGE =~ $image_re ]] || { echo "::error::image '${IMAGE}' is no package of ghcr.io/${owner}"; exit 1; }
[[ $DIGEST =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "::error::candidate digest '${DIGEST}' is not a full sha256 digest"; exit 1; }
[[ $COMMIT =~ ^[0-9a-f]{40}$ ]] || { echo "::error::commit '${COMMIT}' is not a full commit sha"; exit 1; }
count=0
while IFS= read -r ref; do
  [ -n "$ref" ] || continue
  case "$ref" in
    "${IMAGE}":*) ;;
    *) echo "::error::final reference '${ref}' is not a tag of ${IMAGE}"; exit 1 ;;
  esac
  tag="${ref#"${IMAGE}":}"
  [[ $tag =~ ^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$ ]] || { echo "::error::final reference '${ref}' has no valid tag"; exit 1; }
  [[ $tag != sha256-* ]] || { echo "::error::final reference '${ref}' is in cosign's sha256-* tag space"; exit 1; }
  count=$((count + 1))
done <<< "$TAGS"
[ "$count" -gt 0 ] || { echo "::error::no final tag to promote"; exit 1; }
raw="$RUNNER_TEMP/candidate-index.json"
docker buildx imagetools inspect --raw "${IMAGE}@${DIGEST}" > "$raw"
got="sha256:$(sha256sum "$raw" | cut -d' ' -f1)"
[ "$got" = "$DIGEST" ] || { echo "::error::the registry served ${got} for ${IMAGE}@${DIGEST}"; exit 1; }
jq -e '.mediaType == "application/vnd.oci.image.index.v1+json" or .mediaType == "application/vnd.docker.distribution.manifest.list.v2+json"' "$raw" > /dev/null || { echo "::error::${IMAGE}@${DIGEST} is not an image index"; exit 1; }
platforms="$(jq -r '[.manifests[] | select(.annotations["vnd.docker.reference.type"] != "attestation-manifest") | .platform | "\(.os)/\(.architecture)\(if (.variant // "") == "" or (.architecture == "arm64" and .variant == "v8") then "" else "/" + .variant end)"] | sort | join(" ")' "$raw")"
[ "$platforms" = "linux/amd64 linux/arm64" ] || { echo "::error::${IMAGE}@${DIGEST} holds platforms '${platforms}', want exactly 'linux/amd64 linux/arm64'"; exit 1; }
jq -e 'all(.manifests[] | select(.annotations["vnd.docker.reference.type"] == "attestation-manifest"); .platform.os == "unknown" and .platform.architecture == "unknown")' "$raw" > /dev/null || { echo "::error::${IMAGE}@${DIGEST} holds an attestation manifest that names a platform, want unknown/unknown"; exit 1; }
jq -e '[.manifests[] | select(.annotations["vnd.docker.reference.type"] != "attestation-manifest") | .digest] as $images | all(.manifests[] | select(.annotations["vnd.docker.reference.type"] == "attestation-manifest"); .annotations["vnd.docker.reference.digest"] as $d | any($images[]; . == $d))' "$raw" > /dev/null || { echo "::error::${IMAGE}@${DIGEST} holds an attestation manifest bound to no platform manifest of the index"; exit 1; }
echo "candidate ${IMAGE}@${DIGEST}: ${platforms}, ${count} final tag(s)"
`
	signerSbomSumRun = `set -euo pipefail
echo "sha256=$(sha256sum image.spdx.json | cut -d' ' -f1)" >> "$GITHUB_OUTPUT"
`
	signerSbomCheckRun = `set -euo pipefail
[[ $SBOM_SHA256 =~ ^[0-9a-f]{64}$ ]] || { echo "::error::the SBOM job output sha256 '${SBOM_SHA256}', not a sha256"; exit 1; }
got="$(sha256sum sbom/image.spdx.json | cut -d' ' -f1)"
[ "$got" = "$SBOM_SHA256" ] || { echo "::error::the downloaded SBOM hashes to ${got}, the SBOM job wrote ${SBOM_SHA256}"; exit 1; }
`
	signerSignRun = `set -euo pipefail
# Fulcio and Rekor intermittently rate-limit or time out; retry with backoff.
retry() { for a in 1 2 3 4 5; do "$@" && return 0; echo "::warning::cosign attempt $a failed (Sigstore transient?); retry in $((a*10))s"; sleep $((a*10)); done; return 1; }
retry cosign sign --yes -a "version=${VERSION}" -a "commit=${COMMIT}" "${IMAGE}@${DIGEST}" || { echo "::error::cosign sign failed"; exit 1; }
retry cosign attest --yes --predicate sbom/image.spdx.json --type spdx "${IMAGE}@${DIGEST}" || { echo "::error::cosign attest failed"; exit 1; }
`
	signerVerifyRun = `set -euo pipefail
identity="https://github.com/${GITHUB_REPOSITORY}/.github/workflows/_sign-image.yml@${GITHUB_REF}"
issuer="https://token.actions.githubusercontent.com"
retry() { for a in 1 2 3; do "$@" && return 0; echo "::warning::cosign verify attempt $a failed; retry in $((a*10))s"; sleep $((a*10)); done; return 1; }
retry cosign verify "${IMAGE}@${DIGEST}" --certificate-identity "$identity" --certificate-oidc-issuer "$issuer" --certificate-github-workflow-repository "$GITHUB_REPOSITORY" --certificate-github-workflow-sha "$COMMIT" -a "version=${VERSION}" -a "commit=${COMMIT}" > /dev/null || { echo "::error::${IMAGE}@${DIGEST} carries no signature of ${identity} for ${GITHUB_REPOSITORY} at ${COMMIT}"; exit 1; }
retry cosign verify-attestation "${IMAGE}@${DIGEST}" --type spdx --certificate-identity "$identity" --certificate-oidc-issuer "$issuer" --certificate-github-workflow-repository "$GITHUB_REPOSITORY" --certificate-github-workflow-sha "$COMMIT" > /dev/null || { echo "::error::${IMAGE}@${DIGEST} carries no SBOM attestation of ${identity} for ${GITHUB_REPOSITORY} at ${COMMIT}"; exit 1; }
echo "verified ${IMAGE}@${DIGEST} under ${identity}"
`
	signerPromoteRun = `set -euo pipefail
tflags=()
while IFS= read -r ref; do
  [ -n "$ref" ] && tflags+=(--tag "$ref")
done <<< "$TAGS"
docker buildx imagetools create "${tflags[@]}" "${IMAGE}@${DIGEST}"
`
	signerReadBackRun = `set -euo pipefail
while IFS= read -r ref; do
  [ -n "$ref" ] || continue
  got="sha256:$(docker buildx imagetools inspect --raw "$ref" | sha256sum | cut -d' ' -f1)"
  [ "$got" = "$DIGEST" ] || { echo "::error::${ref} is at ${got}, not the signed ${DIGEST}"; exit 1; }
  echo "${ref} -> ${DIGEST}"
done <<< "$TAGS"
`
	// signerRepositoryPin is how every cosign verifier of these workflows
	// pins the certificate's repository extension to the run's repository.
	signerRepositoryPin = `--certificate-github-workflow-repository "$GITHUB_REPOSITORY"`
	// signerSbomNameRun names the SBOM job's one artifact for the candidate
	// digest and the run attempt: a run calls the signer once per image.
	signerSbomNameRun = `set -euo pipefail
[[ $DIGEST =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "::error::candidate digest '${DIGEST}' is not a full sha256 digest"; exit 1; }
[[ $GITHUB_RUN_ATTEMPT =~ ^[0-9]+$ ]] || { echo "::error::run attempt '${GITHUB_RUN_ATTEMPT}' is not a number"; exit 1; }
echo "name=image-sbom-${DIGEST#sha256:}-${GITHUB_RUN_ATTEMPT}" >> "$GITHUB_OUTPUT"
`
	// signerSyftInstallRun installs syft from its release archive, checked
	// against the sha256 the step's env pins.
	signerSyftInstallRun = `set -euo pipefail
[[ $SYFT_VERSION =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "::error::syft version '${SYFT_VERSION}' is not a release version"; exit 1; }
[[ $SYFT_SHA256 =~ ^[0-9a-f]{64}$ ]] || { echo "::error::syft sha256 '${SYFT_SHA256}' is not a sha256"; exit 1; }
dir="$RUNNER_TEMP/syft"
mkdir -p "$dir"
archive="$dir/syft_${SYFT_VERSION}_linux_amd64.tar.gz"
curl -sSfL --proto '=https' -o "$archive" "https://github.com/anchore/syft/releases/download/v${SYFT_VERSION}/syft_${SYFT_VERSION}_linux_amd64.tar.gz"
got="$(sha256sum "$archive" | cut -d' ' -f1)"
[ "$got" = "$SYFT_SHA256" ] || { echo "::error::syft ${SYFT_VERSION} archive hashes to ${got}, want ${SYFT_SHA256}"; exit 1; }
tar -xzf "$archive" -C "$dir" syft
`
	// signerSyftRun writes syft's own registry auth and runs syft under
	// `env -i`: no ACTIONS_* variable and no token reaches it.
	signerSyftRun = `set -euo pipefail
auth="$RUNNER_TEMP/syft-docker"
home="$RUNNER_TEMP/syft-home"
mkdir -p "$auth" "$home"
DOCKER_CONFIG="$auth" docker login ghcr.io --username "$GITHUB_ACTOR" --password-stdin <<< "$GHCR_TOKEN" > /dev/null
env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin HOME="$home" DOCKER_CONFIG="$auth" SYFT_CHECK_FOR_APP_UPDATE=false "$RUNNER_TEMP/syft/syft" scan --from registry --platform linux/amd64 --output spdx-json=image.spdx.json "${IMAGE}@${DIGEST}"
`
	// signerSyftVersion and signerSyftSHA256 pin syft: the sha256 is the one
	// the release's published syft_<version>_checksums.txt lists for
	// syft_<version>_linux_amd64.tar.gz.
	signerSyftVersion = "1.57.2"
	signerSyftSHA256  = "ad92bd3ec1b94a3df01d4d0aec199afa9c42b72e86da436ff5f837914d32706b"
	// signerSbomUploadName is the upload's name: the naming step's output.
	signerSbomUploadName = "${{ steps.sbom-name.outputs.name }}"
	// signerSbomDownloadName is the sign job's download: the name its own
	// sbom job outputs, never one it recomputes.
	signerSbomDownloadName = "${{ needs.sbom.outputs.artifact }}"
)

// signerImageEnv is the env of a signer step that reads the named inputs.
func signerImageEnv(keys ...string) map[string]string {
	all := map[string]string{
		"IMAGE":   "${{ inputs.image }}",
		"DIGEST":  "${{ inputs.digest }}",
		"TAGS":    "${{ inputs.tags }}",
		"VERSION": "${{ inputs.version }}",
		"COMMIT":  "${{ inputs.commit }}",
	}
	env := map[string]string{}
	for _, k := range keys {
		env[k] = all[k]
	}
	return env
}

var (
	signerGateStep  = cliStep{Name: "Refuse a caller outside iterion-cloud/iterion", Run: signerGateRun}
	qualifyGateStep = cliStep{Name: "Refuse a caller outside iterion-cloud/iterion, or a release tag", Run: qualifyGateRun}
	signerLoginStep = cliStep{Name: "Login to GHCR", Uses: "docker/login-action@", With: map[string]string{"registry": "ghcr.io", "username": "${{ github.actor }}", "password": "${{ github.token }}"}}
	signerCheckStep = cliStep{Name: "Check the candidate index", Env: signerImageEnv("IMAGE", "DIGEST", "TAGS", "COMMIT"), Run: signerCheckRun}
)

// signerSbomSteps is _sign-image.yml's sbom job, step for step: the gate,
// the login, the candidate check, syft from its pinned release archive, the
// SBOM, its hash, its upload. It holds no id-token: syft parses the
// candidate's bytes here, under `env -i`.
func signerSbomSteps() []cliStep {
	return []cliStep{
		signerGateStep,
		signerLoginStep,
		signerCheckStep,
		{Name: "Name the SBOM artifact", ID: "sbom-name", Env: signerImageEnv("DIGEST"), Run: signerSbomNameRun},
		{Name: "Install syft (pinned release, sha256-checked)", Env: map[string]string{"SYFT_VERSION": signerSyftVersion, "SYFT_SHA256": signerSyftSHA256}, Run: signerSyftInstallRun},
		{Name: "Generate SBOM (syft) for the candidate index", Env: map[string]string{"IMAGE": "${{ inputs.image }}", "DIGEST": "${{ inputs.digest }}", "GHCR_TOKEN": "${{ github.token }}"}, Run: signerSyftRun},
		{Name: "Hash the SBOM", ID: "sbom-sum", Run: signerSbomSumRun},
		{Uses: "actions/upload-artifact@", With: map[string]string{"name": signerSbomUploadName, "path": "image.spdx.json", "if-no-files-found": "error"}},
	}
}

// signerSteps is _sign-image.yml's sign job, step for step: the gate, the
// login, cosign, the candidate check, the SBOM job's artifact and its hash
// check, the signature, its verification under the signer's identity, the
// promotion, the read-back.
func signerSteps() []cliStep {
	return []cliStep{
		signerGateStep,
		signerLoginStep,
		{Name: "Install cosign", Uses: "sigstore/cosign-installer@"},
		signerCheckStep,
		{Uses: "actions/download-artifact@", With: map[string]string{"name": signerSbomDownloadName, "path": "sbom"}},
		{Name: "Check the SBOM is the SBOM job's", Env: map[string]string{"SBOM_SHA256": "${{ needs.sbom.outputs.sha256 }}"}, Run: signerSbomCheckRun},
		{Name: "Sign and attest the candidate digest (cosign keyless OIDC)", Env: signerImageEnv("IMAGE", "DIGEST", "VERSION", "COMMIT"), Run: signerSignRun},
		{Name: "Verify the signature under the signer identity", Env: signerImageEnv("IMAGE", "DIGEST", "VERSION", "COMMIT"), Run: signerVerifyRun},
		{Name: "Promote the final tags to the signed digest", Env: signerImageEnv("IMAGE", "DIGEST", "TAGS"), Run: signerPromoteRun},
		{Name: "Read every final tag back", Env: signerImageEnv("DIGEST", "TAGS"), Run: signerReadBackRun},
	}
}

// imageSignCommand is a command that writes a signature or an attestation.
var imageSignCommand = regexp.MustCompile(`\bcosign\s+(?:sign|attest)\b|\bsign-blob\b`)

// cosignWord is any occurrence of the word cosign, and cosignLiteral what
// must follow it: whitespace, then a literal lowercase subcommand ending at
// whitespace, `;` or the end of the line. Anything else may hide the
// subcommand from imageSignCommand: `cosign "$verb"`, `cosign $VERB`,
// `cosign --flag sign`, `"$(command -v cosign)" sign`,
// `${COSIGN:-cosign} sign`. Both read a line after shellQuoteRemoval.
var (
	cosignWord    = regexp.MustCompile(`\bcosign\b`)
	cosignLiteral = regexp.MustCompile(`^\s+[a-z][a-z-]*(?:[;\s]|$)`)
)

// shellQuoteRemoval drops every quote and backslash of a line of shell, as
// bash's quote removal drops the unescaped ones from a word: `co""sign`,
// `c"o"sign`, `co\sign` and `"cosign" sign` all run cosign, and read as
// `cosign` here. Dropping an escaped quote too only joins text, so a line
// reads as at least the commands bash would run. A prose possessive
// `cosign's` reads as `cosigns`, which runs no cosign.
func shellQuoteRemoval(line string) string {
	return strings.NewReplacer(`'`, "", `"`, "", `\`, "").Replace(line)
}

// cosignVerbFindings lists the occurrences of cosign in code that are not
// followed by a literal subcommand.
func cosignVerbFindings(where, code string) []string {
	var findings []string
	for _, line := range exactCodeAll(code) {
		line = shellQuoteRemoval(line)
		for _, loc := range cosignWord.FindAllStringIndex(line, -1) {
			if rest := line[loc[1]:]; !cosignLiteral.MatchString(rest) {
				findings = append(findings, fmt.Sprintf("%s names cosign followed by %q: every cosign in code is a call that names its subcommand as a literal word (%q)", where, rest[:min(len(rest), 24)], strings.TrimSpace(line)))
			}
		}
	}
	return findings
}

// TestOnlyTheImageSignerSigns: no workflow but _sign-image.yml writes a
// cosign signature or attestation, and no script under scripts/ does;
// release.yml's CLI and chart signers are out of this guard's scope
// (reproducible_cli_test.go holds the CLI's), and so is the Sigstore
// qualification's scratch blob (TestTheSigstoreQualificationSignsOnlyItsSubject). This guard does not stop a
// build job from signing: the amd64 leg holds `id-token: write`, and code
// it runs could still sign, under the `_build-image.yml` identity, which
// every verifier refuses. Every occurrence of cosign in every workflow's
// run steps and string inputs, and in every script, is followed by a
// literal subcommand (cosignVerbFindings), the form imageSignCommand
// reads. Every buildkit-operator call passes `sign: false`: the action can
// sign the image it pushes, from the build job.
//
// Both checks read each line after shellQuoteRemoval, so a name split by
// quotes (`co""sign sign`) is the cosign it runs. A scan reads exactCodeAll:
// exactCode's stateless lines and exactCodeQuoted's beside them, so it also
// reads a `#` line inside an open quote or after a continuation, and a line
// that a trailing `echo a\\` or a backslash in a comment does not glue to
// the next (`echo hi # x\` then `cosign sign`). The first check also reads
// every decoded scalar of a workflow, each line cut at its shell comment, so
// an escape in a quoted scalar (`"cosign \x73ign-blob"`), a folded or plain
// scalar joined across lines (`cosign` / `sign --yes …`), a lone CR, a CRLF
// line break or a literal block's `cosign si\` / `gn`, and an unmatched
// quote opening a `#` line all read as the command bash runs; prose in a
// folded block's `#` line stays a comment.
//
// Mutations seen red: a `cosign sign --yes "$candidate"` line in
// _build-image.yml's merge step; `sign: true` on its amd64 build;
// `verb=sign; cosign "$verb" --yes "$candidate"` in the merge step;
// `"$(command -v cosign)" sign --yes "$candidate"` in the merge step;
// `co""sign sign --yes "$candidate"` and the same with single quotes in
// the amd64 job; a `run: |` block `: '` / `#'; cosign sign … ; : '` / `'`,
// `cosign si\` / `gn` after a quoted line, a heredoc with an apostrophe, a
// substitution's nested quote, `echo a\ #b`, `${y:= #}`, `bash -c '…'`;
// in a workflow, `run: >` with `cosign` / `sign --yes …`, a plain scalar
// split across lines, a lone CR or NEL comment line, CRLF with a
// continuation, `name: Don't sign here` beside a continuation or a `#`
// line, `run: |` with `cosign si\` / `gn`; scripts under scripts/ with the
// same continuation, heredoc and comment forms.
//
// Known limits (#4493): the shell readings are line by line. A `${…}` or
// `$(…)` expansion left open at the end of a line is not carried to the
// next — its `#` there reads as a comment — and an expansion of one kind
// inside the other is not nested: a `}` inside `$(…)` within `${…}` closes
// the outer expansion early. A `#` line bash runs through an escaped blank
// (`echo a\ #'` then `#'; cosign sign …`) or after a heredoc body's
// apostrophe can be dropped too. A command hidden by such a construct
// escapes this scan; the guard reads what its lexer reads, not what bash
// parses.
func TestOnlyTheImageSignerSigns(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(workflowDir, "*.y*ml"))
	if err != nil || len(paths) < 10 {
		t.Fatalf("read %d workflows from %s (err %v): the guard would hold nothing", len(paths), workflowDir, err)
	}
	operatorCalls, cosignSteps := 0, 0
	for _, path := range paths {
		name := filepath.Base(path)
		text := string(mustRead(t, path))
		if name != signImageWorkflow && name != "release.yml" && name != sigstoreQualification {
			for _, line := range exactCodeAll(text) {
				if m := imageSignCommand.FindString(shellQuoteRemoval(line)); m != "" {
					t.Errorf("%s runs %q: only %s signs an image (%q)", name, m, signImageWorkflow, strings.TrimSpace(line))
				}
			}
			// The decoded scalars too: an escape in a quoted scalar
			// (`"cosign \x73ign-blob"`), a folded or plain scalar joined across
			// lines (`cosign` / `sign --yes …`), a lone CR or a CRLF line break
			// is text the raw bytes do not show line by line. A comment in the
			// decoded text is cut first, as a shell cuts it: the `# …` line of a
			// folded block (`run: >`) is prose, not a call.
			for _, value := range sigstoreScalars(t, []byte(text)) {
				for _, line := range exactCodeAll(exactStripComments(value)) {
					if m := imageSignCommand.FindString(shellQuoteRemoval(line)); m != "" {
						t.Errorf("%s runs %q in a decoded value: only %s signs an image (%q)", name, m, signImageWorkflow, strings.TrimSpace(line))
					}
				}
			}
		}
		var wf struct {
			Jobs map[string]struct {
				Steps []exactStep `yaml:"steps"`
			} `yaml:"jobs"`
		}
		if err := yamlSingle([]byte(text), &wf); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			for _, st := range wf.Jobs[jobName].Steps {
				where := fmt.Sprintf("%s job %s step %q", name, jobName, cmpOr(st.Name, st.Uses))
				if strings.Contains(st.Run, "cosign") {
					cosignSteps++
				}
				for _, f := range cosignVerbFindings(where, st.Run) {
					t.Error(f)
				}
				for _, key := range slices.Sorted(maps.Keys(st.With)) {
					if input, ok := st.With[key].(string); ok {
						for _, f := range cosignVerbFindings(where+" input "+key, input) {
							t.Error(f)
						}
					}
				}
				if !exactUsesAny(st.Uses, []string{buildkitOperatorAction}) {
					continue
				}
				operatorCalls++
				if fmt.Sprint(st.With["sign"]) != "false" {
					t.Errorf("%s calls %s with sign %v: a build job never signs, pass `sign: false`", where, st.Uses, st.With["sign"])
				}
			}
		}
	}
	if operatorCalls == 0 || cosignSteps == 0 {
		t.Fatalf("%d buildkit-operator calls, %d steps calling cosign: the guard reads nothing", operatorCalls, cosignSteps)
	}
	scripts := 0
	err = filepath.WalkDir("../../scripts", func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(path, "/testdata/") {
			return err
		}
		scripts++
		code := string(mustRead(t, path))
		for _, line := range exactCodeAll(code) {
			if m := imageSignCommand.FindString(shellQuoteRemoval(line)); m != "" {
				t.Errorf("%s runs %q: only %s signs an image", path, m, signImageWorkflow)
			}
		}
		for _, f := range cosignVerbFindings(path, code) {
			t.Error(f)
		}
		return nil
	})
	if err != nil || scripts == 0 {
		t.Fatalf("walk scripts/: %d files, %v", scripts, err)
	}
}

// signerWorkflow is _sign-image.yml with its trigger's inputs and secrets.
type signerWorkflow struct {
	On struct {
		WorkflowCall struct {
			Inputs map[string]struct {
				Required bool   `yaml:"required"`
				Type     string `yaml:"type"`
			} `yaml:"inputs"`
			Secrets yaml.Node `yaml:"secrets"`
		} `yaml:"workflow_call"`
	} `yaml:"on"`
}

// TestTheImageSignerRunsItsPinnedSteps holds _sign-image.yml to two jobs,
// sbom and sign, that run exactly signerSbomSteps and signerSteps, under the
// CLI guards' execution allowlist (cliExecutionFindings: no workflow or job
// env:, no defaults:, shell absent or bash, no working-directory, no key the
// guard does not read), with no
// condition or continue-on-error, on the literal ubuntu-latest; sbom holds
// packages read alone and outputs its SBOM's sha256, sign needs it and holds
// packages and id-token write and nothing else; triggered by workflow_call
// alone with its five string inputs and no secret. It also names the order
// the promotion depends on, apart from the pin: the verification runs
// before the promotion, and the read-back right after it, last.
//
// Mutations seen red: `env: { COSIGN_EXPERIMENTAL: "1" }` on the sign job;
// the promotion moved before the verification; a step inserted between the
// promotion and the read-back; `continue-on-error: true` on the verify
// step; `contents: write` granted to the job.
func TestTheImageSignerRunsItsPinnedSteps(t *testing.T) {
	path := filepath.Join(workflowDir, signImageWorkflow)
	wf := readCLIWorkflow(t, path)
	var findings []string
	if keys := slices.Sorted(maps.Keys(wf.On)); !slices.Equal(keys, []string{"workflow_call"}) {
		findings = append(findings, fmt.Sprintf("%s is triggered by %v, want workflow_call alone", path, keys))
	}
	var trigger signerWorkflow
	if err := yamlSingle(mustRead(t, path), &trigger); err != nil {
		t.Fatal(err)
	}
	if keys := slices.Sorted(maps.Keys(trigger.On.WorkflowCall.Inputs)); !slices.Equal(keys, []string{"commit", "digest", "image", "tags", "version"}) {
		findings = append(findings, fmt.Sprintf("%s takes inputs %v, want commit, digest, image, tags, version", path, keys))
	}
	for name, in := range trigger.On.WorkflowCall.Inputs {
		if !in.Required || in.Type != "string" {
			findings = append(findings, fmt.Sprintf("%s input %s is required=%v type=%q, want a required string", path, name, in.Required, in.Type))
		}
	}
	if trigger.On.WorkflowCall.Secrets.Kind != 0 {
		findings = append(findings, fmt.Sprintf("%s declares secrets: the signer holds the job token and the OIDC token, nothing else", path))
	}
	if len(wf.Permissions) != 0 {
		findings = append(findings, fmt.Sprintf("%s grants %v at the workflow level: the job names its own", path, wf.Permissions))
	}
	if keys := slices.Sorted(maps.Keys(wf.Jobs)); !slices.Equal(keys, []string{"sbom", "sign"}) {
		findings = append(findings, fmt.Sprintf("%s has jobs %v, want sbom and sign", path, keys))
	}
	sbom, job := wf.Jobs["sbom"], wf.Jobs["sign"]
	if want := map[string]string{"packages": "read"}; !maps.Equal(sbom.Permissions, want) {
		findings = append(findings, fmt.Sprintf("%s job sbom holds %v, want exactly %v: the job that runs syft holds no signing capability", path, sbom.Permissions, want))
	}
	if want := map[string]string{"sha256": "${{ steps.sbom-sum.outputs.sha256 }}", "artifact": signerSbomUploadName}; !maps.Equal(sbom.Outputs, want) {
		findings = append(findings, fmt.Sprintf("%s job sbom outputs %v, want exactly %v", path, sbom.Outputs, want))
	}
	if want := map[string]string{"packages": "write", "id-token": "write"}; !maps.Equal(job.Permissions, want) {
		findings = append(findings, fmt.Sprintf("%s job sign holds %v, want exactly %v", path, job.Permissions, want))
	}
	if job.Needs.Kind != yaml.ScalarNode || job.Needs.Value != "sbom" {
		findings = append(findings, fmt.Sprintf("%s job sign does not need exactly sbom: it reads the SBOM job's output", path))
	}
	findings = append(findings, cliHostedFindings(path, wf, "sbom", "sign")...)
	findings = append(findings, cliNoEscape(path, wf, "sbom", "sign")...)
	findings = append(findings, cliExecutionFindings(path, wf, "sbom", "sign")...)
	findings = append(findings, cliPinFindings(path+" job sbom", sbom.Steps, signerSbomSteps())...)
	findings = append(findings, cliPinFindings(path+" job sign", job.Steps, signerSteps())...)
	verify, promote := -1, -1
	for i, st := range job.Steps {
		if strings.Contains(st.Run, "cosign verify ") && verify < 0 {
			verify = i
		}
		if strings.Contains(st.Run, "imagetools create") {
			promote = i
		}
	}
	switch {
	case verify < 0 || promote < 0 || verify > promote:
		findings = append(findings, fmt.Sprintf("%s job sign verifies at step %d and promotes at step %d: the verification runs before any final tag moves", path, verify, promote))
	case promote != len(job.Steps)-2 || job.Steps[promote+1].Run != signerReadBackRun:
		findings = append(findings, fmt.Sprintf("%s job sign promotes at step %d of %d: the read-back of every final tag follows it, last", path, promote, len(job.Steps)))
	}
	for _, f := range findings {
		t.Error(f)
	}
}

// cosignVerifyCall is a cosign verification command: the verb followed by
// its image argument, not a log line that names it.
var cosignVerifyCall = regexp.MustCompile(`\bcosign\s+verify(?:-attestation|-blob)?\s+["$]`)

// signerGateJobs lists, for the signer and the qualification leg, every job
// that runs steps and the gate each starts with.
var signerGateJobs = map[string]struct {
	jobs []string
	gate cliStep
}{
	signImageWorkflow:    {jobs: []string{"sbom", "sign"}, gate: signerGateStep},
	qualifyImageWorkflow: {jobs: []string{"candidate", "verdict"}, gate: qualifyGateStep},
}

// TestTheImageSignerRefusesAForeignCaller: a public repository's reusable
// workflow can be called from any repository, and Fulcio names the called
// workflow in the certificate's SAN whoever calls it. Every cosign verifier
// of the signer and of the qualification leg pins the certificate's
// repository extension, which is what refuses a foreign caller's signature.
// In depth, every step job runs the repository gate first, before any token
// is used: it refuses every repository but iterion-cloud/iterion, by name
// and by id; the qualification's gate also refuses a v* tag.
//
// Mutations seen red: the gate removed from the sign job; the gate moved
// after the sign step; the repository pin dropped from the signer's
// verify-attestation; the id check dropped from the signer's gate; the v*
// tag refusal dropped from the qualification's gate.
func TestTheImageSignerRefusesAForeignCaller(t *testing.T) {
	var findings []string
	for _, name := range slices.Sorted(maps.Keys(signerGateJobs)) {
		path := filepath.Join(workflowDir, name)
		wf := readCLIWorkflow(t, path)
		for jobName, job := range wf.Jobs {
			if len(job.Steps) != 0 && !slices.Contains(signerGateJobs[name].jobs, jobName) {
				findings = append(findings, fmt.Sprintf("%s job %s runs steps and is not in signerGateJobs: every step job starts with the repository gate", path, jobName))
			}
		}
		gate := signerGateJobs[name].gate
		for _, jobName := range signerGateJobs[name].jobs {
			steps := wf.Jobs[jobName].Steps
			if len(steps) == 0 {
				findings = append(findings, fmt.Sprintf("%s job %s runs no step: want the repository gate first", path, jobName))
				continue
			}
			if diffs := cliStepDiff(steps[0], gate); len(diffs) != 0 {
				findings = append(findings, fmt.Sprintf("%s job %s step 0 (%q) is not the repository gate, which runs before any token is used: %s", path, jobName, steps[0].label(), strings.Join(diffs, "; ")))
			}
		}
		verifiers := 0
		for jobName, job := range wf.Jobs {
			for _, st := range job.Steps {
				for _, line := range exactCodeAll(st.Run) {
					if !cosignVerifyCall.MatchString(line) {
						continue
					}
					verifiers++
					if !strings.Contains(line, signerRepositoryPin) {
						findings = append(findings, fmt.Sprintf("%s job %s step %q verifies without %s: %q", path, jobName, st.label(), signerRepositoryPin, strings.TrimSpace(line)))
					}
				}
			}
		}
		if verifiers == 0 {
			findings = append(findings, fmt.Sprintf("%s runs no cosign verifier: the guard reads none", path))
		}
	}
	for _, f := range findings {
		t.Error(f)
	}

	// The gates, as the workflows run them.
	signGate := signerStep(t, signerGateStep.Name)
	qwf := readCLIWorkflow(t, filepath.Join(workflowDir, qualifyImageWorkflow))
	_, qualifyGate := cliStepWith(t, qwf.Jobs["candidate"], "named "+qualifyGateStep.Name, func(s cliStep) bool { return s.Name == qualifyGateStep.Name })
	const id = "1187131318"
	for _, tc := range []struct {
		gate          string
		repo, id, ref string
		ok            bool
	}{
		{gate: "signer", repo: "iterion-cloud/iterion", id: id, ref: "refs/tags/v9.9.9", ok: true},
		{gate: "signer", repo: "evil-org/anything", id: "42"},
		{gate: "signer", repo: "iterion-cloud/iterion-fork", id: id},
		{gate: "signer", repo: "Iterion-Cloud/iterion", id: id},
		{gate: "signer", repo: "iterion-cloud/iterion\nevil-org/anything", id: id},
		{gate: "signer", repo: "iterion-cloud/iterion", id: "42"},
		{gate: "signer", repo: "iterion-cloud/iterion", id: ""},
		{gate: "qualification", repo: "iterion-cloud/iterion", id: id, ref: "refs/heads/main", ok: true},
		{gate: "qualification", repo: "iterion-cloud/iterion", id: id, ref: "refs/tags/qualify-1", ok: true},
		{gate: "qualification", repo: "iterion-cloud/iterion", id: "42", ref: "refs/heads/main"},
		{gate: "qualification", repo: "iterion-cloud/iterion", id: id, ref: "refs/tags/v7.57.0"},
		{gate: "qualification", repo: "iterion-cloud/iterion", id: id, ref: "refs/tags/v"},
	} {
		st := signGate
		if tc.gate == "qualification" {
			st = qualifyGate
		}
		r := runStepText(t, st.Run, t.TempDir(), map[string]string{"GITHUB_REPOSITORY": tc.repo, "GITHUB_REPOSITORY_ID": tc.id, "GITHUB_REF": tc.ref})
		if got := r.code == 0; got != tc.ok {
			t.Errorf("the %s gate over repository %q id %q ref %q: exit %d, want accepted=%v:\n%s", tc.gate, tc.repo, tc.id, tc.ref, r.code, tc.ok, r.log)
		}
	}
}

// TestTheSBOMIsWrittenWithoutTheSigningToken: syft runs in a job that holds
// no id-token and writes no package, no anchore action runs anywhere in the
// signer, and the sign job attests the SBOM only once the downloaded file
// hashes to the sha256 that job output.
//
// Mutations seen red: anchore/sbom-action put back in place of the syft
// steps; the syft steps moved into the sign job; `id-token: write` granted
// to the sbom job; the sha256 comparison dropped from the sign job's SBOM
// check.
func TestTheSBOMIsWrittenWithoutTheSigningToken(t *testing.T) {
	path := filepath.Join(workflowDir, signImageWorkflow)
	if src := mustRead(t, path); strings.Contains(strings.ToLower(string(src)), "anchore/sbom-action") {
		t.Errorf("%s names anchore/sbom-action: it runs syft's install script from syft's main branch with the job's whole environment, the Actions runtime token included", path)
	}
	wf := readCLIWorkflow(t, path)
	syftJobs := map[string]bool{}
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		job := wf.Jobs[jobName]
		for _, st := range job.Steps {
			if cliUses(st, "anchore/") {
				t.Errorf("%s job %s step %q uses an anchore action: syft comes from its pinned release archive alone", path, jobName, st.label())
			}
			if !syftRunsIn(st) {
				continue
			}
			syftJobs[jobName] = true
			for scope, level := range job.Permissions {
				if scope == "id-token" || level != "read" {
					t.Errorf("%s job %s runs %s and holds %s: %s: the job that runs syft holds no id-token and writes nothing", path, jobName, st.label(), scope, level)
				}
			}
		}
	}
	if jobs := slices.Sorted(maps.Keys(syftJobs)); !slices.Equal(jobs, []string{"sbom"}) {
		t.Errorf("%s runs syft in jobs %v, want the sbom job alone", path, jobs)
	}

	_, check := cliStepWith(t, wf.Jobs["sign"], "named Check the SBOM is the SBOM job's", func(s cliStep) bool { return s.Name == "Check the SBOM is the SBOM job's" })
	sbom := []byte(`{"spdxVersion":"SPDX-2.3"}`)
	sum := sha256.Sum256(sbom)
	good := hex.EncodeToString(sum[:])
	for _, tc := range []struct {
		name, sha, want string
	}{
		{name: "the SBOM job's file", sha: good},
		{name: "another file", sha: strings.Repeat("0", 64), want: "the downloaded SBOM hashes to"},
		{name: "no output", sha: "", want: "not a sha256"},
		{name: "a two-line output", sha: good + "\n" + good, want: "not a sha256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "sbom"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "sbom", "image.spdx.json"), sbom, 0o600); err != nil {
				t.Fatal(err)
			}
			r := runStepText(t, check.Run, dir, map[string]string{"SBOM_SHA256": tc.sha})
			if tc.want == "" {
				if r.code != 0 {
					t.Fatalf("refused (exit %d):\n%s", r.code, r.log)
				}
				return
			}
			if r.code == 0 || !strings.Contains(r.log, tc.want) {
				t.Fatalf("exit %d, want a refusal naming %q:\n%s", r.code, tc.want, r.log)
			}
		})
	}
}

// sbomStep returns one of the signer's sbom job steps, read from the
// workflow.
func sbomStep(t *testing.T, name string) cliStep {
	t.Helper()
	wf := readCLIWorkflow(t, filepath.Join(workflowDir, signImageWorkflow))
	_, st := cliStepWith(t, wf.Jobs["sbom"], "named "+name, func(s cliStep) bool { return s.Name == name })
	return st
}

// fakeSyftCurl is a curl stand-in for the syft download: it records the URL
// it is asked for in CURL_URL and writes SYFT_ARCHIVE to the -o path.
const fakeSyftCurl = `#!/bin/sh
set -eu
out=
url=
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
printf '%s\n' "$url" >> "$CURL_URL"
cp "$SYFT_ARCHIVE" "$out"
`

// syftArchive writes a release-shaped tar.gz holding one `syft` file and
// returns its path and sha256.
func syftArchive(t *testing.T, body string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "syft"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "syft.tar.gz")
	if out, err := exec.Command("tar", "-czf", archive, "-C", dir, "syft").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return archive, hex.EncodeToString(sum[:])
}

// TestTheSyftDownloadIsPinnedByVersionAndSHA256 runs the sbom job's syft
// install step over a curl stand-in. The workflow pins a release version
// and a sha256; the step downloads exactly that version's linux_amd64
// archive from syft's GitHub release, extracts syft only from an archive
// whose sha256 is the pinned one, and refuses any other archive before
// extracting anything.
//
// Mutation seen red: the sha256 comparison dropped from the install step.
func TestTheSyftDownloadIsPinnedByVersionAndSHA256(t *testing.T) {
	st := sbomStep(t, "Install syft (pinned release, sha256-checked)")
	version, sha := st.Env["SYFT_VERSION"], st.Env["SYFT_SHA256"]
	if !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(version) {
		t.Fatalf("SYFT_VERSION %q is no release version: the download is pinned by version", version)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(sha) {
		t.Fatalf("SYFT_SHA256 %q is no sha256: the download is pinned by digest", sha)
	}
	wantURL := fmt.Sprintf("https://github.com/anchore/syft/releases/download/v%s/syft_%s_linux_amd64.tar.gz", version, version)
	archive, archiveSHA := syftArchive(t, "#!/bin/sh\nexit 0\n")
	if archiveSHA == sha {
		t.Fatal("the fixture archive hashes to the pinned sha256")
	}
	for _, tc := range []struct {
		name, sha, want string
	}{
		{name: "an archive at the pinned sha256", sha: archiveSHA},
		{name: "an archive at another sha256", sha: sha, want: "archive hashes to"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			testfs.WriteExecutable(t, filepath.Join(bin, "curl"), []byte(fakeSyftCurl))
			runnerTemp, urls := t.TempDir(), filepath.Join(t.TempDir(), "urls")
			r := runStepText(t, st.Run, t.TempDir(), map[string]string{
				"PATH":        bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"RUNNER_TEMP": runnerTemp, "CURL_URL": urls, "SYFT_ARCHIVE": archive,
				"SYFT_VERSION": version, "SYFT_SHA256": tc.sha,
			})
			if got := strings.TrimSpace(string(mustRead(t, urls))); got != wantURL {
				t.Errorf("the step downloads %q, want %q", got, wantURL)
			}
			_, statErr := os.Stat(filepath.Join(runnerTemp, "syft", "syft"))
			if tc.want == "" {
				if r.code != 0 || statErr != nil {
					t.Fatalf("exit %d, syft extracted: %v, want an install:\n%s", r.code, statErr == nil, r.log)
				}
				return
			}
			if r.code == 0 || !strings.Contains(r.log, tc.want) || statErr == nil {
				t.Fatalf("exit %d, syft extracted: %v, want a refusal naming %q before any extraction:\n%s", r.code, statErr == nil, tc.want, r.log)
			}
		})
	}
}

// fakeSyftDocker is a docker stand-in for `docker login`: it records its
// arguments, its DOCKER_CONFIG and the password it read on stdin, and
// writes the auth file there as docker login does.
const fakeSyftDocker = `#!/bin/sh
set -eu
[ "$1" = login ] || exit 90
printf '%s\n' "$@" > "$DOCKER_CAPTURE/args"
printf '%s' "$DOCKER_CONFIG" > "$DOCKER_CAPTURE/config"
cat > "$DOCKER_CAPTURE/password"
printf '{"auths":{"ghcr.io":{"auth":"x"}}}' > "$DOCKER_CONFIG/config.json"
`

// fakeSyft records the environment it was started with (the one execve
// handed it, read before the shell adds any variable) and its arguments,
// next to itself, and writes the SBOM its --output names.
const fakeSyft = `#!/bin/sh
set -eu
here="$(dirname "$0")"
tr '\0' '\n' < /proc/$$/environ > "$here/environ"
printf '%s\n' "$@" > "$here/args"
for a in "$@"; do
  case "$a" in spdx-json=*) printf '{"spdxVersion":"SPDX-2.3"}' > "${a#spdx-json=}" ;; esac
done
`

// TestSyftRunsWithoutTheActionsRuntimeToken runs the sbom job's syft step
// with the variables a GitHub job holds (the Actions runtime token, the
// cache and results URLs, the OIDC request pair, the GitHub token). syft is
// started with exactly PATH, its own HOME, the Docker config that `docker
// login` wrote for it, and the update check off: no ACTIONS_* variable and
// no token value is in its environment. A run step does not receive the
// runtime token in the first place; the test keeps any change from passing
// it or another variable to syft. It scans the candidate by digest from the
// registry into image.spdx.json.
//
// Mutation seen red: ACTIONS_RUNTIME_TOKEN passed to syft.
func TestSyftRunsWithoutTheActionsRuntimeToken(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skipf("no /proc/self/environ to read syft's environment from: %v", err)
	}
	st := sbomStep(t, "Generate SBOM (syft) for the candidate index")
	if st.Run == "" {
		t.Fatalf("step %q runs no shell: syft runs from the step's own command under env -i", st.Name)
	}
	const (
		image        = "ghcr.io/iterion-cloud/iterion"
		runtimeToken = "actions-runtime-token-value"
		ghcrToken    = "ghcr-token-value"
	)
	digest := "sha256:" + strings.Repeat("a", 64)
	bin, capture, runnerTemp, work := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	testfs.WriteExecutable(t, filepath.Join(bin, "docker"), []byte(fakeSyftDocker))
	if err := os.MkdirAll(filepath.Join(runnerTemp, "syft"), 0o755); err != nil {
		t.Fatal(err)
	}
	testfs.WriteExecutable(t, filepath.Join(runnerTemp, "syft", "syft"), []byte(fakeSyft))
	env := map[string]string{
		"PATH":        bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"RUNNER_TEMP": runnerTemp, "DOCKER_CAPTURE": capture,
		"IMAGE": image, "DIGEST": digest, "GHCR_TOKEN": ghcrToken,
		"GITHUB_ACTOR":                   "iterion-bot",
		"ACTIONS_RUNTIME_TOKEN":          runtimeToken,
		"ACTIONS_CACHE_URL":              "https://cache.invalid/",
		"ACTIONS_RESULTS_URL":            "https://results.invalid/",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN": "id-token-request-value",
		"ACTIONS_ID_TOKEN_REQUEST_URL":   "https://oidc.invalid/",
		"GITHUB_TOKEN":                   "github-token-value",
	}
	for k := range st.Env {
		if _, ok := env[k]; !ok {
			t.Fatalf("step %q reads %s, which the test does not set", st.Name, k)
		}
	}
	r := runStepText(t, st.Run, work, env)
	if r.code != 0 {
		t.Fatalf("the syft step failed (exit %d):\n%s", r.code, r.log)
	}

	auth, home := filepath.Join(runnerTemp, "syft-docker"), filepath.Join(runnerTemp, "syft-home")
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(mustRead(t, filepath.Join(runnerTemp, "syft", "environ")))), "\n") {
		k, v, _ := strings.Cut(line, "=")
		got[k] = v
	}
	if keys, want := slices.Sorted(maps.Keys(got)), []string{"DOCKER_CONFIG", "HOME", "PATH", "SYFT_CHECK_FOR_APP_UPDATE"}; !slices.Equal(keys, want) {
		t.Errorf("syft starts with %v, want exactly %v", keys, want)
	}
	for k, v := range got {
		if strings.HasPrefix(k, "ACTIONS_") {
			t.Errorf("syft starts with %s", k)
		}
		for _, secret := range []string{runtimeToken, ghcrToken, env["ACTIONS_ID_TOKEN_REQUEST_TOKEN"], env["GITHUB_TOKEN"]} {
			if strings.Contains(v, secret) {
				t.Errorf("syft's %s carries a token value", k)
			}
		}
	}
	if got["HOME"] != home || got["DOCKER_CONFIG"] != auth || got["SYFT_CHECK_FOR_APP_UPDATE"] != "false" {
		t.Errorf("syft starts with HOME=%q DOCKER_CONFIG=%q SYFT_CHECK_FOR_APP_UPDATE=%q, want %q, %q, false", got["HOME"], got["DOCKER_CONFIG"], got["SYFT_CHECK_FOR_APP_UPDATE"], home, auth)
	}

	if args, want := strings.Split(strings.TrimSpace(string(mustRead(t, filepath.Join(capture, "args")))), "\n"), []string{"login", "ghcr.io", "--username", "iterion-bot", "--password-stdin"}; !slices.Equal(args, want) {
		t.Errorf("docker login %q, want %q", args, want)
	}
	if cfg := string(mustRead(t, filepath.Join(capture, "config"))); cfg != auth {
		t.Errorf("docker login writes its auth to DOCKER_CONFIG %q, want syft's %q", cfg, auth)
	}
	if pw := strings.TrimSpace(string(mustRead(t, filepath.Join(capture, "password")))); pw != ghcrToken {
		t.Errorf("docker login reads %q on stdin, want the job's token", pw)
	}
	if args, want := strings.Split(strings.TrimSpace(string(mustRead(t, filepath.Join(runnerTemp, "syft", "args")))), "\n"), []string{"scan", "--from", "registry", "--platform", "linux/amd64", "--output", "spdx-json=image.spdx.json", image + "@" + digest}; !slices.Equal(args, want) {
		t.Errorf("syft %q, want %q", args, want)
	}
	if _, err := os.Stat(filepath.Join(work, "image.spdx.json")); err != nil {
		t.Errorf("no image.spdx.json in the job's working directory: %v", err)
	}
}

// signerStep returns the run and the env names of one of the signer's
// steps, read from the workflow.
func signerStep(t *testing.T, name string) cliStep {
	t.Helper()
	wf := readCLIWorkflow(t, filepath.Join(workflowDir, signImageWorkflow))
	_, st := cliStepWith(t, wf.Jobs["sign"], "named "+name, func(s cliStep) bool { return s.Name == name })
	return st
}

// fakeRegistry is a docker stand-in for `buildx imagetools`: inspect --raw
// prints the file named after the reference's sha256 under REGISTRY (exit
// 1 when absent), create records its arguments in CAPTURE.
const fakeRegistry = `#!/bin/sh
set -eu
[ "$1" = buildx ] && [ "$2" = imagetools ] || exit 90
case "$3" in
  inspect)
    [ "$4" = --raw ] || exit 91
    f="$REGISTRY/$(printf '%s' "$5" | sha256sum | cut -d' ' -f1)"
    [ -f "$f" ] || { echo "not found: $5" >&2; exit 1; }
    cat "$f" ;;
  create) shift 3; printf '%s\n' "$@" > "$CAPTURE" ;;
  *) exit 92 ;;
esac
`

// registryFixture serves manifests by reference.
type registryFixture struct {
	t   *testing.T
	dir string
}

func newRegistryFixture(t *testing.T) registryFixture {
	dir := t.TempDir()
	for _, sub := range []string{"bin", "registry"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	testfs.WriteExecutable(t, filepath.Join(dir, "bin", "docker"), []byte(fakeRegistry))
	return registryFixture{t: t, dir: dir}
}

func (r registryFixture) serve(ref string, raw []byte) {
	sum := sha256.Sum256([]byte(ref))
	if err := os.WriteFile(filepath.Join(r.dir, "registry", hex.EncodeToString(sum[:])), raw, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r registryFixture) run(st cliStep, env map[string]string) stepRun {
	r.t.Helper()
	full := map[string]string{
		"PATH":                    filepath.Join(r.dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"REGISTRY":                filepath.Join(r.dir, "registry"),
		"CAPTURE":                 filepath.Join(r.dir, "capture"),
		"RUNNER_TEMP":             r.t.TempDir(),
		"GITHUB_REPOSITORY_OWNER": "Iterion-Cloud",
	}
	maps.Copy(full, env)
	for k := range st.Env {
		if _, ok := full[k]; !ok {
			r.t.Fatalf("step %q reads %s, which the test does not set", st.Name, k)
		}
	}
	return runStepText(r.t, st.Run, r.t.TempDir(), full)
}

func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// candidateIndex writes an OCI index of platform manifests and, for each,
// an attestation manifest bound to it, as BuildKit merges two staging tags.
func candidateIndex(platforms ...string) []byte {
	var manifests []string
	for i, p := range platforms {
		os, arch, _ := strings.Cut(p, "/")
		arch, variant, _ := strings.Cut(arch, "/")
		image := fmt.Sprintf("sha256:%064x", i+1)
		plat := fmt.Sprintf(`{"os":%q,"architecture":%q`, os, arch)
		if variant != "" {
			plat += fmt.Sprintf(`,"variant":%q`, variant)
		}
		manifests = append(manifests,
			fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":1,"platform":%s}}`, image, plat),
			fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:%064x","size":1,"platform":{"os":"unknown","architecture":"unknown"},"annotations":{"vnd.docker.reference.type":"attestation-manifest","vnd.docker.reference.digest":%q}}`, i+100, image))
	}
	return []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` + strings.Join(manifests, ",") + `]}`)
}

// TestTheImageSignerRefusesABadCandidate runs the signer's candidate check
// over fixture registries: it accepts the two-platform index a release
// merges (arm64 spelled with or without its v8 variant) and refuses every
// other candidate before anything is signed.
//
// Every input check matches the whole value, so a second line passes none
// of them; an attestation entry carries platform unknown/unknown, so a
// platform hidden under the attestation annotation is refused; no final tag
// is in cosign's sha256-* tag space, where the promotion would overwrite the
// signature it verified.
//
// Mutations seen red: the platform comparison dropped from the check; the
// served-bytes digest comparison dropped; the final-reference prefix check
// dropped; the attestation platform check dropped; the sha256-* tag check
// dropped; the COMMIT check written back as `printf '%s\n' "$COMMIT" | grep
// -Eqx '[0-9a-f]{40}'`.
func TestTheImageSignerRefusesABadCandidate(t *testing.T) {
	st := signerStep(t, "Check the candidate index")
	const image = "ghcr.io/iterion-cloud/iterion"
	good := candidateIndex("linux/amd64", "linux/arm64")
	orphan := []byte(strings.Replace(string(candidateIndex("linux/amd64", "linux/arm64")), fmt.Sprintf(`"vnd.docker.reference.digest":"sha256:%064x"`, 2), fmt.Sprintf(`"vnd.docker.reference.digest":"sha256:%064x"`, 9), 1))
	hidden := []byte(strings.Replace(string(good), `"manifests":[`, `"manifests":[`+fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:%064x","size":1,"platform":{"os":"linux","architecture":"s390x"},"annotations":{"vnd.docker.reference.type":"attestation-manifest","vnd.docker.reference.digest":"sha256:%064x"}},`, 0xbad, 1), 1))
	manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[]}`)
	commit := strings.Repeat("a", 40)
	tags := image + ":v9.9.9\n" + image + ":9.9"
	for _, tc := range []struct {
		name         string
		raw, served  []byte
		image, tags  string
		digest       string
		commit, want string
	}{
		{name: "the release index", raw: good},
		{name: "arm64 with its v8 variant", raw: candidateIndex("linux/arm64/v8", "linux/amd64")},
		{name: "amd64 alone", raw: candidateIndex("linux/amd64"), want: "want exactly"},
		{name: "a third platform", raw: candidateIndex("linux/amd64", "linux/arm64", "linux/arm/v7"), want: "want exactly"},
		{name: "amd64 twice", raw: candidateIndex("linux/amd64", "linux/amd64"), want: "want exactly"},
		{name: "an image manifest, no index", raw: manifest, want: "is not an image index"},
		{name: "an attestation bound to no platform", raw: orphan, want: "bound to no platform manifest"},
		{name: "the registry serves other bytes", raw: good, served: candidateIndex("linux/amd64", "linux/arm64", "linux/s390x"), want: "the registry served"},
		{name: "a final tag of another image", raw: good, tags: image + ":v9.9.9\nghcr.io/iterion-cloud/iterion-runner-devbox:v9.9.9", want: "is not a tag of"},
		{name: "a final tag of a longer image name", raw: good, tags: image + "-runner-devbox:v9.9.9", want: "is not a tag of"},
		{name: "a final reference with a digest", raw: good, tags: image + ":v9.9.9@sha256:" + strings.Repeat("0", 64), want: "has no valid tag"},
		{name: "no final tag", raw: good, tags: "\n", want: "no final tag"},
		{name: "an image of another owner", raw: good, image: "ghcr.io/someone/iterion", want: "is no package of"},
		{name: "a short digest", raw: good, digest: "sha256:abc", want: "not a full sha256 digest"},
		{name: "a short commit", raw: good, commit: "abc1234", want: "not a full commit sha"},
		{name: "a two-line commit", raw: good, commit: commit + "\nnot-a-sha --anything", want: "not a full commit sha"},
		{name: "a two-line digest", raw: good, digest: digestOf(good) + "\nsha256:abc", want: "not a full sha256 digest"},
		{name: "a two-line image", raw: good, image: image + "\nghcr.io/someone/payload", want: "is no package of"},
		{name: "an attestation entry on a real platform", raw: hidden, want: "names a platform"},
		{name: "a final tag in cosign's signature space", raw: good, tags: image + ":v9.9.9\n" + image + ":sha256-" + strings.TrimPrefix(digestOf(good), "sha256:") + ".sig", want: "sha256-* tag space"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newRegistryFixture(t)
			img := cmpOr(tc.image, image)
			digest := cmpOr(tc.digest, digestOf(tc.raw))
			served := tc.served
			if served == nil {
				served = tc.raw
			}
			reg.serve(img+"@"+digest, served)
			r := reg.run(st, map[string]string{"IMAGE": img, "DIGEST": digest, "TAGS": cmpOr(tc.tags, tags), "COMMIT": cmpOr(tc.commit, commit)})
			if tc.want == "" {
				if r.code != 0 {
					t.Fatalf("refused the candidate (exit %d):\n%s", r.code, r.log)
				}
				return
			}
			if r.code == 0 || !strings.Contains(r.log, tc.want) {
				t.Fatalf("exit %d, want a refusal naming %q:\n%s", r.code, tc.want, r.log)
			}
		})
	}
}

// TestTheImageSignerPromotesTheSignedDigestAndReadsItBack runs the
// promotion and the read-back over a fixture registry: the promotion tags
// the signed digest and nothing else, and the read-back refuses a final tag
// whose manifest hashes to anything but the signed digest.
//
// Mutations seen red: the read-back's digest comparison dropped; the
// promotion handed `${IMAGE}:candidate` in place of `${IMAGE}@${DIGEST}`.
func TestTheImageSignerPromotesTheSignedDigestAndReadsItBack(t *testing.T) {
	const image = "ghcr.io/iterion-cloud/iterion"
	signed := candidateIndex("linux/amd64", "linux/arm64")
	digest := digestOf(signed)
	tags := image + ":v9.9.9\n" + image + ":9.9\n"

	reg := newRegistryFixture(t)
	r := reg.run(signerStep(t, "Promote the final tags to the signed digest"), map[string]string{"IMAGE": image, "DIGEST": digest, "TAGS": tags})
	if r.code != 0 {
		t.Fatalf("promotion exit %d:\n%s", r.code, r.log)
	}
	args := strings.Fields(string(mustRead(t, filepath.Join(reg.dir, "capture"))))
	if want := []string{"--tag", image + ":v9.9.9", "--tag", image + ":9.9", image + "@" + digest}; !slices.Equal(args, want) {
		t.Errorf("promotion ran imagetools create %v, want %v", args, want)
	}

	readBack := signerStep(t, "Read every final tag back")
	for _, tc := range []struct {
		name  string
		minor []byte
		want  string
	}{
		{name: "every tag on the signed digest", minor: signed},
		{name: "a tag on a rewritten index", minor: candidateIndex("linux/arm64", "linux/amd64"), want: "not the signed"},
		{name: "a tag that does not resolve", want: "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newRegistryFixture(t)
			reg.serve(image+":v9.9.9", signed)
			if tc.minor != nil {
				reg.serve(image+":9.9", tc.minor)
			}
			r := reg.run(readBack, map[string]string{"DIGEST": digest, "TAGS": tags})
			if tc.want == "" {
				if r.code != 0 {
					t.Fatalf("refused (exit %d):\n%s", r.code, r.log)
				}
				return
			}
			if r.code == 0 || !strings.Contains(r.log, tc.want) {
				t.Fatalf("exit %d, want a refusal naming %q:\n%s", r.code, tc.want, r.log)
			}
		})
	}
}

// imageJob is a job of an image workflow as these guards read it: steps, or
// a call of a reusable workflow.
type imageJob struct {
	If          string            `yaml:"if"`
	Needs       yaml.Node         `yaml:"needs"`
	Uses        string            `yaml:"uses"`
	With        map[string]string `yaml:"with"`
	Permissions map[string]string `yaml:"permissions"`
	Outputs     map[string]string `yaml:"outputs"`
	Steps       []exactStep       `yaml:"steps"`
}

type imageWorkflow struct {
	On          yaml.Node           `yaml:"on"`
	Permissions yaml.Node           `yaml:"permissions"`
	Jobs        map[string]imageJob `yaml:"jobs"`
}

// yamlDeref is a node as GitHub reads it: an alias is the node of the anchor
// it names (GitHub resolves YAML anchors in a workflow).
func yamlDeref(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	return n
}

// yamlKeyValue is a key or an item as GitHub reads it: an alias is the value
// of the anchor it names, not the anchor's name.
func yamlKeyValue(n *yaml.Node) string {
	return yamlDeref(n).Value
}

// triggers lists, sorted, the events of an `on:` in each form GitHub
// accepts: a scalar (`on: push`), a sequence (`on: [push, pull_request]`)
// or a mapping of events to their filters.
func (wf imageWorkflow) triggers() []string {
	var events []string
	on := yamlDeref(&wf.On)
	switch on.Kind {
	case yaml.ScalarNode:
		events = append(events, on.Value)
	case yaml.SequenceNode:
		for _, n := range on.Content {
			events = append(events, yamlKeyValue(n))
		}
	case yaml.MappingNode:
		for i := 0; i < len(on.Content); i += 2 {
			events = append(events, yamlKeyValue(on.Content[i]))
		}
	}
	slices.Sort(events)
	return events
}

func readImageWorkflow(t *testing.T, name string) imageWorkflow {
	t.Helper()
	var wf imageWorkflow
	if err := yamlSingle(mustRead(t, filepath.Join(workflowDir, name)), &wf); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return wf
}

// imageRefWrite matches a command that writes a tag: a push, an index
// creation, a build that pushes.
var imageRefWrite = regexp.MustCompile(`\bimagetools\s+create\b|\bdocker\s+(?:image\s+)?push\b|--push\b`)

// buildImageJobs are _build-image.yml's jobs and the permissions each holds:
// amd64 holds id-token for buildd's route auth, sign for the signer's
// keyless signature; no other job holds one.
var buildImageJobs = map[string]map[string]string{
	"pr-validate": {"contents": "read", "packages": "read"},
	"amd64":       {"contents": "read", "packages": "write", "id-token": "write"},
	"arm64":       {"contents": "read", "packages": "write"},
	"merge":       {"contents": "read", "packages": "write"},
	"sign":        {"packages": "write", "id-token": "write"},
}

// buildImageWriteLines are the only write commands a run step of
// _build-image.yml runs, by job and step, in order: the fast path's final
// tags, the merge's dry run of the candidate index then its push, from the
// build digests, and the PR validation's bake, which loads into the local
// daemon.
var buildImageWriteLines = map[string]map[string][]string{
	"pr-validate": {"Qualify finalizer with candidate app (no push)": {`docker buildx bake -f "$RUNNER_TEMP/finalizer-candidate.json" final`}},
	"amd64":       {"Publish final tags (single-arch fast path)": {`docker buildx imagetools create "${tflags[@]}" "${IMAGE_REF}:${SHA}-${BUILD_RUN_ID}-amd64"`}},
	"merge": {"Create multi-arch index from per-arch staging manifests": {
		`index="$(docker buildx imagetools create --dry-run -t "$candidate" "${IMAGE_REF}@${AMD64_DIGEST}" "${IMAGE_REF}@${ARM64_DIGEST}")"`,
		`docker buildx imagetools create -t "$candidate" "${IMAGE_REF}@${AMD64_DIGEST}" "${IMAGE_REF}@${ARM64_DIGEST}"`,
	}},
}

// buildImageStagingTags are the tags the build actions of _build-image.yml
// push: each architecture's staging tag; the PR validation pushes nothing.
var buildImageStagingTags = map[string]string{
	"amd64": "${{ env.IMAGE_REF }}:${{ github.sha }}-${{ github.run_id }}-amd64",
	"arm64": "${{ env.IMAGE_REF }}:${{ github.sha }}-${{ github.run_id }}-arm64",
}

// fastPathTags are the single-arch fast path's metadata-action tags: the
// branch, and `:edge` on main. No semver or tag type: a release tag is the
// signer's.
const fastPathTags = "type=ref,event=branch\ntype=raw,value=edge,enable=${{ github.ref == format('refs/heads/{0}', 'main') }}\n"

// permissionRank orders a permission level: a nested reusable workflow's
// job gets at most what its calling job grants.
var permissionRank = map[string]int{"none": 0, "read": 1, "write": 2}

// TestAMultiarchBuildPublishesOnlyThroughTheSigner holds _build-image.yml's
// release path. Its jobs are exactly buildImageJobs, each with exactly its
// permissions, none at the workflow level, and the sign job grants what
// _sign-image.yml's jobs request. Every step of every job is read for
// writes (stepShipMarkers and imageRefWrite): the build actions push their
// staging tag only (the PR validation pushes nothing), and a run step's
// one write is its buildImageWriteLines line, the fast path's under
// `if: ${{ !inputs.multiarch }}`, reading the fasttags step's branch and
// `:edge` tags alone. Merge holds no OIDC token, writes one tag, this run's
// candidate, and hands the candidate's image and digest and the final tags
// on as job outputs; the sign job calls _sign-image.yml with exactly those,
// the build commit and the ref name, whenever merge ran.
//
// Mutations seen red: `id-token: write` back on merge, and on arm64; the
// merge step's `-t "$candidate"` replaced by the final tags; the sign job's
// digest input read from `needs.merge.outputs.tags`; the fast path's `if:`
// dropped; a `publish-latest` job that runs `docker buildx imagetools
// create -t "${IMAGE_REF}:latest" "${IMAGE_REF}:${SHA}-${BUILD_RUN_ID}-candidate"`;
// `type=semver,pattern={{version}}` added to the fast-path tags.
func TestAMultiarchBuildPublishesOnlyThroughTheSigner(t *testing.T) {
	const name = "_build-image.yml"
	wf := readImageWorkflow(t, name)
	var findings []string
	if keys := slices.Sorted(maps.Keys(wf.Jobs)); !slices.Equal(keys, slices.Sorted(maps.Keys(buildImageJobs))) {
		findings = append(findings, fmt.Sprintf("%s has jobs %v, want exactly %v: a new job is read here first", name, keys, slices.Sorted(maps.Keys(buildImageJobs))))
	}
	if wf.Permissions.Kind != 0 {
		findings = append(findings, fmt.Sprintf("%s grants permissions at the workflow level: each job names its own", name))
	}
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		job := wf.Jobs[jobName]
		if want := buildImageJobs[jobName]; !maps.Equal(job.Permissions, want) {
			findings = append(findings, fmt.Sprintf("%s job %s holds %v, want exactly %v", name, jobName, job.Permissions, want))
		}
		if job.Uses != "" && jobName != "sign" {
			findings = append(findings, fmt.Sprintf("%s job %s calls %s: only the sign job calls a workflow, the signer", name, jobName, job.Uses))
		}
		for _, st := range job.Steps {
			where := fmt.Sprintf("%s job %s step %q", name, jobName, cmpOr(st.Name, st.Uses))
			markers := stepShipMarkers(st)
			var writes []string
			for _, line := range exactCodeAll(st.Run) {
				if exactShipCommand.MatchString(line) || imageRefWrite.MatchString(line) || (exactImageBuild.MatchString(line) && exactBuildPushes.MatchString(line)) {
					writes = append(writes, strings.TrimSpace(line))
				}
			}
			if len(markers) == 0 && len(writes) == 0 {
				continue
			}
			if exactUsesAny(st.Uses, exactDockerfileBuildActions) {
				tags, _ := st.With["tags"].(string)
				push := fmt.Sprint(st.With["push"])
				staging, pushes := buildImageStagingTags[jobName]
				switch {
				case len(markers) != 1:
					findings = append(findings, fmt.Sprintf("%s ships %v: a build action ships through its push alone", where, markers))
				case pushes && (push != "true" || tags != staging):
					findings = append(findings, fmt.Sprintf("%s pushes %q (push %s), want its staging tag %q only", where, tags, push, staging))
				case !pushes && (push != "false" || tags != ""):
					findings = append(findings, fmt.Sprintf("%s pushes %q (push %s): this job pushes nothing", where, tags, push))
				}
				continue
			}
			want := buildImageWriteLines[jobName][st.Name]
			if len(want) == 0 || st.Uses != "" || !slices.Equal(writes, want) || len(markers) != len(want) {
				findings = append(findings, fmt.Sprintf("%s writes %q (%v): a step of %s writes only its staging tag, the merge's candidate or the fast path's branch tags", where, writes, markers, name))
			}
		}
	}

	amd64 := wf.Jobs["amd64"]
	var fastTags, fastPublish *exactStep
	for i := range amd64.Steps {
		switch amd64.Steps[i].Name {
		case "Compute final tags (single-arch fast path)":
			fastTags = &amd64.Steps[i]
		case "Publish final tags (single-arch fast path)":
			fastPublish = &amd64.Steps[i]
		}
	}
	if fastTags == nil || fastPublish == nil {
		t.Fatalf("%s job amd64 has no fast-path tags or publish step", name)
	}
	wantTagsWith := map[string]any{"images": "${{ env.IMAGE_REF }}", "tags": fastPathTags}
	if fastTags.If != "${{ !inputs.multiarch }}" || !exactUsesAny(fastTags.Uses, []string{"docker/metadata-action@"}) || !maps.Equal(fastTags.With, wantTagsWith) {
		findings = append(findings, fmt.Sprintf("%s fast-path tags run under `if: %s` with %v, want the metadata-action with exactly %v", name, fastTags.If, fastTags.With, wantTagsWith))
	}
	wantPublishEnv := map[string]any{"TAGS": "${{ steps.fasttags.outputs.tags }}", "SHA": "${{ github.sha }}", "BUILD_RUN_ID": "${{ github.run_id }}"}
	if fastPublish.If != "${{ !inputs.multiarch }}" || !maps.Equal(fastPublish.Env, wantPublishEnv) {
		findings = append(findings, fmt.Sprintf("%s fast-path publish runs under `if: %s` with env %v, want `if: ${{ !inputs.multiarch }}` and exactly %v", name, fastPublish.If, fastPublish.Env, wantPublishEnv))
	}

	merge := wf.Jobs["merge"]
	if !strings.Contains(merge.If, "inputs.multiarch") {
		findings = append(findings, fmt.Sprintf("%s job merge runs under `if: %s`, which does not require inputs.multiarch", name, merge.If))
	}
	wantOutputs := map[string]string{"image": "${{ steps.index.outputs.image }}", "digest": "${{ steps.index.outputs.digest }}", "tags": "${{ steps.meta.outputs.tags }}"}
	if !maps.Equal(merge.Outputs, wantOutputs) {
		findings = append(findings, fmt.Sprintf("%s job merge outputs %v, want %v", name, merge.Outputs, wantOutputs))
	}
	for _, st := range merge.Steps {
		for k, v := range st.Env {
			if strings.Contains(fmt.Sprint(v), "steps.meta.outputs.tags") {
				findings = append(findings, fmt.Sprintf("%s job merge step %q reads the final tags into %s: merge writes the candidate tag only", name, st.Name, k))
			}
		}
		if strings.Contains(st.Run, "steps.meta.outputs.tags") {
			findings = append(findings, fmt.Sprintf("%s job merge step %q reaches the final tags", name, st.Name))
		}
		if regexp.MustCompile(`(?m)^\s*candidate=`).MatchString(st.Run) && !strings.Contains(st.Run, `candidate="${IMAGE_REF}:${SHA}-${BUILD_RUN_ID}-candidate"`) {
			findings = append(findings, fmt.Sprintf("%s job merge step %q names its candidate otherwise than <sha>-<run_id>-candidate", name, st.Name))
		}
	}
	sign := wf.Jobs["sign"]
	wantWith := map[string]string{
		"image":   "${{ needs.merge.outputs.image }}",
		"digest":  "${{ needs.merge.outputs.digest }}",
		"tags":    "${{ needs.merge.outputs.tags }}",
		"version": "${{ github.ref_name }}",
		"commit":  "${{ github.sha }}",
	}
	switch {
	case sign.Uses != "./.github/workflows/"+signImageWorkflow:
		findings = append(findings, fmt.Sprintf("%s job sign uses %q, want ./.github/workflows/%s", name, sign.Uses, signImageWorkflow))
	case !maps.Equal(sign.With, wantWith):
		findings = append(findings, fmt.Sprintf("%s job sign passes %v, want %v", name, sign.With, wantWith))
	case sign.If != "${{ !inputs.is-pr && inputs.multiarch && needs.merge.result == 'success' }}" || !slices.Equal(needsOf(t, sign.Needs), []string{"merge"}):
		findings = append(findings, fmt.Sprintf("%s job sign runs under `if: %s` after %v: it runs whenever merge succeeded", name, sign.If, needsOf(t, sign.Needs)))
	}
	signer := readCLIWorkflow(t, filepath.Join(workflowDir, signImageWorkflow))
	for _, jobName := range slices.Sorted(maps.Keys(signer.Jobs)) {
		for scope, level := range signer.Jobs[jobName].Permissions {
			if granted, ok := sign.Permissions[scope]; !ok || permissionRank[granted] < permissionRank[level] {
				findings = append(findings, fmt.Sprintf("%s job %s requests %s: %s, which %s job sign grants as %q: a nested call gets at most its caller's grant", signImageWorkflow, jobName, scope, level, name, granted))
			}
		}
	}
	for _, f := range findings {
		t.Error(f)
	}
}

// TestTheFastPathRefusesAReleaseShapedTag runs the single-arch fast path's
// publish step: a branch named like a release would hand it `:vX.Y.Z`,
// `:X.Y` or `:latest`, which it refuses before any write; a branch or
// `:edge` tag goes through.
//
// Mutation seen red: the refusal's `if` removed from the step.
func TestTheFastPathRefusesAReleaseShapedTag(t *testing.T) {
	wf := readImageWorkflow(t, "_build-image.yml")
	var run string
	for _, st := range wf.Jobs["amd64"].Steps {
		if st.Name == "Publish final tags (single-arch fast path)" {
			run = st.Run
		}
	}
	if run == "" {
		t.Fatal("_build-image.yml job amd64 has no fast-path publish step")
	}
	const image = "ghcr.io/iterion-cloud/iterion"
	for _, tc := range []struct {
		tags   string
		refuse bool
	}{
		{tags: image + ":feature-x", refuse: false},
		{tags: image + ":main " + image + ":edge", refuse: false},
		{tags: image + ":release-v7.0.0", refuse: false},
		{tags: image + ":v7.99.0", refuse: true},
		{tags: image + ":v7.99.0-rc.1", refuse: true},
		{tags: image + ":7.99", refuse: true},
		{tags: image + ":latest", refuse: true},
		{tags: image + ":main " + image + ":v1.2.3", refuse: true},
	} {
		t.Run(tc.tags, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			capture := filepath.Join(dir, "docker-args")
			testfs.WriteExecutable(t, filepath.Join(bin, "docker"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$CAPTURE\"\n"))
			r := runStepText(t, run, dir, map[string]string{
				"PATH":         bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"TAGS":         tc.tags,
				"SHA":          "0123456789abcdef0123456789abcdef01234567",
				"BUILD_RUN_ID": "42",
				"IMAGE_REF":    image,
				"CAPTURE":      capture,
			})
			_, statErr := os.Stat(capture)
			wrote := statErr == nil
			if tc.refuse {
				if r.code == 0 || wrote || !strings.Contains(r.log, "refuses") {
					t.Fatalf("exit %d, docker ran %v: want a refusal before any write\n%s", r.code, wrote, r.log)
				}
				return
			}
			if r.code != 0 || !wrote {
				t.Fatalf("exit %d, docker ran %v: want the tags published\n%s", r.code, wrote, r.log)
			}
			var want []string
			want = append(want, "buildx", "imagetools", "create")
			for _, tag := range strings.Fields(tc.tags) {
				want = append(want, "-t", tag)
			}
			want = append(want, image+":0123456789abcdef0123456789abcdef01234567-42-amd64")
			if got := strings.Fields(string(mustRead(t, capture))); !slices.Equal(got, want) {
				t.Fatalf("docker ran %v, want %v", got, want)
			}
		})
	}
}

// imageBuildCallers are the workflows that publish images through
// _build-image.yml (directly or through _finalize.yml).
var imageBuildCallers = []string{"_finalize.yml", "image.yml", "llm-gateway-image.yml", "release-images.yml", "runner-image.yml", "sandbox-images.yml"}

// imageBuildMultiarch is the `multiarch` input of every job that calls
// _build-image.yml or _finalize.yml, by workflow and job: true goes through
// the signer, false takes the unsigned fast path (branch and `:edge` tags).
// The server is multiarch on a tag, the release runner, finalizes and LLM
// gateway and the sandbox bases always; the main runner, the main LLM gateway
// and the nightly finalizes are `:edge`.
var imageBuildMultiarch = map[string]map[string]string{
	"_finalize.yml":         {"finalize": "${{ inputs.multiarch }}"},
	"image.yml":             {"build": "${{ startsWith(github.ref, 'refs/tags/v') }}"},
	"llm-gateway-image.yml": {"build-llm-gateway": "false"},
	"release-images.yml":    {"build-runner-devbox": "true", "build-llm-gateway": "true", "finalize": "true"},
	"runner-image.yml":      {"build-runner-devbox": "false"},
	"sandbox-images.yml":    {"base-slim": "true", "base-full": "true", "base-sec": "true", "base-browser": "true", "base-rgaa": "true", "finalize": "false"},
}

// releasePackageWriters are the steps that may write to a release package,
// by workflow, job and step name: _build-image.yml's, which
// TestAMultiarchBuildPublishesOnlyThroughTheSigner pins job by job, and
// the signer's promotion. "*" stands for every job or step.
var releasePackageWriters = map[string]map[string]string{
	"_build-image.yml": {"*": "*"},
	signImageWorkflow:  {"sign": "Promote the final tags to the signed digest"},
}

var (
	// imageWriteCommand is a command that writes to a registry.
	imageWriteCommand = regexp.MustCompile(`(?i)\b(?:imagetools\s+create|docker\s+(?:image\s+|manifest\s+)?push|(?:podman|buildah)\s+(?:image\s+|manifest\s+)?push|buildx\s+bake|buildctl\b.*\bpush=true|crane\s+(?:push|copy|cp|append|mutate|tag)|skopeo\s+(?:copy|sync)|oras\s+(?:push|cp|copy|tag)|regctl\s+(?:image\s+(?:copy|import)|tag)|cosign\s+copy|ko\s+(?:build|publish|resolve|apply))\b|--push\b|\bpush=true\b`)
	// imageWriteActions write to a registry.
	imageWriteActions = []string{"docker/build-push-action@", "docker/bake-action@", "iterion-cloud/buildkit-operator@", "redhat-actions/push-to-registry@"}
	// releasePackageWord is a word that names a package: a release
	// package when it is iterion, iterion-runner-devbox,
	// iterion-llm-gateway, iterion-sandbox-* or a name an expansion completes (`iterion-${VARIANT}`).
	releasePackageWord = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_.-])(iterion[A-Za-z0-9_.-]*)(\$?)`)
	// repositoryAsPackage is the repository's name in a registry path,
	// which names the iterion package.
	repositoryAsPackage = regexp.MustCompile(`(?i)ghcr\.io/["']?\$\{*\s*(?:github\.repository|GITHUB_REPOSITORY)\s*\}*(?:[^A-Za-z0-9_]|$)`)
	// repositoryName is the repository's own name outside a registry path:
	// a gate or an identity, no package.
	repositoryName = regexp.MustCompile(`(?i)iterion-cloud/iterion\b`)
)

// releasePackagesNamed lists the release packages text names.
func releasePackagesNamed(text string) []string {
	text = strings.NewReplacer("ghcr.io/iterion-cloud/iterion", "ghcr.io/OWNER/iterion", "GHCR.IO/ITERION-CLOUD/ITERION", "ghcr.io/OWNER/iterion").Replace(text)
	text = repositoryName.ReplaceAllString(text, "REPOSITORY")
	var named []string
	for _, m := range releasePackageWord.FindAllStringSubmatch(text, -1) {
		word := strings.ToLower(strings.TrimRight(m[1], "."))
		if word == "iterion" || word == "iterion-runner-devbox" || word == "iterion-llm-gateway" || strings.HasPrefix(word, "iterion-sandbox-") || (strings.HasSuffix(word, "-") && m[2] == "$") {
			named = append(named, word)
		}
	}
	for _, m := range repositoryAsPackage.FindAllString(text, -1) {
		named = append(named, strings.TrimSpace(m))
	}
	return named
}

// TestEveryReleaseImagePathGoesThroughTheSigner: the workflows that build
// images through _build-image.yml are exactly imageBuildCallers, they pass
// `multiarch` as imageBuildMultiarch pins it, and they publish through it
// alone: none of their own steps writes a tag or ships (stepShipMarkers),
// so every multiarch publication is the nested sign job
// TestAMultiarchBuildPublishesOnlyThroughTheSigner holds. Across every
// workflow, classified or not, a step that writes to a registry in a
// workflow whose code names a release package (iterion,
// iterion-runner-devbox, iterion-llm-gateway, iterion-sandbox-*, or the
// repository as a
// registry path) is one of releasePackageWriters; a reusable workflow
// other than these that writes to a registry takes its package from its
// caller, so it is refused too, the qualification's scratch leg aside
// (TestTheQualificationStaysOnItsScratchPackage pins its package). `on:`
// is read in every form GitHub accepts (imageWorkflow.triggers), so a
// legal `on: push` parses and a scalar `on: workflow_call` is reusable.
//
// The release-package check is a name heuristic over the workflow's text:
// a package name the shell assembles (`${GITHUB_REPOSITORY#*/}`,
// `iter""ion`) escapes it. It narrows who writes a release tag; it does not
// decide which digest is accepted. That guarantee is the verifiers'
// repository, identity, commit and ref pins (TestAwaitServerVerifiesTheSignedDigest,
// TestTheDocumentedVerifyNamesTheSigner): a tag a stray write moves names a
// digest they refuse.
//
// Mutations seen red: a release-images.yml job that runs `docker buildx
// imagetools create -t …/iterion-runner-devbox:vX.Y.Z` itself;
// `multiarch: false` on release-images.yml's runner build; a new
// retag.yml, added to exactImageWorkflows, that runs `docker buildx
// imagetools create -t "ghcr.io/${GITHUB_REPOSITORY_OWNER,,}/iterion:latest" …`;
// a new `_retag-probe.yml` on `on: workflow_call` (scalar) whose step runs
// `docker buildx imagetools create -t "ghcr.io/x/y:latest" …`. And green
// where the map decoding was red: a11y-advisory.yml's `on:` written
// `on: workflow_dispatch`.
func TestEveryReleaseImagePathGoesThroughTheSigner(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(workflowDir, "*.y*ml"))
	if err != nil || len(paths) < 10 {
		t.Fatalf("read %d workflows (err %v)", len(paths), err)
	}
	var callers []string
	writers := 0
	for _, path := range paths {
		name := filepath.Base(path)
		wf := readImageWorkflow(t, name)
		text := strings.Join(exactCodeAll(string(mustRead(t, path))), "\n")
		named := releasePackagesNamed(text)
		reusable := slices.Contains(wf.triggers(), "workflow_call")
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			for _, st := range wf.Jobs[jobName].Steps {
				writes := exactUsesAny(st.Uses, imageWriteActions)
				for _, line := range exactCodeAll(st.Run) {
					writes = writes || imageWriteCommand.MatchString(line)
				}
				for _, v := range st.With {
					if s, ok := v.(string); ok && imageWriteCommand.MatchString(s) {
						writes = true
					}
				}
				if !writes {
					continue
				}
				writers++
				allowed := releasePackageWriters[name]
				if allowed["*"] == "*" || (allowed[jobName] != "" && allowed[jobName] == st.Name) {
					continue
				}
				where := fmt.Sprintf("%s job %s step %q", name, jobName, cmpOr(st.Name, st.Uses))
				switch {
				case len(named) > 0:
					t.Errorf("%s writes to a registry in a workflow that names release packages %v: a release package is written by _build-image.yml and the signer's promotion alone", where, named)
				case reusable && name != qualifyImageWorkflow:
					t.Errorf("%s writes to a registry from a reusable workflow, whose package its caller chooses: a release package is written by _build-image.yml and the signer's promotion alone", where)
				}
			}
		}
		calls := false
		for _, job := range wf.Jobs {
			if job.Uses == "./.github/workflows/_build-image.yml" || job.Uses == "./.github/workflows/_finalize.yml" {
				calls = true
			}
		}
		if !calls {
			continue
		}
		callers = append(callers, name)
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			if job.Uses == "./.github/workflows/_build-image.yml" || job.Uses == "./.github/workflows/_finalize.yml" {
				want, pinned := imageBuildMultiarch[name][jobName]
				if got := job.With["multiarch"]; !pinned || got != want {
					t.Errorf("%s job %s calls %s with multiarch %q, want %q (pinned %v): a release build goes through the signer", name, jobName, job.Uses, got, want, pinned)
				}
			}
			for _, st := range job.Steps {
				markers := stepShipMarkers(st)
				for _, line := range exactCodeAll(st.Run) {
					if imageRefWrite.MatchString(line) {
						markers = append(markers, "writes "+strings.TrimSpace(line))
					}
				}
				if len(markers) > 0 {
					t.Errorf("%s job %s step %q ships itself (%s): a caller of _build-image.yml publishes through it, and its signer", name, jobName, cmpOr(st.Name, st.Uses), strings.Join(markers, ", "))
				}
			}
		}
	}
	slices.Sort(callers)
	if !slices.Equal(callers, imageBuildCallers) {
		t.Errorf("the workflows calling _build-image.yml or _finalize.yml are %v, want %v: a new caller is read here first", callers, imageBuildCallers)
	}
	if writers == 0 {
		t.Fatal("no workflow step writes to a registry: the release-package check reads nothing")
	}
	for name, jobs := range imageBuildMultiarch {
		wf := readImageWorkflow(t, name)
		for jobName := range jobs {
			if _, ok := wf.Jobs[jobName]; !ok {
				t.Errorf("imageBuildMultiarch pins %s job %s, which does not exist", name, jobName)
			}
		}
	}
}

// fakeAwait stands in for docker and cosign in await-server's step.
// `imagetools inspect --format` fails while $SERVED is unset; once set, it
// prints $SERVED_DIGEST on its first call and $MOVED_DIGEST on every later
// one (a counter file), the tag moved after the first read. cosign records
// its arguments, one per line, then a line awaitCallEnd closing the call,
// and exits $COSIGN_EXIT; sleep returns at once.
const fakeAwaitDocker = `#!/bin/sh
[ "$1 $2 $3" = "buildx imagetools inspect" ] || exit 90
[ -n "${SERVED:-}" ] || exit 1
n=$(cat "$COUNTER" 2>/dev/null || echo 0)
echo $((n + 1)) > "$COUNTER"
if [ "$n" -eq 0 ]; then printf '%s\n' "$SERVED_DIGEST"; else printf '%s\n' "$MOVED_DIGEST"; fi
`
const fakeAwaitCosign = `#!/bin/sh
printf '%s\n' "$@" "` + awaitCallEnd + `" >> "$CAPTURE"
exit "$COSIGN_EXIT"
`

// awaitCallEnd closes one cosign call in fakeAwaitCosign's capture.
const awaitCallEnd = "<end of call>"

// TestAwaitServerVerifiesTheSignedDigest runs release-images.yml's
// await-server step with a stand-in registry and cosign: it outputs the
// digest the tag resolved to only once `cosign verify` of that digest
// passes under the signer's identity for this repository, ref and commit,
// every cosign call being exactly that verify, argument for argument (an
// appended `--certificate-identity-regexp`, tried before the exact
// identity, or a repeated pin, whose last value wins, would widen it), and
// it outputs that digest even when the tag moves after the read; it
// refuses a tag whose digest does not verify, and times out on an absent
// tag. The runner and the five finalizes build from that output.
//
// Mutations seen red: the step back to an existence check (the cosign call
// replaced by `true`); the identity's `_sign-image.yml` spelled
// `_build-image.yml`; the runner's ITERION_IMAGE back on
// `iterion:${{ needs.prep.outputs.base_tag }}`; the tag resolved again
// after the verify, its new digest output; the repository pin dropped;
// `--certificate-identity-regexp "^https://"
// --certificate-github-workflow-repository ""` appended to the verify.
func TestAwaitServerVerifiesTheSignedDigest(t *testing.T) {
	const name = "release-images.yml"
	wf := readImageWorkflow(t, name)
	var findings []string
	await := wf.Jobs["await-server"]
	if want := map[string]string{"digest": "${{ steps.verified.outputs.digest }}"}; !maps.Equal(await.Outputs, want) {
		findings = append(findings, fmt.Sprintf("%s job await-server outputs %v, want %v", name, await.Outputs, want))
	}
	if want := map[string]string{"packages": "read"}; !maps.Equal(await.Permissions, want) {
		findings = append(findings, fmt.Sprintf("%s job await-server holds %v, want exactly %v: it reads and verifies", name, await.Permissions, want))
	}
	var step *exactStep
	for i := range await.Steps {
		if await.Steps[i].Name == "Wait for a signed iterion:<tag> (published by image.yml)" {
			step = &await.Steps[i]
		}
	}
	if step == nil {
		t.Fatalf("%s job await-server has no step `Wait for a signed iterion:<tag> (published by image.yml)`", name)
	}
	if !strings.Contains(step.Run, signerIdentityLine) {
		findings = append(findings, fmt.Sprintf("%s job await-server does not spell the signer identity %s", name, signerIdentityLine))
	}
	const digestRef = "ghcr.io/${{ needs.prep.outputs.owner_lc }}/iterion@${{ needs.await-server.outputs.digest }}"
	if got := wf.Jobs["build-runner-devbox"].With["build-args"]; got != "ITERION_IMAGE="+digestRef {
		findings = append(findings, fmt.Sprintf("%s job build-runner-devbox builds with %q, want ITERION_IMAGE=%s", name, got, digestRef))
	}
	if got := wf.Jobs["finalize"].With["iterion_image"]; got != digestRef {
		findings = append(findings, fmt.Sprintf("%s job finalize bakes %q, want %s", name, got, digestRef))
	}
	for _, job := range []string{"build-runner-devbox", "finalize"} {
		if !slices.Contains(needsOf(t, wf.Jobs[job].Needs), "await-server") {
			findings = append(findings, fmt.Sprintf("%s job %s does not need await-server", name, job))
		}
	}
	finalize := readImageWorkflow(t, "_finalize.yml")
	if got := finalize.Jobs["finalize"].With["build-args"]; !strings.Contains(got, "ITERION_IMAGE=${{ inputs.iterion_image }}") {
		findings = append(findings, fmt.Sprintf("_finalize.yml builds with %q: ITERION_IMAGE is the caller's iterion_image", got))
	}
	for _, f := range findings {
		t.Error(f)
	}

	const (
		image  = "ghcr.io/iterion-cloud/iterion"
		ref    = "refs/tags/v9.9.9"
		commit = "0123456789abcdef0123456789abcdef01234567"
	)
	digest := "sha256:" + strings.Repeat("ab", 32)
	moved := "sha256:" + strings.Repeat("cd", 32)
	identity := "https://github.com/iterion-cloud/iterion/.github/workflows/_sign-image.yml@" + ref
	for _, tc := range []struct {
		name          string
		served        bool
		cosignExit    string
		wantCode      int
		wantOutput    bool
		wantLogSubstr string
	}{
		{name: "a signed tag", served: true, cosignExit: "0", wantOutput: true},
		{name: "a tag that does not verify", served: true, cosignExit: "1", wantCode: 1, wantLogSubstr: "carries no signature of " + identity},
		{name: "no tag", cosignExit: "0", wantCode: 1, wantLogSubstr: "timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			testfs.WriteExecutable(t, filepath.Join(bin, "docker"), []byte(fakeAwaitDocker))
			testfs.WriteExecutable(t, filepath.Join(bin, "cosign"), []byte(fakeAwaitCosign))
			testfs.WriteExecutable(t, filepath.Join(bin, "sleep"), []byte("#!/bin/sh\n"))
			capture := filepath.Join(dir, "cosign-args")
			env := map[string]string{
				"PATH":              bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"IMAGE":             image,
				"TAG":               "v9.9.9",
				"GITHUB_REPOSITORY": "iterion-cloud/iterion",
				"GITHUB_REF":        ref,
				"GITHUB_SHA":        commit,
				"SERVED_DIGEST":     digest,
				"MOVED_DIGEST":      moved,
				"COUNTER":           filepath.Join(dir, "inspect-count"),
				"COSIGN_EXIT":       tc.cosignExit,
				"CAPTURE":           capture,
			}
			if tc.served {
				env["SERVED"] = "1"
			}
			for k := range step.Env {
				if _, ok := env[k]; !ok {
					t.Fatalf("the step reads %s, which the test does not set", k)
				}
			}
			r := runStepText(t, step.Run, dir, env)
			if r.code != tc.wantCode || !strings.Contains(r.log, tc.wantLogSubstr) {
				t.Fatalf("exit %d, want %d naming %q:\n%s", r.code, tc.wantCode, tc.wantLogSubstr, r.log)
			}
			if got := r.output["digest"]; (got == digest) != tc.wantOutput || (!tc.wantOutput && got != "") {
				t.Fatalf("digest output %q, want %q only for a verified tag: the digest verified, not what the tag names afterwards", got, digest)
			}
			if !tc.served {
				return
			}
			want := []string{"verify", image + "@" + digest, "--certificate-identity", identity, "--certificate-oidc-issuer", "https://token.actions.githubusercontent.com", "--certificate-github-workflow-repository", "iterion-cloud/iterion", "--certificate-github-workflow-sha", commit}
			lines := strings.Split(strings.TrimSuffix(string(mustRead(t, capture)), "\n"), "\n")
			calls := 0
			for len(lines) > 0 {
				end := slices.Index(lines, awaitCallEnd)
				if end < 0 {
					t.Fatalf("cosign capture %q does not close its last call", lines)
				}
				if args := lines[:end]; !slices.Equal(args, want) {
					t.Fatalf("cosign call %d ran %q, want exactly %q", calls+1, args, want)
				}
				lines = lines[end+1:]
				calls++
			}
			if calls == 0 {
				t.Fatal("the step never ran cosign")
			}
		})
	}
}

// documentedVerify is a cosign verify command of a document: the verb and
// its image argument, then its flags, on one logical line.
var documentedVerify = regexp.MustCompile(`\bcosign\s+verify(?:-attestation)?\s+\S+`)

// The runbook's verification: the script call it gives, the identity a
// prose verify may name and the pins each carries.
const (
	// runbookScriptCall is how the runbook verifies a release image: the
	// script decides the identity from the tag's tree and pins everything.
	runbookScriptCall = `scripts/ci/verify-release-image.sh "$TAG" "$PACKAGE"`
	runbookSigner     = "https://github.com/iterion-cloud/iterion/.github/workflows/_sign-image.yml@refs/tags/${TAG}"
	// runbookRule is the rule the runbook states for the former identity.
	runbookRule = "never for a later tag, whatever fails"
	// runbookFormerRepository is what the runbook states about the releases
	// built before the move to iterion-cloud.
	runbookFormerRepository = "The script refuses the releases built under SocialGouv, v7.55.0 and before"
)

// runbookIdentityWorkflow is a workflow whose name, in the runbook's code
// outside a pinned verify, would decide an identity in prose.
var runbookIdentityWorkflow = regexp.MustCompile(`_(?:sign|build)-image\.yml`)

var runbookPins = map[string]string{
	"--certificate-oidc-issuer":                "https://token.actions.githubusercontent.com",
	"--certificate-github-workflow-repository": "iterion-cloud/iterion",
	"--certificate-github-workflow-sha":        "${COMMIT}",
	"--certificate-github-workflow-ref":        "refs/tags/${TAG}",
}

// runbookCode lists the logical lines of a markdown text's code blocks.
func runbookCode(text string) []string {
	var code, block []string
	inCode := false
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if inCode {
				code = append(code, exactCodeAll(strings.Join(block, "\n"))...)
				block = nil
			}
			inCode = !inCode
		} else if inCode {
			block = append(block, line)
		}
	}
	return code
}

// TestTheDocumentedVerifyNamesTheSigner: the deployment runbook verifies a
// release image by running scripts/ci/verify-release-image.sh
// (runbookScriptCall), which decides the identity from the tag's tree and
// pins every value (TestTheReleaseImageVerifyScriptDecidesFromTheTagsTree
// runs it). The runbook's code decides no identity itself: no line names
// `_sign-image.yml` or `_build-image.yml` but a `cosign verify`, and every
// `cosign verify` it still shows names exactly the signer's identity (no
// identity regexp) and pins the issuer, repository, workflow SHA and
// workflow ref. The rule that the former identity is never for a later tag
// stays stated (runbookRule), and so does the refusal of the releases built
// under SocialGouv (runbookFormerRepository).
//
// Mutations seen red: the script call removed; the former
// `gh api …/_build-image.yml?ref=${TAG} --jq .content | base64 -d | grep -q
// '_sign-image.yml'` block put back; a `cosign verify
// ghcr.io/iterion-cloud/iterion@${DIGEST} --certificate-identity <signer>`
// block without pins; the same block naming `_build-image.yml` with every
// pin; the sentence on the releases built under SocialGouv removed.
func TestTheDocumentedVerifyNamesTheSigner(t *testing.T) {
	const path = "../../docs/cloud-deployment.md"
	text := string(mustRead(t, path))
	code := runbookCode(text)
	if !slices.Contains(code, runbookScriptCall) {
		t.Errorf("%s does not verify with %s: the script decides the identity and pins every value", path, runbookScriptCall)
	}
	if !strings.Contains(strings.Join(strings.Fields(text), " "), runbookRule) {
		t.Errorf("%s does not state that the former identity is valid %q", path, runbookRule)
	}
	if !strings.Contains(strings.Join(strings.Fields(text), " "), runbookFormerRepository) {
		t.Errorf("%s does not state %q: the repository pin refuses them, and an operator reading the runbook must know it", path, runbookFormerRepository)
	}
	verifies := 0
	for _, line := range code {
		if !documentedVerify.MatchString(line) {
			if m := runbookIdentityWorkflow.FindString(line); m != "" {
				t.Errorf("%s names %s in code outside a pinned verify: the identity is the script's decision, not the runbook's (%q)", path, m, line)
			}
			continue
		}
		verifies++
		words := strings.Fields(line)
		flags := map[string][]string{}
		for j := 0; j < len(words); j++ {
			w := words[j]
			if !strings.HasPrefix(w, "-") {
				continue
			}
			key, value, inline := strings.Cut(w, "=")
			if !inline && j+1 < len(words) && !strings.HasPrefix(words[j+1], "-") {
				j++
				value = words[j]
			}
			flags[key] = append(flags[key], exactUnquote(value))
		}
		for key := range flags {
			if strings.Contains(key, "regexp") {
				t.Errorf("%s verify %d passes %s: a documented verify names exact values (%q)", path, verifies, key, line)
			}
		}
		for key, want := range runbookPins {
			if got := flags[key]; !slices.Equal(got, []string{want}) {
				t.Errorf("%s verify %d pins %s %v, want %q (%q)", path, verifies, key, got, want, line)
			}
		}
		if got := flags["--certificate-identity"]; !slices.Equal(got, []string{runbookSigner}) {
			t.Errorf("%s verify %d names identities %v, want exactly the signer's %q: any other is the script's decision (%q)", path, verifies, got, runbookSigner, line)
		}
	}
}

// usesWorkflow is a workflow file as GitHub decodes it: the uses of every
// job and of every step.
type usesWorkflow struct {
	Jobs map[string]struct {
		Uses  string `yaml:"uses"`
		Steps []struct {
			Uses string `yaml:"uses"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

// TestTheQualificationStaysOnItsScratchPackage: release-qualification.yml
// runs on dispatch alone, grants nothing at the workflow level and calls
// _qualify-image.yml, which no other workflow calls (read from the decoded
// `uses:` values, so an escape in a quoted scalar spells the same name) and
// which runs on workflow_call alone; every reference _qualify-image.yml
// writes is in the iterion-qualification package, a name it spells itself
// on its one `image=` line.
//
// Mutations seen red: a `pull_request:` trigger on release-qualification.yml;
// the package spelled `iterion` in _qualify-image.yml; a job of image.yml
// calling `"./.github/workflows/_qualify-image.ym\x6c"`; a second
// `image="ghcr.io/x/iterion"; : iterion-qualification` line after the pinned
// one.
func TestTheQualificationStaysOnItsScratchPackage(t *testing.T) {
	dispatch := readImageWorkflow(t, qualificationWorkflow)
	var findings []string
	if keys := dispatch.triggers(); !slices.Equal(keys, []string{"workflow_dispatch"}) {
		findings = append(findings, fmt.Sprintf("%s is triggered by %v, want workflow_dispatch alone", qualificationWorkflow, keys))
	}
	if dispatch.Permissions.Kind != yaml.MappingNode || len(dispatch.Permissions.Content) != 0 {
		findings = append(findings, fmt.Sprintf("%s does not set `permissions: {}`: each job names its own", qualificationWorkflow))
	}
	for name, job := range dispatch.Jobs {
		if job.Uses != "./.github/workflows/"+qualifyImageWorkflow || len(job.Steps) != 0 {
			findings = append(findings, fmt.Sprintf("%s job %s is not a call of %s", qualificationWorkflow, name, qualifyImageWorkflow))
		}
	}
	leg := readImageWorkflow(t, qualifyImageWorkflow)
	if keys := leg.triggers(); !slices.Equal(keys, []string{"workflow_call"}) {
		findings = append(findings, fmt.Sprintf("%s is triggered by %v, want workflow_call alone", qualifyImageWorkflow, keys))
	}
	paths, err := filepath.Glob(filepath.Join(workflowDir, "*.y*ml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		name := filepath.Base(path)
		if name == qualificationWorkflow {
			continue
		}
		var wf usesWorkflow
		if err := yamlSingle(mustRead(t, path), &wf); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for jobName, job := range wf.Jobs {
			uses := []string{job.Uses}
			for _, st := range job.Steps {
				uses = append(uses, st.Uses)
			}
			for _, u := range uses {
				if strings.Contains(strings.ToLower(u), strings.ToLower(qualifyImageWorkflow)) {
					findings = append(findings, fmt.Sprintf("%s job %s uses %q: only %s calls %s", name, jobName, u, qualificationWorkflow, qualifyImageWorkflow))
				}
			}
		}
	}
	text := string(mustRead(t, filepath.Join(workflowDir, qualifyImageWorkflow)))
	const imageLine = `image="ghcr.io/$(printf '%s' "$GITHUB_REPOSITORY_OWNER" | tr '[:upper:]' '[:lower:]')/` + qualificationPackage + `"`
	if !strings.Contains(text, imageLine) {
		findings = append(findings, fmt.Sprintf("%s does not set its image as %s", qualifyImageWorkflow, imageLine))
	}
	imageAssign := regexp.MustCompile(`(?:^|[\s;&|(])image=`)
	for _, line := range exactCodeAll(text) {
		if imageAssign.MatchString(line) && strings.TrimSpace(line) != imageLine {
			findings = append(findings, fmt.Sprintf("%s assigns image in %q: its one image assignment is %s", qualifyImageWorkflow, strings.TrimSpace(line), imageLine))
		}
	}
	for _, line := range exactCodeAll(strings.ReplaceAll(text, imageLine, `image="ghcr.io/OWNER/`+qualificationPackage+`"`)) {
		for _, m := range regexp.MustCompile(`ghcr\.io/[^\s"']*`).FindAllString(line, -1) {
			if !strings.HasSuffix(m, "/"+qualificationPackage) {
				findings = append(findings, fmt.Sprintf("%s names %q: it writes the %s package only", qualifyImageWorkflow, m, qualificationPackage))
			}
		}
		if regexp.MustCompile(`(?m)^\s*candidate=`).MatchString(line) && !strings.HasPrefix(strings.TrimSpace(line), `candidate="${image}:`) {
			findings = append(findings, fmt.Sprintf("%s assigns %q: its references derive from the %s image", qualifyImageWorkflow, strings.TrimSpace(line), qualificationPackage))
		}
		if !imageRefWrite.MatchString(line) {
			continue
		}
		for _, f := range strings.Fields(line) {
			if strings.HasPrefix(f, `"`) && strings.Contains(f, ":") && !strings.HasPrefix(f, `"${image}:`) && f != `"$candidate"` && !strings.HasPrefix(f, `"linux/`) && !strings.HasPrefix(f, `"QUALIFICATION_RUN=`) {
				findings = append(findings, fmt.Sprintf("%s writes %s in %q: every reference it writes is ${image}:…", qualifyImageWorkflow, f, strings.TrimSpace(line)))
			}
		}
	}
	sign := leg.Jobs["sign"]
	if sign.Uses != "./.github/workflows/"+signImageWorkflow || sign.With["image"] != "${{ needs.candidate.outputs.image }}" || leg.Jobs["candidate"].Outputs["image"] != "${{ steps.index.outputs.image }}" {
		findings = append(findings, fmt.Sprintf("%s does not hand the signer the candidate job's own image (uses %q, image %q)", qualifyImageWorkflow, sign.Uses, sign.With["image"]))
	}
	if !strings.Contains(text, `echo "image=${image}"`) {
		findings = append(findings, fmt.Sprintf("%s's candidate does not output the image it pushed", qualifyImageWorkflow))
	}
	for _, f := range findings {
		t.Error(f)
	}
}

// fakeQualificationRegistry is a docker stand-in for the qualification's
// candidate step. It logs every call to DOCKER_LOG. A build writes its
// metadata file with digest sha256:<n>, n counting the builds. `imagetools
// create --dry-run` prints INDEX and a newline, as buildx prints the index;
// `imagetools create` stores PUSHED under the reference of its digest and
// SWAPPED under the tag it was given: a concurrent writer re-points the tag.
// STORE_AT, when set, is the reference PUSHED is stored under instead: a
// registry that serves other bytes at a digest.
// `inspect --raw` prints what is stored under a reference, or fails with
// MISSING (default `ERROR: <ref>: not found`); `inspect <ref> --format`
// prints the digest of what is stored under it.
const fakeQualificationRegistry = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$DOCKER_LOG"
key() { printf '%s' "$1" | sha256sum | cut -d' ' -f1; }
[ "$1" = buildx ] || exit 90
case "$2" in
  build)
    meta=""; prev=""
    for a in "$@"; do [ "$prev" = --metadata-file ] && meta="$a"; prev="$a"; done
    [ -n "$meta" ] || exit 93
    n=$(( $(cat "$REGISTRY/builds" 2>/dev/null || echo 0) + 1 ))
    echo "$n" > "$REGISTRY/builds"
    printf '{"containerimage.digest":"sha256:%064d"}\n' "$n" > "$meta" ;;
  imagetools)
    case "$3" in
      create)
        if [ "$4" = --dry-run ]; then cat "$INDEX"; echo; exit 0; fi
        [ "$4" = -t ] || exit 94
        tag="$5"
        image="${tag%:*}"
        cp "$PUSHED" "$REGISTRY/$(key "${STORE_AT:-${image}@sha256:$(sha256sum < "$PUSHED" | cut -d' ' -f1)}")"
        cp "$SWAPPED" "$REGISTRY/$(key "$tag")" ;;
      inspect)
        if [ "${5:-}" = --format ]; then
          f="$REGISTRY/$(key "$4")"
          [ -f "$f" ] || { echo "ERROR: $4: not found" >&2; exit 1; }
          echo "sha256:$(sha256sum < "$f" | cut -d' ' -f1)"; exit 0
        fi
        [ "$4" = --raw ] || exit 91
        f="$REGISTRY/$(key "$5")"
        if [ -f "$f" ]; then cat "$f"; exit 0; fi
        echo "${MISSING:-ERROR: $5: not found}" >&2; exit 1 ;;
      *) exit 92 ;;
    esac ;;
  *) exit 95 ;;
esac
`

// TestTheQualificationCandidateDigestComesFromItsBytes runs the
// qualification's candidate step over a registry whose candidate tag a
// concurrent writer re-points: the digest handed to the signer is the hash
// of the index the step created from its builds' digests, never what a tag
// resolves to; every reference the step writes or creates from is in the
// iterion-qualification package; a final tag is taken as absent only on a
// not-found answer.
//
// Mutations seen red: the candidate digest read back from the candidate tag
// (`imagetools inspect "$candidate" --format '{{.Manifest.Digest}}'`); the
// read-back of the computed digest dropped; the absence check written back
// as `if docker buildx imagetools inspect "$ref" > /dev/null 2>&1`.
func TestTheQualificationCandidateDigestComesFromItsBytes(t *testing.T) {
	wf := readCLIWorkflow(t, filepath.Join(workflowDir, qualifyImageWorkflow))
	_, st := cliStepWith(t, wf.Jobs["candidate"], "id index", func(s cliStep) bool { return s.ID == "index" })
	const image = "ghcr.io/iterion-cloud/" + qualificationPackage
	index := candidateIndex("linux/amd64", "linux/arm64")
	swapped := candidateIndex("linux/amd64", "linux/arm64", "linux/s390x")
	run := "42-1-promote"
	for _, tc := range []struct {
		name    string
		pushed  []byte
		storeAt string
		missing string
		present string
		want    string
	}{
		{name: "the created index, its tag re-pointed", pushed: index},
		{name: "the registry stored other bytes", pushed: swapped, want: "not found"},
		{name: "the registry serves other bytes at the computed digest", pushed: swapped, storeAt: image + "@" + digestOf(index), want: "the pushed index is not the one computed"},
		{name: "a final tag the registry cannot answer for", pushed: index, missing: "ERROR: unexpected status from HEAD request: 429 Too Many Requests", want: "cannot tell whether"},
		{name: "a final tag already present", pushed: index, present: image + ":" + run + "-minor", want: "exists before the signer ran"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newRegistryFixture(t)
			testfs.WriteExecutable(t, filepath.Join(reg.dir, "bin", "docker"), []byte(fakeQualificationRegistry))
			files := map[string][]byte{"index": index, "pushed": tc.pushed, "swapped": swapped}
			for name, raw := range files {
				if err := os.WriteFile(filepath.Join(reg.dir, name), raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.present != "" {
				reg.serve(tc.present, index)
			}
			dlog := filepath.Join(reg.dir, "docker.log")
			r := reg.run(st, map[string]string{
				"SCENARIO": "promote", "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
				"INDEX": filepath.Join(reg.dir, "index"), "PUSHED": filepath.Join(reg.dir, "pushed"), "SWAPPED": filepath.Join(reg.dir, "swapped"),
				"DOCKER_LOG": dlog, "MISSING": tc.missing, "STORE_AT": tc.storeAt,
			})
			if tc.want != "" {
				if r.code == 0 || !strings.Contains(r.log, tc.want) {
					t.Fatalf("exit %d, want a refusal naming %q:\n%s", r.code, tc.want, r.log)
				}
				return
			}
			if r.code != 0 {
				t.Fatalf("candidate step exit %d:\n%s", r.code, r.log)
			}
			if got, want := r.output["digest"], digestOf(index); got != want {
				t.Errorf("the candidate step hands the signer %s, want %s, the hash of the index it created (the re-pointed tag is at %s)", got, want, digestOf(swapped))
			}
			calls := strings.Split(strings.TrimSpace(string(mustRead(t, dlog))), "\n")
			var creates int
			for _, call := range calls {
				for _, f := range strings.Fields(call) {
					if strings.Contains(f, "ghcr.io") && !strings.HasPrefix(f, image+":") && !strings.HasPrefix(f, image+"@") {
						t.Errorf("the candidate step names %q in `docker %s`: every reference it writes or reads is in %s", f, call, image)
					}
				}
				if strings.HasPrefix(call, "buildx imagetools create") {
					creates++
					for n := 1; n <= 2; n++ {
						if src := fmt.Sprintf("%s@sha256:%064d", image, n); !strings.Contains(call, src) {
							t.Errorf("`docker %s` does not create the index from the build digest %s", call, src)
						}
					}
				}
			}
			if creates != 2 {
				t.Errorf("the candidate step ran imagetools create %d times, want the dry run and the push:\n%s", creates, strings.Join(calls, "\n"))
			}
		})
	}
}

// TestTheReleaseCandidateDigestComesFromItsBytes runs _build-image.yml's
// merge step over a registry whose candidate tag a concurrent writer
// re-points: the digest handed to the signer is the hash of the index the
// step created from the two build jobs' digests, never what a tag resolves
// to. Each build job outputs its build step's digest and the merge step
// reads exactly those outputs; a digest that is not a full sha256 is
// refused before anything is created.
//
// Mutations seen red: the candidate digest read back from the candidate tag
// (`imagetools inspect "$candidate" --format '{{.Manifest.Digest}}'`); the
// read-back of the computed digest dropped; the arm64 output read from the
// amd64 build.
func TestTheReleaseCandidateDigestComesFromItsBytes(t *testing.T) {
	wf := readCLIWorkflow(t, filepath.Join(workflowDir, "_build-image.yml"))
	for _, arch := range []string{"amd64", "arm64"} {
		job := wf.Jobs[arch]
		if want := map[string]string{"digest": "${{ steps.build.outputs.digest }}"}; !maps.Equal(job.Outputs, want) {
			t.Errorf("_build-image.yml job %s outputs %v, want %v", arch, job.Outputs, want)
		}
		_, build := cliStepWith(t, job, "id build", func(s cliStep) bool { return s.ID == "build" })
		if !exactUsesAny(build.Uses, exactDockerfileBuildActions) || build.With["push"] != "true" {
			t.Errorf("_build-image.yml job %s step build uses %q with push %q: the digest it outputs is its pushed build's", arch, build.Uses, build.With["push"])
		}
	}
	_, st := cliStepWith(t, wf.Jobs["merge"], "id index", func(s cliStep) bool { return s.ID == "index" })
	wantEnv := map[string]string{
		"SHA":          "${{ github.sha }}",
		"BUILD_RUN_ID": "${{ github.run_id }}",
		"AMD64_DIGEST": "${{ needs.amd64.outputs.digest }}",
		"ARM64_DIGEST": "${{ needs.arm64.outputs.digest }}",
	}
	if !maps.Equal(st.Env, wantEnv) {
		t.Errorf("_build-image.yml merge step env %v, want %v", st.Env, wantEnv)
	}
	const image = "ghcr.io/iterion-cloud/iterion"
	amd64, arm64 := fmt.Sprintf("sha256:%064d", 1), fmt.Sprintf("sha256:%064d", 2)
	index := candidateIndex("linux/amd64", "linux/arm64")
	swapped := candidateIndex("linux/amd64", "linux/arm64", "linux/s390x")
	for _, tc := range []struct {
		name    string
		pushed  []byte
		storeAt string
		amd64   string
		want    string
	}{
		{name: "the created index, its tag re-pointed", pushed: index, amd64: amd64},
		{name: "the registry stored other bytes", pushed: swapped, amd64: amd64, want: "not found"},
		{name: "the registry serves other bytes at the computed digest", pushed: swapped, amd64: amd64, storeAt: image + "@" + digestOf(index), want: "the pushed index is not the one computed"},
		{name: "an amd64 build that reported no digest", pushed: index, want: "the amd64 build reported digest ''"},
		{name: "an amd64 digest on two lines", pushed: index, amd64: amd64 + "\n" + amd64, want: "not a sha256 digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newRegistryFixture(t)
			testfs.WriteExecutable(t, filepath.Join(reg.dir, "bin", "docker"), []byte(fakeQualificationRegistry))
			files := map[string][]byte{"index": index, "pushed": tc.pushed, "swapped": swapped}
			for name, raw := range files {
				if err := os.WriteFile(filepath.Join(reg.dir, name), raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			dlog := filepath.Join(reg.dir, "docker.log")
			r := reg.run(st, map[string]string{
				"IMAGE_REF": image, "SHA": "same-source-sha", "BUILD_RUN_ID": "42",
				"AMD64_DIGEST": tc.amd64, "ARM64_DIGEST": arm64,
				"INDEX": filepath.Join(reg.dir, "index"), "PUSHED": filepath.Join(reg.dir, "pushed"), "SWAPPED": filepath.Join(reg.dir, "swapped"),
				"DOCKER_LOG": dlog, "STORE_AT": tc.storeAt,
			})
			if tc.want != "" {
				if r.code == 0 || !strings.Contains(r.log, tc.want) {
					t.Fatalf("exit %d, want a refusal naming %q:\n%s", r.code, tc.want, r.log)
				}
				return
			}
			if r.code != 0 {
				t.Fatalf("merge step exit %d:\n%s", r.code, r.log)
			}
			if got, want := r.output["digest"], digestOf(index); got != want {
				t.Errorf("the merge step hands the signer %s, want %s, the hash of the index it created (the re-pointed tag is at %s)", got, want, digestOf(swapped))
			}
			if got := r.output["image"]; got != image {
				t.Errorf("the merge step outputs image %q, want %q", got, image)
			}
			calls := strings.Split(strings.TrimSpace(string(mustRead(t, dlog))), "\n")
			var creates int
			for _, call := range calls {
				if !strings.HasPrefix(call, "buildx imagetools create") {
					continue
				}
				creates++
				if !strings.Contains(call, " -t "+image+":same-source-sha-42-candidate ") {
					t.Errorf("`docker %s` does not write this run's candidate tag", call)
				}
				if !strings.HasSuffix(call, " "+image+"@"+amd64+" "+image+"@"+arm64) {
					t.Errorf("`docker %s` does not create the index from the build digests %s and %s", call, amd64, arm64)
				}
			}
			if creates != 2 {
				t.Errorf("the merge step ran imagetools create %d times, want the dry run and the push:\n%s", creates, strings.Join(calls, "\n"))
			}
		})
	}
}

// fakeVerdictDocker answers the verdict's reads: the candidate by digest
// reads; a final tag answers TAG_ANSWER (absent: not found; error: a 429;
// present: the manifest `{}`; rewritten: another manifest).
const fakeVerdictDocker = `#!/bin/sh
case "$*" in
  *"@sha256:"*) echo '{}'; exit 0 ;;
esac
case "$TAG_ANSWER" in
  present) echo '{}'; exit 0 ;;
  rewritten) echo '{"rewritten":true}'; exit 0 ;;
  error) echo "ERROR: unexpected status from HEAD request: 429 Too Many Requests" >&2; exit 1 ;;
  *) echo "ERROR: $5: not found" >&2; exit 1 ;;
esac
`

// fakeVerdictCosign records every call in COSIGN_LOG, one argument per
// line and a cosignCallEnd line after each call, so the test checks the
// arguments themselves. It verifies a signature only under the signer's
// identity and this repository's certificate extension. Under any other
// identity it answers as cosign v2.5.2 does: `verify` exits 12 for
// ErrNoMatchingSignatures (pkg/cosign/verify.go, wrapped in
// cmd/cosign/errors), `verify-attestation` exits 1, its error not wrapped;
// or, when COSIGN_OTHER is set, it prints that and exits 1: a failure that
// is no identity mismatch.
const fakeVerdictCosign = `#!/bin/sh
for a in "$@"; do printf '%s\n' "$a"; done >> "$COSIGN_LOG"
printf '%s\n' '` + cosignCallEnd + `' >> "$COSIGN_LOG"
case "$1" in
  verify|verify-attestation)
    case "$*" in
      *"_sign-image.yml@"*"--certificate-github-workflow-repository iterion-cloud/iterion "*) echo '[{"critical":{}}]'; exit 0 ;;
    esac
    if [ -n "${COSIGN_OTHER:-}" ]; then echo "$COSIGN_OTHER" >&2; exit 1; fi
    if [ "$1" = verify-attestation ]; then
      echo "Error: no matching attestations: none of the expected identities matched what was in the certificate" >&2
      exit 1
    fi
    echo "Error: no matching signatures: none of the expected identities matched what was in the certificate, got subjects [https://github.com/iterion-cloud/iterion/.github/workflows/_sign-image.yml@refs/tags/qualify-1] with issuer https://token.actions.githubusercontent.com" >&2
    exit 12 ;;
esac
exit 1
`

// cosignCallEnd ends one call in fakeVerdictCosign's log.
const cosignCallEnd = "--- end of cosign call ---"

// verdictVerifyOrder is the order the verdict verifies identities in: the
// signer's, then every other workflow on the call path, each expected to
// answer no-match.
var verdictVerifyOrder = []string{"_sign-image.yml", "_qualify-image.yml", "release-qualification.yml", "_build-image.yml"}

// verdictCosignCallFindings checks every cosign call the verdict made, from
// its arguments, not from a substring of them: the subcommand is verify;
// the one positional argument is the candidate by digest; the flags are
// exactly the identity, the issuer, the repository and the commit, each
// given once with its exact value (cosignVerifyArgFindings); and the
// identities follow verdictVerifyOrder from its start.
func verdictCosignCallFindings(calls [][]string, ref, repository, gitRef, sha string) []string {
	var findings []string
	if len(calls) == 0 {
		return []string{"the verdict ran no cosign call"}
	}
	workflows := "https://github.com/" + repository + "/.github/workflows/"
	for i, call := range calls {
		where := fmt.Sprintf("cosign call %d %q", i+1, call)
		if len(call) == 0 || call[0] != "verify" {
			findings = append(findings, where+": want cosign verify")
			continue
		}
		if i >= len(verdictVerifyOrder) {
			findings = append(findings, fmt.Sprintf("%s: the verdict verifies %d identities, want at most %d", where, len(calls), len(verdictVerifyOrder)))
			continue
		}
		want := map[string]string{
			"--certificate-identity":                   workflows + verdictVerifyOrder[i] + "@" + gitRef,
			"--certificate-oidc-issuer":                "https://token.actions.githubusercontent.com",
			"--certificate-github-workflow-repository": repository,
			"--certificate-github-workflow-sha":        sha,
		}
		findings = append(findings, cosignVerifyArgFindings(where, call[1:], ref, want)...)
	}
	return findings
}

// cosignVerifyArgFindings checks the arguments of one cosign verify call,
// after its subcommand: the one positional argument is ref, and the flags
// are exactly want, each given once with its exact value (pflag keeps the
// last of a repeated flag, and cosign tries --certificate-identity-regexp
// before the exact identity, so a second or a regexp flag would neutralise
// a pin; cosign reads an empty pin as no pin).
func cosignVerifyArgFindings(where string, args []string, ref string, want map[string]string) []string {
	var findings []string
	flags := map[string]string{}
	var positional []string
	for j := 0; j < len(args); j++ {
		a := args[j]
		if !strings.HasPrefix(a, "-") {
			positional = append(positional, a)
			continue
		}
		name, value, inline := strings.Cut(a, "=")
		if !inline {
			if j+1 >= len(args) {
				findings = append(findings, fmt.Sprintf("%s: flag %s has no value", where, name))
				break
			}
			j++
			value = args[j]
		}
		if strings.Contains(name, "regexp") {
			findings = append(findings, fmt.Sprintf("%s: %s is a regexp flag: cosign tries it before the exact identity", where, name))
		}
		if _, seen := flags[name]; seen {
			findings = append(findings, fmt.Sprintf("%s: %s is given twice: pflag keeps the last value", where, name))
		}
		if value == "" {
			findings = append(findings, fmt.Sprintf("%s: %s is empty: cosign reads an empty pin as no pin", where, name))
		}
		flags[name] = value
	}
	if !slices.Equal(positional, []string{ref}) {
		findings = append(findings, fmt.Sprintf("%s: positional arguments %q, want exactly %q", where, positional, ref))
	}
	for _, name := range slices.Sorted(maps.Keys(flags)) {
		if w, ok := want[name]; !ok {
			findings = append(findings, fmt.Sprintf("%s: flag %s is not one the caller pins", where, name))
		} else if flags[name] != w {
			findings = append(findings, fmt.Sprintf("%s: %s %q, want %q", where, name, flags[name], w))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if _, ok := flags[name]; !ok {
			findings = append(findings, fmt.Sprintf("%s: %s is missing", where, name))
		}
	}
	return findings
}

// readCosignCalls splits fakeVerdictCosign's log into calls.
func readCosignCalls(t *testing.T, path string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	var call []string
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		if line == cosignCallEnd {
			calls = append(calls, call)
			call = nil
			continue
		}
		call = append(call, line)
	}
	return calls
}

// TestVerdictCosignCallCheckRefusesALooseVerify feeds the argument check
// calls written here: the verdict's own call passes, in both flag
// spellings; a regexp flag, a repeated pin, a dropped pin, an extra flag, a
// second positional argument and another subcommand are each refused.
func TestVerdictCosignCallCheckRefusesALooseVerify(t *testing.T) {
	const (
		ref  = "ghcr.io/iterion-cloud/iterion-qualification@sha256:bb"
		repo = "iterion-cloud/iterion"
		sha  = "cccc"
	)
	identity := "https://github.com/" + repo + "/.github/workflows/_sign-image.yml@refs/tags/qualify-1"
	good := []string{"verify", ref, "--certificate-identity", identity, "--certificate-oidc-issuer", "https://token.actions.githubusercontent.com", "--certificate-github-workflow-repository", repo, "--certificate-github-workflow-sha", sha}
	with := func(extra ...string) []string { return append(slices.Clone(good), extra...) }
	for _, tc := range []struct {
		name string
		call []string
		want string
	}{
		{name: "the verdict's call", call: good},
		{name: "flag=value spelling", call: []string{"verify", "--certificate-identity=" + identity, "--certificate-oidc-issuer=https://token.actions.githubusercontent.com", "--certificate-github-workflow-repository=" + repo, "--certificate-github-workflow-sha=" + sha, ref}},
		{name: "a regexp identity appended", call: with("--certificate-identity-regexp", "^https://"), want: "is a regexp flag"},
		{name: "the repository pin repeated empty", call: with("--certificate-github-workflow-repository", ""), want: "is given twice"},
		{name: "the repository pin dropped", call: good[:len(good)-4], want: "--certificate-github-workflow-repository is missing"},
		{name: "an extra flag", call: with("--insecure-ignore-tlog", "true"), want: "is not one the caller pins"},
		{name: "a second positional", call: with("ghcr.io/other@sha256:aa"), want: "positional arguments"},
		{name: "another subcommand", call: append([]string{"verify-blob"}, good[1:]...), want: "want cosign verify"},
		{name: "another identity value", call: []string{"verify", ref, "--certificate-identity", identity + "x", "--certificate-oidc-issuer", "https://token.actions.githubusercontent.com", "--certificate-github-workflow-repository", repo, "--certificate-github-workflow-sha", sha}, want: "--certificate-identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(verdictCosignCallFindings([][]string{tc.call}, ref, repo, "refs/tags/qualify-1", sha), "\n")
			if tc.want == "" {
				if got != "" {
					t.Fatalf("refused the verdict's call:\n%s", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("findings %q, want one naming %q", got, tc.want)
			}
		})
	}
}

// fakeVerdictGH prints GH_JOBS for the run attempt's jobs listing.
const fakeVerdictGH = `#!/bin/sh
[ "$1" = api ] || exit 90
case "$*" in
  *"repos/iterion-cloud/iterion/actions/runs/7/attempts/2/jobs"*) cat "$GH_JOBS" ;;
  *) echo "unexpected gh call: $*" >&2; exit 91 ;;
esac
`

// signerJobSteps writes the jobs API's steps of the sign job for a run that
// stopped at step `failed` (a name of signerSteps): the steps before it
// succeeded, the later ones skipped, the runner's own steps around them.
func signerJobSteps(failed string, override map[string]string) string {
	var steps []string
	add := func(name, conclusion string) {
		if c, ok := override[name]; ok {
			conclusion = c
		}
		steps = append(steps, fmt.Sprintf(`{"name":%q,"number":%d,"status":"completed","conclusion":%q}`, name, len(steps)+1, conclusion))
	}
	add("Set up job", "success")
	state := "success"
	for _, st := range signerSteps() {
		name := st.Name
		if name == "" {
			name = "Run " + st.Uses
		}
		if name == failed {
			add(name, "failure")
			state = "skipped"
		} else {
			add(name, state)
		}
	}
	add("Post Login to GHCR", "success")
	add("Complete job", "success")
	return "[" + strings.Join(steps, ",") + "]"
}

// TestTheQualificationVerdictProvesWhereTheSignerFailed runs the verdict
// step over the jobs API, cosign and a registry. In failed-signature it
// holds that the signer's sign job failed at its verify step, every step
// before it green and the promotion and the read-back skipped, and that no
// final tag exists, a tag counting as absent only on a not-found answer. In
// promote it holds that every final tag reads back at the candidate digest.
// In both, the signature verifies under the signer's identity, and a
// negative under another identity counts only as cosign's no-match answer.
// Every cosign call is checked from its parsed arguments
// (verdictCosignCallFindings): each pin given once with its exact value, the
// certificate's repository among them, and no regexp flag.
//
// Mutations seen red: the jobs API check dropped from the verdict; the
// absence check written back as `if docker buildx imagetools inspect "$ref"
// > /dev/null 2>&1`; the repository pin dropped from the verdict's verify();
// the promote read-back comparison replaced by `true`; the negative identity
// check written back as `if verify "$other"; then …; fi`;
// `--certificate-identity-regexp "^https://"
// --certificate-github-workflow-repository ""` appended to verify().
func TestTheQualificationVerdictProvesWhereTheSignerFailed(t *testing.T) {
	wf := readCLIWorkflow(t, filepath.Join(workflowDir, qualifyImageWorkflow))
	if want := map[string]string{"packages": "read", "actions": "read"}; !maps.Equal(wf.Jobs["verdict"].Permissions, want) {
		t.Errorf("%s job verdict holds %v, want exactly %v", qualifyImageWorkflow, wf.Jobs["verdict"].Permissions, want)
	}
	_, st := cliStepWith(t, wf.Jobs["verdict"], "named Check what the scenario proves", func(s cliStep) bool { return s.Name == "Check what the scenario proves" })
	const image = "ghcr.io/iterion-cloud/" + qualificationPackage
	const verifyStep = "Verify the signature under the signer identity"
	job := func(name, steps string) string { return fmt.Sprintf(`{"name":%q,"steps":%s}`, name, steps) }
	atVerify := job("qualify / sign / sign", signerJobSteps(verifyStep, nil))
	sbomJob := job("qualify / sign / sbom", `[{"name":"Set up job","number":1,"conclusion":"success"}]`)
	promoted := digestOf([]byte("{}\n"))
	for _, tc := range []struct {
		name, jobs, tags, want string
		promote                bool
		cosignOther            string
	}{
		{name: "failed at its verify step, no final tag", jobs: sbomJob + "\n" + atVerify},
		{name: "failed at the sign step", jobs: job("qualify / sign / sign", signerJobSteps("Sign and attest the candidate digest (cosign keyless OIDC)", nil)), want: "did not fail at its verify step"},
		{name: "failed at the candidate check", jobs: job("qualify / sign / sign", signerJobSteps("Check the candidate index", nil)), want: "did not fail at its verify step"},
		{name: "the promotion ran after a failed verify", jobs: job("qualify / sign / sign", signerJobSteps(verifyStep, map[string]string{"Promote the final tags to the signed digest": "success"})), want: "did not fail at its verify step"},
		{name: "no signer job in the attempt", jobs: sbomJob, want: "want one signer sign job"},
		{name: "a final tag the registry cannot answer for", jobs: atVerify, tags: "error", want: "cannot tell whether"},
		{name: "a final tag present", jobs: atVerify, tags: "present", want: "exists after a failed verification"},
		{name: "another identity fails on a TUF error", jobs: atVerify, cosignOther: "Error: unable to update TUF root: dial tcp: lookup tuf-repo-cdn.sigstore.dev: i/o timeout", want: "something other than an identity mismatch"},
		{name: "promote: every final tag at the candidate", promote: true, tags: "present"},
		{name: "promote: a final tag at another digest", promote: true, tags: "rewritten", want: "promotion rewrote the index"},
		{name: "promote: another identity fails on a TUF error", promote: true, tags: "present", cosignOther: "Error: unable to update TUF root: i/o timeout", want: "something other than an identity mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newRegistryFixture(t)
			bin := filepath.Join(reg.dir, "bin")
			testfs.WriteExecutable(t, filepath.Join(bin, "docker"), []byte(fakeVerdictDocker))
			testfs.WriteExecutable(t, filepath.Join(bin, "cosign"), []byte(fakeVerdictCosign))
			testfs.WriteExecutable(t, filepath.Join(bin, "gh"), []byte(fakeVerdictGH))
			cosignLog := filepath.Join(reg.dir, "cosign.log")
			jobs := filepath.Join(reg.dir, "jobs.json")
			if err := os.WriteFile(jobs, []byte(tc.jobs+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			scenario, result, digest := "failed-signature", "failure", "sha256:"+strings.Repeat("b", 64)
			if tc.promote {
				scenario, result, digest = "promote", "success", promoted
			}
			r := reg.run(st, map[string]string{
				"SCENARIO": scenario, "SIGN_RESULT": result, "IMAGE": image,
				"DIGEST": digest, "TAGS": image + ":7-2-" + scenario + "\n" + image + ":7-2-" + scenario + "-minor",
				"GH_TOKEN": "token", "GH_JOBS": jobs, "TAG_ANSWER": tc.tags, "COSIGN_OTHER": tc.cosignOther, "COSIGN_LOG": cosignLog,
				"GITHUB_REPOSITORY": "iterion-cloud/iterion", "GITHUB_REF": "refs/tags/qualify-1", "GITHUB_SHA": strings.Repeat("c", 40),
				"GITHUB_RUN_ID": "7", "GITHUB_RUN_ATTEMPT": "2",
			})
			for _, f := range verdictCosignCallFindings(readCosignCalls(t, cosignLog), image+"@"+digest, "iterion-cloud/iterion", "refs/tags/qualify-1", strings.Repeat("c", 40)) {
				t.Error(f)
			}
			if tc.want == "" {
				if r.code != 0 {
					t.Fatalf("verdict refused (exit %d):\n%s", r.code, r.log)
				}
				return
			}
			if r.code == 0 || !strings.Contains(r.log, tc.want) {
				t.Fatalf("exit %d, want a refusal naming %q:\n%s", r.code, tc.want, r.log)
			}
		})
	}
}

// signerExpr resolves the one `${{ steps.<id>.outputs.<k> }}` or
// `${{ needs.<job>.outputs.<k> }}` a with value of the signer is, after
// `${{ github.run_attempt }}` is written as attempt; a value with no other
// expression resolves to itself.
func signerExpr(t *testing.T, value, attempt string, steps map[string]map[string]string, needs map[string]map[string]string) string {
	t.Helper()
	value = strings.ReplaceAll(value, "${{ github.run_attempt }}", attempt)
	m := regexp.MustCompile(`^\$\{\{ (steps|needs)\.([a-z-]+)\.outputs\.([a-z0-9_-]+) \}\}$`).FindStringSubmatch(value)
	if m == nil {
		if strings.Contains(value, "${{") {
			t.Fatalf("with value %q is not one step or needs output", value)
		}
		return value
	}
	src := steps
	if m[1] == "needs" {
		src = needs
	}
	got, ok := src[m[2]][m[3]]
	if !ok {
		t.Fatalf("%q resolves to nothing", value)
	}
	return got
}

// TestTheSignerArtifactIsOnePerSignedImage: a run can call the signer
// several times (the release images will: one call per image a release
// workflow signs), and an artifact name is unique within a run. It runs
// the sbom job's naming step for two signer calls of one run attempt, with
// two candidate digests, and resolves each call's upload and the sign job's
// download from the workflow's own expressions: the two calls upload under
// different names, each carrying the run attempt, and each sign job
// downloads the name its own sbom job wrote.
//
// Mutation seen red: the upload and download named back to
// `image-sbom-${{ github.run_attempt }}`.
func TestTheSignerArtifactIsOnePerSignedImage(t *testing.T) {
	wf := readCLIWorkflow(t, filepath.Join(workflowDir, signImageWorkflow))
	sbomJob, signJob := wf.Jobs["sbom"], wf.Jobs["sign"]
	_, naming := cliStepWith(t, sbomJob, "id sbom-name", func(s cliStep) bool { return s.ID == "sbom-name" })
	_, upload := cliStepWith(t, sbomJob, "the upload", func(s cliStep) bool { return cliUses(s, "actions/upload-artifact@") })
	_, download := cliStepWith(t, signJob, "the download", func(s cliStep) bool { return cliUses(s, "actions/download-artifact@") })
	const attempt = "3"
	seen := map[string]string{}
	for _, digest := range []string{digestOf([]byte("runner-devbox")), digestOf([]byte("sandbox-node"))} {
		r := runStepText(t, naming.Run, t.TempDir(), map[string]string{"DIGEST": digest, "GITHUB_RUN_ATTEMPT": attempt})
		if r.code != 0 {
			t.Fatalf("naming step for %s: exit %d:\n%s", digest, r.code, r.log)
		}
		steps := map[string]map[string]string{"sbom-name": r.output}
		uploaded := signerExpr(t, upload.With["name"], attempt, steps, nil)
		jobOutputs := map[string]string{}
		for k, v := range sbomJob.Outputs {
			if strings.Contains(v, "steps.sbom-name.") {
				jobOutputs[k] = signerExpr(t, v, attempt, steps, nil)
			}
		}
		downloaded := signerExpr(t, download.With["name"], attempt, nil, map[string]map[string]string{"sbom": jobOutputs})
		if !strings.HasSuffix(uploaded, "-"+attempt) {
			t.Errorf("the call for %s uploads %q, a name without the run attempt %s", digest, uploaded, attempt)
		}
		if downloaded != uploaded {
			t.Errorf("the call for %s uploads %q and its sign job downloads %q: each sign job reads its own sbom job's artifact", digest, uploaded, downloaded)
		}
		if other, dup := seen[uploaded]; dup {
			t.Errorf("the calls for %s and %s both upload %q: a second signer call in one run collides", other, digest, uploaded)
		}
		seen[uploaded] = digest
	}
	r := runStepText(t, naming.Run, t.TempDir(), map[string]string{"DIGEST": digestOf(nil) + "\nx", "GITHUB_RUN_ATTEMPT": attempt})
	if r.code == 0 || !strings.Contains(r.log, "not a full sha256 digest") {
		t.Errorf("the naming step accepts a two-line digest: exit %d:\n%s", r.code, r.log)
	}
}
