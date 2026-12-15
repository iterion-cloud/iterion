package ciguard

import (
	"maps"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// ADR-189 D1: the CI is the gate. A session no longer owes the full local
// gate before a merge, so every task of `task check` that runs a command of
// its own runs in a job of tests.yml that a pull request asking for CI runs,
// through a member of that job's .github/ci-gate-map.yaml row (the member, or
// a task its closure reaches). Two lists name the rest.

// checkTasksCIRunsAsAnother names the `check` tasks CI runs under another
// member: the same analysis or its exact report, without the task itself.
var checkTasksCIRunsAsAnother = map[string]string{
	// `lint` is golangci-lint with deps [fmt, vet]; golangci runs the same
	// analysis with the same config as `ci:golangci`, and test-unit runs vet.
	"lint": "ci:golangci",
	// `fmt` rewrites what `go fmt` would change; test-unit's `ci:gofmt`
	// reports exactly that, without rewriting the tree it judges.
	"fmt": "ci:gofmt",
}

// checkTasksCIDoesNotRun names the `check` tasks no CI job runs yet, with why
// and what a session does meanwhile. Each entry is a gap in ADR-189 D1, and
// the test below fails when CI starts running one (the entry is stale).
var checkTasksCIDoesNotRun = map[string]string{
	"brand:check": "needs the magick, pngquant and oxipng devbox.lock pins; its CI step is #4332's second slice — until then a change to assets/brand/, scripts/brand/ or a generated copy runs `task brand:check` before its push",
}

// lightPullRequest is the event a session's pull request asks for CI with.
const lightPullRequest = "a ci:run pull request, synchronize"

// TestEveryTaskCheckCommandRunsInCI holds `task check` to tests.yml: each task
// of its closure that runs a command of its own is reached by a member of a
// gate-map row whose job runs on a pull request that asked for CI, or is named
// by one of the two lists above.
func TestEveryTaskCheckCommandRunsInCI(t *testing.T) {
	t.Parallel()

	closure := taskClosure(t, "check")
	if !closure["test"] || !closure["deadcode"] {
		t.Fatalf("`check` reaches neither `test` nor `deadcode`: the closure walk reads the wrong file or `check` was gutted")
	}
	ownCommand := tasksRunningAnOwnCommand(t)

	var wf struct{ Jobs map[string]map[string]any }
	if err := yaml.Unmarshal(mustRead(t, workflowPaths[0]), &wf); err != nil {
		t.Fatalf("parse %s: %v", workflowPaths[0], err)
	}
	i := slices.IndexFunc(ciEvents, func(ev ciEvent) bool { return ev.name == lightPullRequest })
	if i < 0 {
		t.Fatalf("ciEvents holds no %q: the event this guard judges against is gone", lightPullRequest)
	}
	ev := ciEvents[i]
	runs, _ := jobRunner(t, wf.Jobs, ev.github, ev.needs)

	m := readGateMap(t)
	ranBy := map[string]string{} // task → the row whose job runs it
	for _, row := range slices.Sorted(maps.Keys(m.Jobs)) {
		if _, isJob := wf.Jobs[row]; !isJob {
			t.Fatalf("gate-map row %q names no job of %s", row, workflowPaths[0])
		}
		if !runs(row) {
			continue
		}
		for _, member := range m.Jobs[row].Members {
			for task := range taskClosure(t, member) {
				if _, seen := ranBy[task]; !seen {
					ranBy[task] = row
				}
			}
		}
	}
	if ranBy["test"] == "" {
		t.Fatalf("no job a ci:run pull request runs reaches `test`: the event or the map changed shape, and every verdict below would be blind")
	}

	for _, task := range slices.Sorted(maps.Keys(closure)) {
		if !ownCommand[task] {
			continue
		}
		row, ran := ranBy[task]
		other, asAnother := checkTasksCIRunsAsAnother[task]
		reason, gap := checkTasksCIDoesNotRun[task]
		switch {
		case ran && (asAnother || gap):
			t.Errorf("`check` task %q runs in CI (job %s), and a list below names it too: drop the stale entry", task, row)
		case asAnother:
			if ranBy[other] == "" {
				t.Errorf("checkTasksCIRunsAsAnother says CI runs `check` task %q as %q, and no job a ci:run pull request runs reaches %q", task, other, other)
			}
		case gap:
			if reason == "" {
				t.Errorf("checkTasksCIDoesNotRun[%q] gives no reason", task)
			}
		case !ran:
			t.Errorf("`check` task %q runs a command that no job of %s runs on a pull request that asked for CI (ADR-189 D1: the CI is the gate): run it in a job and name it in that job's row of %s, or name it in checkTasksCIDoesNotRun with why",
				task, workflowPaths[0], gateMapPath)
		}
	}
	for _, list := range []map[string]string{checkTasksCIRunsAsAnother, checkTasksCIDoesNotRun} {
		for task := range list {
			if !closure[task] || !ownCommand[task] {
				t.Errorf("%q is listed, and it is not a `check` task that runs a command of its own: the entry is dead, drop it", task)
			}
		}
	}
}

// tasksRunningAnOwnCommand is the set of Taskfile tasks with at least one
// `cmds` entry that is not a call to another task.
func tasksRunningAnOwnCommand(t *testing.T) map[string]bool {
	t.Helper()
	var tf struct {
		Tasks map[string]struct {
			Cmds []yaml.Node `yaml:"cmds"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(mustRead(t, taskfilePath), &tf); err != nil {
		t.Fatalf("parse %s: %v", taskfilePath, err)
	}
	own := map[string]bool{}
	for name, task := range tf.Tasks {
		for _, node := range task.Cmds {
			if _, call := taskCallName(t, name, node, false); !call {
				own[name] = true
			}
		}
	}
	if len(own) < 50 {
		t.Fatalf("%d tasks of %s run a command of their own: the reading has gone blind", len(own), taskfilePath)
	}
	return own
}
