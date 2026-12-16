package ciguard

import (
	"bytes"
	"cmp"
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
)

// The workflows version.yml dispatches (ADR-187): a push of the job token
// starts no run, so release.yml runs on a dispatch at the tag, and docs.yml
// and image.yml on a dispatch on main with the release commit as an input
// (release_sha and source_sha).
const (
	desktopReleaseWorkflow    = "../../.github/workflows/desktop-release.yml"
	imageWorkflowPath         = "../../.github/workflows/image.yml"
	docsWorkflowPath          = "../../.github/workflows/docs.yml"
	releaseImagesWorkflowPath = "../../.github/workflows/release-images.yml"

	// refGateRun is the publication gate both release workflows run: main's
	// release helper, over the run's ref and commit.
	refGateRun = `go run -mod=vendor ./scripts/ci/releaseflow verify-tag -ref "$REF" -sha "$GITHUB_SHA" -hold-script scripts/ci/release-major-hold.sh >> "$GITHUB_OUTPUT"`
)

// dispatchedJob is what these guards read of a job.
type dispatchedJob struct {
	If              string            `yaml:"if"`
	Needs           yaml.Node         `yaml:"needs"`
	Outputs         map[string]string `yaml:"outputs"`
	Permissions     map[string]string `yaml:"permissions"`
	ContinueOnError string            `yaml:"continue-on-error"`
	Steps           []gateStep        `yaml:"steps"`
}

// gateStep is a step as these guards read it.
type gateStep struct {
	workflowStep    `yaml:",inline"`
	ContinueOnError string `yaml:"continue-on-error"`
}

// dispatchedWorkflow is what these guards read of a workflow.
type dispatchedWorkflow struct {
	On          map[string]yaml.Node     `yaml:"on"`
	Permissions map[string]string        `yaml:"permissions"`
	Jobs        map[string]dispatchedJob `yaml:"jobs"`
}

func readDispatched(t *testing.T, path string) dispatchedWorkflow {
	t.Helper()
	var wf dispatchedWorkflow
	if err := yaml.Unmarshal(mustRead(t, path), &wf); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return wf
}

// needsOf lists a job's `needs:`, a string or a list.
func needsOf(t *testing.T, n yaml.Node) []string {
	t.Helper()
	switch n.Kind {
	case 0:
		return nil
	case yaml.ScalarNode:
		return []string{n.Value}
	}
	var list []string
	if err := n.Decode(&list); err != nil {
		t.Fatalf("needs: %v", err)
	}
	return list
}

// releaseStatusFunction is an `if:` that runs a job whatever its needs
// concluded.
var releaseStatusFunction = regexp.MustCompile(`(?i)\b(?:always|failure|cancelled|success)\s*\(`)

// checkRefGate holds one workflow's ref job: it runs first, unconditioned,
// reads only, checks main's helper out with no credential persisted, and
// runs the gate as its last step, which nothing lets pass on a refusal.
func checkRefGate(t *testing.T, path string, wf dispatchedWorkflow) {
	t.Helper()
	ref, ok := wf.Jobs["ref"]
	if !ok {
		t.Fatalf("%s has no `ref` job", path)
	}
	// desktop-release.yml validates its builds on a branch dispatch: its
	// gate runs on a release tag only (its publish job needs it).
	wantIf := ""
	if path == desktopReleaseWorkflow {
		wantIf = "startsWith(github.ref, 'refs/tags/v')"
	}
	if len(needsOf(t, ref.Needs)) > 0 || ref.If != wantIf || ref.ContinueOnError != "" {
		t.Errorf("%s's ref job needs %v under `if: %s`, continue-on-error %q: it runs first, on every run, and fails the run when it refuses", path, needsOf(t, ref.Needs), ref.If, ref.ContinueOnError)
	}
	if !maps.Equal(ref.Permissions, map[string]string{"contents": "read", "actions": "read"}) {
		t.Errorf("%s's ref job grants %v, want contents: read and actions: read only", path, ref.Permissions)
	}
	if ref.Outputs["version"] != "${{ steps.ref.outputs.version }}" {
		t.Errorf("%s's ref job outputs %v", path, ref.Outputs)
	}
	last := ref.Steps[len(ref.Steps)-1]
	if last.ID != "ref" || last.Run != refGateRun || last.Env["REF"] != "${{ github.ref }}" || last.Env["GH_TOKEN"] != "${{ github.token }}" || last.If != "" || last.ContinueOnError != "" {
		t.Errorf("%s's ref job does not end with the gate `%s` over REF=${{ github.ref }}, unconditioned (it ends with %+v)", path, refGateRun, last)
	}
	checkout := ref.Steps[0]
	if !strings.HasPrefix(checkout.Uses, "actions/checkout@") || checkout.With["ref"] != "main" || checkout.With["persist-credentials"] != "false" {
		t.Errorf("%s's ref job does not first check main out with no credential persisted: %+v", path, checkout)
	}
}

