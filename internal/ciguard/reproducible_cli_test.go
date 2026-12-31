package ciguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"gopkg.in/yaml.v3"
)

// ADR-188, slice 1: a CLI release binary ships only once a rebuild from its
// tag equals it. These tests hold release.yml's job graph to that order,
// the two recipes to the Go environment they write out, the dry run to
// release.yml's own steps, and the comparison script to what it refuses; one
// runs the jobs' own steps end to end over a fixture laid out like the
// repository.

const (
	cliBuildRecipe     = "../../scripts/ci/build-cli.sh"
	cliReproduceRecipe = "../../scripts/ci/reproduce-cli.sh"
	cliVerifyScript    = "../../scripts/ci/verify-cli.sh"
	cliFetchGoScript   = "../../scripts/ci/fetch-go.sh"
	cliFetchNodeScript = "../../scripts/ci/fetch-node.sh"
	cliDryRunWorkflow  = "../../.github/workflows/reproducibility.yml"
	cliNodeVersion     = "../../.node-version"

	cliAttempt      = "-${{ github.run_attempt }}"
	cliCompareRun   = "bash scripts/ci/verify-cli.sh compare candidate set"
	cliToolchainGo  = "${{ needs.toolchain.outputs.go }}"
	cliFrontendTree = "${{ needs.frontend.outputs.tree }}"
	cliRebuildSums  = "${{ needs.reproduce.outputs.sums }}"
	cliRebuildFront = "${{ needs.reproduce.outputs.frontend }}"
	cliSignedSet    = "${{ needs.verify-and-sign.outputs.set }}"
	cliReproduceRun = "set -euo pipefail\nbash scripts/ci/reproduce-cli.sh \"$RUNNER_TEMP/rebuild\" "
	// cliGoInstallRun installs the toolchain job's Go from go.dev and puts it
	// on the PATH of the job's later steps: the jobs that compare, sign and
	// attach run `go version -m` with it, never with actions/setup-go's.
	cliGoInstallRun = "set -euo pipefail\nbash scripts/ci/fetch-go.sh \"$RELEASE_GO\" \"$RUNNER_TEMP/go-dist\"\necho \"$RUNNER_TEMP/go-dist/go/bin\" >> \"$GITHUB_PATH\"\n"
	// cliNodeInstallRun installs the Node .node-version pins from nodejs.org
	// for the rebuild, which reads it as REPRODUCE_NODEROOT (cliNodeRoot):
	// nothing reaches the job's PATH.
	cliNodeInstallRun = `bash scripts/ci/fetch-node.sh "$(cat .node-version)" "$RUNNER_TEMP/node-dist"`
	cliNodeRoot       = "${{ runner.temp }}/node-dist/node"
	cliGoInstallName  = "Install the release's Go from go.dev"
	// cliLatestRun is the release job's latest predicate, byte for byte: it
	// runs before the probe and the digest check, in the job that attaches.
	cliLatestRun = `set -euo pipefail
VERSION="${TAG#v}"
export VERSION
# The checkout persists no credential: this listing alone gets the
# token, through the environment.
if [ -n "${GH_TOKEN:-}" ]; then
  export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0="http.${GITHUB_SERVER_URL}/.extraheader"
  GIT_CONFIG_VALUE_0="AUTHORIZATION: basic $(printf 'x-access-token:%s' "$GH_TOKEN" | base64 -w0)"
  export GIT_CONFIG_VALUE_0
fi
tags="$(git ls-remote --tags --refs origin 'v*')"
printf '%s\n' "$tags" | bash scripts/ci/release-line-latest.sh >> "$GITHUB_OUTPUT"
`
	// cliHostedRunner is the runner of the jobs that rebuild and compare: a
	// GitHub-hosted image, fresh for each job, named literally.
	cliHostedRunner = "ubuntu-latest"
)

// cliStep is a step as these guards read it: every key GitHub honours on a
// step. A key beside them is kept in Unknown, never dropped unread.
type cliStep struct {
	ID               string            `yaml:"id"`
	Name             string            `yaml:"name"`
	Uses             string            `yaml:"uses"`
	If               string            `yaml:"if"`
	ContinueOnError  string            `yaml:"continue-on-error"`
	TimeoutMinutes   string            `yaml:"timeout-minutes"`
	Shell            string            `yaml:"shell"`
	WorkingDirectory string            `yaml:"working-directory"`
	With             map[string]string `yaml:"with"`
	Env              map[string]string `yaml:"env"`
	Run              string            `yaml:"run"`
	Unknown          []string          `yaml:"-"`
}

// cliStepKeys are the step keys cliStep reads.
var cliStepKeys = []string{"id", "name", "uses", "if", "continue-on-error", "timeout-minutes", "shell", "working-directory", "with", "env", "run"}

func (s *cliStep) UnmarshalYAML(n *yaml.Node) error {
	type plain cliStep
	var p plain
	if err := n.Decode(&p); err != nil {
		return err
	}
	*s = cliStep(p)
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if k := n.Content[i].Value; !slices.Contains(cliStepKeys, k) {
				s.Unknown = append(s.Unknown, k)
			}
		}
	}
	return nil
}

func (s cliStep) label() string {
	if s.Name != "" {
		return s.Name
	}
	return s.Uses
}

// key writes every field of a step, for a message.
func (s cliStep) key() string {
	return fmt.Sprintf("name=%q uses=%s id=%s if=%s continue-on-error=%s timeout-minutes=%s shell=%s working-directory=%s with=%v env=%v run=%q unknown=%v", s.Name, s.Uses, s.ID, s.If, s.ContinueOnError, s.TimeoutMinutes, s.Shell, s.WorkingDirectory, s.With, s.Env, s.Run, s.Unknown)
}

// cliUsesKey is a step's uses as GitHub resolves it: the owner and the
// repository case-insensitively, the path inside it and the ref as written.
func cliUsesKey(uses string) string {
	action, ref, hasRef := strings.Cut(uses, "@")
	parts := strings.SplitN(action, "/", 3)
	for i := 0; i < len(parts) && i < 2; i++ {
		parts[i] = strings.ToLower(parts[i])
	}
	key := strings.Join(parts, "/")
	if hasRef {
		key += "@" + ref
	}
	return key
}

// cliUses reports whether a step uses the action (`owner/repo@`, or a
// prefix of it), its owner and repository compared as GitHub resolves them.
func cliUses(s cliStep, action string) bool {
	return exactUsesAny(s.Uses, []string{action})
}

// cliCommitSHA is a ref that names one commit: a tag or a branch can move.
var cliCommitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// cliStepDiff compares a step with its pin, field by field, and lists every
// field that differs. A pin whose uses ends in "@" holds the action at a
// full commit sha, any one: which sha is the Renovate bump's and the
// review's; any other uses is compared whole.
func cliStepDiff(got, want cliStep) []string {
	var diffs []string
	field := func(name, g, w string) {
		if g != w {
			diffs = append(diffs, fmt.Sprintf("%s %q, want %q", name, g, w))
		}
	}
	gotUses, wantUses := cliUsesKey(got.Uses), cliUsesKey(want.Uses)
	if strings.HasSuffix(wantUses, "@") {
		if action, ref, ok := strings.Cut(gotUses, "@"); ok {
			if !cliCommitSHA.MatchString(ref) {
				diffs = append(diffs, fmt.Sprintf("uses %q at %q, want a full 40-character commit sha", action, ref))
			}
			gotUses = action + "@"
		}
	}
	field("id", got.ID, want.ID)
	field("name", got.Name, want.Name)
	field("uses", gotUses, wantUses)
	field("if", got.If, want.If)
	field("continue-on-error", got.ContinueOnError, want.ContinueOnError)
	field("timeout-minutes", got.TimeoutMinutes, want.TimeoutMinutes)
	field("shell", got.Shell, want.Shell)
	field("working-directory", got.WorkingDirectory, want.WorkingDirectory)
	field("run", got.Run, want.Run)
	if !maps.Equal(got.With, want.With) {
		diffs = append(diffs, fmt.Sprintf("with %v, want %v", got.With, want.With))
	}
	if !maps.Equal(got.Env, want.Env) {
		diffs = append(diffs, fmt.Sprintf("env %v, want %v", got.Env, want.Env))
	}
	if len(got.Unknown) != 0 || len(want.Unknown) != 0 {
		diffs = append(diffs, fmt.Sprintf("keys %v beside the ones this guard reads, want %v", got.Unknown, want.Unknown))
	}
	return diffs
}

// cliPinFindings holds a job's steps to their pins, step for step: the same
// number of steps, each equal to its pin in every field (cliStepDiff).
func cliPinFindings(where string, got, want []cliStep) []string {
	var findings []string
	if len(got) != len(want) {
		findings = append(findings, fmt.Sprintf("%s runs %d steps, want exactly %d: no step may be added or dropped", where, len(got), len(want)))
	}
	for i := range min(len(got), len(want)) {
		if diffs := cliStepDiff(got[i], want[i]); len(diffs) != 0 {
			findings = append(findings, fmt.Sprintf("%s step %d (%q) is not its pin: %s", where, i, got[i].label(), strings.Join(diffs, "; ")))
		}
	}
	return findings
}

type cliJob struct {
	Needs           yaml.Node         `yaml:"needs"`
	If              string            `yaml:"if"`
	ContinueOnError string            `yaml:"continue-on-error"`
	RunsOn          any               `yaml:"runs-on"`
	Outputs         map[string]string `yaml:"outputs"`
	Permissions     map[string]string `yaml:"permissions"`
	Env             map[string]string `yaml:"env"`
	Defaults        yaml.Node         `yaml:"defaults"`
	Container       yaml.Node         `yaml:"container"`
	Services        yaml.Node         `yaml:"services"`
	Strategy        struct {
		Matrix struct {
			Include []map[string]string `yaml:"include"`
		} `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []cliStep `yaml:"steps"`
}

type cliWorkflow struct {
	On          map[string]yaml.Node `yaml:"on"`
	Permissions map[string]string    `yaml:"permissions"`
	Env         map[string]string    `yaml:"env"`
	Defaults    yaml.Node            `yaml:"defaults"`
	Jobs        map[string]cliJob    `yaml:"jobs"`
}

func readCLIWorkflow(t *testing.T, path string) cliWorkflow {
	t.Helper()
	var wf cliWorkflow
	if err := yamlSingle(mustRead(t, path), &wf); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return wf
}

// cliTargets reads the targets verify-cli.sh compares: its `targets=` line.
func cliTargets(t *testing.T) []string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^targets="([^"]+)"$`).FindStringSubmatch(string(mustRead(t, cliVerifyScript)))
	if m == nil {
		t.Fatalf("%s has no targets=\"...\" line", cliVerifyScript)
	}
	return strings.Fields(m[1])
}

func cliBinaryName(target string) string {
	goos, goarch, _ := strings.Cut(target, "/")
	if goos == "windows" {
		return "iterion-" + goos + "-" + goarch + ".exe"
	}
	return "iterion-" + goos + "-" + goarch
}

// cliMatrixTargets lists a job's matrix as goos/goarch.
func cliMatrixTargets(job cliJob) []string {
	var targets []string
	for _, leg := range job.Strategy.Matrix.Include {
		targets = append(targets, leg["goos"]+"/"+leg["goarch"])
	}
	return targets
}

// cliExpandMatrix writes a step's matrix expressions for one leg.
func cliExpandMatrix(s string, leg map[string]string) string {
	for k, v := range leg {
		s = strings.ReplaceAll(s, "${{ matrix."+k+" }}", v)
	}
	return s
}

// cliIsGoInstall reports whether s is exactly the go.dev install of the
// toolchain job's Go that puts it on the job's PATH.
func cliIsGoInstall(s cliStep) bool {
	return s.Run == cliGoInstallRun && maps.Equal(s.Env, map[string]string{"RELEASE_GO": cliToolchainGo}) && s.Uses == "" && s.If == "" && s.ContinueOnError == "" && s.Shell == "" && s.WorkingDirectory == "" && s.TimeoutMinutes == "" && len(s.Unknown) == 0 && len(s.With) == 0
}

// cliGoPathFindings refuses, in every job of a workflow, a step writing
// GITHUB_PATH that is not cliIsGoInstall: the guard's GITHUB_PATH line is
// allowed for that one step.
func cliGoPathFindings(path string, wf cliWorkflow) []string {
	var findings []string
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		for _, st := range wf.Jobs[jobName].Steps {
			if strings.Contains(st.Run, "GITHUB_PATH") && !cliIsGoInstall(st) {
				findings = append(findings, fmt.Sprintf("%s job %s step %q writes GITHUB_PATH and is not the go.dev install of the toolchain job's Go", path, jobName, st.label()))
			}
		}
	}
	return findings
}

// cliSetupGoFindings refuses actions/setup-go, at any SHA, in the named
// jobs: each takes its Go from go.dev.
func cliSetupGoFindings(path string, wf cliWorkflow, jobs ...string) []string {
	var findings []string
	for _, name := range jobs {
		for _, st := range wf.Jobs[name].Steps {
			if cliUses(st, "actions/setup-go@") {
				findings = append(findings, fmt.Sprintf("%s job %s installs Go through actions/setup-go, the build legs' channel: it fetches the toolchain job's Go from go.dev", path, name))
			}
		}
	}
	return findings
}

// cliHostedFindings refuses, for the named jobs, any runs-on but the literal
// hosted label: an expression or a self-hosted label lets the runner that
// compares be the one that built.
func cliHostedFindings(path string, wf cliWorkflow, jobs ...string) []string {
	var findings []string
	for _, name := range jobs {
		if got := wf.Jobs[name].RunsOn; got != cliHostedRunner {
			findings = append(findings, fmt.Sprintf("%s job %s runs on %v, want the literal %s", path, name, got, cliHostedRunner))
		}
	}
	return findings
}

