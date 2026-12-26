package ciguard

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// GitHub refuses a run at load when a job of a called reusable workflow
// requests a permission its caller does not grant ("The nested job 'verdict'
// is requesting 'actions: read', but is only allowed 'actions: none'"). No
// test of a step ever sees that refusal: the workflow never starts. This
// guard models the rule over every workflow of the repository.

// tokenScopes are the GITHUB_TOKEN scopes read-all and write-all expand to.
// id-token has write and none only: read-all leaves it at none.
var tokenScopes = []string{"actions", "attestations", "checks", "contents", "deployments", "discussions", "id-token", "issues", "models", "packages", "pages", "pull-requests", "repository-projects", "security-events", "statuses"}

// tokenLevel orders the access levels; a scope a map leaves out is none.
func tokenLevel(level string) int {
	switch level {
	case "read":
		return 1
	case "write":
		return 2
	}
	return 0
}

// tokenGrant is a permissions block as GitHub reads it: set reports whether
// the block is present (absent, a job inherits).
type tokenGrant struct {
	set    bool
	scopes map[string]string
}

func readTokenGrant(where string, n yaml.Node) (tokenGrant, error) {
	switch n.Kind {
	case 0:
		return tokenGrant{}, nil
	case yaml.ScalarNode:
		scopes := map[string]string{}
		switch n.Value {
		case "read-all":
			for _, s := range tokenScopes {
				if s != "id-token" {
					scopes[s] = "read"
				}
			}
		case "write-all":
			for _, s := range tokenScopes {
				scopes[s] = "write"
			}
		default:
			return tokenGrant{}, fmt.Errorf("%s: permissions %q is neither read-all nor write-all", where, n.Value)
		}
		return tokenGrant{set: true, scopes: scopes}, nil
	case yaml.MappingNode:
		scopes := map[string]string{}
		if err := n.Decode(&scopes); err != nil {
			return tokenGrant{}, fmt.Errorf("%s: %w", where, err)
		}
		return tokenGrant{set: true, scopes: scopes}, nil
	}
	return tokenGrant{}, fmt.Errorf("%s: permissions is neither a mapping nor a scalar", where)
}

// permissionsWorkflow is a workflow as this guard reads it.
type permissionsWorkflow struct {
	On          yaml.Node `yaml:"on"`
	Permissions yaml.Node `yaml:"permissions"`
	Jobs        map[string]struct {
		Uses        string    `yaml:"uses"`
		Permissions yaml.Node `yaml:"permissions"`
	} `yaml:"jobs"`
}

// callOnly reports whether a workflow runs on workflow_call alone: its jobs
// run with what a caller grants, checked through each caller.
func (wf permissionsWorkflow) callOnly() bool {
	on := yamlDeref(&wf.On)
	switch on.Kind {
	case yaml.ScalarNode:
		return on.Value == "workflow_call"
	case yaml.SequenceNode:
		return len(on.Content) == 1 && yamlKeyValue(on.Content[0]) == "workflow_call"
	case yaml.MappingNode:
		return len(on.Content) == 2 && yamlKeyValue(on.Content[0]) == "workflow_call"
	}
	return false
}

// nestedPermissionFindings checks every job of the called workflow against
// grant, the calling job's effective permissions, and recurses into the
// local reusable workflows those jobs call. A nested job requests its own
// block, or else its workflow's top-level block, or else inherits grant.
func nestedPermissionFindings(t *testing.T, workflows map[string]permissionsWorkflow, path []string, callee string, grant map[string]string) []string {
	t.Helper()
	wf, ok := workflows[callee]
	if !ok {
		return []string{fmt.Sprintf("%s calls %s, which is not in %s", strings.Join(path, " → "), callee, workflowDir)}
	}
	if slices.Contains(path, callee) {
		return []string{fmt.Sprintf("%s → %s: a call cycle", strings.Join(path, " → "), callee)}
	}
	top, err := readTokenGrant(callee, wf.Permissions)
	if err != nil {
		t.Fatal(err)
	}
	var findings []string
	for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
		job := wf.Jobs[jobName]
		where := strings.Join(append(slices.Clone(path), callee+" job "+jobName), " → ")
		own, err := readTokenGrant(where, job.Permissions)
		if err != nil {
			t.Fatal(err)
		}
		request := grant
		switch {
		case own.set:
			request = own.scopes
		case top.set:
			request = top.scopes
		}
		for _, scope := range slices.Sorted(maps.Keys(request)) {
			if tokenLevel(request[scope]) > tokenLevel(grant[scope]) {
				allowed := cmpOr(grant[scope], "none")
				findings = append(findings, fmt.Sprintf("%s requests %s: %s, but its caller grants %s: %s: GitHub refuses the run at load", where, scope, request[scope], scope, allowed))
			}
		}
		if callee2, local := strings.CutPrefix(job.Uses, "./.github/workflows/"); local {
			effective := map[string]string{}
			for scope, level := range request {
				if tokenLevel(level) <= tokenLevel(grant[scope]) {
					effective[scope] = level
				} else {
					effective[scope] = grant[scope]
				}
			}
			findings = append(findings, nestedPermissionFindings(t, workflows, append(slices.Clone(path), callee+" job "+jobName), callee2, effective)...)
		}
	}
	return findings
}

