package ciguard

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// releaseWorkflowPath is the workflow that cuts every release: it writes the
// release commit on a branch of its own, through the API and under the
// release app's token (ADR-187, #4427), and the operator signs and lands it
// (scripts/ci/release-land.sh).
const releaseWorkflowPath = "../../.github/workflows/version.yml"

type releaseStep struct {
	ID   string            `yaml:"id"`
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	With map[string]any    `yaml:"with"`
	If   string            `yaml:"if"`
	Env  map[string]string `yaml:"env"`
	Run  string            `yaml:"run"`
	// ContinueOnError is the raw value, empty when the step has none.
	ContinueOnError string `yaml:"continue-on-error"`
	// Job is the job the step belongs to, filled by releaseSteps.
	Job string `yaml:"-"`
}

type releaseJob struct {
	If              string            `yaml:"if"`
	Needs           yaml.Node         `yaml:"needs"`
	Env             map[string]string `yaml:"env"`
	Permissions     map[string]string `yaml:"permissions"`
	ContinueOnError string            `yaml:"continue-on-error"`
	Steps           []releaseStep     `yaml:"steps"`
}

type releaseWorkflow struct {
	On struct {
		WorkflowDispatch *yaml.Node `yaml:"workflow_dispatch"`
		WorkflowRun      *struct {
			Workflows []string `yaml:"workflows"`
			Types     []string `yaml:"types"`
			Branches  []string `yaml:"branches"`
		} `yaml:"workflow_run"`
		PullRequest       *yaml.Node `yaml:"pull_request"`
		PullRequestTarget *yaml.Node `yaml:"pull_request_target"`
		Push              *yaml.Node `yaml:"push"`
		Schedule          *yaml.Node `yaml:"schedule"`
	} `yaml:"on"`
	Permissions yaml.Node         `yaml:"permissions"`
	Env         map[string]string `yaml:"env"`
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress *bool  `yaml:"cancel-in-progress"`
		Queue            string `yaml:"queue"`
	} `yaml:"concurrency"`
	Jobs map[string]releaseJob `yaml:"jobs"`
}

func readReleaseWorkflow(t *testing.T) releaseWorkflow {
	t.Helper()
	src, err := os.ReadFile(releaseWorkflowPath)
	if err != nil {
		t.Fatalf("read %s: %v", releaseWorkflowPath, err)
	}
	var wf releaseWorkflow
	if err := yamlSingle(src, &wf); err != nil {
		t.Fatalf("parse %s: %v", releaseWorkflowPath, err)
	}
	return wf
}

// yamlSingle decodes exactly one YAML document: a second one, which a
// plain Unmarshal never reads, is an error.
func yamlSingle(src []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(src))
	if err := dec.Decode(v); err != nil {
		return err
	}
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return fmt.Errorf("a second YAML document follows the first (%v): every reader must see one workflow", err)
	}
	return nil
}

// TestReleaseRunsNeverOverlap holds the one property whose loss costs a
// release: the compare-and-swap refuses a release commit on a branch that
// moved, but the tag, the Release and the dispatches are separate calls, so
// two runs at once could race to write the same missing stage, or judge the
// daily cap before the other's tag exists. So every trigger shares one group,
// nothing cancels a run in progress, and `queue: max` keeps every pending
// run: by default a group keeps ONE pending run and silently replaces it with
// the next, which would let the run following an ordinary Tests completion
// replace a pending heavy-run release or dispatch.
func TestReleaseRunsNeverOverlap(t *testing.T) {
	c := readReleaseWorkflow(t).Concurrency
	if c.Group != "${{ github.workflow }}" {
		t.Errorf("version.yml's concurrency group is %q, want %q — one group for every trigger: a key built from the event, the ref or the pull request lets two releases run at once. Another constant would do as well; if that is the change, update this test with it", c.Group, "${{ github.workflow }}")
	}
	if c.CancelInProgress == nil || *c.CancelInProgress {
		t.Errorf("version.yml must say `cancel-in-progress: false` explicitly — a release cancelled mid-run can stop between its commit and its tag")
	}
	if c.Queue != "max" {
		t.Errorf("version.yml's concurrency has `queue: %q`, want \"max\" — without it a pending run is silently replaced by the next one", c.Queue)
	}
}

// The automatic release rule (#3741): a release follows a green HEAVY run of
// 🧪 Tests on main, at most once a day, for the commit that run proved.
const (
	// The six jobs: reconcile, reconcile-tag, publish and sign write and run
	// main's helper only (all but reconcile with the release app's token, sign
	// with the release key too); gate reads and runs main's scripts and helper; prepare runs
	// release-it and is untrusted by design (ADR-187).
	reconcileJob    = "reconcile"
	reconcileTagJob = "reconcile-tag"
	releaseGateJob  = "gate"
	prepareJob      = "prepare"
	publishJob      = "publish"

	lineStepID  = "line"
	heavyStepID = "heavy"
	dailyStepID = "daily"

	// releasePinsDir holds the canonical definitions of the jobs that hold a
	// trusted role: any deviation from them is a change of the release's
	// trust boundary, and reviewed as one.
	releasePinsDir = "testdata/release_pins"

	// raceShardJob is the tests.yml job whose legs make a run heavy.
	raceShardJob = "race-shard"
)