// cliRebuildNodeFindings holds a workflow's reproduce job to its own Node:
// no actions/setup-node at any ref (the frontend job's channel), one plain
// step running fetch-node.sh before the rebuild, and the rebuild reading the
// Node it unpacked as REPRODUCE_NODEROOT.
func cliRebuildNodeFindings(path string, wf cliWorkflow) []string {
	var findings []string
	job := wf.Jobs["reproduce"]
	fetch, rebuild := -1, -1
	for i, st := range job.Steps {
		if cliUses(st, "actions/setup-node") {
			findings = append(findings, fmt.Sprintf("%s job reproduce step %q installs Node through actions/setup-node, the frontend job's channel: the rebuild fetches its Node from nodejs.org", path, st.label()))
		}
		if strings.Contains(st.Run, "fetch-node.sh") {
			if fetch >= 0 || st.Run != cliNodeInstallRun || st.Uses != "" || st.If != "" || st.ContinueOnError != "" || st.Shell != "" || st.WorkingDirectory != "" || st.TimeoutMinutes != "" || len(st.Unknown) != 0 || len(st.With) != 0 || len(st.Env) != 0 {
				findings = append(findings, fmt.Sprintf("%s job reproduce step %q is not the one plain nodejs.org install %q", path, st.label(), cliNodeInstallRun))
			}
			fetch = i
		}
		if st.ID == "rebuild" {
			rebuild = i
			if st.Env["REPRODUCE_NODEROOT"] != cliNodeRoot {
				findings = append(findings, fmt.Sprintf("%s job reproduce step %q builds with REPRODUCE_NODEROOT %q, want the Node fetch-node.sh unpacked, %s", path, st.label(), st.Env["REPRODUCE_NODEROOT"], cliNodeRoot))
			}
		}
	}
	if fetch < 0 || rebuild < 0 || fetch > rebuild {
		findings = append(findings, fmt.Sprintf("%s job reproduce does not install its Node from nodejs.org (step %d) before it rebuilds (step %d)", path, fetch, rebuild))
	}
	return findings
}

// cliShellEnvKey reports whether an environment key changes how bash runs
// every `run:` it reaches: a file it sources first (BASH_ENV, ENV), a
// function it imports in place of a command (BASH_FUNC_*), options it starts
// with (SHELLOPTS, BASHOPTS).
func cliShellEnvKey(k string) bool {
	return k == "BASH_ENV" || k == "ENV" || k == "SHELLOPTS" || k == "BASHOPTS" || strings.HasPrefix(k, "BASH_FUNC_")
}

// cliExecutionFindings holds a CLI workflow to an allowlist of what reaches
// its steps: nothing but what each step names. It refuses `env:` and
// `defaults:` at the workflow level; on each CLI job (jobs), `env:`,
// `defaults:`, `container:` and `services:`; on each step of a CLI job, a
// `shell:` other than bash, a `working-directory:` and any key cliStep does
// not read; on any step of the workflow, a shell-start environment key
// (cliShellEnvKey) and, on an exact-tag probe step (exactProbeRun), any
// `env:`. Each step's own env is held by its pin (cliPinFindings) where the
// job is pinned step for step.
func cliExecutionFindings(path string, wf cliWorkflow, jobs ...string) []string {
	var findings []string
	if wf.Defaults.Kind != 0 {
		findings = append(findings, fmt.Sprintf("%s sets defaults: at the workflow level: a default shell or working directory changes how every pinned run: executes", path))
	}
	if len(wf.Env) != 0 {
		findings = append(findings, fmt.Sprintf("%s sets env %v at the workflow level: it reaches every step of every job, actions included; a step names its own env", path, slices.Sorted(maps.Keys(wf.Env))))
	}
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		for _, st := range wf.Jobs[jobName].Steps {
			where := fmt.Sprintf("%s job %s step %q", path, jobName, st.label())
			for _, k := range slices.Sorted(maps.Keys(st.Env)) {
				if cliShellEnvKey(k) {
					findings = append(findings, fmt.Sprintf("%s sets env %s, which bash reads before every command it runs", where, k))
				}
			}
			if exactProbeRun(st.Run) != nil && len(st.Env) != 0 {
				findings = append(findings, fmt.Sprintf("%s probes with env %v: a probe step carries no env:", where, slices.Sorted(maps.Keys(st.Env))))
			}
		}
	}
	for _, name := range jobs {
		job, ok := wf.Jobs[name]
		if !ok {
			findings = append(findings, fmt.Sprintf("%s has no %s job", path, name))
			continue
		}
		if len(job.Env) != 0 {
			findings = append(findings, fmt.Sprintf("%s job %s sets env %v at the job level: it reaches every step of the job, actions included; a step names its own env", path, name, slices.Sorted(maps.Keys(job.Env))))
		}
		for key, node := range map[string]yaml.Node{"defaults": job.Defaults, "container": job.Container, "services": job.Services} {
			if node.Kind != 0 {
				findings = append(findings, fmt.Sprintf("%s job %s sets %s:, which changes where or how its pinned steps run", path, name, key))
			}
		}
		for _, st := range job.Steps {
			where := fmt.Sprintf("%s job %s step %q", path, name, st.label())
			if st.Shell != "" && st.Shell != "bash" {
				findings = append(findings, fmt.Sprintf("%s runs in shell %q: a CLI step runs in the runner's bash, shell absent or exactly bash", where, st.Shell))
			}
			if st.WorkingDirectory != "" {
				findings = append(findings, fmt.Sprintf("%s sets working-directory %q: a CLI step runs in the checkout", where, st.WorkingDirectory))
			}
			if len(st.Unknown) != 0 {
				findings = append(findings, fmt.Sprintf("%s sets %v, keys this guard does not read", where, st.Unknown))
			}
		}
	}
	slices.Sort(findings)
	return findings
}

// cliStepWith finds the one step of a job a predicate selects.
func cliStepWith(t *testing.T, job cliJob, what string, pred func(cliStep) bool) (int, cliStep) {
	t.Helper()
	at := -1
	for i, st := range job.Steps {
		if pred(st) {
			if at >= 0 {
				t.Fatalf("two steps are %s: %d and %d", what, at, i)
			}
			at = i
		}
	}
	if at < 0 {
		t.Fatalf("no step is %s", what)
	}
	return at, job.Steps[at]
}

// cliArtifactFindings holds a workflow's artifacts to ADR-188 decision 5:
// every name it uploads or downloads carries the run attempt, every download
// names one artifact of this run (no pattern, no merge over the run's
// artifacts, no other run or repository) that a job of this workflow uploads
// under that name.
func cliArtifactFindings(t *testing.T, path string, wf cliWorkflow) []string {
	t.Helper()
	var findings []string
	uploaded := map[string]string{}
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		job := wf.Jobs[jobName]
		legs := job.Strategy.Matrix.Include
		if len(legs) == 0 {
			legs = []map[string]string{{}}
		}
		for _, st := range job.Steps {
			if !cliUses(st, "actions/upload-artifact@") {
				continue
			}
			if !strings.HasSuffix(st.With["name"], cliAttempt) {
				findings = append(findings, fmt.Sprintf("%s job %s uploads %q, a name without the run attempt", path, jobName, st.With["name"]))
			}
			for _, leg := range legs {
				uploaded[cliExpandMatrix(st.With["name"], leg)] = jobName
			}
		}
	}
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		for _, st := range wf.Jobs[jobName].Steps {
			if !cliUses(st, "actions/download-artifact@") {
				continue
			}
			name := st.With["name"]
			foreign := st.With["run-id"] != "" || st.With["repository"] != "" || st.With["github-token"] != ""
			switch {
			case name == "" || st.With["pattern"] != "" || st.With["artifact-ids"] != "" || st.With["merge-multiple"] != "" || foreign:
				findings = append(findings, fmt.Sprintf("%s job %s downloads %v: one artifact of this run by its exact name, never a pattern, a merge over the run's artifacts, another run or another repository", path, jobName, st.With))
			case !strings.HasSuffix(name, cliAttempt):
				findings = append(findings, fmt.Sprintf("%s job %s downloads %q, a name without the run attempt: a re-run would read another attempt's bytes", path, jobName, name))
			case uploaded[name] == "":
				findings = append(findings, fmt.Sprintf("%s job %s downloads %q, which no job of the workflow uploads", path, jobName, name))
			}
		}
	}
	return findings
}

// cliNoEscape reports, for jobs that compare or rebuild, a job-level `if` or
// `continue-on-error`, and a step's `continue-on-error`: each lets a refused
// comparison go on to sign, or skip it.
func cliNoEscape(path string, wf cliWorkflow, jobs ...string) []string {
	var findings []string
	for _, name := range jobs {
		job := wf.Jobs[name]
		if job.If != "" || job.ContinueOnError != "" {
			findings = append(findings, fmt.Sprintf("%s job %s runs under `if: %s`, continue-on-error %q: a comparing job has no condition and fails the run", path, name, job.If, job.ContinueOnError))
		}
		for _, st := range job.Steps {
			if st.ContinueOnError != "" {
				findings = append(findings, fmt.Sprintf("%s job %s step %q sets continue-on-error: %s, so a refusal does not stop the job", path, name, st.label(), st.ContinueOnError))
			}
		}
	}
	return findings
}

// cliSigningSequence is verify-and-sign's steps after its comparison, step
// for step: nothing else may touch the compared set before it is signed and
// uploaded.
func cliSigningSequence(targets []string) []cliStep {
	var bins, sign strings.Builder
	sign.WriteString("set -euo pipefail\nbash scripts/ci/verify-cli.sh recheck set\n")
	for _, target := range targets {
		bin := "set/" + cliBinaryName(target)
		fmt.Fprintf(&bins, " %s", bin)
		fmt.Fprintf(&sign, "cosign sign-blob --yes %s --output-signature=%s.sig --output-certificate=%s.pem\n", bin, bin, bin)
	}
	return []cliStep{
		{Uses: "actions/download-artifact@", With: map[string]string{"name": "cli-sbom" + cliAttempt, "path": "sbom"}},
		{Name: "Take the SBOMs of the compared binary", Env: map[string]string{"SBOM_SUMS": "${{ needs.sbom.outputs.sums }}"}, Run: "bash scripts/ci/verify-cli.sh sbom sbom set"},
		{Name: "Install cosign", Uses: "sigstore/cosign-installer@"},
		{Name: "Probe the binaries before signing them", Shell: "bash", Run: "sh scripts/ci/exact-tag-probe.sh --payload" + bins.String()},
		{Name: "Sign binaries (cosign keyless OIDC)", Env: map[string]string{"REBUILD_SUMS": cliRebuildSums}, Run: sign.String()},
		{Name: "Check the signed set", ID: "set", Run: `bash scripts/ci/verify-cli.sh check-set set >> "$GITHUB_OUTPUT"`},
		{Name: "Probe what the artifact uploads", Shell: "bash", Run: "sh scripts/ci/exact-tag-probe.sh --payload set/*"},
		{Uses: "actions/upload-artifact@", With: map[string]string{"name": "cli-signed" + cliAttempt, "path": "set/*", "if-no-files-found": "error"}},
	}
}

// cliSBOMSteps is the sbom job's steps, step for step: the checkout, syft
// installed by the very step _sign-image.yml runs (one pin, one verification
// of it), the linux/amd64 candidate, the SBOMs written through cli-sbom.sh,
// their sums and the binary's as the job's output, the probe, the upload.
func cliSBOMSteps(t *testing.T) []cliStep {
	t.Helper()
	signer := readCLIWorkflow(t, filepath.Join(workflowDir, signImageWorkflow))
	_, install := cliStepWith(t, signer.Jobs["sbom"], "the syft install", func(s cliStep) bool { return s.Name == "Install syft (pinned release, sha256-checked)" })
	return []cliStep{
		{Uses: "actions/checkout@", With: map[string]string{"persist-credentials": "false"}},
		install,
		{Uses: "actions/download-artifact@", With: map[string]string{"name": "cli-unsigned-linux-amd64" + cliAttempt, "path": "candidate/linux-amd64"}},
		{Name: "Generate the SBOMs (syft, SPDX + CycloneDX)", Run: `bash scripts/ci/cli-sbom.sh "$RUNNER_TEMP/syft/syft" candidate/linux-amd64/iterion-linux-amd64 sbom`},
		{Name: "Hash the binary and its SBOMs", ID: "sums", Run: `bash scripts/ci/verify-cli.sh sbom-sums candidate/linux-amd64 sbom >> "$GITHUB_OUTPUT"`},
		{Name: "Probe what the artifact uploads", Shell: "bash", Run: "sh scripts/ci/exact-tag-probe.sh --payload sbom/*"},
		{Uses: "actions/upload-artifact@", With: map[string]string{"name": "cli-sbom" + cliAttempt, "path": "sbom/*", "if-no-files-found": "error"}},
	}
}

// cliComparingSequence is verify-and-sign's steps up to and including its
// comparison, step for step: the checkout, the go.dev Go, one download per
// target in verify-cli.sh's order, the comparison. Nothing else runs in the
// job that holds the signing token before it compares.
func cliComparingSequence(targets []string) []cliStep {
	seq := []cliStep{
		{Uses: "actions/checkout@", With: map[string]string{"persist-credentials": "false"}},
		{Name: cliGoInstallName, Env: map[string]string{"RELEASE_GO": cliToolchainGo}, Run: cliGoInstallRun},
	}
	for _, target := range targets {
		goos, goarch, _ := strings.Cut(target, "/")
		seq = append(seq, cliStep{Uses: "actions/download-artifact@", With: map[string]string{"name": "cli-unsigned-" + goos + "-" + goarch + cliAttempt, "path": "candidate/" + goos + "-" + goarch}})
	}
	return append(seq, cliStep{Name: "Compare every binary with its rebuild from the tag", Env: map[string]string{"FRONTEND_TREE": cliFrontendTree, "REBUILD_SUMS": cliRebuildSums, "REBUILD_FRONTEND": cliRebuildFront}, Run: cliCompareRun})
}

// cliToolchainSteps is the toolchain job's steps, step for step: the
// checkout, go.mod's minor, setup-go's newest patch of it, the exact version
// it outputs. Nothing else, no env on any of them, reaches the Go it
// resolves.
func cliToolchainSteps() []cliStep {
	return []cliStep{
		{Uses: "actions/checkout@", With: map[string]string{"persist-credentials": "false"}},
		{Name: "Go minor from go.mod", ID: "go-minor", Shell: "bash", Run: `echo "version=$(awk '$1 == "go" { split($2, v, "."); print v[1] "." v[2]; exit }' go.mod)" >> "$GITHUB_OUTPUT"`},
		{Uses: "actions/setup-go@", With: map[string]string{"go-version": "${{ steps.go-minor.outputs.version }}", "check-latest": "true", "cache": "false"}},
		{Name: "The exact Go every build installs", ID: "go", Shell: "bash", Run: "set -euo pipefail\n" +
			`have="$(go env GOVERSION)"` + "\n" +
			`printf '%s\n' "$have" | grep -Eqx 'go[0-9]+\.[0-9]+\.[0-9]+'` + "\n" +
			`echo "version=${have#go}" >> "$GITHUB_OUTPUT"` + "\n"},
	}
}