// TestEveryReleasePublicationWaitsOnTheTagCheck holds release.yml to its
// ref job (F4, I1, I3): now that a dispatch starts it, every job needs the
// ref job, which runs main's helper (TestTheGateTagIsARecordedRelease in
// scripts/ci/releaseflow proves what it refuses), and no job has a
// condition of its own — so nothing runs past a refusal. Permissions are
// granted job by job (S2-M4); the version the gate proved is the one the
// build embeds (S2-L4); a replay replaces no published asset or chart
// (S2-M2).
//
// Mutations seen red: `needs: ref` dropped from publish-chart; `if:
// success() || true` on the release job; `continue-on-error: true` on the
// ref step; contents: write granted at the workflow level; a job added that
// the permission table does not name.
func TestEveryReleasePublicationWaitsOnTheTagCheck(t *testing.T) {
	wf := readDispatched(t, tagReleaseWorkflowPath)
	if _, ok := wf.On["workflow_dispatch"]; !ok {
		t.Errorf("release.yml has no workflow_dispatch trigger: version.yml's dispatch at the tag is the only event a job-token release starts")
	}
	if push, ok := wf.On["push"]; ok {
		var p struct {
			Tags     []string `yaml:"tags"`
			Branches []string `yaml:"branches"`
		}
		if err := push.Decode(&p); err != nil || !slices.Equal(p.Tags, []string{"v*"}) || len(p.Branches) > 0 {
			t.Errorf("release.yml's push trigger is %+v (%v), want tags [v*] only", p, err)
		}
	}
	checkRefGate(t, tagReleaseWorkflowPath, wf)
	if !maps.Equal(wf.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("release.yml grants %v at the workflow level, want contents: read", wf.Permissions)
	}
	table := map[string]map[string]string{
		"ref":             {"contents": "read", "actions": "read"},
		"toolchain":       {"contents": "read"},
		"frontend":        {"contents": "read"},
		"build-binaries":  {"contents": "read"},
		"reproduce":       {"contents": "read"},
		"sbom":            {"contents": "read"},
		"verify-and-sign": {"contents": "read", "id-token": "write"},
		"release":         {"contents": "write"},
		"publish-chart":   {"contents": "read", "packages": "write", "id-token": "write"},
	}
	if got, want := slices.Sorted(maps.Keys(wf.Jobs)), slices.Sorted(maps.Keys(table)); !slices.Equal(got, want) {
		t.Errorf("release.yml's jobs are %v, the permission table names %v: every job's grant is pinned", got, want)
	}
	for job, want := range table {
		if got := wf.Jobs[job].Permissions; !maps.Equal(got, want) {
			t.Errorf("release.yml's %s job grants %v, want exactly %v", job, got, want)
		}
	}
	// transitive reports whether job needs ref, directly or through another.
	var transitive func(job string, seen map[string]bool) bool
	transitive = func(job string, seen map[string]bool) bool {
		for _, n := range needsOf(t, wf.Jobs[job].Needs) {
			if n == "ref" || (!seen[n] && func() bool { seen[n] = true; return transitive(n, seen) }()) {
				return true
			}
		}
		return false
	}
	for name, job := range wf.Jobs {
		if name == "ref" {
			continue
		}
		t.Run(name+" waits on the ref job", func(t *testing.T) {
			if !transitive(name, map[string]bool{}) {
				t.Errorf("release.yml's %s job does not need the ref job: a dispatch on main would run it", name)
			}
		})
		t.Run(name+": no condition of its own", func(t *testing.T) {
			if job.If != "" || job.ContinueOnError != "" {
				t.Errorf("release.yml's %s job runs under `if: %s` (continue-on-error %q): a publishing job has no condition, so a refused ref job skips it", name, job.If, job.ContinueOnError)
			}
		})
	}
	// Both recipes embed the version and the commit the ref job proved.
	for job, name := range map[string]string{"build-binaries": "Build binary", "reproduce": "Rebuild every binary from the tag"} {
		var build *gateStep
		for i, st := range wf.Jobs[job].Steps {
			if st.Name == name {
				build = &wf.Jobs[job].Steps[i]
			}
		}
		if build == nil || build.Env["RELEASE_VERSION"] != "${{ needs.ref.outputs.version }}" || build.Env["RELEASE_SHA"] != "${{ github.sha }}" {
			t.Errorf("release.yml's %s job does not build the version and the commit the ref job proved: %+v", job, build)
		}
	}
	chart := wf.Jobs["publish-chart"].Steps
	published := -1
	for i, st := range chart {
		if st.ID == "published" {
			published = i
			if st.Env["VERSION"] != "${{ needs.ref.outputs.version }}" || st.Env["OWNER"] != "${{ github.repository_owner }}" || st.Run != `bash scripts/ci/chart-published.sh >> "$GITHUB_OUTPUT"` {
				t.Errorf("the chart's published check does not ask the packages API for the proved version:\n%s", st.Run)
			}
		}
	}
	if published < 0 {
		t.Fatal("publish-chart does not check whether its chart is already published")
	}
	for _, st := range chart[published+1:] {
		if st.If != "steps.published.outputs.exists == 'false'" {
			t.Errorf("publish-chart's step %q runs under `if: %s` — every step after the check packages, pushes or signs only a chart not yet published", cmp.Or(st.Name, st.Uses), st.If)
		}
	}
}

