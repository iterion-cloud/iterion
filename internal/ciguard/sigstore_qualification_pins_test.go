package ciguard

// The Sigstore qualification's jobs, step for step (#4361, S1a): every run
// text, condition, env and input, and every action by its full
// owner/repo@sha, as Go source. A change to either job, a Renovate bump of
// one of its actions included, is a change of these constants, read in
// review; `task ci:release-pins` does not write them. An action's sha is
// held here because nothing else holds it whatever the YAML spelling: the
// baked-actions manifest reads plain `uses:` lines only, and GitHub runs any
// commit of an action's fork network.

// sigstoreSignSteps is sigstore-qualification.yml's sign job: the refusals,
// the checkout, cosign v3.1.5 and its version, the subject, its probe, the
// three signatures, the bundle checks, the artifact's probe and upload.
func sigstoreSignSteps() []cliStep {
	return []cliStep{
		{Name: "Refuse a caller outside iterion-cloud/iterion, or a release tag", Run: `set -euo pipefail
[[ $GITHUB_REPOSITORY == iterion-cloud/iterion && $GITHUB_REPOSITORY_ID == 1187131318 ]] || { echo "::error::this workflow runs for iterion-cloud/iterion (id 1187131318) only, not for ${GITHUB_REPOSITORY} (id ${GITHUB_REPOSITORY_ID})"; exit 1; }
[[ $GITHUB_REF != refs/tags/v* ]] || { echo "::error::the qualification does not run at ${GITHUB_REF}: at a v* tag it would sign under a release's ref and commit"; exit 1; }
`},
		{Uses: "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1", With: map[string]string{"persist-credentials": "false"}},
		{Name: "Install cosign", Uses: "sigstore/cosign-installer@881c63bd87e38389154debd8331404ce7ca8a3ab", With: map[string]string{"cosign-release": "v3.1.5"}},
		{Name: "Check the installed version", Run: `set -euo pipefail
got="$(cosign version --json | jq -r .gitVersion)"
[ "$got" = v3.1.5 ] || { echo "::error::the installer gave ${got}, want v3.1.5"; exit 1; }
`},
		{Name: "Write the subject", Run: `set -euo pipefail
mkdir q
# A fixed first line: the probe reads a file's leading bytes, and
# random base64 can open with a magic number (MZ, BZh).
{ echo sigstore qualification subject; head -c 786432 /dev/urandom | base64 -w 76; } > q/subject.txt
`},
		{Name: "Probe the subject before signing it", Shell: "bash", Run: `sh scripts/ci/exact-tag-probe.sh --payload q/subject.txt`},
		{Name: "Sign the subject (cosign keyless OIDC)", Run: `set -euo pipefail
cosign sign-blob --yes --signing-algorithm=ecdsa-sha2-384-nistp384 --bundle=q/p384.sigstore.json q/subject.txt
cosign sign-blob --yes --bundle=q/p256.sigstore.json q/subject.txt
rc=0
cosign sign-blob --yes --signing-algorithm=ecdsa-sha2-384-nistp384 --new-bundle-format=false --use-signing-config=false --output-signature=q/legacy-p384.sig --output-certificate=q/legacy-p384.pem q/subject.txt 2> q/legacy-p384.log || rc=$?
echo "$rc" > q/legacy-p384.rc
`},
		{Name: "Check what each bundle carries", Run: `set -euo pipefail
# check BUNDLE CURVE DIGEST
check() {
  local leaf der text
  leaf="$(jq -r '.verificationMaterial.certificate.rawBytes // .verificationMaterial.x509CertificateChain.certificates[0].rawBytes // empty' "$1")"
  [ -n "$leaf" ] || { echo "::error::$1 holds no leaf certificate"; exit 1; }
  # Outside q/: the artifact's probe refuses a DER file.
  der="$RUNNER_TEMP/${1##*/}.leaf.der"
  base64 -d <<< "$leaf" > "$der"
  text="$(openssl x509 -inform DER -in "$der" -noout -text)"
  grep -q "ASN1 OID: $2" <<< "$text" || { echo "::error::$1: the leaf certificate's key is not on $2"; exit 1; }
  jq -e --arg d "$3" '.messageSignature.messageDigest.algorithm == $d' "$1" > /dev/null || { echo "::error::$1: the message digest is $(jq -r .messageSignature.messageDigest.algorithm "$1"), want $3"; exit 1; }
  jq -e '(.verificationMaterial.tlogEntries | length) >= 1' "$1" > /dev/null || { echo "::error::$1 carries no transparency log entry"; exit 1; }
  echo "$1: leaf on $2, digest $3, $(jq '.verificationMaterial.tlogEntries | length' "$1") log entry"
}
check q/p384.sigstore.json secp384r1 SHA2_384
check q/p256.sigstore.json prime256v1 SHA2_256
`},
		{Name: "Probe what the artifact uploads", Shell: "bash", Run: `sh scripts/ci/exact-tag-probe.sh --payload q`},
		{Uses: "actions/upload-artifact@043fb46d1a93c77aae656e7c1c64a875d1fc6a0a", With: map[string]string{"name": "sigstore-qualification-signed", "path": "q", "if-no-files-found": "error", "retention-days": "30"}},
	}
}