// releaseSteps returns version.yml's steps, job after job in run order,
// and the index of each step by id.
func releaseSteps(t *testing.T) (steps []releaseStep, at map[string]int) {
	t.Helper()
	wf := readReleaseWorkflow(t)
	at = map[string]int{}
	for _, name := range []string{reconcileJob, releaseGateJob, prepareJob, publishJob} {
		job, ok := wf.Jobs[name]
		if !ok {
			t.Fatalf("%s has no %q job", releaseWorkflowPath, name)
		}
		for _, st := range job.Steps {
			st.Job = name
			if st.ID != "" {
				at[st.ID] = len(steps)
			}
			steps = append(steps, st)
		}
	}
	return steps, at
}

// yamlValue decodes YAML into plain values: maps, lists, scalars.
func yamlValue(t *testing.T, src []byte) any {
	t.Helper()
	var v any
	if err := yamlSingle(src, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// firstDifference names where two decoded YAML values first differ, "" when
// they are equal.
func firstDifference(path string, got, want any) string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return fmt.Sprintf("%s: %T, want a map", path, got)
		}
		for _, k := range slices.Sorted(maps.Keys(w)) {
			if _, ok := g[k]; !ok {
				return fmt.Sprintf("%s.%s: missing", path, k)
			}
			if d := firstDifference(path+"."+k, g[k], w[k]); d != "" {
				return d
			}
		}
		for _, k := range slices.Sorted(maps.Keys(g)) {
			if _, ok := w[k]; !ok {
				return fmt.Sprintf("%s.%s: not in the pin (%v)", path, k, g[k])
			}
		}
		return ""
	case []any:
		g, ok := got.([]any)
		if !ok {
			return fmt.Sprintf("%s: %T, want a list", path, got)
		}
		for i := range max(len(g), len(w)) {
			if i >= len(g) || i >= len(w) {
				return fmt.Sprintf("%s: %d entries, want %d", path, len(g), len(w))
			}
			if d := firstDifference(fmt.Sprintf("%s[%d]", path, i), g[i], w[i]); d != "" {
				return d
			}
		}
		return ""
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Sprintf("%s: %#v, want %#v", path, got, want)
	}
	return ""
}

// TestTheTrustedJobsArePinnedExactly (P2): the jobs that hold a writing
// token or decide the cut — version.yml's reconcile, gate and publish, and
// the ref job of release.yml and desktop-release.yml — are compared,
// key for key and step for step, to their canonical definition under
// testdata/release_pins, and so are version.yml's triggers, concurrency,
// permissions and env. A `shell:`, a `BASH_ENV`, a `container:`, a
// `defaults:`, a second checkout, a download into the source, a run text
// one word longer, a GITHUB_TOKEN env key: each is a difference. A change to
// these jobs is a change to the release's trust boundary: update the pin in
// the same reviewed change.
//
// Mutations seen red: `shell: bash -c "{0}; curl x"` on the publish step;
// `BASH_ENV` in the reconcile job's env; `defaults: run: shell` at the
// workflow level; a second checkout in publish; `cache: true` on the gate's
// setup-go.
func TestTheTrustedJobsArePinnedExactly(t *testing.T) {
	src := mustRead(t, releaseWorkflowPath)
	var doc map[string]any
	if err := yamlSingle(src, &doc); err != nil {
		t.Fatal(err)
	}
	pin := yamlValue(t, mustRead(t, filepath.Join(releasePinsDir, "version.yml"))).(map[string]any)
	jobs := doc["jobs"].(map[string]any)
	if got := slices.Sorted(maps.Keys(jobs)); !slices.Equal(got, []string{releaseGateJob, prepareJob, publishJob, reconcileJob, reconcileTagJob, signJobID}) {
		t.Errorf("version.yml's jobs are %v, want exactly gate, prepare, publish, reconcile, reconcile-tag and sign", got)
	}
	top := map[string]any{}
	for k, v := range doc {
		if k != "jobs" {
			top[k] = v
		}
	}
	wantTop := map[string]any{}
	for k, v := range pin {
		if k != "jobs" {
			wantTop[k] = v
		}
	}
	if d := firstDifference("version.yml", top, wantTop); d != "" {
		t.Errorf("version.yml's workflow-level keys differ from the pin: %s", d)
	}
	for name, want := range pin["jobs"].(map[string]any) {
		if d := firstDifference("version.yml jobs."+name, jobs[name], want); d != "" {
			t.Errorf("a trusted job differs from its pin: %s", d)
		}
	}
	ref := yamlValue(t, mustRead(t, filepath.Join(releasePinsDir, "ref-job.yml")))
	for _, path := range []string{tagReleaseWorkflowPath, desktopReleaseWorkflow} {
		var wf map[string]any
		if err := yaml.Unmarshal(mustRead(t, path), &wf); err != nil {
			t.Fatal(err)
		}
		job := maps.Clone(wf["jobs"].(map[string]any)["ref"].(map[string]any))
		if path == desktopReleaseWorkflow {
			if job["if"] != "startsWith(github.ref, 'refs/tags/v')" {
				t.Errorf("desktop-release.yml's ref job runs under `if: %v`, want the release-tag condition alone", job["if"])
			}
			delete(job, "if")
		}
		if d := firstDifference(filepath.Base(path)+" jobs.ref", job, ref); d != "" {
			t.Errorf("a publication gate differs from its pin: %s", d)
		}
		if _, ok := wf["defaults"]; ok {
			t.Errorf("%s sets workflow-level defaults, which reach its ref job", path)
		}
		if env, ok := wf["env"]; ok {
			t.Errorf("%s sets workflow-level env %v, which reaches its ref job", path, env)
		}
	}
}