// cliReproduceSteps is the reproduce job's steps, step for step: the
// checkout, the go.dev Go, the nodejs.org Node, the rebuild of every target
// with exactly its env map. version is the release's version expression, or
// the dry run's.
func cliReproduceSteps(targets []string, version string) []cliStep {
	return []cliStep{
		{Uses: "actions/checkout@", With: map[string]string{"persist-credentials": "false"}},
		{Name: cliGoInstallName, Env: map[string]string{"RELEASE_GO": cliToolchainGo}, Run: `bash scripts/ci/fetch-go.sh "$RELEASE_GO" "$RUNNER_TEMP/go-dist"`},
		{Name: "Install the release's Node from nodejs.org", Run: cliNodeInstallRun},
		{Name: "Rebuild every binary from the tag", ID: "rebuild", Env: map[string]string{
			"RELEASE_VERSION":    version,
			"RELEASE_SHA":        "${{ github.sha }}",
			"RELEASE_GO":         cliToolchainGo,
			"REPRODUCE_GOROOT":   "${{ runner.temp }}/go-dist/go",
			"REPRODUCE_NODEROOT": cliNodeRoot,
		}, Run: cliReproduceRun + strings.Join(targets, " ") + "\n" + `cat "$RUNNER_TEMP/rebuild/outputs" >> "$GITHUB_OUTPUT"` + "\n"},
	}
}

// cliReleaseSteps is the release job's steps, step for step: main's
// checkout, the go.dev Go, the signed set alone, the latest predicate, the
// probe, the digest check last before the attach, the attach.
func cliReleaseSteps() []cliStep {
	return []cliStep{
		{Uses: "actions/checkout@", With: map[string]string{"ref": "main", "persist-credentials": "false"}},
		{Name: cliGoInstallName, Env: map[string]string{"RELEASE_GO": cliToolchainGo}, Run: cliGoInstallRun},
		{Uses: "actions/download-artifact@", With: map[string]string{"name": "cli-signed" + cliAttempt, "path": "artifacts"}},
		{Name: "Is this tag the latest release?", ID: "line", Env: map[string]string{"GH_TOKEN": "${{ github.token }}", "TAG": "v${{ needs.ref.outputs.version }}"}, Run: cliLatestRun},
		{Name: "Probe what the release attaches", Shell: "bash", Run: "sh scripts/ci/exact-tag-probe.sh --payload artifacts/*"},
		{Name: "Check the release set", Env: map[string]string{"SET_DIGESTS": cliSignedSet}, Run: "bash scripts/ci/verify-cli.sh check-digests artifacts"},
		{Name: "Create GitHub release", Uses: "softprops/action-gh-release@", With: map[string]string{"make_latest": "${{ steps.line.outputs.latest }}", "files": "artifacts/*", "overwrite_files": "false", "token": "${{ github.token }}"}},
	}
}

// TestTheCLIReleaseSignsOnlyWhatItsRebuildEquals holds release.yml to
// ADR-188's job graph: one Go and one frontend per release, every build
// target rebuilt by the reproduce job with a Go it fetches itself, the
// trusted side bound through job outputs, the SBOMs written by an sbom job
// that holds no token and taken only for the compared binary,
// verify-and-sign comparing before it writes a sidecar, takes an SBOM or
// signs and running exactly the signing sequence after it, no other job
// signing a CLI binary or holding the token to, and the release attaching
// the signed set alone, checked against verify-and-sign's digests, through
// exactly its own steps.
//
// Mutations seen red (each on release.yml or verify-cli.sh, restored after):
// the windows/arm64 leg dropped from the reproduce step; darwin/amd64
// dropped from verify-cli.sh's targets; `check-latest: true` added to
// build-binaries' setup-go; the compare step moved after the SPDX SBOM step;
// a `cosign sign-blob` step added to build-binaries; `id-token: write`
// granted to reproduce; the release job's download given `pattern: cli-*`
// and `merge-multiple: true` in place of its name; the run attempt dropped
// from the signed set's upload name; `node-version: "24"` in place of the
// frontend job's node-version-file; the compare step's REBUILD_SUMS read
// from an env the job does not get from reproduce; a step that rewrites
// set/iterion-linux-amd64 inserted before the signing probe; the recheck line
// dropped from the signing step; `continue-on-error: true` on the compare
// step; a step inserted in the release job before its probe; the release
// set check given no SET_DIGESTS; setup-go put back in the reproduce job,
// in verify-and-sign and in the release job; reproduce's runs-on made an
// expression and verify-and-sign's a self-hosted list; a step inserted
// between the release's digest check and its attach; the digest check moved
// before the probe; a second step writing GITHUB_PATH; actions/setup-node
// back in place of the reproduce job's nodejs.org install; `defaults: run:
// shell: bash` at the workflow level; a step inserted before verify-and-sign's
// comparison; `container:` on build-binaries; a `BASH_FUNC_go%%` env on the
// reproduce job; an `env:` on the signing probe; the release job's runs-on
// made an expression; build-binaries back on `${{ matrix.runner }}` with its
// darwin legs on macos-latest; a job-level `NODE_OPTIONS` on verify-and-sign;
// an env on the release's attach step; `shell: bash --noprofile --norc {0}`
// and a `GIT_CONFIG_COUNT` env on the rebuild step; an extra step in
// reproduce; a `sed -i` line in the release's latest predicate;
// `Actions/Setup-Node@…` in reproduce; `GOTOOLCHAIN: go1.25.0` on the
// toolchain's version step; a probe step with an env and a leading blank line
// in its run; `sbom` dropped from verify-and-sign's needs.
func TestTheCLIReleaseSignsOnlyWhatItsRebuildEquals(t *testing.T) {
	wf := readCLIWorkflow(t, tagReleaseWorkflowPath)
	for _, name := range []string{"ref", "toolchain", "frontend", "build-binaries", "reproduce", "sbom", "verify-and-sign", "release"} {
		if _, ok := wf.Jobs[name]; !ok {
			t.Fatalf("release.yml has no %s job", name)
		}
	}
	targets := cliTargets(t)
	build, reproduce, verify, release := wf.Jobs["build-binaries"], wf.Jobs["reproduce"], wf.Jobs["verify-and-sign"], wf.Jobs["release"]

	t.Run("every build target has its rebuild and its comparison", func(t *testing.T) {
		if got := cliMatrixTargets(build); !slices.Equal(got, targets) {
			t.Errorf("build-binaries builds %v, verify-cli.sh compares %v", got, targets)
		}
		_, rebuild := cliStepWith(t, reproduce, "the rebuild", func(s cliStep) bool { return s.ID == "rebuild" })
		rest, ok := strings.CutPrefix(rebuild.Run, cliReproduceRun)
		line, tail, _ := strings.Cut(rest, "\n")
		if !ok || tail != "cat \"$RUNNER_TEMP/rebuild/outputs\" >> \"$GITHUB_OUTPUT\"\n" {
			t.Errorf("the reproduce job's rebuild step does not run the recipe into $RUNNER_TEMP/rebuild and hand its outputs on:\n%s", rebuild.Run)
		}
		if got := strings.Fields(line); !slices.Equal(got, targets) {
			t.Errorf("the reproduce job rebuilds %v, verify-cli.sh compares %v", got, targets)
		}
		downloads := map[string]string{}
		for _, st := range verify.Steps {
			if cliUses(st, "actions/download-artifact@") {
				downloads[st.With["name"]] = st.With["path"]
			}
		}
		for _, target := range targets {
			goos, goarch, _ := strings.Cut(target, "/")
			name := "cli-unsigned-" + goos + "-" + goarch + cliAttempt
			if downloads[name] != "candidate/"+goos+"-"+goarch {
				t.Errorf("verify-and-sign does not download %s into candidate/%s-%s (downloads: %v)", name, goos, goarch, downloads)
			}
		}
		if downloads["cli-sbom"+cliAttempt] != "sbom" {
			t.Errorf("verify-and-sign does not download the sbom job's SBOMs into sbom/, apart from the set (downloads: %v)", downloads)
		}
		if len(downloads) != len(targets)+1 {
			t.Errorf("verify-and-sign downloads %d artifacts, want one per target and the SBOMs, nothing else: %v", len(downloads), downloads)
		}
	})

	t.Run("the trusted side travels as job outputs", func(t *testing.T) {
		if !maps.Equal(reproduce.Outputs, map[string]string{"sums": "${{ steps.rebuild.outputs.sums }}", "frontend": "${{ steps.rebuild.outputs.frontend }}"}) {
			t.Errorf("the reproduce job outputs %v, want sums and frontend from its rebuild step", reproduce.Outputs)
		}
		for name, job := range wf.Jobs {
			for _, st := range job.Steps {
				if cliUses(st, "actions/upload-artifact@") && strings.Contains(st.With["name"], "rebuild") {
					t.Errorf("release.yml's %s job uploads the rebuild as an artifact (%s): another job of the run could replace it", name, st.With["name"])
				}
			}
		}
		_, compare := cliStepWith(t, verify, "the comparison", func(s cliStep) bool { return s.Run == cliCompareRun })
		if !maps.Equal(compare.Env, map[string]string{"FRONTEND_TREE": cliFrontendTree, "REBUILD_SUMS": cliRebuildSums, "REBUILD_FRONTEND": cliRebuildFront}) {
			t.Errorf("verify-and-sign's comparison reads %v, want the frontend job's tree and the reproduce job's outputs", compare.Env)
		}
		if !maps.Equal(verify.Outputs, map[string]string{"set": "${{ steps.set.outputs.digests }}"}) {
			t.Errorf("verify-and-sign outputs %v, want set from its check-set step", verify.Outputs)
		}
		_, check := cliStepWith(t, release, "the set check", func(s cliStep) bool { return strings.Contains(s.Run, "verify-cli.sh check-") })
		if check.Run != "bash scripts/ci/verify-cli.sh check-digests artifacts" || !maps.Equal(check.Env, map[string]string{"SET_DIGESTS": cliSignedSet}) {
			t.Errorf("the release job checks its set with %q over %v, want check-digests against verify-and-sign's set output", check.Run, check.Env)
		}
	})

	t.Run("one Go per release, and the rebuild's own", func(t *testing.T) {
		tool := wf.Jobs["toolchain"]
		if tool.Outputs["go"] != "${{ steps.go.outputs.version }}" {
			t.Errorf("the toolchain job outputs %v, want go from its go step", tool.Outputs)
		}
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			for _, st := range wf.Jobs[jobName].Steps {
				if !cliUses(st, "actions/setup-go@") {
					continue
				}
				switch jobName {
				case "toolchain":
					if st.With["check-latest"] != "true" {
						t.Errorf("the toolchain job does not resolve the newest patch (check-latest %q)", st.With["check-latest"])
					}
				case "build-binaries":
					if st.With["go-version"] != cliToolchainGo || st.With["check-latest"] != "" || st.With["go-version-file"] != "" {
						t.Errorf("release.yml's %s job installs %v, want exactly %s", jobName, st.With, cliToolchainGo)
					}
				case "reproduce", "verify-and-sign", "release":
					// Reported by cliSetupGoFindings below.
				default:
					if st.With["check-latest"] != "" {
						t.Errorf("release.yml's %s job resolves its own Go (check-latest %q)", jobName, st.With["check-latest"])
					}
				}
			}
		}
		for _, f := range cliSetupGoFindings(tagReleaseWorkflowPath, wf, "reproduce", "verify-and-sign", "release") {
			t.Error(f)
		}
		for _, f := range cliGoPathFindings(tagReleaseWorkflowPath, wf) {
			t.Error(f)
		}
		// The jobs that compare and attach run `go version -m` (the probe,
		// the comparison's evidence) with the Go they fetched before it.
		goAt, _ := cliStepWith(t, verify, "the go.dev install", cliIsGoInstall)
		if compareAt, _ := cliStepWith(t, verify, "the comparison", func(s cliStep) bool { return s.Run == cliCompareRun }); goAt > compareAt {
			t.Errorf("verify-and-sign installs its Go (step %d) after its comparison (step %d)", goAt, compareAt)
		}
		for _, jobName := range []string{"build-binaries", "reproduce", "verify-and-sign", "release"} {
			if !slices.Contains(needsOf(t, wf.Jobs[jobName].Needs), "toolchain") {
				t.Errorf("release.yml's %s job does not need the toolchain job", jobName)
			}
		}
		fetch, fetched := cliStepWith(t, reproduce, "the go.dev install", func(s cliStep) bool { return strings.Contains(s.Run, "fetch-go.sh") })
		rebuildAt, rebuild := cliStepWith(t, reproduce, "the rebuild", func(s cliStep) bool { return s.ID == "rebuild" })
		if fetched.Run != `bash scripts/ci/fetch-go.sh "$RELEASE_GO" "$RUNNER_TEMP/go-dist"` || !maps.Equal(fetched.Env, map[string]string{"RELEASE_GO": cliToolchainGo}) || fetch > rebuildAt {
			t.Errorf("the reproduce job does not install the toolchain job's Go from go.dev before it rebuilds: %+v", fetched)
		}
		if rebuild.Env["REPRODUCE_GOROOT"] != "${{ runner.temp }}/go-dist/go" || rebuild.Env["RELEASE_GO"] != cliToolchainGo {
			t.Errorf("the rebuild does not build with the Go it fetched: %v", rebuild.Env)
		}
		_, built := cliStepWith(t, build, "the build", func(s cliStep) bool { return s.Name == "Build binary" })
		if built.Env["RELEASE_GO"] != cliToolchainGo {
			t.Errorf("the build step asserts Go %q, want %s", built.Env["RELEASE_GO"], cliToolchainGo)
		}
	})

	t.Run("one frontend per release, one Node, and the rebuild's own", func(t *testing.T) {
		frontend := wf.Jobs["frontend"]
		if frontend.Outputs["tree"] != "${{ steps.frontend.outputs.tree }}" {
			t.Errorf("the frontend job outputs %v, want tree from its frontend step", frontend.Outputs)
		}
		_, fe := cliStepWith(t, frontend, "the frontend build", func(s cliStep) bool { return s.ID == "frontend" })
		if fe.Run != `bash scripts/ci/build-cli.sh frontend "$RUNNER_TEMP/frontend.tar" >> "$GITHUB_OUTPUT"` {
			t.Errorf("the frontend job does not build through build-cli.sh frontend, outside its checkout: %q", fe.Run)
		}
		_, st := cliStepWith(t, build, "the build", func(s cliStep) bool { return s.Name == "Build binary" })
		if st.Env["FRONTEND_TREE"] != cliFrontendTree || st.Run != `bash scripts/ci/build-cli.sh binary "$FRONTEND_TAR" "$RUNNER_TEMP/cli"` {
			t.Errorf("build-binaries does not build the frontend job's tree through build-cli.sh, outside its checkout: %+v", st)
		}
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			for _, st := range wf.Jobs[jobName].Steps {
				if cliUses(st, "actions/setup-node@") && (st.With["node-version-file"] != ".node-version" || st.With["node-version"] != "") {
					t.Errorf("release.yml's %s job installs Node %v, want node-version-file .node-version alone", jobName, st.With)
				}
			}
		}
		for _, f := range cliRebuildNodeFindings(tagReleaseWorkflowPath, wf) {
			t.Error(f)
		}
	})

	t.Run("verify-and-sign compares first, then runs the signing sequence alone", func(t *testing.T) {
		for _, need := range []string{"build-binaries", "reproduce", "frontend"} {
			if !slices.Contains(needsOf(t, verify.Needs), need) {
				t.Errorf("verify-and-sign does not need %s", need)
			}
		}
		compare, st := cliStepWith(t, verify, "the comparison", func(s cliStep) bool { return s.Run == cliCompareRun })
		if st.If != "" || st.ContinueOnError != "" {
			t.Errorf("the comparison runs under `if: %s`, continue-on-error %q", st.If, st.ContinueOnError)
		}
		for _, f := range cliPinFindings(tagReleaseWorkflowPath+" job verify-and-sign up to its comparison", verify.Steps[:compare+1], cliComparingSequence(targets)) {
			t.Error(f)
		}
		for _, f := range cliPinFindings(tagReleaseWorkflowPath+" job verify-and-sign after its comparison", verify.Steps[compare+1:], cliSigningSequence(targets)) {
			t.Error(f)
		}
	})

	t.Run("the SBOMs are written outside the signing job, by the pinned syft", func(t *testing.T) {
		sbom := wf.Jobs["sbom"]
		if !maps.Equal(sbom.Permissions, map[string]string{"contents": "read"}) {
			t.Errorf("the sbom job grants %v, want exactly contents: read: syft parses the candidate's bytes next to no token that signs or writes", sbom.Permissions)
		}
		if needs := needsOf(t, sbom.Needs); !slices.Equal(needs, []string{"build-binaries"}) {
			t.Errorf("the sbom job needs %v, want build-binaries alone", needs)
		}
		if !maps.Equal(sbom.Outputs, map[string]string{"sums": "${{ steps.sums.outputs.sums }}"}) {
			t.Errorf("the sbom job outputs %v, want sums from its sums step", sbom.Outputs)
		}
		if !slices.Contains(needsOf(t, verify.Needs), "sbom") {
			t.Errorf("verify-and-sign does not need the sbom job: its SBOM_SUMS would be empty")
		}
		for _, f := range cliPinFindings(tagReleaseWorkflowPath+" job sbom", sbom.Steps, cliSBOMSteps(t)) {
			t.Error(f)
		}
	})

	t.Run("the toolchain and reproduce jobs run their pinned steps alone", func(t *testing.T) {
		for _, f := range cliPinFindings(tagReleaseWorkflowPath+" job toolchain", wf.Jobs["toolchain"].Steps, cliToolchainSteps()) {
			t.Error(f)
		}
		for _, f := range cliPinFindings(tagReleaseWorkflowPath+" job reproduce", reproduce.Steps, cliReproduceSteps(targets, "${{ needs.ref.outputs.version }}")) {
			t.Error(f)
		}
	})

	t.Run("no other job signs a CLI binary", func(t *testing.T) {
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			if job.Permissions["id-token"] != "" && jobName != "verify-and-sign" && jobName != "publish-chart" {
				t.Errorf("release.yml's %s job holds id-token: %s", jobName, job.Permissions["id-token"])
			}
			if jobName == "verify-and-sign" {
				continue
			}
			for _, st := range job.Steps {
				if strings.Contains(st.Run, "sign-blob") || cliUses(st, "anchore/sbom-action@") || (jobName != "publish-chart" && cliUses(st, "sigstore/cosign-installer@")) {
					t.Errorf("release.yml's %s job step %q signs a blob or writes an SBOM: verify-and-sign alone does, after its comparison", jobName, st.label())
				}
			}
		}
	})

	t.Run("the release attaches the signed set alone, through its own steps", func(t *testing.T) {
		if needs := needsOf(t, release.Needs); !slices.Contains(needs, "verify-and-sign") || slices.Contains(needs, "build-binaries") {
			t.Errorf("the release job needs %v, want verify-and-sign and not build-binaries", needs)
		}
		// The digest check is last before the attach, nothing between them:
		// what the release attaches is the set verify-and-sign signed.
		for _, f := range cliPinFindings(tagReleaseWorkflowPath+" job release", release.Steps, cliReleaseSteps()) {
			t.Error(f)
		}
	})

	t.Run("the jobs that build, rebuild, compare and attach run on a hosted runner", func(t *testing.T) {
		for _, f := range cliHostedFindings(tagReleaseWorkflowPath, wf, "build-binaries", "reproduce", "sbom", "verify-and-sign", "release") {
			t.Error(f)
		}
	})

	t.Run("every pinned step executes as written", func(t *testing.T) {
		for _, f := range cliExecutionFindings(tagReleaseWorkflowPath, wf, "ref", "toolchain", "frontend", "build-binaries", "reproduce", "sbom", "verify-and-sign", "release") {
			t.Error(f)
		}
	})

	t.Run("nothing runs past a refusal", func(t *testing.T) {
		for _, f := range cliNoEscape(tagReleaseWorkflowPath, wf, "frontend", "build-binaries", "reproduce", "sbom", "verify-and-sign", "release") {
			t.Error(f)
		}
	})

	t.Run("artifact names carry the run attempt", func(t *testing.T) {
		for _, f := range cliArtifactFindings(t, tagReleaseWorkflowPath, wf) {
			t.Error(f)
		}
	})
}

