package ciguard

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"golang.org/x/text/cases"
	"gopkg.in/yaml.v3"
)

const sigstoreVerifyWorkflow = "_sigstore-verify.yml"

// sigstoreReserved names what neither file may carry in any YAML value:
// the variables cosign reads (COSIGN_<FLAG> binds every flag; SIGSTORE_
// and TUF_ the trust roots and the identity token), the files that carry
// an environment or a PATH to the steps after a step, and the runner's
// id-token request, which a step could fetch and hand on.
var sigstoreReserved = regexp.MustCompile(`\b(?:COSIGN|SIGSTORE|TUF)_|GITHUB_ENV|GITHUB_PATH|ACTIONS_ID_TOKEN_REQUEST`)

// TestTheSigstoreQualificationSignsOnlyItsSubject: sigstore-qualification.yml
// is the one workflow besides the release signers that runs a signing
// command (TestOnlyTheImageSignerSigns lets it), so it is held here to what
// it signs, in three layers.
//
//  1. The steps, as Go source: the sign job and the verify leg's job are
//     compared step for step, every field, each action by its full
//     owner/repo@sha, to sigstoreSignSteps and sigstoreVerifySteps
//     (cliPinFindings). No reading of shell holds what a run text does (a
//     continuation, an `initialize` that moves the trust root, an
//     environment dump, an `export`, another client); the text itself is
//     held, and `task ci:release-pins` does not write it.
//  2. Both files whole (comments aside) against testdata/release_pins, which
//     `task ci:release-pins` regenerates: a key this test does not name.
//  3. What lies outside the steps, read: dispatch alone, `permissions: {}`,
//     the jobs sign and verify; the sign job with contents read and
//     id-token write, no outputs, a hosted runner, no job-level `if:` or
//     continue-on-error (cliNoEscape), nothing set above its steps
//     (cliExecutionFindings); the verify job a call of _sigstore-verify.yml
//     with contents read, no secrets, `version` alone over the matrix
//     v3.1.5 and v2.5.2; the leg on workflow_call alone with `version` as
//     its one input, contents read alone, the same runner and escape
//     rules; no YAML value of either file naming sigstoreReserved; no other
//     workflow, Taskfile task or script naming the qualification, by file
//     or by display name, through one normalisation of names and text (a
//     heuristic: an ANSI-C escape, a glob, a computed name or the numeric
//     id escapes it).
//
// Mutations seen red with testdata/release_pins regenerated, as a mechanical
// regeneration would leave them: in the sign job, an image sign after `;`,
// `--key=k.key` after `2>&1`, another Fulcio after `>&2`, README.md through
// `<<<` and stdin, a signature over README.md, a backslash-newline splitting
// the verb and the subject, `cosign initialize --mirror=…` or `--staging`,
// a hand-written TUF remote.json, `curl --data-raw "$(env)"`, `export
// HTTPS_PROXY=…`, a python signing client, an eval-built cosign function, a
// download over the subject, a second writer through `q/./subject.txt` or
// `q/sub$'j'ect.txt`, `if: false` on a step or on the job, HTTPS_PROXY in a
// step's env; in the leg, `cosign initialize` in its version check, `jq -s`
// for `jq -s -e` in the hold, a job-level `if:`, continue-on-error on the
// hold; around them, a `push:` trigger, `id-token: write` on the verify
// call, `secrets: inherit`, a v2.5.2-only matrix, `outputs:` on the sign
// job, a `shell:` template, `COSIGN_KEY` as an escaped YAML key, a
// workflow dispatching the qualification by file, by display name, by
// `ſigstore`, by `sigstore-"qualification".yml`, a continuation, `$'q'`,
// `${{ 'qualification' }}` or an apostrophe in the display name, a Task
// template, a package.json postinstall, a job of image.yml
// calling the leg, another commit of an action under a plain, quoted,
// next-line or flow-mapping `uses` key.
func TestTheSigstoreQualificationSignsOnlyItsSubject(t *testing.T) {
	var findings []string
	qualPath := filepath.Join(workflowDir, sigstoreQualification)
	legPath := filepath.Join(workflowDir, sigstoreVerifyWorkflow)
	for _, path := range []string{qualPath, legPath} {
		name := filepath.Base(path)
		got := yamlValue(t, mustRead(t, path))
		want := yamlValue(t, mustRead(t, filepath.Join(releasePinsDir, name)))
		if d := firstDifference(name, got, want); d != "" {
			findings = append(findings, fmt.Sprintf("%s differs from its pin %s: %s (a reviewed change regenerates it with `task ci:release-pins`)", name, filepath.Join(releasePinsDir, name), d))
		}
		findings = append(findings, sigstoreReservedFindings(t, path)...)
	}

	qual := readCLIWorkflow(t, qualPath)
	findings = append(findings, cliPinFindings(qualPath+" job sign", qual.Jobs["sign"].Steps, sigstoreSignSteps())...)
	findings = append(findings, cliHostedFindings(qualPath, qual, "sign")...)
	findings = append(findings, cliNoEscape(qualPath, qual, "sign", "verify")...)
	findings = append(findings, cliExecutionFindings(qualPath, qual, "sign")...)
	wf := readImageWorkflow(t, sigstoreQualification)
	// The decoded keys: an alias key reads as the trigger GitHub resolves.
	if keys := slices.Sorted(maps.Keys(qual.On)); !slices.Equal(keys, []string{"workflow_dispatch"}) {
		findings = append(findings, fmt.Sprintf("%s is triggered by %v, want workflow_dispatch alone", sigstoreQualification, keys))
	}
	if wf.Permissions.Kind != yaml.MappingNode || len(wf.Permissions.Content) != 0 {
		findings = append(findings, fmt.Sprintf("%s does not set `permissions: {}`: each job names its own", sigstoreQualification))
	}
	if jobs := slices.Sorted(maps.Keys(wf.Jobs)); !slices.Equal(jobs, []string{"sign", "verify"}) {
		findings = append(findings, fmt.Sprintf("%s has jobs %v, want sign and verify", sigstoreQualification, jobs))
	}
	if sign, ok := wf.Jobs["sign"]; ok {
		if want := map[string]string{"contents": "read", "id-token": "write"}; !maps.Equal(sign.Permissions, want) {
			findings = append(findings, fmt.Sprintf("%s job sign grants %v, want %v", sigstoreQualification, sign.Permissions, want))
		}
		if len(sign.Outputs) != 0 {
			findings = append(findings, fmt.Sprintf("%s job sign has outputs %v: what it hands on is the artifact, read by the probe", sigstoreQualification, slices.Sorted(maps.Keys(sign.Outputs))))
		}
	}
	doc, _ := yamlValue(t, mustRead(t, qualPath)).(map[string]any)
	jobs, _ := doc["jobs"].(map[string]any)
	verify, _ := jobs["verify"].(map[string]any)
	if keys := slices.Sorted(maps.Keys(verify)); !slices.Equal(keys, []string{"needs", "permissions", "strategy", "uses", "with"}) {
		findings = append(findings, fmt.Sprintf("%s job verify sets %v, want needs, permissions, strategy, uses and with alone (no secrets, no if)", sigstoreQualification, keys))
	}
	if verify["uses"] != "./.github/workflows/"+sigstoreVerifyWorkflow {
		findings = append(findings, fmt.Sprintf("%s job verify is not a call of %s", sigstoreQualification, sigstoreVerifyWorkflow))
	}
	if perms, _ := verify["permissions"].(map[string]any); len(perms) != 1 || perms["contents"] != "read" {
		findings = append(findings, fmt.Sprintf("%s job verify grants %v, want contents read alone", sigstoreQualification, verify["permissions"]))
	}
	if with, _ := verify["with"].(map[string]any); len(with) != 1 || with["version"] != "${{ matrix.version }}" {
		findings = append(findings, fmt.Sprintf("%s job verify passes %v, want version: ${{ matrix.version }} alone", sigstoreQualification, verify["with"]))
	}
	wantStrategy := map[string]any{"fail-fast": false, "matrix": map[string]any{"version": []any{"v3.1.5", "v2.5.2"}}}
	if d := firstDifference(sigstoreQualification+" jobs.verify.strategy", verify["strategy"], wantStrategy); d != "" {
		findings = append(findings, fmt.Sprintf("%s: the verify matrix is v3.1.5, held, and v2.5.2, recorded, neither failing the other: %s", sigstoreQualification, d))
	}

	leg := readCLIWorkflow(t, legPath)
	if keys := slices.Sorted(maps.Keys(leg.On)); !slices.Equal(keys, []string{"workflow_call"}) {
		findings = append(findings, fmt.Sprintf("%s is triggered by %v, want workflow_call alone", sigstoreVerifyWorkflow, keys))
	}
	legDoc, _ := yamlValue(t, mustRead(t, legPath)).(map[string]any)
	on, _ := legDoc["on"].(map[string]any)
	call, _ := on["workflow_call"].(map[string]any)
	inputs, _ := call["inputs"].(map[string]any)
	if keys := slices.Sorted(maps.Keys(call)); !slices.Equal(keys, []string{"inputs"}) || !slices.Equal(slices.Sorted(maps.Keys(inputs)), []string{"version"}) {
		findings = append(findings, fmt.Sprintf("%s takes %v (inputs %v), want the input version alone", sigstoreVerifyWorkflow, keys, slices.Sorted(maps.Keys(inputs))))
	}
	if len(leg.Permissions) != 0 {
		findings = append(findings, fmt.Sprintf("%s grants %v at the workflow level: the job names its own", sigstoreVerifyWorkflow, leg.Permissions))
	}
	if jobs := slices.Sorted(maps.Keys(leg.Jobs)); !slices.Equal(jobs, []string{"verify"}) {
		findings = append(findings, fmt.Sprintf("%s has jobs %v, want verify alone", sigstoreVerifyWorkflow, jobs))
	}
	if want := map[string]string{"contents": "read"}; !maps.Equal(leg.Jobs["verify"].Permissions, want) {
		findings = append(findings, fmt.Sprintf("%s job verify grants %v, want %v", sigstoreVerifyWorkflow, leg.Jobs["verify"].Permissions, want))
	}
	findings = append(findings, cliPinFindings(legPath+" job verify", leg.Jobs["verify"].Steps, sigstoreVerifySteps())...)
	findings = append(findings, cliHostedFindings(legPath, leg, "verify")...)
	findings = append(findings, cliNoEscape(legPath, leg, "verify")...)
	findings = append(findings, cliExecutionFindings(legPath, leg, "verify")...)

	findings = append(findings, sigstoreOtherNamersFindings(t)...)
	for _, f := range findings {
		t.Error(f)
	}
}