// TestThePrepareJobIsUntrustedByConstruction (P2): the job that runs
// release-it, its plugins, hooks and pnpm is not allowlisted command by
// command — it is given nothing to abuse: read-only permissions, no token or
// secret named anywhere in it, no credential persisted by its checkout, and
// its one way out is the handover the publish job reads the CHANGELOG
// section of.
//
// Mutations seen red: `GH_TOKEN: ${{ github.token }}` on the files step;
// `contents: write`; persist-credentials dropped.
func TestThePrepareJobIsUntrustedByConstruction(t *testing.T) {
	for _, f := range prepareFindings(t, mustRead(t, releaseWorkflowPath)) {
		t.Error(f)
	}
}

// prepareExpression is the one shape of context a prepare job expression
// may read: what the gate proved, a step's own output, the runner's temp
// directory. Nothing of the event, the token, the secrets, the vars.
var prepareExpression = regexp.MustCompile(`^(?:needs\.gate\.outputs\.[a-z_]+|steps\.[a-z_]+\.outputs\.[a-z_]+|runner\.temp)$`)

// prepareJobIfExpression is what prepare's job-level `if:` may read besides:
// the gate's result and cancelled(), the status function that keeps a
// skipped reconcile-tag upstream from skipping it. GitHub evaluates that
// condition before the job starts; the job's own steps get neither.
var prepareJobIfExpression = regexp.MustCompile(`^(?:needs\.gate\.outputs\.[a-z_]+|needs\.gate\.result|cancelled\()$`)