// TestTheDesktopReleaseSaysWhetherItIsTheLatest: desktop-release.yml edits
// the same Release, so its softprops edit says make_latest from main's copy
// of the predicate too — an edit that omits it takes GitHub's default and a
// v7 desktop build after v8 would promote v7 (F15) — and it uploads with the
// job's own token, which needs no OIDC token (ADR-187).
//
// Mutations seen red: make_latest dropped from the publish step; the line
// job's `ref: main` dropped ("a v7 maintenance tag below v8" answers the tag
// tree's true).
func TestTheDesktopReleaseSaysWhetherItIsTheLatest(t *testing.T) {
	wf := readDispatched(t, desktopReleaseWorkflow)
	if !maps.Equal(wf.Permissions, map[string]string{"contents": "read"}) {
		t.Errorf("desktop-release.yml grants %v at the workflow level, want contents: read — the publish job alone writes", wf.Permissions)
	}
	checkRefGate(t, desktopReleaseWorkflow, wf)
	publish, ok := wf.Jobs["publish"]
	if !ok {
		t.Fatal("desktop-release.yml has no publish job")
	}
	if got := needsOf(t, publish.Needs); !slices.Equal(got, []string{"build", "ref", "line"}) {
		t.Errorf("the publish job needs %v, want [build ref line]: the gate, and the latest answer it passes", got)
	}
	if publish.If != "startsWith(github.ref, 'refs/tags/v')" || publish.ContinueOnError != "" {
		t.Errorf("the publish job runs under `if: %s` (continue-on-error %q), want exactly startsWith(github.ref, 'refs/tags/v')", publish.If, publish.ContinueOnError)
	}
	if !maps.Equal(publish.Permissions, map[string]string{"contents": "write"}) {
		t.Errorf("the publish job grants %v, want contents: write", publish.Permissions)
	}
	if line := wf.Jobs["line"]; !slices.Equal(needsOf(t, line.Needs), []string{"ref"}) || line.If != "" {
		t.Errorf("the line job needs %v under `if: %s`, want the ref job, unconditioned", needsOf(t, line.Needs), line.If)
	}
	var softprops *gateStep
	for i, st := range publish.Steps {
		if strings.Contains(strings.ToLower(st.Uses), "token-bureau") {
			t.Errorf("the publish job still uses %s", st.Uses)
		}
		if strings.HasPrefix(st.Uses, "softprops/action-gh-release@") {
			softprops = &publish.Steps[i]
		}
	}
	if softprops == nil {
		t.Fatal("the publish job has no softprops step")
	}
	if softprops.With["make_latest"] != "${{ needs.line.outputs.latest }}" {
		t.Errorf("the desktop edit's make_latest is %q, want ${{ needs.line.outputs.latest }}", softprops.With["make_latest"])
	}
	if softprops.With["token"] != "${{ github.token }}" {
		t.Errorf("the desktop edit's token is %q, want ${{ github.token }}", softprops.With["token"])
	}
	if softprops.With["overwrite_files"] != "false" {
		t.Errorf("the desktop edit's overwrite_files is %q, want false: a replay replaces no published asset", softprops.With["overwrite_files"])
	}
	for _, key := range []string{"generate_release_notes", "body", "body_path", "append_body"} {
		if v, ok := softprops.With[key]; ok {
			t.Errorf("the desktop edit sets %s: %q — version.yml owns the Release's body", key, v)
		}
	}
	line, ok := wf.Jobs["line"]
	if !ok {
		t.Fatal("desktop-release.yml has no line job")
	}
	if line.Outputs["latest"] != "${{ steps.line.outputs.latest }}" {
		t.Errorf("the line job's outputs are %v", line.Outputs)
	}
	var lineSteps []workflowStep
	for _, st := range line.Steps {
		lineSteps = append(lineSteps, st.workflowStep)
	}
	lineAt := stepByID(t, lineSteps, "line", desktopReleaseWorkflow)
	if steps := jobSteps(t, tagReleaseWorkflowPath, "release"); steps[stepByID(t, steps, "line", tagReleaseWorkflowPath)].Run != line.Steps[lineAt].Run {
		t.Errorf("the desktop line step's run differs from release.yml's: one question, one text")
	}
	checkout := stepCheckout(t, lineSteps, lineAt, desktopReleaseWorkflow)
	for _, tc := range []struct{ name, tag, wantLatest string }{
		{name: "a v7 maintenance tag below v8", tag: "v7.43.2", wantLatest: "false"},
		{name: "a v8 tag", tag: "v8.0.1", wantLatest: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := tagCheckout(t, checkout.With["ref"], tc.tag, "v7.43.1", "v8.0.0")
			r := runStepText(t, lineSteps[lineAt].Run, work, map[string]string{"TAG": tc.tag})
			if r.code != 0 {
				t.Fatalf("exit %d\nlog: %s", r.code, r.log)
			}
			if got := r.output["latest"]; got != tc.wantLatest || strings.Contains(r.log, "TAG TREE LATEST") {
				t.Errorf("latest=%q, want %q from main's predicate\nlog: %s", got, tc.wantLatest, r.log)
			}
		})
	}
}