// sigstoreVerifySteps is _sigstore-verify.yml's verify job: the refusals,
// the checkout, the one version installed and checked, the artifact, the
// subject's cells and their hold, the latest release's cells and their hold.
func sigstoreVerifySteps() []cliStep {
	return []cliStep{
		{Name: "Refuse a caller outside iterion-cloud/iterion, a release tag, or another version", Env: map[string]string{"VERSION": "${{ inputs.version }}"}, Run: `set -euo pipefail
[[ $GITHUB_REPOSITORY == iterion-cloud/iterion && $GITHUB_REPOSITORY_ID == 1187131318 ]] || { echo "::error::this workflow runs for iterion-cloud/iterion (id 1187131318) only, not for ${GITHUB_REPOSITORY} (id ${GITHUB_REPOSITORY_ID})"; exit 1; }
[[ $GITHUB_REF != refs/tags/v* ]] || { echo "::error::the qualification does not run at ${GITHUB_REF}: at a v* tag it would sign under a release's ref and commit"; exit 1; }
case "$VERSION" in
  v3.1.5|v2.5.2) ;;
  *) echo "::error::unknown version '${VERSION}': v3.1.5 or v2.5.2"; exit 1 ;;
esac
`},
		{Uses: "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1", With: map[string]string{"persist-credentials": "false"}},
		{Name: "Install cosign (v3.1.5)", Uses: "sigstore/cosign-installer@881c63bd87e38389154debd8331404ce7ca8a3ab", If: "inputs.version == 'v3.1.5'", With: map[string]string{"cosign-release": "v3.1.5"}},
		{Name: "Install cosign (v2.5.2)", Uses: "sigstore/cosign-installer@398d4b0eeef1380460a10c8013a76f728fb906ac", If: "inputs.version == 'v2.5.2'", With: map[string]string{"cosign-release": "v2.5.2"}},
		{ID: "cosign", Name: "Check the installed version", Env: map[string]string{"WANT": "${{ inputs.version }}"}, Run: `set -euo pipefail
got="$(cosign version --json | jq -r .gitVersion)"
[ "$got" = "$WANT" ] || { echo "::error::the installer gave ${got}, want ${WANT}"; exit 1; }
`},
		{Uses: "actions/download-artifact@3e5f45b2cfb9172054b4087a40e8e0b5a5461e7c", With: map[string]string{"name": "sigstore-qualification-signed", "path": "q"}},
		{Name: "Verify the subject's signatures", Env: map[string]string{"VERSION": "${{ inputs.version }}"}, Run: `set -euo pipefail
cells="$RUNNER_TEMP/cells.jsonl"
: > "$cells"
report() {
  {
    echo "## Sigstore qualification: ${VERSION}, the subject"
    echo
    echo "Signed under v3.1.5; legacy P-384 .sig/.pem written: exit $(cat q/legacy-p384.rc 2>/dev/null || echo unknown)."
    echo
    echo "| cell | exit | output (end) |"
    echo "|---|---|---|"
    if [ -s "$cells" ]; then
      jq -s -r '.[] | "| \(.cell) | \(.rc) | \(.out | gsub("\n"; " ") | gsub("\\|"; "\\|") | .[0:240]) |"' "$cells"
    fi
  } >> "$GITHUB_STEP_SUMMARY"
}
trap report EXIT
# cell NAME COMMAND...: runs COMMAND, records its exit code and the
# end of its output.
cell() {
  local name=$1 rc=0 out
  shift
  out="$("$@" 2>&1)" || rc=$?
  jq -cn --arg c "$name" --argjson rc "$rc" --arg out "$(tail -n 3 <<< "$out")" '{cell: $c, rc: $rc, out: $out}' >> "$cells"
  echo "${name}: exit ${rc}"
}
workflows="https://github.com/${GITHUB_REPOSITORY}/.github/workflows"
pins() { printf '%s\n' --certificate-identity "${workflows}/$1@${GITHUB_REF}" --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-github-workflow-repository "$GITHUB_REPOSITORY" --certificate-github-workflow-sha "$GITHUB_SHA"; }
mapfile -t own < <(pins sigstore-qualification.yml)
mapfile -t release < <(pins release.yml)
# v2.5.2 reads a v3 bundle only when told it is one.
bundle=()
[ "$VERSION" != v2.5.2 ] || bundle=(--new-bundle-format)
cell p384-bundle cosign verify-blob q/subject.txt --bundle q/p384.sigstore.json "${bundle[@]}" "${own[@]}"
cell p256-bundle cosign verify-blob q/subject.txt --bundle q/p256.sigstore.json "${bundle[@]}" "${own[@]}"
cell p384-bundle-release-identity cosign verify-blob q/subject.txt --bundle q/p384.sigstore.json "${bundle[@]}" "${release[@]}"
if [ "$(cat q/legacy-p384.rc)" = 0 ]; then
  cell p384-legacy cosign verify-blob q/subject.txt --signature q/legacy-p384.sig --certificate q/legacy-p384.pem "${own[@]}"
fi
`},
		{Name: "Hold v3.1.5 to the subject's cells", If: "inputs.version == 'v3.1.5'", Run: `set -euo pipefail
cells="$RUNNER_TEMP/cells.jsonl"
jq -s -e '
  def cell($c): (map(select(.cell == $c)) | if length == 1 then .[0] else error("want one cell \($c), found \(length)") end);
  cell("p384-bundle").rc == 0 and cell("p256-bundle").rc == 0
  and cell("p384-bundle-release-identity").rc != 0
  and (cell("p384-bundle-release-identity").out | test("none of the expected identities matched|no matching CertificateIdentity found"))
' "$cells" > /dev/null || { echo "::error::v3.1.5 does not hold the subject's cells:"; cat "$cells"; exit 1; }
echo "v3.1.5 verifies the P-384 and P-256 bundles and refuses a release identity"
`},
		{ID: "release", Name: "Verify the latest release", If: "${{ !cancelled() && steps.cosign.outcome == 'success' }}", Env: map[string]string{"VERSION": "${{ inputs.version }}", "GH_TOKEN": "${{ github.token }}"}, Run: `set -euo pipefail
cells="$RUNNER_TEMP/release-cells.jsonl"
: > "$cells"
tag=unknown
report() {
  {
    echo "## Sigstore qualification: ${VERSION}, the latest release (${tag})"
    echo
    echo "| cell | exit | output (end) |"
    echo "|---|---|---|"
    if [ -s "$cells" ]; then
      jq -s -r '.[] | "| \(.cell) | \(.rc) | \(.out | gsub("\n"; " ") | gsub("\\|"; "\\|") | .[0:240]) |"' "$cells"
    fi
  } >> "$GITHUB_STEP_SUMMARY"
}
trap report EXIT
# cell NAME COMMAND...: runs COMMAND, records its exit code and the
# end of its output.
cell() {
  local name=$1 rc=0 out
  shift
  out="$("$@" 2>&1)" || rc=$?
  jq -cn --arg c "$name" --argjson rc "$rc" --arg out "$(tail -n 3 <<< "$out")" '{cell: $c, rc: $rc, out: $out}' >> "$cells"
  echo "${name}: exit ${rc}"
}
latest="$(gh api "repos/${GITHUB_REPOSITORY}/releases/latest" --jq .tag_name)"
tag="$latest"
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "::error::the latest release is '${tag}', not a vX.Y.Z tag"; exit 1; }
mkdir rel
gh release download "$tag" --repo "$GITHUB_REPOSITORY" --dir rel --pattern iterion-linux-amd64 --pattern iterion-linux-amd64.sig --pattern iterion-linux-amd64.pem
cell "release-cli" bash scripts/ci/verify-release-cli.sh "$tag" rel iterion-linux-amd64
cell "release-image" bash scripts/ci/verify-release-image.sh "$tag" iterion
`},
		{Name: "Hold v3.1.5 to the release cells", If: "${{ !cancelled() && inputs.version == 'v3.1.5' && steps.release.outcome == 'success' }}", Run: `set -euo pipefail
cells="$RUNNER_TEMP/release-cells.jsonl"
jq -s -e '
  def cell($c): (map(select(.cell == $c)) | if length == 1 then .[0] else error("want one cell \($c), found \(length)") end);
  cell("release-cli").rc == 0 and cell("release-image").rc == 0
' "$cells" > /dev/null || { echo "::error::v3.1.5 does not verify the latest release:"; cat "$cells"; exit 1; }
echo "v3.1.5 verifies the latest release"
`},
	}
}