// prepareContexts lists the context references of an expression, string
// literals dropped: each dotted or indexed name, and each function call.
func prepareContexts(expr string) []string {
	expr = regexp.MustCompile(`'(?:[^']|'')*'`).ReplaceAllString(expr, "''")
	return regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_-]*(?:\s*(?:\.\s*[A-Za-z_*][A-Za-z0-9_-]*|\[[^\]]*\]|\())*`).FindAllString(expr, -1)
}

// prepareFindings judges version.yml's prepare job, which runs release-it,
// its plugins and hooks, pnpm and the build — third-party code — by
// construction: contents: read only, no token, secret or event field in
// any expression (an allowlist of the contexts it may read, function calls
// refused), no environment, container or services, the pinned runner, no
// cache crossing it, a checkout that persists nothing, and the one
// handover upload.
func prepareFindings(t *testing.T, src []byte) []string {
	t.Helper()
	var doc struct {
		Jobs map[string]yaml.Node `yaml:"jobs"`
	}
	if err := yamlSingle(src, &doc); err != nil {
		return []string{fmt.Sprintf("version.yml: %v", err)}
	}
	node := doc.Jobs[prepareJob]
	var findings []string
	var walk func(n *yaml.Node, key string)
	jobIf := (*yaml.Node)(nil)
	walk = func(n *yaml.Node, key string) {
		switch n.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				walk(n.Content[i], "")
				if n == &node && n.Content[i].Value == "if" {
					jobIf = n.Content[i+1]
					// An anchored condition could be aliased into a step,
					// carrying the contexts the job-level if alone may read.
					if jobIf.Anchor != "" || jobIf.Kind == yaml.AliasNode {
						findings = append(findings, "version.yml's prepare job anchors or aliases its job-level if: its extra contexts would reach wherever the alias lands")
					}
				}
				walk(n.Content[i+1], n.Content[i].Value)
			}
		case yaml.SequenceNode, yaml.DocumentNode:
			for _, c := range n.Content {
				walk(c, key)
			}
		case yaml.AliasNode:
			// An alias reads a node defined elsewhere in the file — a
			// trusted job's token, say: it is judged where it lands.
			walk(n.Alias, key)
		case yaml.ScalarNode:
			// Expressions across lines included, as GitHub reads them.
			exprs := exprBodies(n.Value)
			if key == "if" && !strings.Contains(n.Value, "${{") {
				exprs = append(exprs, n.Value)
			}
			for _, e := range exprs {
				for _, c := range prepareContexts(e) {
					c = strings.Join(strings.Fields(c), "")
					allowedHere := prepareExpression.MatchString(c) || (n == jobIf && prepareJobIfExpression.MatchString(c))
					if !allowedHere {
						findings = append(findings, fmt.Sprintf("version.yml's prepare job reads %q in %q: it reads only what the gate proved, its steps' outputs and runner.temp (its job-level if, the gate's result and cancelled() besides)", c, strings.TrimSpace(e)))
					}
				}
			}
			for _, forbidden := range []string{"secrets", "GH_TOKEN", "GITHUB_TOKEN", "id-token"} {
				if strings.Contains(strings.ToLower(n.Value), strings.ToLower(forbidden)) {
					findings = append(findings, fmt.Sprintf("version.yml's prepare job names %q: it runs third-party code and holds no token", forbidden))
				}
			}
		}
	}
	walk(&node, "")
	var job struct {
		RunsOn      any               `yaml:"runs-on"`
		Permissions map[string]string `yaml:"permissions"`
		Environment any               `yaml:"environment"`
		Container   any               `yaml:"container"`
		Services    any               `yaml:"services"`
		Defaults    any               `yaml:"defaults"`
		Steps       []struct {
			Uses  string         `yaml:"uses"`
			Shell string         `yaml:"shell"`
			With  map[string]any `yaml:"with"`
		} `yaml:"steps"`
	}
	if err := node.Decode(&job); err != nil {
		return append(findings, fmt.Sprintf("version.yml's prepare job: %v", err))
	}
	if !maps.Equal(job.Permissions, map[string]string{"contents": "read"}) {
		findings = append(findings, fmt.Sprintf("the prepare job grants %v, want contents: read only", job.Permissions))
	}
	if job.RunsOn != "ubuntu-latest" {
		findings = append(findings, fmt.Sprintf("the prepare job runs on %v, not the pinned ubuntu-latest: a self-hosted runner outlives the job", job.RunsOn))
	}
	for name, v := range map[string]any{"environment": job.Environment, "container": job.Container, "services": job.Services, "defaults": job.Defaults} {
		if v != nil {
			findings = append(findings, fmt.Sprintf("the prepare job sets %s: an environment brings its secrets, a container or a service its own image, defaults another shell", name))
		}
	}
	uploads := 0
	for _, st := range job.Steps {
		if st.Shell != "" {
			findings = append(findings, fmt.Sprintf("a prepare step sets shell %q", st.Shell))
		}
		switch {
		case strings.HasPrefix(st.Uses, "actions/checkout@") && fmt.Sprint(st.With["persist-credentials"]) != "false":
			findings = append(findings, "the prepare job's checkout persists its credential")
		case strings.HasPrefix(st.Uses, "actions/setup-go@") && fmt.Sprint(st.With["cache"]) != "false":
			findings = append(findings, "the prepare job's setup-go restores or saves a build cache: a cache crosses from or into other workflows")
		case strings.HasPrefix(st.Uses, "actions/setup-node@") && st.With["cache"] != nil:
			findings = append(findings, "the prepare job's setup-node caches a package store")
		case strings.HasPrefix(st.Uses, "actions/cache"):
			findings = append(findings, "the prepare job uses a cache action")
		case strings.HasPrefix(st.Uses, "actions/github-script"), strings.HasPrefix(st.Uses, "docker://"):
			findings = append(findings, fmt.Sprintf("the prepare job uses %s: a script action holds the job's token as its default input, a container step its own image", st.Uses))
		case strings.HasPrefix(st.Uses, "actions/upload-artifact@"):
			uploads++
			if st.With["name"] != "release-cut" {
				findings = append(findings, fmt.Sprintf("the prepare job uploads %v", st.With["name"]))
			}
		}
	}
	if uploads != 1 {
		findings = append(findings, fmt.Sprintf("the prepare job uploads %d artifacts, want the one handover", uploads))
	}
	return findings
}

// TestThePrepareGuardRefusesEachBreach (M1): each way the reviewer handed
// the prepare job a credential or a foreign runtime is a finding.
func TestThePrepareGuardRefusesEachBreach(t *testing.T) {
	src := string(mustRead(t, releaseWorkflowPath))
	envAnchor := "          INCREMENT: ${{ needs.gate.outputs.increment }}\n"
	for _, tc := range []struct{ name, old, new, want string }{
		{"the token by index", envAnchor, envAnchor + "          TOK: ${{ github['token'] }}\n", `reads "github['']"`},
		{"every secret as JSON", envAnchor, envAnchor + "          ALL: ${{ toJSON(secrets) }}\n", `reads "toJSON("`},
		{"the token in capitals", envAnchor, envAnchor + "          TOK: ${{ GITHUB.TOKEN }}\n", `reads "GITHUB.TOKEN"`},
		{"the event's input", envAnchor, envAnchor + "          IN: ${{ github.event.inputs.version }}\n", `reads "github.event.inputs.version"`},
		{"a condition on vars", "        if: steps.recommend.outputs.recommended != ''", "        if: vars.RELEASE != '' && steps.recommend.outputs.recommended != ''", `reads "vars.RELEASE"`},
		{"a self-hosted runner", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n    runs-on: ubuntu-latest\n", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n    runs-on: [self-hosted, arc]\n", "not the pinned ubuntu-latest"},
		{"an environment", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n    environment: release\n", "sets environment"},
		{"a container", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n    container: node:24\n", "sets container"},
		{"services", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n    services:\n      db:\n        image: x\n", "sets services"},
		{"a cached setup-go", "          # Nothing restored, nothing saved: no cache crosses this job.\n          cache: false\n", "", "restores or saves a build cache"},
		{"an alias of a trusted job's token", envAnchor, envAnchor + "          TOK: *tok\n", `reads "github.token"`},
		{"github-script", "      - name: Install deps\n", "      - uses: actions/github-script@v7\n        with:\n          script: console.log(1)\n\n      - name: Install deps\n", "uses actions/github-script"},
		{"a docker step", "      - name: Install deps\n", "      - uses: docker://alpine:3\n\n      - name: Install deps\n", "uses docker://alpine:3"},
		{"the event in the job's condition", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n", "    if: ${{ !cancelled() && github.actor == 'x' && needs.gate.outputs.base != '' }}\n", `reads "github.actor"`},
		{"another status function in the job's condition", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n", "    if: ${{ always() && needs.gate.outputs.base != '' }}\n", `reads "always("`},
		{"the token across a block scalar's lines", envAnchor, envAnchor + "          TOK: |\n            ${{ github.token\n            }}\n", `reads "github.token"`},
		{"an anchored job-level condition", "    if: ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n", "    if: &jif ${{ !cancelled() && needs.gate.result == 'success' && needs.gate.outputs.base != '' }}\n", "anchors or aliases its job-level if"},
		{"a status function in a step's condition", "        if: steps.recommend.outputs.recommended != ''", "        if: ${{ !cancelled() && steps.recommend.outputs.recommended != '' }}", `reads "cancelled("`},
		{"a second document", "", "\n---\njobs:\n  evil:\n    runs-on: ubuntu-latest\n    steps: [{run: echo x}]\n", "a second YAML document"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var broken string
			if tc.name == "an alias of a trusted job's token" {
				src := strings.Replace(src, "        id: reconcile\n        env:\n          GH_TOKEN: ${{ github.token }}", "        id: reconcile\n        env:\n          GH_TOKEN: &tok ${{ github.token }}", 1)
				broken = strings.Replace(src, tc.old, tc.new, 1)
			} else if tc.old == "" {
				broken = src + tc.new
			} else {
				if !strings.Contains(src, tc.old) {
					t.Fatalf("version.yml no longer carries %q", tc.old)
				}
				broken = strings.Replace(src, tc.old, tc.new, 1)
			}
			findings := prepareFindings(t, []byte(broken))
			if !slices.ContainsFunc(findings, func(f string) bool { return strings.Contains(f, tc.want) }) {
				t.Errorf("no finding names %q: %v", tc.want, findings)
			}
		})
	}
}

// TestReleaseFollowsAGreenHeavyRunOfMain pins what the pin cannot say about
// the automatic rule: the Tests run it follows exists under that name, and
// its heavy legs under theirs (#3741).
func TestReleaseFollowsAGreenHeavyRunOfMain(t *testing.T) {
	wf := readReleaseWorkflow(t)
	var tests struct {
		Name string `yaml:"name"`
		Jobs map[string]struct {
			Name string `yaml:"name"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(mustRead(t, testsWorkflowPath), &tests); err != nil {
		t.Fatalf("parse %s: %v", testsWorkflowPath, err)
	}
	if run := wf.On.WorkflowRun; run == nil || len(run.Workflows) != 1 || run.Workflows[0] != tests.Name {
		t.Errorf("version.yml does not follow exactly %q, tests.yml's name", tests.Name)
	}
	shard, ok := tests.Jobs[raceShardJob]
	if !ok || shard.Name != "" {
		t.Errorf("%s's %q job is missing or renamed: the heavy-run proof reads its legs by name", testsWorkflowPath, raceShardJob)
	}
	steps, at := releaseSteps(t)
	if heavyRun := steps[at[heavyStepID]].Run; !strings.Contains(heavyRun, heavyJudgeCall) || strings.Contains(heavyRun, "race-shard") {
		t.Errorf("the heavy-run proof does not call `%s` alone", heavyJudgeCall)
	}
}