// The checks a workflow version.yml dispatches on a branch runs first:
// image.yml builds the release commit or nothing (source_sha); docs.yml
// builds the branch's tip, which must contain it (release_sha).
const (
	sourceCheckName  = "Build only the commit a release dispatched"
	releaseCheckName = "Build only a tip that contains the release dispatched"
)

// branchDispatched is a workflow version.yml dispatches on a branch: the
// input it declares, and the step that checks it.
type branchDispatched struct {
	path, input, step, env string
}

var branchDispatchedWorkflows = []branchDispatched{
	{imageWorkflowPath, "source_sha", sourceCheckName, "SOURCE_SHA"},
	{docsWorkflowPath, "release_sha", releaseCheckName, "RELEASE_SHA"},
}

// TestABranchDispatchBuildsTheReleaseOrNothing: version.yml dispatches
// docs.yml and image.yml on main with the release commit as an input, and a
// dispatch runs the branch's tip — another commit once a merge landed
// between the release and the dispatch (F13). image.yml builds exactly the
// release commit (source_sha) and fails on another; docs.yml builds the tip
// when it contains the release commit (release_sha) and fails otherwise.
// Each workflow checks its input first, in every job's path, and fails
// rather than build a tree it was not dispatched for.
//
// Mutations seen red: image.yml's comparison turned into `!=` of
// SOURCE_SHA with itself ("main moved since the release" passed); docs.yml
// building whatever the compare answers; docs.yml's sha check dropped, or
// read line by line.
func TestABranchDispatchBuildsTheReleaseOrNothing(t *testing.T) {
	texts := map[string]string{}
	for _, wd := range branchDispatchedWorkflows {
		path := wd.path
		wf := readDispatched(t, path)
		var dispatch struct {
			Inputs map[string]struct {
				Required bool `yaml:"required"`
			} `yaml:"inputs"`
		}
		node := wf.On["workflow_dispatch"]
		if err := node.Decode(&dispatch); err != nil {
			t.Fatalf("%s: workflow_dispatch: %v", path, err)
		}
		if in, ok := dispatch.Inputs[wd.input]; !ok || in.Required || len(dispatch.Inputs) != 1 {
			t.Errorf("%s declares %+v, want one optional %s dispatch input", path, dispatch.Inputs, wd.input)
			continue
		}
		checked := map[string]bool{}
		for name, job := range wf.Jobs {
			for i, st := range job.Steps {
				if st.Name != wd.step {
					continue
				}
				if i != 0 {
					t.Errorf("%s job %s checks the release at step %d, not first", path, name, i)
				}
				if st.ContinueOnError != "" || job.ContinueOnError != "" {
					t.Errorf("%s job %s's release check can pass on a refusal (continue-on-error)", path, name)
				}
				if st.If != "github.event_name == 'workflow_dispatch' && inputs."+wd.input+" != ''" || st.Env[wd.env] != "${{ inputs."+wd.input+" }}" {
					t.Errorf("%s job %s's release check runs `if: %s` over %q", path, name, st.If, st.Env[wd.env])
				}
				if path == docsWorkflowPath && st.Env["LC_ALL"] != "C" {
					t.Errorf("%s job %s's release check runs under LC_ALL=%q: its [0-9a-f] matches non-ASCII digits outside the C locale", path, name, st.Env["LC_ALL"])
				}
				texts[path] = st.Run
				checked[name] = true
			}
		}
		if len(checked) == 0 {
			t.Errorf("%s declares %s and checks it nowhere", path, wd.input)
			continue
		}
		var covered func(job string, seen map[string]bool) bool
		covered = func(job string, seen map[string]bool) bool {
			if checked[job] {
				return true
			}
			for _, n := range needsOf(t, wf.Jobs[job].Needs) {
				if !seen[n] {
					seen[n] = true
					if covered(n, seen) {
						return true
					}
				}
			}
			return false
		}
		for name, job := range wf.Jobs {
			if strings.Contains(job.If, "github.event_name == 'push'") && !strings.Contains(job.If, "workflow_dispatch") {
				continue // a push-only job never runs on a dispatch
			}
			if !covered(name, map[string]bool{}) {
				t.Errorf("%s job %s neither checks %s nor needs a job that does: a dispatch for an older release commit would build a tree it was not dispatched for there", path, name, wd.input)
			}
			if releaseStatusFunction.MatchString(job.If) && !strings.Contains(job.If, "github.event_name == 'push'") {
				t.Errorf("%s job %s runs under `if: %s`: past a failed release check", path, name, job.If)
			}
		}
	}
	if len(texts) != len(branchDispatchedWorkflows) {
		t.Fatalf("found release checks in %d workflows, want %d", len(texts), len(branchDispatchedWorkflows))
	}
	sha, tip := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, githubSHA string
		wantCode        int
	}{
		{name: "main is the release commit", githubSHA: sha},
		{name: "main moved since the release", githubSHA: tip, wantCode: 1},
	} {
		t.Run("image.yml, "+tc.name, func(t *testing.T) {
			r := runStepText(t, texts[imageWorkflowPath], t.TempDir(), map[string]string{"SOURCE_SHA": sha, "GITHUB_SHA": tc.githubSHA, "GITHUB_REF_NAME": "main"})
			if r.code != tc.wantCode {
				t.Fatalf("exit %d, want %d\nlog: %s", r.code, tc.wantCode, r.log)
			}
			if tc.wantCode == 1 && !strings.Contains(r.log, "::error::") {
				t.Errorf("a refusal without an ::error:: annotation:\n%s", r.log)
			}
		})
	}
	// docs.yml asks GitHub's compare API whether the tip contains the
	// release commit: a stand-in gh answers for it, and fails on any other
	// request.
	for _, tc := range []struct {
		name, release, githubSHA, compare string
		wantCode                          int
		wantNotice                        bool
	}{
		{name: "main is the release commit", release: sha, githubSHA: sha},
		{name: "main moved on, containing the release", release: sha, githubSHA: tip, compare: "ahead", wantNotice: true},
		{name: "main was rewritten past the release", release: sha, githubSHA: tip, compare: "diverged", wantCode: 1},
		{name: "main is behind the release", release: sha, githubSHA: tip, compare: "behind", wantCode: 1},
		{name: "the compare fails", release: sha, githubSHA: tip, compare: "FAIL", wantCode: 1},
		{name: "a release_sha that is no sha", release: "main", githubSHA: tip, compare: "ahead", wantCode: 1},
		{name: "a release_sha with a second line", release: sha + "\nx", githubSHA: tip, compare: "ahead", wantCode: 1},
	} {
		t.Run("docs.yml, "+tc.name, func(t *testing.T) {
			stubs := t.TempDir()
			gh := fmt.Sprintf(`#!/bin/sh
[ "$1 $2 $3 $4" = "api repos/iterion-cloud/iterion/compare/%s...%s --jq .status" ] || { echo "gh stub: $*" >&2; exit 64; }
[ %q = FAIL ] && { echo "gh: HTTP 404" >&2; exit 1; }
echo %q
`, tc.release, tc.githubSHA, tc.compare, tc.compare)
			if err := os.WriteFile(filepath.Join(stubs, "gh"), []byte(gh), 0o755); err != nil {
				t.Fatal(err)
			}
			r := runStepText(t, texts[docsWorkflowPath], t.TempDir(), map[string]string{
				"RELEASE_SHA": tc.release, "GITHUB_SHA": tc.githubSHA, "GITHUB_REF_NAME": "main", "GITHUB_REPOSITORY": "iterion-cloud/iterion",
				"GH_TOKEN": "t", "PATH": stubs + string(os.PathListSeparator) + os.Getenv("PATH"),
			})
			if r.code != tc.wantCode {
				t.Fatalf("exit %d, want %d\nlog: %s", r.code, tc.wantCode, r.log)
			}
			if tc.wantCode == 1 && !strings.Contains(r.log, "::error::") && tc.compare != "FAIL" {
				t.Errorf("a refusal without an ::error:: annotation:\n%s", r.log)
			}
			if strings.Contains(r.log, "::notice::") != tc.wantNotice {
				t.Errorf("notice = %v, want %v:\n%s", !tc.wantNotice, tc.wantNotice, r.log)
			}
		})
	}
	if _, err := os.Stat(filepath.Clean(releaseImagesWorkflowPath)); err != nil {
		t.Fatal(err)
	}
	if _, ok := readDispatched(t, releaseImagesWorkflowPath).On["workflow_dispatch"]; !ok {
		t.Errorf("release-images.yml has no workflow_dispatch trigger: version.yml dispatches it at the tag")
	}
}