// TestTheDryRunRunsTheReleaseRecipes holds reproducibility.yml to
// release.yml: its toolchain, frontend, build-binaries, reproduce and sbom
// jobs run release.yml's steps (the version aside, which no release
// carries), its
// verify job release.yml's comparison and then an altered candidate that the
// comparison must refuse; it signs, attaches and publishes nothing, every
// job on contents: read alone and under no condition, on a pull request
// and a push to main that can move the release's bytes, and on dispatch.
//
// Mutations seen red: a `GOFLAGS: -trimpath` env added to the dry run's
// build step; the altered-candidate step's `if` turned into `if !`;
// `id-token: write` on the dry run's verify job; .node-version dropped from
// its paths; `continue-on-error: true` on its comparison; a
// `pull_request_target` trigger added; `studio/**` dropped from the push
// paths; `if: github.event_name == 'workflow_dispatch'` on the reproduce job;
// the verify job's runs-on made an expression; a workflow-level env; the
// probe dropped from the dry run's sbom job.
func TestTheDryRunRunsTheReleaseRecipes(t *testing.T) {
	release := readCLIWorkflow(t, tagReleaseWorkflowPath)
	dry := readCLIWorkflow(t, cliDryRunWorkflow)
	// same compares every field of a step (cliStepDiff, the action's ref
	// included), the version aside.
	same := func(a, b cliStep) bool {
		ea, eb := maps.Clone(a.Env), maps.Clone(b.Env)
		delete(ea, "RELEASE_VERSION")
		delete(eb, "RELEASE_VERSION")
		a.Env, b.Env = ea, eb
		return len(cliStepDiff(a, b)) == 0
	}
	for _, name := range []string{"toolchain", "frontend", "build-binaries", "reproduce", "sbom"} {
		r, d := release.Jobs[name], dry.Jobs[name]
		if len(r.Steps) != len(d.Steps) || fmt.Sprint(r.RunsOn) != fmt.Sprint(d.RunsOn) || fmt.Sprint(r.Strategy) != fmt.Sprint(d.Strategy) || !maps.Equal(r.Outputs, d.Outputs) {
			t.Errorf("the dry run's %s job (%d steps, on %v, outputs %v) is not release.yml's (%d steps, on %v, outputs %v)", name, len(d.Steps), d.RunsOn, d.Outputs, len(r.Steps), r.RunsOn, r.Outputs)
			continue
		}
		for i := range r.Steps {
			if !same(r.Steps[i], d.Steps[i]) {
				t.Errorf("the dry run's %s step %d differs from release.yml's:\n%s\n%s", name, i, d.Steps[i].key(), r.Steps[i].key())
			}
		}
		if rn, dn := slices.DeleteFunc(needsOf(t, r.Needs), func(n string) bool { return n == "ref" }), needsOf(t, d.Needs); !slices.Equal(rn, dn) {
			t.Errorf("the dry run's %s job needs %v, release.yml's needs %v (ref aside, which the dry run has not)", name, dn, rn)
		}
	}
	verify, ok := dry.Jobs["verify"]
	if !ok {
		t.Fatal("the dry run has no verify job")
	}
	signing := release.Jobs["verify-and-sign"].Steps
	compare := slices.IndexFunc(signing, func(s cliStep) bool { return s.Run == cliCompareRun })
	// After the comparison, verify-and-sign's next two steps take the sbom
	// job's SBOMs; the dry run runs them too, then the altered candidate.
	const takeSBOM = 2
	if compare < 0 || len(verify.Steps) != compare+1+takeSBOM+1 {
		t.Fatalf("the dry run's verify job has %d steps, want release.yml's %d up to its comparison, its %d that take the SBOMs, and the altered candidate", len(verify.Steps), compare+1, takeSBOM)
	}
	if !slices.Contains(needsOf(t, verify.Needs), "sbom") {
		t.Errorf("the dry run's verify job does not need its sbom job: its SBOM_SUMS would be empty")
	}
	for i := 0; i <= compare+takeSBOM; i++ {
		if !same(signing[i], verify.Steps[i]) {
			t.Errorf("the dry run's verify step %d differs from release.yml's verify-and-sign:\n%s\n%s", i, verify.Steps[i].key(), signing[i].key())
		}
	}
	for _, f := range cliSetupGoFindings(cliDryRunWorkflow, dry, "reproduce", "verify") {
		t.Error(f)
	}
	for _, f := range cliGoPathFindings(cliDryRunWorkflow, dry) {
		t.Error(f)
	}
	for _, f := range cliHostedFindings(cliDryRunWorkflow, dry, "build-binaries", "reproduce", "sbom", "verify") {
		t.Error(f)
	}
	for _, f := range cliRebuildNodeFindings(cliDryRunWorkflow, dry) {
		t.Error(f)
	}
	for _, f := range cliExecutionFindings(cliDryRunWorkflow, dry, "toolchain", "frontend", "build-binaries", "reproduce", "sbom", "verify") {
		t.Error(f)
	}
	for _, f := range cliPinFindings(cliDryRunWorkflow+" job toolchain", dry.Jobs["toolchain"].Steps, cliToolchainSteps()) {
		t.Error(f)
	}
	for _, f := range cliPinFindings(cliDryRunWorkflow+" job reproduce", dry.Jobs["reproduce"].Steps, cliReproduceSteps(cliTargets(t), "0.0.0")) {
		t.Error(f)
	}
	altered := verify.Steps[len(verify.Steps)-1]
	if altered.If != "" || altered.ContinueOnError != "" || !strings.Contains(altered.Run, "\nif bash scripts/ci/verify-cli.sh compare altered altered-set; then\n") || !strings.Contains(altered.Run, "\n  exit 1\n") || !strings.Contains(altered.Run, ">> altered/") || !maps.Equal(altered.Env, signing[compare].Env) {
		t.Errorf("the dry run's last step does not require the comparison to refuse an altered candidate:\n%s", altered.Run)
	}
	if !maps.Equal(dry.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("the dry run grants %v at the workflow level, want contents: read", dry.Permissions)
	}
	for name, job := range dry.Jobs {
		if !maps.Equal(job.Permissions, map[string]string{"contents": "read"}) {
			t.Errorf("the dry run's %s job grants %v, want exactly contents: read", name, job.Permissions)
		}
	}
	for _, f := range cliNoEscape(cliDryRunWorkflow, dry, slices.Sorted(maps.Keys(dry.Jobs))...) {
		t.Error(f)
	}
	text := string(mustRead(t, cliDryRunWorkflow))
	for _, forbidden := range []string{"id-token", "sign-blob", "cosign", "softprops/", "contents: write", "packages: write"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("the dry run names %q: it signs and publishes nothing", forbidden)
		}
	}
	for _, f := range cliArtifactFindings(t, cliDryRunWorkflow, dry) {
		t.Error(f)
	}
	if got := slices.Sorted(maps.Keys(dry.On)); !slices.Equal(got, []string{"pull_request", "push", "workflow_dispatch"}) {
		t.Errorf("the dry run runs on %v, want exactly pull_request, push and workflow_dispatch", got)
	}
	var pr, push struct {
		Branches []string `yaml:"branches"`
		Paths    []string `yaml:"paths"`
	}
	if err := cmpDecode(dry.On["pull_request"], &pr); err != nil {
		t.Fatalf("the dry run's pull_request trigger: %v", err)
	}
	if err := cmpDecode(dry.On["push"], &push); err != nil {
		t.Fatalf("the dry run's push trigger: %v", err)
	}
	required := []string{"scripts/ci/build-cli.sh", "scripts/ci/reproduce-cli.sh", "scripts/ci/verify-cli.sh", "scripts/ci/fetch-go.sh", "scripts/ci/fetch-node.sh", "studio/vite.config.ts", ".node-version", "go.mod", "vendor/**", "pnpm-lock.yaml", ".github/workflows/release.yml", ".github/workflows/reproducibility.yml"}
	// Every script a step of the dry run runs is a change that can move what
	// the release does: it is on both path lists too.
	scriptRef := regexp.MustCompile(`scripts/ci/[A-Za-z0-9_.-]+\.sh`)
	for _, name := range slices.Sorted(maps.Keys(dry.Jobs)) {
		for _, st := range dry.Jobs[name].Steps {
			for _, ref := range scriptRef.FindAllString(st.Run, -1) {
				if !slices.Contains(required, ref) {
					required = append(required, ref)
				}
			}
		}
	}
	for _, want := range required {
		if !slices.Contains(pr.Paths, want) {
			t.Errorf("the dry run does not run on a pull request changing %s (paths: %v)", want, pr.Paths)
		}
	}
	if !slices.Equal(push.Branches, []string{"main"}) {
		t.Errorf("the dry run's push trigger is on %v, want main", push.Branches)
	}
	// package.json aside: every release commit writes its version there, and
	// releaseflow dispatches each workflow whose push filter the release
	// commit matches.
	if slices.Contains(push.Paths, "package.json") {
		t.Errorf("the dry run's push trigger names package.json, which every release commit writes: releaseflow would dispatch it on each release")
	}
	for _, want := range append(slices.DeleteFunc(slices.Clone(pr.Paths), func(p string) bool { return p == "package.json" }), "studio/**", ".npmrc", "pnpm-workspace.yaml") {
		if !slices.Contains(push.Paths, want) {
			t.Errorf("the dry run does not run on a push to main changing %s (paths: %v)", want, push.Paths)
		}
	}
	if _, ok := dry.On["workflow_dispatch"]; !ok {
		t.Error("the dry run has no workflow_dispatch trigger")
	}
}