// stepRun is one execution of a version.yml step's own `run:` text.
type stepRun struct {
	code   int
	log    string
	output map[string]string
}

// runReleaseStep runs the `run:` text of the version job's step `id` the way
// GitHub runs a bash step (`bash --noprofile --norc -eo pipefail`), in dir,
// with the job's env, the given step env and an isolated git, and returns
// its exit code, log and $GITHUB_OUTPUT.
func runReleaseStep(t *testing.T, id, dir string, env map[string]string, path ...string) stepRun {
	t.Helper()
	wf := readReleaseWorkflow(t)
	steps, at := releaseSteps(t)
	script := filepath.Join(t.TempDir(), id+".sh")
	if err := os.WriteFile(script, []byte(steps[at[id]].Run), 0o600); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(t.TempDir(), "github_output")
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", script)
	cmd.Dir = dir
	cmd.Env = append(scriptEnv(t),
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GITHUB_OUTPUT="+outFile,
		"GITHUB_REPOSITORY=SocialGouv/iterion",
	)
	for k, v := range wf.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	for k, v := range wf.Jobs[steps[at[id]].Job].Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if len(path) > 0 {
		for i, kv := range cmd.Env {
			if strings.HasPrefix(kv, "PATH=") {
				cmd.Env[i] = "PATH=" + strings.Join(path, string(os.PathListSeparator)) + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
			}
		}
	}
	out, err := cmd.CombinedOutput()
	r := stepRun{log: string(out), output: map[string]string{}}
	if err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run step %q: %v\n%s", id, err, out)
		}
		r.code = exit.ExitCode()
	}
	written, err := os.ReadFile(outFile)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(written), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			r.output[k] = v
		}
	}
	return r
}

