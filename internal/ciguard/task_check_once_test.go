package ciguard

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// taskRunTree is the call tree a Taskfile runs from a root, as go-task
// expands it: every deps and cmds call is one run of the called task, except
// a repeated call to a task declaring `run: once`, which go-task answers with
// the first run. first holds the call path of each task's first run, root
// included; again holds the call path of every further run. It reads the
// task-level `run:` alone: a Taskfile-level one other than `always` is
// refused by TestTheTaskfileRunsEveryTaskCallAgain.
type taskRunTree struct {
	first map[string][]string
	again map[string][][]string
}

// readTaskRunTree expands root's call tree in a Taskfile, depth-first, deps
// before cmds, each in file order. It reads calls with taskCallName, the same
// reader as taskClosure, and fails on a call to an undefined task and on a
// cycle: go-task never finishes a cyclic tree, and a walk that stopped at the
// loop would report a finite one. A repeated run is recorded and not expanded
// again: its subtree repeats with it, and the report names the call that
// repeats, not each task under it.
func readTaskRunTree(t *testing.T, source string, taskfile []byte, root string) taskRunTree {
	t.Helper()
	var tf struct {
		Tasks map[string]struct {
			Cmds []yaml.Node `yaml:"cmds"`
			Deps []yaml.Node `yaml:"deps"`
			Run  string      `yaml:"run"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(taskfile, &tf); err != nil {
		t.Fatalf("parse %s: %v", source, err)
	}
	if _, ok := tf.Tasks[root]; !ok {
		t.Fatalf("%s defines no task %q — the call tree would be empty", source, root)
	}
	tree := taskRunTree{first: map[string][]string{}, again: map[string][][]string{}}
	var visit func(path []string)
	visit = func(path []string) {
		name := path[len(path)-1]
		if _, ran := tree.first[name]; ran {
			if tf.Tasks[name].Run != "once" {
				tree.again[name] = append(tree.again[name], path)
			}
			return
		}
		tree.first[name] = path
		entry := tf.Tasks[name]
		var calls []string
		for _, node := range entry.Deps {
			if called, ok := taskCallName(t, name, node, true); ok {
				calls = append(calls, called)
			}
		}
		for _, node := range entry.Cmds {
			if called, ok := taskCallName(t, name, node, false); ok {
				calls = append(calls, called)
			}
		}
		for _, called := range calls {
			if _, defined := tf.Tasks[called]; !defined {
				t.Fatalf("task %q calls %q, which %s does not define", name, called, source)
			}
			if slices.Contains(path, called) {
				t.Fatalf("%s has a call cycle: %s > %s — go-task never finishes this tree", source, strings.Join(path, " > "), called)
			}
			visit(append(slices.Clip(path), called))
		}
	}
	visit([]string{root})
	return tree
}

// repeatedRuns reports each task the tree runs more than once, keyed by
// task, with the call path of its first run and of every repeat.
func (tree taskRunTree) repeatedRuns() map[string]string {
	report := map[string]string{}
	for name, again := range tree.again {
		paths := []string{strings.Join(tree.first[name], " > ")}
		for _, path := range again {
			paths = append(paths, strings.Join(path, " > "))
		}
		report[name] = fmt.Sprintf("%s runs %d times: %s", name, len(paths), strings.Join(paths, " | "))
	}
	return report
}

// repeatedRunInCheck pins one repeat `task check` is known to carry: the
// exact report the tree yields for the task, and why it stands.
type repeatedRunInCheck struct {
	report string
	why    string
}

// repeatedRunsInCheck names each repeated run of the `check` tree with the
// exact report it yields. An entry is a claim about Taskfile.yml that
// judgeRepeatedRuns holds both ways: a repeat it does not name verbatim — a
// new one, or a further path to a named task — fails, and so does an entry
// the tree no longer yields.
var repeatedRunsInCheck = map[string]repeatedRunInCheck{
	"chart:check-version": {
		report: "chart:check-version runs 2 times: check > gen:check > chart:check-version | check > chart:check > chart:check-version",
		why:    "declared repeat (#3981): `gen:check` calls it and `chart:check` depends on it, each so that it stands alone; the run is a node/awk comparison of three version strings, and collapsing it (`run: once` on the task, or dropping one call) is a Taskfile change of its own",
	},
}

// judgeRepeatedRuns returns, sorted, one complaint per repeated run the
// allowance does not pin verbatim, one per allowance entry the tree no longer
// yields and one per entry that gives no reason.
func judgeRepeatedRuns(tree taskRunTree, allowed map[string]repeatedRunInCheck) []string {
	report := tree.repeatedRuns()
	var complaints []string
	for _, name := range slices.Sorted(maps.Keys(report)) {
		entry, named := allowed[name]
		switch {
		case !named:
			complaints = append(complaints, fmt.Sprintf("under `task check`, %s — drop the redundant call from %s, or declare `run: once` on the task", report[name], taskfilePath))
		case entry.report != report[name]:
			complaints = append(complaints, fmt.Sprintf("under `task check`, %s — repeatedRunsInCheck pins %q: a call was added or moved, re-read it and update the entry or drop the call", report[name], entry.report))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(allowed)) {
		if strings.TrimSpace(allowed[name].why) == "" {
			complaints = append(complaints, fmt.Sprintf("repeatedRunsInCheck[%q] says no why: a repeat stands for a reason, write it", name))
		}
		if _, repeats := report[name]; !repeats {
			complaints = append(complaints, fmt.Sprintf("repeatedRunsInCheck[%q] names a task `task check` runs once: the entry is stale, drop it", name))
		}
	}
	return complaints
}

// TestNoTaskRunsTwiceInCheck holds `task check` to one run of each task: a
// task its tree calls from two places runs twice (go-task's default `run:` is
// `always`), which costs the gate its runtime and hides which call the author
// meant. `gen:check` carries `map:check`, so `check` must not call it again.
// A task that has to be reached from two places declares `run: once`; a
// repeat that stands is pinned in repeatedRunsInCheck.
//
// The witness: TestARepeatedTaskInCheckIsNamed plants `- task: map:check`
// in `check:` of an in-memory copy of the Taskfile, and the judgement names
// it with both paths.
func TestNoTaskRunsTwiceInCheck(t *testing.T) {
	t.Parallel()

	tree := readTaskRunTree(t, taskfilePath, mustRead(t, taskfilePath), "check")
	if len(tree.first) < 15 {
		t.Fatalf("`check` runs %d tasks: either the gate was gutted or this guard is reading the wrong file", len(tree.first))
	}
	if got := strings.Join(tree.first["map:check"], " > "); got != "check > gen:check > map:check" {
		t.Fatalf("`map:check` first runs at %q, want check > gen:check > map:check: the tree this guard was written against changed shape", got)
	}
	for _, complaint := range judgeRepeatedRuns(tree, repeatedRunsInCheck) {
		t.Error(complaint)
	}
}

// TestARepeatedTaskInCheckIsNamed plants the duplicate the guard exists for
// — `map:check` called by `check` directly, beside the run `gen:check`
// carries — in an in-memory copy of the real Taskfile, and requires the
// judgement to name the task and both call paths, and nothing else.
func TestARepeatedTaskInCheckIsNamed(t *testing.T) {
	t.Parallel()

	var doc yaml.Node
	if err := yaml.Unmarshal(mustRead(t, taskfilePath), &doc); err != nil {
		t.Fatalf("parse %s: %v", taskfilePath, err)
	}
	cmds := mappingValue(mappingValue(mappingValue(doc.Content[0], "tasks"), "check"), "cmds")
	if cmds == nil || cmds.Kind != yaml.SequenceNode {
		t.Fatalf("%s: `check:` cmds is not a sequence", taskfilePath)
	}
	var planted yaml.Node
	if err := yaml.Unmarshal([]byte("task: map:check\n"), &planted); err != nil {
		t.Fatal(err)
	}
	cmds.Content = append(cmds.Content, planted.Content[0])
	text, err := yaml.Marshal(&doc)
	if err != nil {
		t.Fatalf("marshal the planted Taskfile: %v", err)
	}

	complaints := judgeRepeatedRuns(readTaskRunTree(t, "the planted Taskfile", text, "check"), repeatedRunsInCheck)
	want := "under `task check`, map:check runs 2 times: check > gen:check > map:check | check > map:check — "
	if len(complaints) != 1 || !strings.HasPrefix(complaints[0], want) {
		t.Fatalf("judgement over a Taskfile whose `check` calls map:check twice = %q, want exactly one complaint starting %q", complaints, want)
	}
}

// TestARepeatedRunAllowanceIsHeldBothWays holds repeatedRunsInCheck to the
// tree: an entry whose task runs once is stale, and an entry whose pinned
// report differs from the tree's — a further path to the named task — does
// not excuse it.
func TestARepeatedRunAllowanceIsHeldBothWays(t *testing.T) {
	t.Parallel()

	const taskfile = `version: "3"
tasks:
  root:
    deps: [lint]
    cmds:
      - task: test
      - task: build
  lint:
    deps: [install]
  test:
    deps: [install]
  build:
    cmds:
      - go build ./...
  install:
    cmds:
      - pnpm install
`
	tree := readTaskRunTree(t, "a fixture", []byte(taskfile), "root")
	pinned := repeatedRunInCheck{report: "install runs 2 times: root > lint > install | root > test > install", why: "fixture"}
	for name, tc := range map[string]struct {
		allowed map[string]repeatedRunInCheck
		want    []string
	}{
		"pinned verbatim": {allowed: map[string]repeatedRunInCheck{"install": pinned}},
		"no reason": {
			allowed: map[string]repeatedRunInCheck{"install": {report: pinned.report}},
			want:    []string{`repeatedRunsInCheck["install"] says no why: a repeat stands for a reason, write it`},
		},
		"stale entry": {
			allowed: map[string]repeatedRunInCheck{"install": pinned, "build": {report: "build runs 2 times: root > build | root > build", why: "fixture"}},
			want:    []string{`repeatedRunsInCheck["build"] names a task ` + "`task check`" + ` runs once: the entry is stale, drop it`},
		},
		"report drifted": {
			allowed: map[string]repeatedRunInCheck{"install": {report: "install runs 2 times: root > lint > install | root > other > install", why: "fixture"}},
			want:    []string{"under `task check`, install runs 2 times: root > lint > install | root > test > install — repeatedRunsInCheck pins \"install runs 2 times: root > lint > install | root > other > install\": a call was added or moved, re-read it and update the entry or drop the call"},
		},
	} {
		if got := judgeRepeatedRuns(tree, tc.allowed); strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
			t.Errorf("%s: judgement = %q, want %q", name, got, tc.want)
		}
	}
}

// TestARunOnceTaskReachedTwiceRunsOnce holds the one exemption: go-task
// answers a repeated call to a `run: once` task with its first run, so two
// paths to it are no repeat; the same tree without `run: once` is one.
func TestARunOnceTaskReachedTwiceRunsOnce(t *testing.T) {
	t.Parallel()

	const taskfile = `version: "3"
tasks:
  root:
    deps: [lint]
    cmds:
      - task: test
      - echo done
  lint:
    deps: [install]
  test:
    deps: [install]
  install:
    RUN
    cmds:
      - pnpm install
`
	for _, tc := range []struct {
		run  string
		want []string
	}{
		{run: "run: once"},
		{run: "run: always", want: []string{"install runs 2 times: root > lint > install | root > test > install"}},
		{run: "", want: []string{"install runs 2 times: root > lint > install | root > test > install"}},
	} {
		text := strings.Replace(taskfile, "RUN", tc.run, 1)
		got := slices.Sorted(maps.Values(readTaskRunTree(t, "a fixture", []byte(text), "root").repeatedRuns()))
		if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
			t.Errorf("with %q on the shared task, report = %q, want %q", tc.run, got, tc.want)
		}
	}
}