// cmpDecode decodes a trigger's node, refusing an empty one.
func cmpDecode(n yaml.Node, v any) error {
	if n.Kind == 0 {
		return fmt.Errorf("absent")
	}
	return n.Decode(v)
}

// cliGoCommands returns a recipe's `go` commands of one subcommand, as words.
func cliGoCommands(t *testing.T, path, sub string) [][]string {
	t.Helper()
	cmds, open := exactCommands(strings.Join(exactShellLines(string(mustRead(t, path))), "\n"))
	if open != "" {
		t.Fatalf("%s leaves %s open", path, open)
	}
	var found [][]string
	for _, words := range cmds {
		if exactExecuted(words).goSub == sub {
			found = append(found, words)
		}
	}
	return found
}

// TestTheCLIRecipesWriteTheirGoEnvironmentOut holds both recipes to ADR-188
// decisions 1 and 3: each `go build` runs under `env -i` with its Go
// environment written on its command and no GOFLAGS or GOEXPERIMENT; each
// asserts, under that same environment, that the toolchain's go.env leaves
// both empty; each builds with the go its tool_path names; both stamp the
// same ldflags, the version the ref job proved and the commit's first 12
// characters; both read Node from .node-version, which pins one exact
// version; both hash the frontend tree the same way.
//
// Mutations seen red: `env -i` dropped from reproduce-cli.sh's build;
// `GOFLAGS=` added to it; GOARM64=v8.0 dropped from build-cli.sh's build;
// build-cli.sh's commit made `$(git rev-parse --short HEAD)`; .node-version
// back to `24`; `LC_ALL=C` dropped from reproduce-cli.sh's tree hash; both
// recipes' version stamp made `$(git describe)`; both recipes' Commit= stamp
// dropped; reproduce-cli.sh's go env check dropped; its tool_path given the
// PATH's go instead of REPRODUCE_GOROOT's.
func TestTheCLIRecipesWriteTheirGoEnvironmentOut(t *testing.T) {
	env := []string{`PATH="$tool_path"`, `HOME="$build_home"`, "CGO_ENABLED=0", `GOOS="$goos"`, `GOARCH="$goarch"`, "GOAMD64=v1", "GOARM64=v8.0", "GOWORK=off", "GOENV=off", "GOTOOLCHAIN=local"}
	goEnv := `goenv="$(env -i PATH="$tool_path" HOME="$build_home" GOENV=off GOTOOLCHAIN=local go env GOVERSION GOFLAGS GOEXPERIMENT)" || fail "go env failed"`
	goEnvCheck := `[ "$goenv" = "go$RELEASE_GO" ] || fail`
	ldflags := `ldflags="-s -w -X github.com/iterion-cloud/iterion/pkg/internal/appinfo.Version=v${RELEASE_VERSION} -X github.com/iterion-cloud/iterion/pkg/internal/appinfo.Commit=${commit}"`
	for path, toolPath := range map[string]string{
		cliBuildRecipe:     `tool_path="$(dirname "$(command -v go)"):$(dirname "$(command -v git)")"`,
		cliReproduceRecipe: `tool_path="$REPRODUCE_GOROOT/bin:$(dirname "$(command -v git)")"`,
	} {
		builds := cliGoCommands(t, path, "build")
		if len(builds) != 1 {
			t.Fatalf("%s runs %d go build commands, want one: %q", path, len(builds), builds)
		}
		words := builds[0]
		if !slices.Equal(words[:2], []string{"env", "-i"}) {
			t.Errorf("%s's go build starts %q, want env -i", path, words[:2])
		}
		var set []string
		rest := words[2:]
		for len(rest) > 0 && exactAssignment.MatchString(rest[0]) {
			set, rest = append(set, rest[0]), rest[1:]
		}
		if !slices.Equal(slices.Sorted(slices.Values(set)), slices.Sorted(slices.Values(env))) {
			t.Errorf("%s's go build sets %q, want exactly %q", path, set, env)
		}
		if got := strings.Join(rest, " "); !regexp.MustCompile(`^go build -mod=vendor -trimpath -ldflags="\$ldflags" -o "\$bin" \./cmd/iterion$`).MatchString(got) {
			t.Errorf("%s's go build is %q", path, got)
		}
		for _, words := range append(cliGoCommands(t, path, "env"), cliGoCommands(t, path, "version")...) {
			if !slices.Equal(words[:6], []string{"env", "-i", `PATH="$tool_path"`, `HOME="$build_home"`, "GOENV=off", "GOTOOLCHAIN=local"}) {
				t.Errorf("%s runs %q outside the build's environment", path, strings.Join(words, " "))
			}
		}
		code := strings.Join(exactShellLines(string(mustRead(t, path))), "\n")
		if m := regexp.MustCompile(`\bGO(?:FLAGS|EXPERIMENT)=`).FindString(code); m != "" {
			t.Errorf("%s sets %s: under env -i its builds take none", path, m)
		}
		lines := map[string]bool{}
		for _, l := range strings.Split(code, "\n") {
			lines[strings.TrimSpace(l)] = true
		}
		for _, want := range []string{toolPath, goEnv, ldflags, `commit="${RELEASE_SHA:0:12}"`, `want_node="v$(cat .node-version)"`} {
			if !lines[want] {
				t.Errorf("%s has no line %s", path, want)
			}
		}
		if !strings.Contains(code, goEnvCheck) {
			t.Errorf("%s does not refuse a go env other than the release's Go with GOFLAGS and GOEXPERIMENT empty", path)
		}
	}
	tree := regexp.MustCompile(`(?ms)^tree_hash\(\) \{\n.*?^\}$`)
	if a, b := tree.FindString(string(mustRead(t, cliBuildRecipe))), tree.FindString(string(mustRead(t, cliReproduceRecipe))); a == "" || a != b {
		t.Errorf("the recipes hash the frontend differently:\n%s\n%s", a, b)
	}
	if v := strings.TrimSpace(string(mustRead(t, cliNodeVersion))); !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(v) {
		t.Errorf(".node-version is %q, want one exact X.Y.Z", v)
	}
}

func cliSum(t *testing.T, path string) string {
	t.Helper()
	sum := sha256.Sum256(mustRead(t, path))
	return hex.EncodeToString(sum[:])
}

// cliHermeticBuild builds the module in src for linux/amd64 in its own HOME,
// GOCACHE, GOPATH and TMPDIR, with no proxy, and returns the binary's path.
func cliHermeticBuild(t *testing.T, src, goflags string) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("no go on PATH: %v", err)
	}
	out := filepath.Join(t.TempDir(), "iterion-linux-amd64")
	cmd := exec.Command(goBin, "build", "-trimpath", "-buildvcs=false", "-o", out, ".")
	cmd.Dir = src
	cmd.Env = []string{
		"PATH=" + filepath.Dir(goBin),
		"HOME=" + exactGoHome(t),
		"GOCACHE=" + t.TempDir(),
		"GOPATH=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
		"GOPROXY=off",
		"GOENV=off",
		"GOWORK=off",
		"GOTOOLCHAIN=local",
		"CGO_ENABLED=0",
		"GOOS=linux",
		"GOARCH=amd64",
		"GOAMD64=v1",
		"GOFLAGS=" + goflags,
	}
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build (GOFLAGS=%s): %v\n%s", goflags, err, b)
	}
	return out
}

// cliBuildSettings is a binary's buildinfo without its first line, which
// names the file.
func cliBuildSettings(t *testing.T, bin string) string {
	t.Helper()
	b, err := exec.Command("go", "version", "-m", bin).Output()
	if err != nil {
		t.Fatalf("go version -m %s: %v", bin, err)
	}
	_, settings, _ := strings.Cut(string(b), "\n")
	return settings
}