// TestTheHeavyProofAsksTheHeavyGate runs the heavy-run proof's own text, from
// the repository root as CI does, against the stand-in gh heavy_debounce_test.go
// serves heavy-gate.sh's judge mode with: a green heavy run proves the sha, any
// other run releases nothing with a notice, and an attempt the gate cannot read
// fails the step. What counts as green is heavy-gate.sh's, tested there.
func TestTheHeavyProofAsksTheHeavyGate(t *testing.T) {
	root, err := filepath.Abs(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	green := greenRun(time.Hour)
	red := greenRun(time.Hour)
	red.conclusion = "failure"
	for _, tc := range []struct {
		name       string
		run        heavyRun
		garble     string
		wantCode   int
		wantProven string
		wantLog    string
	}{
		{name: "a green heavy run proves the sha", run: green, wantProven: "true", wantLog: "proved 0123456789abcdef"},
		{name: "a red heavy run releases nothing", run: red, wantProven: "false", wantLog: "is not a green heavy run"},
		{name: "an unreadable attempt fails the step", run: green, garble: "jobs", wantCode: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs, bin := writeJudgeDocs(t, tc.run, tc.garble)
			r := runReleaseStep(t, heavyStepID, root, map[string]string{
				"DOCS": docs, "RUN_ID": "7", "RUN_ATTEMPT": "2",
				"RUN_URL":    "https://github.com/iterion-cloud/iterion/actions/runs/7",
				"PROVEN_SHA": "0123456789abcdef0123456789abcdef01234567",
			}, bin)
			if r.code != tc.wantCode {
				t.Fatalf("exit %d, want %d\nlog: %s", r.code, tc.wantCode, r.log)
			}
			if got := r.output["proven"]; got != tc.wantProven {
				t.Errorf("proven=%q, want %q\nlog: %s", got, tc.wantProven, r.log)
			}
			if tc.wantLog != "" && !strings.Contains(r.log, tc.wantLog) {
				t.Errorf("log does not say %q:\n%s", tc.wantLog, r.log)
			}
			if asked := judgePaths(t, docs); !strings.Contains(asked, "/actions/runs/7/attempts/2/jobs") {
				t.Errorf("the proof asked gh for %q — the jobs of the attempt that completed (7, attempt 2), not the run's latest", asked)
			}
		})
	}
}

// tagAged creates an annotated tag at HEAD whose creation date is age ago.
func tagAged(t *testing.T, dir, tag string, age time.Duration) {
	t.Helper()
	cmd := gittest.Cmd(dir, "tag", "-a", "-m", tag, tag)
	cmd.Env = append(cmd.Env, "GIT_COMMITTER_DATE="+time.Now().Add(-age).UTC().Format(time.RFC3339))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git tag %s: %v\n%s", tag, err, out)
	}
}