// TestNoWorkflowNamesTokenBureau: every workflow runs on the job's own token
// (ADR-187, decision 1), the release flow, main-watch and brew-update
// included: none names token-bureau, the previous organisation's App-token
// exchange, in a step or anywhere else.
func TestNoWorkflowNamesTokenBureau(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(workflowDir, "*.y*ml"))
	if err != nil || len(paths) < 10 {
		t.Fatalf("read %d workflows from %s (err %v): the guard would hold nothing", len(paths), workflowDir, err)
	}
	for _, path := range paths {
		if strings.Contains(strings.ToLower(string(mustRead(t, path))), "token-bureau") {
			t.Errorf("%s still names token-bureau", path)
		}
	}
}

// TestTheDocsAlertWatchesTheReleaseDispatch (F16): a release dispatches
// docs.yml in place of its push, with release_sha, and nobody watches that
// run either: the alert opens on its failure and the resolve closes on its
// success, like a push's. A manual dispatch, without release_sha, stays out.
//
// Mutation seen red: the alert back to `github.event_name == 'push'` alone.
func TestTheDocsAlertWatchesTheReleaseDispatch(t *testing.T) {
	wf := readDispatched(t, docsWorkflowPath)
	for job, want := range map[string]string{
		"alert": "failure() && (github.event_name == 'push' || inputs.release_sha != '')",
		// deploy is skipped while the repository is private (#4213), so resolve
		// reads each need's result rather than success(): a whole publish
		// closes the issue, a cancelled deploy does not.
		"resolve": "${{ !cancelled() && needs.build.result == 'success' && (needs.deploy.result == 'success' || (needs.deploy.result == 'skipped' && needs.build.outputs.private == 'true')) && (github.event_name == 'push' || inputs.release_sha != '') }}",
	} {
		if got := wf.Jobs[job].If; got != want {
			t.Errorf("docs.yml's %s job runs under `if: %s`, want `if: %s`", job, got, want)
		}
	}
}