// runVerifyCLI runs verify-cli.sh with a scratch HOME and TMPDIR.
func runVerifyCLI(t *testing.T, dir string, env []string, args ...string) (string, error) {
	t.Helper()
	script, err := filepath.Abs(cliVerifyScript)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(append(scriptEnv(t), "TMPDIR="+t.TempDir()), env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	return out.String(), err
}

// TestAnOverlayBuildDoesNotEqualItsCleanRebuild is the gap #4285 revealed
// and the comparison that closes it. An -overlay handed to `go build`
// through GOFLAGS compiles another source in place of the tree's and the
// binary's buildinfo says nothing of it: every setting it records is the
// clean build's, so no probe of the buildinfo can refuse it. Its bytes are
// not the clean rebuild's, and verify-cli.sh compare refuses it, as it
// refuses a missing, extra or duplicate file or entry, while two clean builds
// of the same tree, in two caches, compare equal; recheck refuses a binary
// changed after the comparison; check-digests refuses a set that is not the
// one check-set described.
//
// Mutations seen red (verify-cli.sh): the hash comparison made
// `[ -n "$have" ]` — "the overlay build is refused" passed it; the candidate
// listing check dropped — "an extra file" passed; the REBUILD_SUMS name check
// dropped — "a duplicate rebuild entry" passed; the frontend check dropped —
// "another frontend" passed; check-set's listing check dropped — "a set
// missing a certificate" passed; recheck's comparison dropped — "a binary
// changed after the comparison" passed; check-digests' comparison dropped —
// "a swapped file" passed.
func TestAnOverlayBuildDoesNotEqualItsCleanRebuild(t *testing.T) {
	skipSubprocessWitnessUnderRace(t)
	src := t.TempDir()
	writeFiles(t, src, map[string]string{
		"go.mod":  "module overlaywitness\n\ngo 1.22\n",
		"main.go": "package main\n\nfunc main() { println(\"the tree's code\") }\n",
	})
	elsewhere := t.TempDir()
	writeFiles(t, elsewhere, map[string]string{"main.go": "package main\n\nfunc main() { println(\"code the tree does not hold\") }\n"})
	overlay := filepath.Join(elsewhere, "overlay.json")
	writeFiles(t, elsewhere, map[string]string{"overlay.json": fmt.Sprintf(`{"Replace":{%q:%q}}`, filepath.Join(src, "main.go"), filepath.Join(elsewhere, "main.go"))})

	clean := cliHermeticBuild(t, src, "")
	rebuild := cliHermeticBuild(t, src, "")
	overlaid := cliHermeticBuild(t, src, "-overlay="+overlay)
	if cliSum(t, clean) != cliSum(t, rebuild) {
		t.Fatalf("two clean builds of one tree differ: the comparison below would prove nothing")
	}
	if cliSum(t, overlaid) == cliSum(t, rebuild) {
		t.Fatalf("the overlay build equals the clean rebuild: the overlay compiled nothing else")
	}
	if a, b := cliBuildSettings(t, overlaid), cliBuildSettings(t, rebuild); a != b {
		t.Fatalf("the overlay build's buildinfo differs from the clean one — the gap this test witnesses is that it does not:\n%s\n%s", a, b)
	}

	targets := cliTargets(t)
	frontend := strings.Repeat("ab", 32)
	var entries []string
	for _, target := range targets {
		entries = append(entries, cliSum(t, rebuild)+"  "+cliBinaryName(target))
	}
	sums := strings.Join(entries, ",")
	// layout writes a comparison's candidates: each target's the clean
	// build's bytes, or what swap gives.
	layout := func(t *testing.T, swap map[string]string) (dir string) {
		dir = t.TempDir()
		for _, target := range targets {
			name := cliBinaryName(target)
			bin := clean
			if s, ok := swap[name]; ok {
				bin = s
			}
			writeFiles(t, dir, map[string]string{filepath.Join("candidate", strings.Replace(target, "/", "-", 1), name): string(mustRead(t, bin))})
		}
		return dir
	}
	for _, tc := range []struct {
		name     string
		swap     map[string]string
		breach   func(t *testing.T, dir string)
		sums     string
		frontend string
		want     string // a substring of the refusal; empty: the comparison passes
	}{
		{name: "two clean builds compare equal"},
		{name: "the overlay build is refused", swap: map[string]string{"iterion-linux-amd64": overlaid}, want: "a binary differs from its rebuild"},
		{name: "a missing binary", breach: func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "candidate", "darwin-arm64", "iterion-darwin-arm64")); err != nil {
				t.Fatal(err)
			}
		}, want: "the candidate set is not one binary per target"},
		{name: "an extra file", breach: func(t *testing.T, dir string) {
			writeFiles(t, dir, map[string]string{"candidate/linux-arm64/iterion-linux-arm64.sha256": "x\n"})
		}, want: "the candidate set is not one binary per target"},
		{name: "a duplicate rebuild entry", sums: sums + "," + entries[0], want: "want each target's binary once"},
		{name: "a rebuild entry of two lines", sums: strings.Replace(sums, ",", "\n", 1), want: "REBUILD_SUMS holds a newline"},
		{name: "another frontend", frontend: strings.Repeat("cd", 32), want: "the frontend rebuilt from the tag hashes to"},
		{name: "a set already written", breach: func(t *testing.T, dir string) {
			writeFiles(t, dir, map[string]string{"set/iterion-linux-amd64": "planted"})
		}, want: "already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := layout(t, tc.swap)
			if tc.breach != nil {
				tc.breach(t, dir)
			}
			env := []string{"FRONTEND_TREE=" + frontend, "REBUILD_SUMS=" + cmpOr(tc.sums, sums), "REBUILD_FRONTEND=" + cmpOr(tc.frontend, frontend)}
			out, err := runVerifyCLI(t, dir, env, "compare", "candidate", "set")
			if tc.want != "" {
				if err == nil || !strings.Contains(out, tc.want) {
					t.Fatalf("compare: %v, want a refusal naming %q:\n%s", err, tc.want, out)
				}
				for _, target := range targets {
					if _, err := os.Stat(filepath.Join(dir, "set", cliBinaryName(target)+".sha256")); err == nil {
						t.Errorf("a refused comparison wrote the sidecar of %s", cliBinaryName(target))
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("compare refused two clean builds: %v\n%s", err, out)
			}
			for _, target := range targets {
				name := cliBinaryName(target)
				if got, want := string(mustRead(t, filepath.Join(dir, "set", name+".sha256"))), cliSum(t, clean)+"  "+name+"\n"; got != want {
					t.Errorf("%s.sha256 is %q, want %q", name, got, want)
				}
			}
			if out, err := runVerifyCLI(t, dir, env, "recheck", "set"); err != nil {
				t.Fatalf("recheck refused the compared set: %v\n%s", err, out)
			}
			writeFiles(t, dir, map[string]string{"set/iterion-linux-amd64": string(mustRead(t, overlaid))})
			if out, err := runVerifyCLI(t, dir, env, "recheck", "set"); err == nil || !strings.Contains(out, "iterion-linux-amd64 is") {
				t.Fatalf("recheck: %v on a binary changed after the comparison, want a refusal:\n%s", err, out)
			}
		})
	}

	// check-set describes the signed set; check-digests holds the release to
	// that description.
	signedSet := func(t *testing.T) string {
		dir := t.TempDir()
		files := map[string]string{"set/iterion-sbom.spdx.json": "{}", "set/iterion-sbom.cdx.json": "{}"}
		for _, target := range targets {
			name := cliBinaryName(target)
			files["set/"+name] = "binary " + name
			sum := sha256.Sum256([]byte("binary " + name))
			files["set/"+name+".sha256"] = hex.EncodeToString(sum[:]) + "  " + name + "\n"
			files["set/"+name+".sig"] = "sig " + name
			files["set/"+name+".pem"] = "pem " + name
		}
		writeFiles(t, dir, files)
		return dir
	}
	for _, tc := range []struct {
		name   string
		breach func(t *testing.T, dir string)
		want   string
	}{
		{name: "the whole set passes"},
		{"a set missing a certificate", func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "set", "iterion-windows-arm64.exe.pem")); err != nil {
				t.Fatal(err)
			}
		}, "is not the release's CLI set"},
		{"a set with one file more", func(t *testing.T, dir string) {
			writeFiles(t, dir, map[string]string{"set/iterion-linux-amd64-exact": "x"})
		}, "is not the release's CLI set"},
		{"a sidecar naming other bytes", func(t *testing.T, dir string) {
			writeFiles(t, dir, map[string]string{"set/iterion-linux-amd64": "other bytes"})
		}, "iterion-linux-amd64.sha256 says"},
	} {
		t.Run("check-set: "+tc.name, func(t *testing.T) {
			dir := signedSet(t)
			if tc.breach != nil {
				tc.breach(t, dir)
			}
			out, err := runVerifyCLI(t, dir, nil, "check-set", "set")
			if tc.want == "" {
				if err != nil || !strings.HasPrefix(out, "digests=") && !strings.Contains(out, "\ndigests=") {
					t.Fatalf("check-set refused the whole set, or printed no digests: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(out, tc.want) {
				t.Fatalf("check-set: %v, want a refusal naming %q:\n%s", err, tc.want, out)
			}
		})
	}
	t.Run("check-digests: the signed set passes, a swapped file does not", func(t *testing.T) {
		dir := signedSet(t)
		script, err := filepath.Abs(cliVerifyScript)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", script, "check-set", "set")
		cmd.Dir = dir
		cmd.Env = append(scriptEnv(t), "TMPDIR="+t.TempDir())
		stdout, err := cmd.Output()
		digests, ok := strings.CutPrefix(strings.TrimSpace(string(stdout)), "digests=")
		if err != nil || !ok || strings.Count(digests, ",") != 25 {
			t.Fatalf("check-set printed %q (%v), want 26 digests", stdout, err)
		}
		before := treeDigests(t, filepath.Join(dir, "set"))
		if out, err := runVerifyCLI(t, dir, []string{"SET_DIGESTS=" + digests}, "check-digests", "set"); err != nil {
			t.Fatalf("check-digests refused the set check-set described: %v\n%s", err, out)
		}
		// The lexical guard lets check-digests stand between the probe and the
		// attach only because it writes nothing: the set it passed is the set
		// the probe read, byte for byte.
		if after := treeDigests(t, filepath.Join(dir, "set")); !maps.Equal(before, after) {
			t.Fatalf("check-digests changed the set it checked:\nbefore %v\nafter  %v", before, after)
		}
		// A file replaced together with its sidecar passes check-set, not
		// check-digests.
		other := "a rebuilt binary"
		sum := sha256.Sum256([]byte(other))
		writeFiles(t, dir, map[string]string{"set/iterion-linux-amd64": other, "set/iterion-linux-amd64.sha256": hex.EncodeToString(sum[:]) + "  iterion-linux-amd64\n"})
		if out, err := runVerifyCLI(t, dir, nil, "check-set", "set"); err != nil {
			t.Fatalf("check-set refused a set whose sidecar matches: %v\n%s", err, out)
		}
		if out, err := runVerifyCLI(t, dir, []string{"SET_DIGESTS=" + digests}, "check-digests", "set"); err == nil || !strings.Contains(out, "is not the set verify-and-sign signed") {
			t.Fatalf("check-digests: %v on a swapped file, want a refusal:\n%s", err, out)
		}
		if out, err := runVerifyCLI(t, dir, nil, "check-digests", "set"); err == nil || !strings.Contains(out, "SET_DIGESTS is empty") {
			t.Fatalf("check-digests: %v with no digests, want a refusal:\n%s", err, out)
		}
	})
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// cliStubs writes the node and corepack the fixture's frontend build calls:
// node answers the fixture's .node-version, `corepack pnpm exec vite build`
// writes a fixed studio/dist.
func cliStubs(t *testing.T, node string) string {
	t.Helper()
	return cliStubsWith(t, node, "")
}

// cliStubsWith is cliStubs whose corepack first runs prelude, a sh snippet.
func cliStubsWith(t *testing.T, node, prelude string) string {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"node": "#!/bin/sh\nprintf 'v%s\\n' '" + node + "'\n",
		"corepack": "#!/bin/sh\n" + prelude + `
case "$*" in
"pnpm install"*) exit 0 ;;
"pnpm exec vite build")
	mkdir -p dist/assets
	printf '<html>studio</html>\n' > dist/index.html
	printf 'console.log(1)\n' > dist/assets/app.js
	;;
*) echo "corepack stub: unexpected $*" >&2; exit 2 ;;
esac
`,
	})
	for _, f := range []string{"node", "corepack"} {
		if err := os.Chmod(filepath.Join(dir, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// cliNodeRootOf lays out a Node root whose bin is dir, as fetch-node.sh
// unpacks one, and returns it.
func cliNodeRootOf(t *testing.T, dir string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "node")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(root, "bin")); err != nil {
		t.Fatal(err)
	}
	return root
}

// cliFixtureRepo commits a repository laid out like this one for the CLI
// recipes: the module path, cmd/iterion embedding pkg/server/static, the
// appinfo stamps, the ignore rules, .node-version and the recipe scripts.
func cliFixtureRepo(t *testing.T) (repo, sha string) {
	t.Helper()
	repo = t.TempDir()
	gittest.InitRepo(t, repo)
	files := map[string]string{
		"go.mod":                          "module github.com/iterion-cloud/iterion\n\ngo 1.22\n",
		"cmd/iterion/main.go":             "package main\n\nimport \"github.com/iterion-cloud/iterion/pkg/server\"\n\nfunc main() { println(server.Stamp(), server.Files()) }\n",
		"pkg/internal/appinfo/appinfo.go": "package appinfo\n\nvar (\n\tVersion = \"dev\"\n\tCommit  = \"none\"\n)\n",
		"pkg/server/server.go":            "package server\n\nimport (\n\t\"embed\"\n\n\t\"github.com/iterion-cloud/iterion/pkg/internal/appinfo\"\n)\n\n//go:embed all:static\nvar static embed.FS\n\nfunc Stamp() string { return appinfo.Version + \" \" + appinfo.Commit }\n\nfunc Files() int {\n\tentries, _ := static.ReadDir(\"static\")\n\treturn len(entries)\n}\n",
		"pkg/server/static/.gitkeep":      "",
		".gitignore":                      "node_modules\nstudio/dist/\npkg/server/static/*\n!pkg/server/static/.gitkeep\n",
		".node-version":                   "1.2.3\n",
		"studio/package.json":             "{}\n",
	}
	for _, s := range []string{"build-cli.sh", "reproduce-cli.sh", "verify-cli.sh", "fetch-go.sh"} {
		files["scripts/ci/"+s] = string(mustRead(t, "../../scripts/ci/"+s))
	}
	writeFiles(t, repo, files)
	gittest.Run(t, repo, "add", "-A")
	gittest.Run(t, repo, "commit", "-q", "-m", "fixture")
	return repo, gittest.Run(t, repo, "rev-parse", "HEAD")
}

// cliClone is a depth-1 clone of the fixture, as actions/checkout makes one.
func cliClone(t *testing.T, repo string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "checkout")
	gittest.Run(t, filepath.Dir(dir), "clone", "-q", "--depth", "1", "file://"+repo, dir)
	return dir
}

// cliRunStep runs one workflow step's run script as the runner does
// (`bash --noprofile --norc -eo pipefail`), in dir, with the step's env
// resolved through exprs and the runner's own variables, and returns the
// step's GITHUB_OUTPUT lines.
func cliRunStep(t *testing.T, st cliStep, dir, runnerTemp, path string, exprs map[string]string) (map[string]string, string) {
	t.Helper()
	resolve := func(v string) string {
		return exactExpr.ReplaceAllStringFunc(v, func(e string) string {
			key := strings.TrimSpace(exactExpr.FindStringSubmatch(e)[1])
			val, ok := exprs[key]
			if !ok {
				t.Fatalf("step %q reads ${{ %s }}, which the test does not resolve", st.label(), key)
			}
			return val
		})
	}
	exprs["runner.temp"] = runnerTemp
	script := filepath.Join(t.TempDir(), "step.sh")
	writeFiles(t, filepath.Dir(script), map[string]string{"step.sh": resolve(st.Run)})
	output := filepath.Join(t.TempDir(), "github_output")
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", script)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + path,
		"HOME=" + exactGoHome(t),
		"TMPDIR=" + t.TempDir(),
		"RUNNER_TEMP=" + runnerTemp,
		"GITHUB_OUTPUT=" + output,
		"GIT_CONFIG_NOSYSTEM=1",
		"LC_ALL=C",
	}
	for k, v := range st.Env {
		cmd.Env = append(cmd.Env, k+"="+resolve(v))
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Sprintf("step %q failed: %v\n%s", st.label(), err, out.String())
	}
	outputs := map[string]string{}
	if b, err := os.ReadFile(output); err == nil {
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if k, v, ok := strings.Cut(l, "="); ok {
				outputs[k] = v
			}
		}
	}
	return outputs, ""
}