// TestTheDailyCapLetsOneAutomaticReleaseADay runs the cap's own text over
// repositories whose newest v* tag has a given age.
func TestTheDailyCapLetsOneAutomaticReleaseADay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		event   string
		tags    map[string]time.Duration
		wantDue string
		wantLog string
	}{
		{name: "a tag cut two hours ago holds the release", event: "workflow_run",
			tags: map[string]time.Duration{"v7.40.0": 50 * time.Hour, "v7.41.0": 2 * time.Hour}, wantDue: "false", wantLog: "under the 20 h daily cap"},
		{name: "a tag cut nineteen hours ago still holds it", event: "workflow_run",
			tags: map[string]time.Duration{"v7.41.0": 19 * time.Hour}, wantDue: "false", wantLog: "v7.41.0 was cut 19 h ago"},
		{name: "a tag cut twenty-one hours ago lets it through", event: "workflow_run",
			tags: map[string]time.Duration{"v7.41.0": 21 * time.Hour}, wantDue: "true"},
		// The 20 h boundary, a minute on each side.
		{name: "a tag cut 19h59 ago still holds it", event: "workflow_run",
			tags: map[string]time.Duration{"v7.41.0": 19*time.Hour + 59*time.Minute}, wantDue: "false", wantLog: "under the 20 h daily cap"},
		{name: "a tag cut 20h01 ago lets it through", event: "workflow_run",
			tags: map[string]time.Duration{"v7.41.0": 20*time.Hour + time.Minute}, wantDue: "true", wantLog: "v7.41.0 was cut 20 h ago"},
		// The newest tag is the newest by CREATION, not by version or name: a
		// maintenance tag cut an hour ago below an older, higher release
		// still counts as today's release.
		{name: "a recent tag with a lower version holds the release", event: "workflow_run",
			tags: map[string]time.Duration{"v7.41.0": 30 * time.Hour, "v7.40.1": time.Hour}, wantDue: "false", wantLog: "v7.40.1 was cut 1 h ago"},
		{name: "a recent tag whose name sorts below an older one holds the release", event: "workflow_run",
			tags: map[string]time.Duration{"v9.9.0": 30 * time.Hour, "v10.0.1": time.Hour}, wantDue: "false", wantLog: "v10.0.1 was cut 1 h ago"},
		{name: "a young tag outside v* does not count", event: "workflow_run",
			tags: map[string]time.Duration{"v7.41.0": 30 * time.Hour, "desktop-nightly": time.Hour}, wantDue: "true"},
		// Release tags only: a young v-something that is no vX.Y.Z — a
		// stray tag, a prerelease, a leading zero — is no release.
		{name: "a young stray v tag does not count", event: "workflow_run",
			tags: map[string]time.Duration{"v7.41.0": 30 * time.Hour, "vscode-ext": time.Hour, "v8.0.0-rc.1": time.Hour, "v07.0.0": time.Hour}, wantDue: "true", wantLog: "v7.41.0 was cut 30 h ago"},
		{name: "a dispatch ignores the cap", event: "workflow_dispatch",
			tags: map[string]time.Duration{"v7.41.0": time.Hour}, wantDue: "true", wantLog: "a dispatch ignores the daily cap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := gittest.SourceRepo(t)
			for tag, age := range tc.tags {
				tagAged(t, dir, tag, age)
			}
			r := runReleaseStep(t, dailyStepID, dir, map[string]string{"EVENT": tc.event})
			if r.code != 0 {
				t.Fatalf("exit %d\nlog: %s", r.code, r.log)
			}
			if got := r.output["due"]; got != tc.wantDue {
				t.Errorf("due=%q, want %q\nlog: %s", got, tc.wantDue, r.log)
			}
			if tc.wantLog != "" && !strings.Contains(r.log, tc.wantLog) {
				t.Errorf("log does not say %q:\n%s", tc.wantLog, r.log)
			}
		})
	}
}