// TestTheReleaseItProbesRunWhereTheyPromise (I5): the release-it harness of
// scripts/ci/releaseflow and the hook probe of internal/floorsalign fail
// under CI without node_modules, so each tests.yml job that runs those
// packages installs the lockfile's node dependencies, scripts off, before
// its Go tests.
//
// Mutation seen red: the install step dropped from race-shard.
func TestTheReleaseItProbesRunWhereTheyPromise(t *testing.T) {
	const install = "corepack enable && pnpm install --frozen-lockfile --ignore-scripts --prefer-offline"
	for job, suite := range map[string]string{"test-unit": "Unit tests", "race-shard": "Race tests"} {
		steps := jobSteps(t, testsWorkflowPath, job)
		at, goTest := -1, -1
		for i, st := range steps {
			if st.Run == install && at < 0 {
				at = i
			}
			if strings.HasPrefix(st.Name, suite) && goTest < 0 {
				goTest = i
			}
		}
		if at < 0 || goTest < 0 || at > goTest {
			t.Errorf("tests.yml's %s job installs the release toolchain at step %d and runs go test at %d: the install comes first", job, at, goTest)
		}
		if at >= 0 && steps[at].If != "" {
			t.Errorf("tests.yml's %s job installs the release toolchain under `if: %s`", job, steps[at].If)
		}
	}
}

