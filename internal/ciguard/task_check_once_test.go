package ciguard

import (
	"fmt"
	"maps"
	"regexp"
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

// readTaskRunTree is walkTaskRunTree for a guard: a tree the walk cannot
// count fails the test.
func readTaskRunTree(t *testing.T, source string, taskfile []byte, root string) taskRunTree {
	t.Helper()
	tree, err := walkTaskRunTree(t, source, taskfile, root)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// shellTaskCall matches a shell line that starts go-task itself — `task X`
// at the start of a line (after an optional `exec`), or `{{.TASK_EXE}}`
// anywhere. The child process runs X again whatever X's `run:` says, and the
// walk reads only `task:` calls, so a line it matches is refused. A `task`
// buried mid-line after `&&`, `;` or `|` is not matched.
var shellTaskCall = regexp.MustCompile(`(?m)^\s*(exec\s+)?task\s|\{\{-?\s*\.TASK_EXE\s*-?\}\}`)

// walkTaskRunTree expands root's call tree in a Taskfile, depth-first, deps
// before cmds, each in file order. It reads calls with taskCallName, the same
// reader as taskClosure. A repeated run of a task without `run: once` is
// expanded again: go-task reruns its calls, so every task under it is
// recorded under its own key, and a task added under a pinned repeat is a
// repeat of its own.
//
// It refuses, with an error, a tree whose runs it cannot count: a call to an
// undefined task; a cycle (go-task never finishes it, and a walk that stopped
// at the loop would report a finite tree); a deferred task call (`defer:
// {task: X}` runs X at the task's end, and go-task 3.48 swallows its failure,
// so the call is no gate member either); a `run:` other than `always` or
// `once` (`when_changed` dedupes on the call's vars, which the walk does not
// compare); and a shell line shellTaskCall matches.
func walkTaskRunTree(t *testing.T, source string, taskfile []byte, root string) (taskRunTree, error) {
	t.Helper()
	var tf struct {
		Tasks map[string]struct {
			Cmds []yaml.Node `yaml:"cmds"`
			Deps []yaml.Node `yaml:"deps"`
			Run  string      `yaml:"run"`
		} `yaml:"tasks"`
	}
	if err := yaml.Unmarshal(taskfile, &tf); err != nil {
		return taskRunTree{}, fmt.Errorf("parse %s: %w", source, err)
	}
	if _, ok := tf.Tasks[root]; !ok {
		return taskRunTree{}, fmt.Errorf("%s defines no task %q — the call tree would be empty", source, root)
	}
	tree := taskRunTree{first: map[string][]string{}, again: map[string][][]string{}}
	var visit func(path []string) error
	visit = func(path []string) error {
		name := path[len(path)-1]
		entry := tf.Tasks[name]
		if _, ran := tree.first[name]; ran {
			if entry.Run == "once" {
				return nil
			}
			tree.again[name] = append(tree.again[name], path)
		} else {
			tree.first[name] = path
			if err := countableTask(name, entry.Run, entry.Cmds); err != nil {
				return fmt.Errorf("%s: %w", source, err)
			}
		}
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
				return fmt.Errorf("task %q calls %q, which %s does not define", name, called, source)
			}
			if slices.Contains(path, called) {
				return fmt.Errorf("%s has a call cycle: %s > %s — go-task never finishes this tree", source, strings.Join(path, " > "), called)
			}
			if err := visit(append(slices.Clip(path), called)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := visit([]string{root}); err != nil {
		return taskRunTree{}, err
	}
	return tree, nil
}

// countableTask refuses a task whose runs walkTaskRunTree cannot count: its
// `run:` and its cmds, read as walkTaskRunTree's godoc says.
func countableTask(name, run string, cmds []yaml.Node) error {
	switch run {
	case "", "always", "once":
	case "when_changed":
		return fmt.Errorf("task %q declares `run: when_changed`: go-task dedupes its calls on their vars, which this walk does not compare — declare `run: once` or `run: always`", name)
	default:
		return fmt.Errorf("task %q declares `run: %s`, which go-task refuses as an invalid run", name, run)
	}
	for _, node := range cmds {
		var shell []string
		switch node.Kind {
		case yaml.ScalarNode:
			shell = append(shell, node.Value)
		case yaml.MappingNode:
			for i := 0; i+1 < len(node.Content); i += 2 {
				key, value := node.Content[i].Value, node.Content[i+1]
				switch {
				case (key == "cmd" || key == "defer") && value.Kind == yaml.ScalarNode:
					shell = append(shell, value.Value)
				case key == "defer" && value.Kind == yaml.MappingNode && mappingValue(value, "task") != nil:
					return fmt.Errorf("task %q defers a call to %q: a deferred task runs at the task's end and its failure is swallowed — call it with `task:` or drop it", name, mappingValue(value, "task").Value)
				}
			}
		}
		for _, line := range shell {
			if found := shellTaskCall.FindString(line); found != "" {
				return fmt.Errorf("task %q starts go-task from a shell line (%q): the child process runs the task again whatever its `run:` says, and this walk reads only `task:` calls — call it with `task:`", name, strings.TrimSpace(found))
			}
		}
	}
	return nil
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
// It names none today: `chart:check-version`, reached from `gen:check` and
// from `chart:check`, declares `run: once` (#3981).
var repeatedRunsInCheck = map[string]repeatedRunInCheck{}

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

	text := plantedTaskfile(t, func(tasks *yaml.Node) {
		appendCmd(t, tasks, "check", "task: map:check")
	})

	complaints := judgeRepeatedRuns(readTaskRunTree(t, "the planted Taskfile", text, "check"), repeatedRunsInCheck)
	want := "under `task check`, map:check runs 2 times: check > gen:check > map:check | check > map:check — "
	if len(complaints) != 1 || !strings.HasPrefix(complaints[0], want) {
		t.Fatalf("judgement over a Taskfile whose `check` calls map:check twice = %q, want exactly one complaint starting %q", complaints, want)
	}
}

// TestATaskUnderAnAllowedRepeatIsARepeatOfItsOwn plants a repeated task
// and a call under it in an in-memory copy of the real Taskfile: `probe:parent`
// called by `gen:check` and by `chart:check`, allowed verbatim, and
// `probe:child` called by `probe:parent`. go-task runs the child once per
// run of its parent, so the judgement names the child with both paths while
// the allowance's own report stays as pinned.
func TestATaskUnderAnAllowedRepeatIsARepeatOfItsOwn(t *testing.T) {
	t.Parallel()

	text := plantedTaskfile(t, func(tasks *yaml.Node) {
		appendCmd(t, tasks, "gen:check", "task: probe:parent")
		appendCmd(t, tasks, "chart:check", "task: probe:parent")
		tasks.Content = append(tasks.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: "probe:parent"}, yamlNode(t, "cmds: [task: probe:child]"),
			&yaml.Node{Kind: yaml.ScalarNode, Value: "probe:child"}, yamlNode(t, "cmds: [echo child]"))
	})

	allowed := map[string]repeatedRunInCheck{
		"probe:parent": {report: "probe:parent runs 2 times: check > gen:check > probe:parent | check > chart:check > probe:parent", why: "fixture"},
	}
	complaints := judgeRepeatedRuns(readTaskRunTree(t, "the planted Taskfile", text, "check"), allowed)
	want := "under `task check`, probe:child runs 2 times: check > gen:check > probe:parent > probe:child | check > chart:check > probe:parent > probe:child — "
	if len(complaints) != 1 || !strings.HasPrefix(complaints[0], want) {
		t.Fatalf("judgement over a Taskfile with a task planted under an allowed repeat = %q, want exactly one complaint starting %q", complaints, want)
	}
}

// TestATreeTheWalkCannotCountIsRefused holds each refusal of
// walkTaskRunTree's godoc to a fixture that must fail with it, beside the
// neighbouring shapes that must not.
func TestATreeTheWalkCannotCountIsRefused(t *testing.T) {
	t.Parallel()

	const taskfile = `version: "3"
tasks:
  root:
    RUN
    cmds:
      - CMD
  leaf:
    cmds: [echo leaf]
`
	for _, tc := range []struct {
		run, cmd string
		want     string
	}{
		{cmd: "defer: {task: leaf}", want: `task "root" defers a call to "leaf"`},
		{run: "run: when_changed", cmd: "task: leaf", want: "declares `run: when_changed`: go-task dedupes its calls on their vars"},
		{run: "run: sometimes", cmd: "task: leaf", want: "declares `run: sometimes`"},
		{cmd: "task leaf", want: `starts go-task from a shell line ("task")`},
		{cmd: "exec task leaf", want: `starts go-task from a shell line ("exec task")`},
		{cmd: "'{{.TASK_EXE}} leaf'", want: `starts go-task from a shell line ("{{.TASK_EXE}}")`},
		{cmd: "|\n        echo first\n        task leaf", want: `starts go-task from a shell line ("task")`},
		{cmd: "cmd: task leaf", want: `starts go-task from a shell line ("task")`},
		{cmd: "defer: task leaf", want: `starts go-task from a shell line ("task")`},
		{cmd: "task: leaf"},
		{run: "run: always", cmd: "task: leaf"},
		{run: "run: once", cmd: "task: leaf"},
		{cmd: "defer: echo done"},
		{cmd: `echo "the task leaf runs"`},
		{cmd: "taskset -c 0 echo pinned"},
		{cmd: "cmd: pnpm install"},
	} {
		text := strings.Replace(strings.Replace(taskfile, "RUN", tc.run, 1), "CMD", tc.cmd, 1)
		_, err := walkTaskRunTree(t, "a fixture", []byte(text), "root")
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("run %q, cmd %q: walk refused a countable tree: %v", tc.run, tc.cmd, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("run %q, cmd %q: walk error = %v, want one containing %q", tc.run, tc.cmd, err, tc.want)
		}
	}
}

// plantedTaskfile returns the real Taskfile, re-marshalled after plant has
// edited its `tasks:` mapping in memory.
func plantedTaskfile(t *testing.T, plant func(tasks *yaml.Node)) []byte {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal(mustRead(t, taskfilePath), &doc); err != nil {
		t.Fatalf("parse %s: %v", taskfilePath, err)
	}
	tasks := mappingValue(doc.Content[0], "tasks")
	if tasks == nil || tasks.Kind != yaml.MappingNode {
		t.Fatalf("%s: `tasks:` is not a mapping", taskfilePath)
	}
	plant(tasks)
	text, err := yaml.Marshal(&doc)
	if err != nil {
		t.Fatalf("marshal the planted Taskfile: %v", err)
	}
	return text
}

// appendCmd appends the cmds entry text to the task's cmds.
func appendCmd(t *testing.T, tasks *yaml.Node, task, text string) {
	t.Helper()
	cmds := mappingValue(mappingValue(tasks, task), "cmds")
	if cmds == nil || cmds.Kind != yaml.SequenceNode {
		t.Fatalf("%s: `%s:` cmds is not a sequence", taskfilePath, task)
	}
	cmds.Content = append(cmds.Content, yamlNode(t, text))
}

// yamlNode parses text and returns its root node.
func yamlNode(t *testing.T, text string) *yaml.Node {
	t.Helper()
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	return doc.Content[0]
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