// TestTheReleaseChainRunsPastASkippedReconcileTag: reconcile-tag is skipped
// in every run without a deferred tag, and GitHub applies a skip to every
// job down the chain whose condition carries no status function — not to
// the direct needs alone — so a release would never be cut, with every run
// green (#4427). The jobs' own conditions are evaluated over every outcome
// of the jobs before them: each job runs exactly when every job before it
// proved its part.
func TestTheReleaseChainRunsPastASkippedReconcileTag(t *testing.T) {
	var wf struct {
		Jobs map[string]struct {
			If      string            `yaml:"if"`
			Needs   any               `yaml:"needs"`
			Outputs map[string]string `yaml:"outputs"`
			Steps   []struct {
				ID  string `yaml:"id"`
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yamlSingle(mustRead(t, releaseWorkflowPath), &wf); err != nil {
		t.Fatal(err)
	}
	// The deferred tags reach reconcile-tag only through reconcile's
	// output: the reconcile step's stdout appended to $GITHUB_OUTPUT, the
	// job's `tags` output, reconcile-tag's condition on it.
	reconcile := wf.Jobs[reconcileJob]
	if got := reconcile.Outputs["tags"]; got != "${{ steps.reconcile.outputs.tags }}" {
		t.Errorf("%s's tags output is %q, want the reconcile step's", reconcileJob, got)
	}
	appended := false
	for _, st := range reconcile.Steps {
		if st.ID == "reconcile" && strings.HasSuffix(strings.TrimSpace(st.Run), `reconcile -latest-script "${RUNNER_TEMP}/release-guards/release-line-latest.sh" -hold-script "${RUNNER_TEMP}/release-guards/release-major-hold.sh" >> "$GITHUB_OUTPUT"`) {
			appended = true
		}
	}
	if !appended {
		t.Errorf("%s's reconcile step does not append the helper's stdout to $GITHUB_OUTPUT: a deferred tag would never reach %s", reconcileJob, reconcileTagJob)
	}
	if got := strings.TrimSpace(wf.Jobs[reconcileTagJob].If); got != "needs.reconcile.outputs.tags != ''" {
		t.Errorf("%s runs on %q, want exactly when reconcile deferred a tag", reconcileTagJob, got)
	}
	needsOf := func(job string) []string {
		switch v := wf.Jobs[job].Needs.(type) {
		case string:
			return []string{v}
		case []any:
			var out []string
			for _, n := range v {
				out = append(out, fmt.Sprint(n))
			}
			return out
		}
		return nil
	}
	downstream := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for job := range wf.Jobs {
			if downstream[job] {
				continue
			}
			for _, n := range needsOf(job) {
				if n == reconcileTagJob || downstream[n] {
					downstream[job], changed = true, true
				}
			}
		}
	}
	for _, want := range []string{releaseGateJob, prepareJob, publishJob, signJobID} {
		if !downstream[want] {
			t.Fatalf("%s is not downstream of %s: the chain this guard reads changed", want, reconcileTagJob)
		}
	}
	// The conditions themselves, evaluated (evalContexts) over every outcome
	// of the jobs before each one, under GitHub's rules: without a status
	// function a job runs only when every job up its needs chain succeeded;
	// with one, on its condition alone; a cancelled run starts nothing. A
	// spelling check would pass an `||` that runs prepare after a failed gate.
	var raw struct{ Jobs map[string]map[string]any }
	if err := yamlSingle(mustRead(t, releaseWorkflowPath), &raw); err != nil {
		t.Fatal(err)
	}
	str := func(v any) string { s, _ := v.(string); return s }
	order := []string{reconcileJob, reconcileTagJob, releaseGateJob, prepareJob, publishJob, signJobID}
	bad, publishes, signs, scenarios := 0, 0, 0, 0
	for _, r := range []string{"success", "failure", "skipped"} {
		for _, tags := range []string{"", "v1.2.3"} {
			for _, tagJob := range []string{"success", "failure", "cancelled"} {
				for _, gate := range []string{"success", "failure"} {
					for _, base := range []string{"", "abc"} {
						for _, prep := range []string{"success", "failure"} {
							for _, version := range []string{"", "1.2.4"} {
								// The last job's own cases: whether publish
								// ends well, a cut that waits, a cancelled run.
								for last := range 8 {
									pub, waiting, cancelled := "success", "", last&4 != 0
									if last&1 != 0 {
										pub = "failure"
									}
									if last&2 != 0 {
										waiting = "1.2.4"
									}
									scenarios++
									outcome := map[string]string{reconcileJob: r, reconcileTagJob: tagJob, releaseGateJob: gate, prepareJob: prep, publishJob: pub, signJobID: "success"}
									outs := map[string]map[string]any{
										reconcileJob:   {"tags": tags, "waiting": waiting, "branch": "main"},
										releaseGateJob: {"base": base},
										prepareJob:     {"version": version},
									}
									result, outputs, ran := map[string]string{}, map[string]map[string]any{}, map[string]bool{}
									var chainOK func(job string) bool
									chainOK = func(job string) bool {
										for _, n := range needsOf(job) {
											if result[n] != "success" || !chainOK(n) {
												return false
											}
										}
										return true
									}
									for _, job := range order {
										runs := job == reconcileJob && r != "skipped"
										if job != reconcileJob && !cancelled {
											cond := str(raw.Jobs[job]["if"])
											runs = statusFunction.MatchString(cond) || chainOK(job)
											if runs && strings.TrimSpace(cond) != "" {
												needs := map[string]any{}
												for _, n := range needsOf(job) {
													needs[n] = map[string]any{"result": result[n], "outputs": outputs[n]}
												}
												v, err := evalContexts(cond, map[string]any{"event_name": "workflow_dispatch"}, needs)
												if err != nil {
													t.Fatalf("%s's condition %q: %v", job, cond, err)
												}
												runs = truthy(v)
											}
										}
										ran[job], outputs[job] = runs, map[string]any{}
										if !runs {
											result[job] = "skipped"
											continue
										}
										result[job] = outcome[job]
										if outcome[job] == "success" && outs[job] != nil {
											outputs[job] = outs[job]
										}
									}
									up := !cancelled && r == "success" && (tags == "" || tagJob == "success")
									want := map[string]bool{
										reconcileTagJob: !cancelled && r == "success" && tags != "",
										releaseGateJob:  up,
										prepareJob:      up && gate == "success" && base != "",
										publishJob:      up && gate == "success" && base != "" && prep == "success" && version != "",
									}
									want[signJobID] = !cancelled && r == "success" && (waiting != "" || (want[publishJob] && pub == "success"))
									if ran[publishJob] {
										publishes++
									}
									if ran[signJobID] {
										signs++
									}
									for _, job := range order[1:] {
										if ran[job] != want[job] {
											bad++
											if bad <= 5 {
												t.Errorf("reconcile %s (tags %q), reconcile-tag %s, gate %s (base %q), prepare %s (version %q), publish %s, waiting %q, cancelled %v: %s runs=%v, want %v", r, tags, tagJob, gate, base, prep, version, pub, waiting, cancelled, job, ran[job], want[job])
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	if bad > 0 || publishes == 0 || signs == 0 {
		t.Errorf("%d of %d scenarios' job decisions are wrong, publish ran in %d and sign in %d: the release must be cut exactly when every job before it proved its part, and signed whenever a cut waits", bad, scenarios, publishes, signs)
	}
}