// TestTheReleaseWritingJobsLeaveNoCredential (P1, P3-H3): the jobs that
// hold contents: write outside version.yml — release.yml's release job and
// desktop-release.yml's publish job, where softprops (third-party code) runs
// — and release.yml's verify-and-sign, which holds the signing token, check
// out with no credential persisted, and every job that builds a binary
// through setup-go sets Go up with no restored cache another workflow could
// have written (release.yml's reproduce, verify-and-sign and release jobs
// install their Go from go.dev, outside setup-go: reproducible_cli_test.go
// holds them to it).
//
// Mutations seen red: persist-credentials dropped from the release job;
// cache: false dropped from release.yml's build leg.
func TestTheReleaseWritingJobsLeaveNoCredential(t *testing.T) {
	for _, c := range []struct{ path, job string }{
		{tagReleaseWorkflowPath, "release"},
		{tagReleaseWorkflowPath, "verify-and-sign"},
		{desktopReleaseWorkflow, "publish"},
		{desktopReleaseWorkflow, "line"},
	} {
		for _, st := range readDispatched(t, c.path).Jobs[c.job].Steps {
			if strings.HasPrefix(st.Uses, "actions/checkout@") && st.With["persist-credentials"] != "false" {
				t.Errorf("%s's %s job checks out with its credential persisted", c.path, c.job)
			}
		}
	}
	for _, c := range []struct{ path, job string }{
		{tagReleaseWorkflowPath, "toolchain"},
		{tagReleaseWorkflowPath, "build-binaries"},
		{desktopReleaseWorkflow, "build"},
		{desktopReleaseWorkflow, "publish"},
	} {
		found := false
		for _, st := range readDispatched(t, c.path).Jobs[c.job].Steps {
			if strings.HasPrefix(st.Uses, "actions/setup-go@") {
				found = true
				if st.With["cache"] != "false" {
					t.Errorf("%s's %s job restores a Go build cache (cache: %q)", c.path, c.job, st.With["cache"])
				}
			}
		}
		if !found {
			t.Errorf("%s's %s job sets no Go up", c.path, c.job)
		}
	}
}