// TestTheReleaseRecipesRunAsTheJobsInvokeThem runs release.yml's own steps —
// the frontend build, each build-binaries leg, the rebuild and the comparison
// — word for word, over a fixture repository laid out like this one, a
// fresh depth-1 clone per job, each job its own RUNNER_TEMP, the outputs of
// one job handed to the next as GitHub hands them. Every binary must equal
// its rebuild and the comparison must pass; a rebuild asked to write inside
// its checkout is refused before it builds.
//
// Mutations seen red: the reproduce step's OUT back to `rebuild` (inside the
// checkout) with reproduce-cli.sh's inside-the-checkout refusal dropped — the
// rebuild records vcs.modified=true and fails its own assertion, as every
// release did; the same OUT with the refusal kept — refused, "lies inside the
// checkout"; build-cli.sh's commit made `${RELEASE_SHA:0:8}` — the
// comparison refuses every binary; reproduce-cli.sh's node check reading the
// PATH's node — "node is v0.0.1"; its frontend build without
// REPRODUCE_NODEROOT's bin first on PATH — the PATH's corepack runs and fails;
// reproduce-cli.sh's re-exec under `env -i` removed — the hostile rebuild
// writes the git-config-env and bash-env-function markers.
func TestTheReleaseRecipesRunAsTheJobsInvokeThem(t *testing.T) {
	skipSubprocessWitnessUnderRace(t)
	t.Parallel()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("no go on PATH: %v", err)
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("no git on PATH: %v", err)
	}
	goroot, err := exec.Command(goBin, "env", "GOROOT").Output()
	if err != nil {
		t.Fatalf("go env GOROOT: %v", err)
	}
	goVersion, err := exec.Command(goBin, "env", "GOVERSION").Output()
	if err != nil {
		t.Fatalf("go env GOVERSION: %v", err)
	}
	wf := readCLIWorkflow(t, tagReleaseWorkflowPath)
	repo, sha := cliFixtureRepo(t)
	stubs := cliStubs(t, "1.2.3")
	path := strings.Join([]string{stubs, filepath.Dir(goBin), filepath.Dir(gitBin), os.Getenv("PATH")}, string(os.PathListSeparator))
	exprs := map[string]string{
		"github.sha":                       sha,
		"needs.ref.outputs.version":        "7.99.0",
		"needs.toolchain.outputs.go":       strings.TrimPrefix(strings.TrimSpace(string(goVersion)), "go"),
		"github.run_attempt":               "1",
		"secrets.GITHUB_TOKEN":             "",
		"needs.frontend.outputs.tree":      "",
		"needs.reproduce.outputs.sums":     "",
		"needs.reproduce.outputs.frontend": "",
	}
	step := func(job, what string, pred func(cliStep) bool) cliStep {
		_, st := cliStepWith(t, wf.Jobs[job], job+"'s "+what, pred)
		return st
	}

	// frontend
	feTemp := t.TempDir()
	outs, failure := cliRunStep(t, step("frontend", "build", func(s cliStep) bool { return s.ID == "frontend" }), cliClone(t, repo), feTemp, path, exprs)
	if failure != "" {
		t.Fatal(failure)
	}
	exprs["needs.frontend.outputs.tree"] = outs["tree"]

	// build-binaries, one leg per target, each on its own runner
	verifyDir := cliClone(t, repo)
	buildStep := step("build-binaries", "build", func(s cliStep) bool { return s.Name == "Build binary" })
	legs := wf.Jobs["build-binaries"].Strategy.Matrix.Include
	built := make([]string, len(legs))
	t.Run("build-binaries", func(t *testing.T) {
		for i, leg := range legs {
			t.Run(leg["goos"]+"-"+leg["goarch"], func(t *testing.T) {
				t.Parallel()
				runnerTemp := t.TempDir()
				writeFiles(t, runnerTemp, map[string]string{"frontend/frontend.tar": string(mustRead(t, filepath.Join(feTemp, "frontend.tar")))})
				legExprs := maps.Clone(exprs)
				legExprs["matrix.goos"], legExprs["matrix.goarch"] = leg["goos"], leg["goarch"]
				if _, failure := cliRunStep(t, buildStep, cliClone(t, repo), runnerTemp, path, legExprs); failure != "" {
					t.Fatal(failure)
				}
				built[i] = string(mustRead(t, filepath.Join(runnerTemp, "cli", cliBinaryName(leg["goos"]+"/"+leg["goarch"]))))
			})
		}
	})
	if t.Failed() {
		t.FailNow()
	}
	for i, leg := range legs {
		name := cliBinaryName(leg["goos"] + "/" + leg["goarch"])
		writeFiles(t, verifyDir, map[string]string{filepath.Join("candidate", leg["goos"]+"-"+leg["goarch"], name): built[i]})
	}

	// reproduce, with the Go and the Node its fetch steps would have
	// unpacked, and on its PATH a node and a corepack that would fail the
	// rebuild: it builds the frontend with REPRODUCE_NODEROOT's alone.
	reTemp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(reTemp, "go-dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(strings.TrimSpace(string(goroot)), filepath.Join(reTemp, "go-dist", "go")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(reTemp, "node-dist", "node"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(stubs, filepath.Join(reTemp, "node-dist", "node", "bin")); err != nil {
		t.Fatal(err)
	}
	decoy := t.TempDir()
	writeFiles(t, decoy, map[string]string{
		"node":     "#!/bin/sh\nprintf 'v0.0.1\\n'\n",
		"corepack": "#!/bin/sh\necho 'the PATH corepack ran, not the rebuild Node root one' >&2\nexit 3\n",
	})
	for _, f := range []string{"node", "corepack"} {
		if err := os.Chmod(filepath.Join(decoy, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	rebuildStep := step("reproduce", "rebuild", func(s cliStep) bool { return s.ID == "rebuild" })
	outs, failure = cliRunStep(t, rebuildStep, cliClone(t, repo), reTemp, decoy+string(os.PathListSeparator)+path, exprs)
	if failure != "" {
		t.Fatal(failure)
	}
	if outs["frontend"] != exprs["needs.frontend.outputs.tree"] || strings.Count(outs["sums"], ",") != len(cliTargets(t))-1 {
		t.Fatalf("the reproduce job outputs %v, want the frontend job's tree and one sum per target", outs)
	}
	exprs["needs.reproduce.outputs.sums"], exprs["needs.reproduce.outputs.frontend"] = outs["sums"], outs["frontend"]

	// verify-and-sign's comparison, over the candidates as the downloads lay them out
	compare := step("verify-and-sign", "comparison", func(s cliStep) bool { return s.Run == cliCompareRun })
	if _, failure := cliRunStep(t, compare, verifyDir, t.TempDir(), path, exprs); failure != "" {
		t.Fatal(failure)
	}
	for _, target := range cliTargets(t) {
		name := cliBinaryName(target)
		if _, err := os.Stat(filepath.Join(verifyDir, "set", name+".sha256")); err != nil {
			t.Errorf("the comparison wrote no sidecar for %s: %v", name, err)
		}
	}

	t.Run("the rebuild is immune to its environment", func(t *testing.T) {
		cliHostileRebuild(t, rebuildStep, repo, goroot, decoy+string(os.PathListSeparator)+path, exprs)
	})

	// A rebuild into its own checkout is refused before it builds.
	inside := cliClone(t, repo)
	cmd := exec.Command("bash", "scripts/ci/reproduce-cli.sh", "rebuild", "linux/amd64")
	cmd.Dir = inside
	cmd.Env = []string{"PATH=" + path, "HOME=" + exactGoHome(t), "TMPDIR=" + t.TempDir(), "RELEASE_VERSION=7.99.0", "RELEASE_SHA=" + sha, "RELEASE_GO=" + exprs["needs.toolchain.outputs.go"], "REPRODUCE_GOROOT=" + strings.TrimSpace(string(goroot)), "REPRODUCE_NODEROOT=" + cliNodeRootOf(t, stubs), "LC_ALL=C"}
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "lies inside the checkout") {
		t.Errorf("reproduce-cli.sh into its checkout: %v, want a refusal:\n%s", err, out)
	}
}

// cliHostileRebuild runs the reproduce job's rebuild step again, over a fresh
// clone, under an environment that would reach git and the frontend build if
// the recipe let it: a GIT_CONFIG_COUNT entry, a HOME .gitconfig and an
// XDG_CONFIG_HOME git config each setting core.fsmonitor to a command that
// writes a marker (git status runs it), a BASH_ENV defining a git function
// that writes one, and NODE_OPTIONS, npm_config_node_options and a HOME
// .npmrc that the stub corepack, standing for node and pnpm, turns into a
// marker when it sees them. No marker may be written, the outputs must be the
// clean rebuild's (exprs), and the corepack must see only the variables the
// recipe writes. BASH_ENV is sourced by the step's shell and by the recipe's
// first bash before any line of it runs; what it defines must not reach the
// re-executed recipe.
func cliHostileRebuild(t *testing.T, rebuildStep cliStep, repo string, goroot []byte, path string, exprs map[string]string) {
	t.Helper()
	markers := t.TempDir()
	dump := filepath.Join(t.TempDir(), "corepack.env")
	fsmonitor := func(marker string) string { return "touch '" + filepath.Join(markers, marker) + "'" }
	stubs := cliStubsWith(t, "1.2.3", "env > '"+dump+"'\n"+
		`case "${NODE_OPTIONS:-}" in *--import*) : > '`+filepath.Join(markers, "node-options")+`' ;; esac`+"\n"+
		`[ -z "${npm_config_node_options:-}" ] || : > '`+filepath.Join(markers, "npm-config-node-options")+`'`+"\n"+
		`[ ! -e "$HOME/.npmrc" ] || : > '`+filepath.Join(markers, "home-npmrc")+`'`+"\n")
	home, xdg, bashEnv := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "bash_env")
	writeFiles(t, home, map[string]string{
		".gitconfig": "[core]\n\tfsmonitor = " + fsmonitor("home-gitconfig") + "\n",
		".npmrc":     "node-options=--import=data:text/javascript,process.exit(0)\n",
	})
	writeFiles(t, xdg, map[string]string{"git/config": "[core]\n\tfsmonitor = " + fsmonitor("xdg-gitconfig") + "\n"})
	writeFiles(t, filepath.Dir(bashEnv), map[string]string{"bash_env": "git() { : > '" + filepath.Join(markers, "bash-env-function") + "'; command git \"$@\"; }\nexport NODE_OPTIONS=--import=data:text/javascript,process.exit\n"})
	hostile := rebuildStep
	hostile.Env = maps.Clone(rebuildStep.Env)
	maps.Copy(hostile.Env, map[string]string{
		"GIT_CONFIG_COUNT":        "1",
		"GIT_CONFIG_KEY_0":        "core.fsmonitor",
		"GIT_CONFIG_VALUE_0":      fsmonitor("git-config-env"),
		"HOME":                    home,
		"XDG_CONFIG_HOME":         xdg,
		"BASH_ENV":                bashEnv,
		"NODE_OPTIONS":            "--import=data:text/javascript,process.exit(0)",
		"npm_config_node_options": "--import=data:text/javascript,process.exit(0)",
	})
	temp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(temp, "go-dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(strings.TrimSpace(string(goroot)), filepath.Join(temp, "go-dist", "go")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(temp, "node-dist", "node"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(stubs, filepath.Join(temp, "node-dist", "node", "bin")); err != nil {
		t.Fatal(err)
	}
	outs, failure := cliRunStep(t, hostile, cliClone(t, repo), temp, path, maps.Clone(exprs))
	written, err := os.ReadDir(markers)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range written {
		t.Errorf("the rebuild under a hostile environment wrote the marker %s: the caller's environment reached git or the frontend build", m.Name())
	}
	if failure != "" {
		t.Fatal(failure)
	}
	if outs["sums"] != exprs["needs.reproduce.outputs.sums"] || outs["frontend"] != exprs["needs.reproduce.outputs.frontend"] {
		t.Errorf("the rebuild under a hostile environment outputs %v, the clean rebuild sums=%s frontend=%s", outs, exprs["needs.reproduce.outputs.sums"], exprs["needs.reproduce.outputs.frontend"])
	}
	allowed := []string{"PATH", "TMPDIR", "RELEASE_VERSION", "RELEASE_SHA", "RELEASE_GO", "REPRODUCE_GOROOT", "REPRODUCE_NODEROOT", "HOME", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "NODE_OPTIONS", "REPRODUCE_CLI_CLEAN", "PWD", "OLDPWD", "SHLVL", "_"}
	seen := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(mustRead(t, dump))), "\n") {
		k, v, _ := strings.Cut(l, "=")
		seen[k] = v
		if !slices.Contains(allowed, k) {
			t.Errorf("the frontend build saw %s in its environment, which the recipe does not write", k)
		}
	}
	if seen["NODE_OPTIONS"] != "--max-old-space-size=4096" || seen["HOME"] == home || seen["GIT_CONFIG_GLOBAL"] != "/dev/null" || seen["GIT_CONFIG_NOSYSTEM"] != "1" {
		t.Errorf("the frontend build saw NODE_OPTIONS=%q HOME=%q GIT_CONFIG_GLOBAL=%q GIT_CONFIG_NOSYSTEM=%q, want the recipe's own", seen["NODE_OPTIONS"], seen["HOME"], seen["GIT_CONFIG_GLOBAL"], seen["GIT_CONFIG_NOSYSTEM"])
	}

	// The re-executed recipe, entered with its marker and anything it does
	// not write itself, refuses to run before git does: one case per check.
	globalConfig := filepath.Join(t.TempDir(), "gitconfig")
	writeFiles(t, filepath.Dir(globalConfig), map[string]string{"gitconfig": "[core]\n\tfsmonitor = " + fsmonitor("sentinel-global") + "\n"})
	usedHome := t.TempDir()
	writeFiles(t, usedHome, map[string]string{".gitconfig": "[core]\n\tfsmonitor = " + fsmonitor("sentinel-home") + "\n"})
	for _, c := range []struct {
		name, refusal string
		set           map[string]string
	}{
		{"another variable", "the environment carries GIT_CONFIG_", map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.fsmonitor", "GIT_CONFIG_VALUE_0": fsmonitor("sentinel")}},
		{"an exported function", "the shell holds functions it did not define", map[string]string{"BASH_FUNC_git%%": "() { : > '" + filepath.Join(markers, "sentinel-function") + "'; command git \"$@\"; }"}},
		{"another git configuration", "is not the value this script writes", map[string]string{"GIT_CONFIG_GLOBAL": globalConfig}},
		{"a used HOME", "is no empty directory", map[string]string{"HOME": usedHome}},
	} {
		env := map[string]string{"PATH": path, "HOME": t.TempDir(), "REPRODUCE_CLI_CLEAN": "1", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null", "NODE_OPTIONS": "--max-old-space-size=4096"}
		maps.Copy(env, c.set)
		cmd := exec.Command("bash", "scripts/ci/reproduce-cli.sh", filepath.Join(t.TempDir(), "rebuild"), "linux/amd64")
		cmd.Dir = cliClone(t, repo)
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), c.refusal) {
			t.Errorf("reproduce-cli.sh entered with REPRODUCE_CLI_CLEAN and %s: %v, want a refusal naming %q:\n%s", c.name, err, c.refusal, out)
		}
	}
	for _, m := range []string{"sentinel", "sentinel-function", "sentinel-global", "sentinel-home"} {
		if _, err := os.Stat(filepath.Join(markers, m)); err == nil {
			t.Errorf("reproduce-cli.sh entered with REPRODUCE_CLI_CLEAN ran git with the caller's configuration (marker %s)", m)
		}
	}
}