// sigstoreScalars lists every scalar of a YAML document as decoded, keys
// included: an escape in a quoted scalar spells what GitHub reads.
func sigstoreScalars(t *testing.T, src []byte) []string {
	t.Helper()
	var doc yaml.Node
	if err := yamlSingle(src, &doc); err != nil {
		t.Fatal(err)
	}
	var out []string
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode {
			out = append(out, n.Value)
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(&doc)
	return out
}

// sigstoreReservedFindings: a decoded YAML value of a file that names
// sigstoreReserved.
func sigstoreReservedFindings(t *testing.T, path string) []string {
	t.Helper()
	var findings []string
	for _, s := range sigstoreScalars(t, mustRead(t, path)) {
		for _, line := range strings.Split(s, "\n") {
			if m := sigstoreReserved.FindString(shellQuoteRemoval(line)); m != "" {
				findings = append(findings, fmt.Sprintf("%s names %s in %q: no value of the qualification sets a variable cosign reads, carries an environment or PATH to later steps, or requests the id-token", filepath.Base(path), m, strings.TrimSpace(line)))
			}
		}
	}
	return findings
}

// sigstoreOtherNamersFindings: another file a workflow runs that names the
// qualification (by file or display name) or its leg: a workflow, the
// Taskfile, a script under scripts/, ci/ or docs/scripts/, a package.json
// (its scripts run on install). The names and the text are read through
// one normalisation: case-folded as gh folds a display name
// (strings.EqualFold: ſ is s), with whitespace, quotes, backslashes, `$`,
// `{` and `}` dropped, so what bash, a GitHub expression or a Task template
// joins back (`sigstore-"qualification"`, a continuation, `$'q'`,
// `${{ 'qualification' }}`, `{{"qualification"}}`) reads as the name. A
// workflow, the Taskfile or a package.json is read as decoded YAML or JSON
// values (YAML comments aside), a script as text. This is a heuristic: an
// ANSI-C escape, a glob, a name computed at run time or the workflow's
// numeric id escapes it.
func sigstoreOtherNamersFindings(t *testing.T) []string {
	t.Helper()
	fold := cases.Fold()
	norm := func(s string) string {
		return fold.String(strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || strings.ContainsRune("'\"\\${}", r) {
				return -1
			}
			return r
		}, s))
	}
	display, _ := yamlValue(t, mustRead(t, filepath.Join(workflowDir, sigstoreQualification))).(map[string]any)["name"].(string)
	if display == "" {
		t.Fatalf("%s has no name:", sigstoreQualification)
	}
	var names []string
	for _, n := range []string{"sigstore-qualification", strings.TrimSuffix(sigstoreVerifyWorkflow, ".yml"), display} {
		names = append(names, norm(n))
	}
	named := func(s string) bool {
		s = norm(s)
		return slices.ContainsFunc(names, func(n string) bool { return strings.Contains(s, n) })
	}
	var findings []string
	paths, err := filepath.Glob(filepath.Join(workflowDir, "*.y*ml"))
	if err != nil || len(paths) < 10 {
		t.Fatalf("read %d workflows from %s (err %v): the guard would hold nothing", len(paths), workflowDir, err)
	}
	paths = append(paths, "../../Taskfile.yml")
	for _, pattern := range []string{"../../package.json", "../../*/package.json", "../../*/*/package.json", "../../*/*/*/package.json", "../../*/*/*/*/package.json"} {
		found, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range found {
			if !strings.Contains(f, "/node_modules/") && !strings.Contains(f, "/vendor/") {
				paths = append(paths, f)
			}
		}
	}
	manifests := 0
	for _, path := range paths {
		base := filepath.Base(path)
		if base == sigstoreQualification || base == sigstoreVerifyWorkflow {
			continue
		}
		if base == "package.json" {
			manifests++
		}
		for _, s := range sigstoreScalars(t, mustRead(t, path)) {
			if named(s) {
				findings = append(findings, fmt.Sprintf("%s names the Sigstore qualification or its leg in %q: only an operator's dispatch runs it", path, firstLine(s)))
			}
		}
	}
	if manifests < 5 {
		t.Fatalf("read %d package.json files: the guard would miss what an install runs", manifests)
	}
	for _, dir := range []string{"../../scripts", "../../ci", "../../docs/scripts"} {
		files := 0
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			files++
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if named(string(src)) {
				findings = append(findings, fmt.Sprintf("%s names the Sigstore qualification or its leg: only an operator's dispatch runs it", path))
			}
			return nil
		})
		if err != nil || files == 0 {
			t.Fatalf("read %d files under %s (err %v): the guard would hold nothing there", files, dir, err)
		}
	}
	return findings
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}