// TestTheChartCheckReadsThePackagesAPI runs scripts/ci/chart-published.sh
// over a stub gh: a missing package is not published, a version tagged on
// any page is, and any other answer fails rather than guessing (low,
// round 5: no registry error string decides).
func TestTheChartCheckReadsThePackagesAPI(t *testing.T) {
	for _, tc := range []struct {
		name, pkg, versions string
		want                string // stdout, or "" for a failure
	}{
		{"never published", "exit-404", "", "exists=false\n"},
		{"this version published", "ok", "7.55.0\nlatest\n7.56.0\n", "exists=true\n"},
		{"another version only", "ok", "7.55.0\n7.56.1\n", "exists=false\n"},
		{"a forbidden answer", "exit-403", "", ""},
		{"an unreadable listing", "ok", "exit-500", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubs := t.TempDir()
			stub := `#!/bin/sh
case "$*" in
  *versions*) answer="$VERSIONS" ;;
  *) answer="$PKG" ;;
esac
case "$answer" in
  exit-404) echo "gh: Not Found (HTTP 404)" >&2; exit 1 ;;
  exit-403) echo "gh: Forbidden (HTTP 403)" >&2; exit 1 ;;
  exit-500) echo "gh: Server Error (HTTP 500)" >&2; exit 1 ;;
  ok) exit 0 ;;
  *) printf '%b' "$answer" ;;
esac
`
			if err := os.WriteFile(filepath.Join(stubs, "gh"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "../../scripts/ci/chart-published.sh")
			cmd.Env = append(os.Environ(), "PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"), "OWNER=iterion-cloud", "VERSION=7.56.0", "PKG="+tc.pkg, "VERSIONS="+tc.versions, "TMPDIR="+t.TempDir())
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if tc.want == "" {
				if err == nil {
					t.Errorf("answered %q on %s, want a failure", stdout.String(), tc.name)
				}
				return
			}
			if err != nil || stdout.String() != tc.want {
				t.Errorf("stdout %q, %v (stderr %s), want %q", stdout.String(), err, stderr.String(), tc.want)
			}
		})
	}
}
