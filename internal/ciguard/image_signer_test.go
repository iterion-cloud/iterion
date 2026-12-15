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
// registries, and keep the qualification workflow on its scratch package.
// The release path goes through the signer in a follow-up change (#4360).

const (
	signImageWorkflow     = "_sign-image.yml"
	qualifyImageWorkflow  = "_qualify-image.yml"
	qualificationWorkflow = "release-qualification.yml"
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
				for _, line := range exactCode(st.Run) {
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

// syftRunsIn reports whether a step runs or installs syft.
func syftRunsIn(st cliStep) bool {
	return strings.Contains(st.Run, "syft") || cliUses(st, "anchore/")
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
	On          map[string]yaml.Node `yaml:"on"`
	Permissions yaml.Node            `yaml:"permissions"`
	Jobs        map[string]imageJob  `yaml:"jobs"`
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
	if keys := slices.Sorted(maps.Keys(dispatch.On)); !slices.Equal(keys, []string{"workflow_dispatch"}) {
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
	if keys := slices.Sorted(maps.Keys(leg.On)); !slices.Equal(keys, []string{"workflow_call"}) {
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
	for _, line := range exactCode(text) {
		if imageAssign.MatchString(line) && strings.TrimSpace(line) != imageLine {
			findings = append(findings, fmt.Sprintf("%s assigns image in %q: its one image assignment is %s", qualifyImageWorkflow, strings.TrimSpace(line), imageLine))
		}
	}
	for _, line := range exactCode(strings.ReplaceAll(text, imageLine, `image="ghcr.io/OWNER/`+qualificationPackage+`"`)) {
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
// given once with its exact value (pflag keeps the last of a repeated flag,
// and cosign tries --certificate-identity-regexp before the exact identity,
// so a second or a regexp flag would neutralise a pin); and the identities
// follow verdictVerifyOrder from its start.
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
		flags := map[string]string{}
		var positional []string
		args := call[1:]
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
			flags[name] = value
		}
		if !slices.Equal(positional, []string{ref}) {
			findings = append(findings, fmt.Sprintf("%s: positional arguments %q, want exactly %q", where, positional, ref))
		}
		for _, name := range slices.Sorted(maps.Keys(flags)) {
			if w, ok := want[name]; !ok {
				findings = append(findings, fmt.Sprintf("%s: flag %s is not one the verdict pins", where, name))
			} else if flags[name] != w {
				findings = append(findings, fmt.Sprintf("%s: %s %q, want %q", where, name, flags[name], w))
			}
		}
		for _, name := range slices.Sorted(maps.Keys(want)) {
			if _, ok := flags[name]; !ok {
				findings = append(findings, fmt.Sprintf("%s: %s is missing", where, name))
			}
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
		{name: "an extra flag", call: with("--insecure-ignore-tlog", "true"), want: "is not one the verdict pins"},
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