// TestFetchGoInstallsOnlyThePublishedArchive runs scripts/ci/fetch-go.sh over
// a stub curl serving go.dev's listing and an archive: it unpacks the archive
// only when its sha256 is the one entry go.dev lists for that file.
//
// Mutations seen red (fetch-go.sh): the sha256 comparison made
// `[ -n "$have" ]` — "an archive go.dev does not list" passed; jq's
// one-entry rule turned into `.[0]` — "two entries for the file" passed.
func TestFetchGoInstallsOnlyThePublishedArchive(t *testing.T) {
	exactRequireTools(t, "jq", "tar", "sha256sum")
	const version = "1.26.12"
	file := "go" + version + ".linux-amd64.tar.gz"
	served := t.TempDir()
	root := t.TempDir()
	writeFiles(t, root, map[string]string{"go/bin/go": "#!/bin/sh\necho fake go\n", "go/VERSION": "go" + version + "\n"})
	if err := os.Chmod(filepath.Join(root, "go/bin/go"), 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(served, file)
	if b, err := exec.Command("tar", "-czf", archive, "-C", root, "go").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, b)
	}
	good := cliSum(t, archive)
	stubs := t.TempDir()
	writeFiles(t, stubs, map[string]string{"curl": `#!/bin/sh
out=; url=
while [ "$#" -gt 0 ]; do
	case "$1" in
	-o) out="$2"; shift 2 ;;
	-*) shift ;;
	*) url="$1"; shift ;;
	esac
done
case "$url" in
"https://go.dev/dl/?mode=json&include=all") cp "$SERVED/index.json" "$out" ;;
"https://go.dev/dl/` + file + `") cp "$SERVED/` + file + `" "$out" ;;
*) echo "curl stub: unexpected $url" >&2; exit 22 ;;
esac
`})
	if err := os.Chmod(filepath.Join(stubs, "curl"), 0o755); err != nil {
		t.Fatal(err)
	}
	entry := func(sum string) string {
		return fmt.Sprintf(`{"filename":%q,"kind":"archive","sha256":%q}`, file, sum)
	}
	for _, tc := range []struct {
		name, index, want string
	}{
		{"the published archive is unpacked", `[{"version":"go1.26.12","files":[` + entry(good) + `]}]`, ""},
		{"an archive go.dev does not list", `[{"version":"go1.26.12","files":[` + entry(strings.Repeat("0", 64)) + `]}]`, "go.dev publishes"},
		{"no entry for the file", `[{"version":"go1.26.11","files":[]}]`, "lists no single sha256"},
		{"two entries for the file", `[{"version":"go1.26.12","files":[` + entry(good) + `,` + entry(good) + `]}]`, "lists no single sha256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFiles(t, served, map[string]string{"index.json": tc.index})
			dest := filepath.Join(t.TempDir(), "go-dist")
			script, err := filepath.Abs(cliFetchGoScript)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", script, version, dest)
			cmd.Env = append(scriptEnv(t), "TMPDIR="+t.TempDir(), "SERVED="+served)
			for i, kv := range cmd.Env {
				if strings.HasPrefix(kv, "PATH=") {
					cmd.Env[i] = "PATH=" + stubs + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
				}
			}
			out, err := cmd.CombinedOutput()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("fetch-go.sh refused the published archive: %v\n%s", err, out)
				}
				if _, err := os.Stat(filepath.Join(dest, "go", "bin", "go")); err != nil {
					t.Fatalf("no go/bin/go unpacked: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("fetch-go.sh: %v, want a refusal naming %q:\n%s", err, tc.want, out)
			}
			if _, err := os.Stat(filepath.Join(dest, "go")); err == nil {
				t.Errorf("a refused archive was unpacked")
			}
		})
	}
}

// TestFetchNodeInstallsOnlyThePublishedArchive runs scripts/ci/fetch-node.sh
// over a stub curl serving a nodejs.org release's SHASUMS256.txt and its
// linux-x64 archive: it unpacks the archive into DEST/node only when its
// sha256 is the one line SHASUMS256.txt lists for that file and it holds an
// executable bin/node and bin/corepack, and refuses a malformed version and a
// DEST that already exists before it downloads.
//
// Mutations seen red (fetch-node.sh): the sha256 comparison made
// `[ -n "$have" ]` — "an archive nodejs.org does not list" passed; the
// executable check of bin/node and bin/corepack dropped — "an archive
// without an executable bin/corepack" passed.
func TestFetchNodeInstallsOnlyThePublishedArchive(t *testing.T) {
	exactRequireTools(t, "tar", "xz", "sha256sum", "awk")
	const version = "24.24.0"
	dir := "node-v" + version + "-linux-x64"
	file := dir + ".tar.xz"
	served := t.TempDir()
	root := t.TempDir()
	writeFiles(t, root, map[string]string{dir + "/bin/node": "#!/bin/sh\necho v" + version + "\n", dir + "/bin/corepack": "#!/bin/sh\nexit 0\n"})
	for _, f := range []string{"node", "corepack"} {
		if err := os.Chmod(filepath.Join(root, dir, "bin", f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(served, file)
	if b, err := exec.Command("tar", "-cJf", archive, "-C", root, dir).CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, b)
	}
	good := cliSum(t, archive)
	// The same release, its bin/corepack not executable, served elsewhere
	// under the same name with its own published digest.
	if err := os.Chmod(filepath.Join(root, dir, "bin", "corepack"), 0o644); err != nil {
		t.Fatal(err)
	}
	servedNoCorepack := t.TempDir()
	noCorepack := filepath.Join(servedNoCorepack, file)
	if b, err := exec.Command("tar", "-cJf", noCorepack, "-C", root, dir).CombinedOutput(); err != nil {
		t.Fatalf("tar: %v\n%s", err, b)
	}
	stubs := t.TempDir()
	writeFiles(t, stubs, map[string]string{"curl": `#!/bin/sh
out=; url=
while [ "$#" -gt 0 ]; do
	case "$1" in
	-o) out="$2"; shift 2 ;;
	-*) shift ;;
	*) url="$1"; shift ;;
	esac
done
echo "$url" >> "$SERVED/requests"
case "$url" in
"https://nodejs.org/dist/v` + version + `/SHASUMS256.txt") cp "$SERVED/SHASUMS256.txt" "$out" ;;
"https://nodejs.org/dist/v` + version + `/` + file + `") cp "$SERVED/` + file + `" "$out" ;;
*) echo "curl stub: unexpected $url" >&2; exit 22 ;;
esac
`})
	if err := os.Chmod(filepath.Join(stubs, "curl"), 0o755); err != nil {
		t.Fatal(err)
	}
	line := func(sum, name string) string { return sum + "  " + name + "\n" }
	other := line(strings.Repeat("1", 64), "node-v"+version+"-linux-arm64.tar.xz") + line(strings.Repeat("2", 64), dir+".tar.gz")
	for _, tc := range []struct {
		name, sums, version string
		existing            bool
		served              string
		want                string
	}{
		{name: "the published archive is unpacked", sums: other + line(good, file)},
		{name: "an archive without an executable bin/corepack", sums: other + line(cliSum(t, noCorepack), file), served: servedNoCorepack, want: "unpacked no executable " + dir + "/bin/corepack"},
		{name: "an archive nodejs.org does not list", sums: other + line(strings.Repeat("0", 64), file), want: "nodejs.org publishes"},
		{name: "no line for the file", sums: other, want: "lists 0 lines for " + file},
		{name: "two lines for the file", sums: line(good, file) + other + line(good, file), want: "lists 2 lines for " + file},
		{name: "a version that is no X.Y.Z", sums: line(good, file), version: "24.24.0\n1.0.0", want: "want X.Y.Z"},
		{name: "a version naming another path", sums: line(good, file), version: "../24.24.0", want: "want X.Y.Z"},
		{name: "a DEST that already exists", sums: line(good, file), existing: true, want: "already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			served := cmpOr(tc.served, served)
			writeFiles(t, served, map[string]string{"SHASUMS256.txt": tc.sums, "requests": ""})
			dest := filepath.Join(t.TempDir(), "node-dist")
			if tc.existing {
				writeFiles(t, dest, map[string]string{"planted": "x"})
			}
			script, err := filepath.Abs(cliFetchNodeScript)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", script, cmpOr(tc.version, version), dest)
			cmd.Env = append(scriptEnv(t), "TMPDIR="+t.TempDir(), "SERVED="+served)
			for i, kv := range cmd.Env {
				if strings.HasPrefix(kv, "PATH=") {
					cmd.Env[i] = "PATH=" + stubs + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
				}
			}
			out, err := cmd.CombinedOutput()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("fetch-node.sh refused the published archive: %v\n%s", err, out)
				}
				for _, f := range []string{"node", "corepack"} {
					if fi, err := os.Stat(filepath.Join(dest, "node", "bin", f)); err != nil || fi.Mode()&0o111 == 0 {
						t.Fatalf("no executable node/bin/%s unpacked: %v", f, err)
					}
				}
				return
			}
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("fetch-node.sh: %v, want a refusal naming %q:\n%s", err, tc.want, out)
			}
			if _, err := os.Stat(filepath.Join(dest, "node")); err == nil {
				t.Errorf("a refused archive was unpacked")
			}
			if tc.version != "" || tc.existing {
				if requests := string(mustRead(t, filepath.Join(served, "requests"))); requests != "" {
					t.Errorf("fetch-node.sh downloaded before it refused its arguments: %s", requests)
				}
			}
		})
	}
}

// TestTheRecipesRefuseATreeBeyondItsCommit runs each recipe over a fixture
// clone in the states a build must not read: an untracked file a repository
// setting hides from `git status`, a tracked file changed under a
// skip-worktree bit, a version of two lines, a frontend file the hash cannot
// read. Each recipe refuses before it builds.
//
// Mutations seen red: `-c status.showUntrackedFiles=all` dropped from
// build-cli.sh's status — "an untracked file the repository hides" passed;
// the skip-worktree check dropped from reproduce-cli.sh — "a change under
// skip-worktree" passed; build-cli.sh's version check back to `printf | grep
// -Eqx` — "a version of two lines" passed; tree_hash's `|| exit 1` and the
// caller's `|| fail` dropped — "a frontend file the hash cannot read" passed.
func TestTheRecipesRefuseATreeBeyondItsCommit(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("no go on PATH: %v", err)
	}
	goroot, err := exec.Command(goBin, "env", "GOROOT").Output()
	if err != nil {
		t.Fatalf("go env GOROOT: %v", err)
	}
	repo, sha := cliFixtureRepo(t)
	stubs := cliStubs(t, "1.2.3")
	path := stubs + string(os.PathListSeparator) + filepath.Dir(goBin) + string(os.PathListSeparator) + os.Getenv("PATH")
	run := func(t *testing.T, dir string, extra []string, args ...string) (string, error) {
		cmd := exec.Command("bash", args...)
		cmd.Dir = dir
		cmd.Env = append([]string{
			"PATH=" + path, "HOME=" + exactGoHome(t), "TMPDIR=" + t.TempDir(), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1",
			"TARGET=linux/amd64", "RELEASE_VERSION=7.99.0", "RELEASE_SHA=" + sha, "RELEASE_GO=1.26.12",
			"FRONTEND_TREE=" + strings.Repeat("ab", 32), "REPRODUCE_GOROOT=" + strings.TrimSpace(string(goroot)), "REPRODUCE_NODEROOT=" + cliNodeRootOf(t, stubs),
		}, extra...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	tar := filepath.Join(t.TempDir(), "frontend.tar")
	writeFiles(t, filepath.Dir(tar), map[string]string{"frontend.tar": ""})
	recipes := map[string][]string{
		"build-cli.sh binary": {"scripts/ci/build-cli.sh", "binary", tar, filepath.Join(t.TempDir(), "cli")},
		"reproduce-cli.sh":    {"scripts/ci/reproduce-cli.sh", filepath.Join(t.TempDir(), "rebuild"), "linux/amd64"},
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, clone string)
		extra []string
		want  string
	}{
		{"an untracked file the repository hides", func(t *testing.T, clone string) {
			gittest.Run(t, clone, "config", "status.showUntrackedFiles", "no")
			writeFiles(t, clone, map[string]string{"pkg/server/overlay.go": "package server\n"})
		}, nil, "the tree holds files beyond its commit"},
		{"a change under skip-worktree", func(t *testing.T, clone string) {
			writeFiles(t, clone, map[string]string{"pkg/internal/appinfo/appinfo.go": "package appinfo\n\nvar (\n\tVersion = \"exact\"\n\tCommit  = \"none\"\n)\n"})
			gittest.Run(t, clone, "update-index", "--skip-worktree", "pkg/internal/appinfo/appinfo.go")
		}, nil, "the index hides changes"},
		{"a version of two lines", func(*testing.T, string) {}, []string{"RELEASE_VERSION=7.99.0\n1.0.0"}, "RELEASE_VERSION is"},
	} {
		for recipe, args := range recipes {
			t.Run(tc.name+" ("+recipe+")", func(t *testing.T) {
				clone := cliClone(t, repo)
				tc.setup(t, clone)
				out, err := run(t, clone, tc.extra, args...)
				if err == nil || !strings.Contains(out, tc.want) {
					t.Fatalf("%s: %v, want a refusal naming %q:\n%s", recipe, err, tc.want, out)
				}
			})
		}
	}
	t.Run("a frontend file the hash cannot read (build-cli.sh frontend)", func(t *testing.T) {
		clone := cliClone(t, repo)
		locked := t.TempDir()
		writeFiles(t, locked, map[string]string{"corepack": `#!/bin/sh
case "$*" in
"pnpm install"*) exit 0 ;;
"pnpm exec vite build")
	mkdir -p dist
	printf 'x\n' > dist/index.html
	printf 'y\n' > dist/locked.js
	chmod 000 dist/locked.js
	;;
esac
`})
		if err := os.Chmod(filepath.Join(locked, "corepack"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "scripts/ci/build-cli.sh", "frontend", filepath.Join(t.TempDir(), "frontend.tar"))
		cmd.Dir = clone
		cmd.Env = []string{"PATH=" + locked + string(os.PathListSeparator) + path, "HOME=" + exactGoHome(t), "TMPDIR=" + t.TempDir(), "LC_ALL=C"}
		out, err := cmd.CombinedOutput()
		if err := os.Chmod(filepath.Join(clone, "studio", "dist", "locked.js"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err == nil || !strings.Contains(string(out), "hashing studio/dist failed") {
			t.Fatalf("build-cli.sh frontend: %v over a file it cannot read, want a refusal:\n%s", err, out)
		}
	})
}

// treeDigests maps every regular file under root, by its path relative to
// root, to the sha256 of its bytes.
func treeDigests(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		out[rel] = fmt.Sprintf("%x", sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatalf("hashing %s: %v", root, err)
	}
	return out
}