// TestNestedJobsRequestNoMoreThanTheirCallerGrants: for every workflow and
// every job of it that calls a local reusable workflow, each job of the
// called workflow (its own permissions, else the called workflow's
// top-level ones, else the caller's grant) requests no scope beyond the
// calling job's grant (its own permissions, else its workflow's top-level
// ones), recursively through nested calls; a scope a block leaves out is
// none. A caller with no permissions block at either level runs on the
// repository's default token, which this guard cannot read: it is refused.
// A workflow triggered by workflow_call alone is checked through its
// callers only.
//
// Mutations seen red: `actions: read` dropped from release-qualification.yml's
// qualify job (the verdict job of _qualify-image.yml requests it);
// release-images.yml's top-level permissions block removed.
func TestNestedJobsRequestNoMoreThanTheirCallerGrants(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(workflowDir, "*.y*ml"))
	if err != nil {
		t.Fatal(err)
	}
	workflows := map[string]permissionsWorkflow{}
	for _, path := range paths {
		var wf permissionsWorkflow
		if err := yamlSingle(mustRead(t, path), &wf); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		workflows[filepath.Base(path)] = wf
	}
	var findings []string
	calls := 0
	for _, name := range slices.Sorted(maps.Keys(workflows)) {
		wf := workflows[name]
		if wf.callOnly() {
			continue
		}
		top, err := readTokenGrant(name, wf.Permissions)
		if err != nil {
			t.Fatal(err)
		}
		for _, jobName := range slices.Sorted(maps.Keys(wf.Jobs)) {
			job := wf.Jobs[jobName]
			callee, local := strings.CutPrefix(job.Uses, "./.github/workflows/")
			if !local {
				continue
			}
			own, err := readTokenGrant(name+" job "+jobName, job.Permissions)
			if err != nil {
				t.Fatal(err)
			}
			grant := own
			if !grant.set {
				grant = top
			}
			if !grant.set {
				findings = append(findings, fmt.Sprintf("%s job %s calls %s with no permissions block on the job or the workflow: it runs on the repository's default token, which this guard cannot read; grant the call its scopes explicitly", name, jobName, callee))
				continue
			}
			calls++
			findings = append(findings, nestedPermissionFindings(t, workflows, []string{name + " job " + jobName}, callee, grant.scopes)...)
		}
	}
	if calls == 0 {
		t.Fatalf("no job of %s calls a local reusable workflow under a permissions block: the guard reads nothing", workflowDir)
	}
	for _, f := range findings {
		t.Error(f)
	}
}

// TestNestedPermissionGuardRefusesAnUngrantedScope feeds the guard a caller
// and a callee written here: a nested job requesting a scope the caller does
// not grant is refused, directly, through the callee's top-level block and
// through a second level of nesting; a request within the grant passes.
func TestNestedPermissionGuardRefusesAnUngrantedScope(t *testing.T) {
	parse := func(src string) permissionsWorkflow {
		var wf permissionsWorkflow
		if err := yaml.Unmarshal([]byte(src), &wf); err != nil {
			t.Fatal(err)
		}
		return wf
	}
	grant := map[string]string{"contents": "read", "packages": "write"}
	for _, tc := range []struct {
		name    string
		callee  string
		inner   string
		finding string
	}{
		{name: "within the grant", callee: "jobs:\n  a:\n    permissions:\n      packages: read\n"},
		{name: "inherits the grant", callee: "jobs:\n  a:\n    runs-on: x\n"},
		{name: "an ungranted scope", callee: "jobs:\n  a:\n    permissions:\n      actions: read\n", finding: "requests actions: read, but its caller grants actions: none"},
		{name: "a higher level", callee: "jobs:\n  a:\n    permissions:\n      contents: write\n", finding: "requests contents: write"},
		{name: "through the top level", callee: "permissions:\n  id-token: write\njobs:\n  a:\n    runs-on: x\n", finding: "requests id-token: write"},
		{name: "write-all", callee: "jobs:\n  a:\n    permissions: write-all\n", finding: "requests actions: write"},
		{name: "two levels down", callee: "jobs:\n  a:\n    permissions:\n      contents: read\n    uses: ./.github/workflows/inner.yml\n", inner: "jobs:\n  b:\n    permissions:\n      packages: write\n", finding: "inner.yml job b requests packages: write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflows := map[string]permissionsWorkflow{"callee.yml": parse(tc.callee)}
			if tc.inner != "" {
				workflows["inner.yml"] = parse(tc.inner)
			}
			got := strings.Join(nestedPermissionFindings(t, workflows, []string{"caller.yml job c"}, "callee.yml", grant), "\n")
			if tc.finding == "" {
				if got != "" {
					t.Fatalf("refused a request within the grant:\n%s", got)
				}
				return
			}
			if !strings.Contains(got, tc.finding) {
				t.Fatalf("findings %q, want one naming %q", got, tc.finding)
			}
		})
	}
}
