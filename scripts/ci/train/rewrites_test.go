package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// What the gate and its generators leave behind, and what the train makes of
// it: its own mutating member's rewrite, a generator that died of a signal.

const gateMapWithAMutatingMember = "jobs:\n  vendor-check:\n    members: [\"ci:vendor-check\"]\n    mutates: true\n"

// rewritingGate is markerGate plus what ci:vendor-check does when it is red:
// its Full leaves the tracked files paths rewritten. A directory missing for
// a path is created.
type rewritingGate struct {
	markerGate
	paths []string
	// hide is a tracked file the gate edits and hides with a skip-worktree
	// bit: git status no longer lists it. stage has the gate stage what it
	// rewrote: the index then differs from HEAD. greenRerun has every probe
	// come back green: the red of the full gate was a flake.
	hide       string
	stage      bool
	greenRerun bool
}

func (g *rewritingGate) Probe(ctx context.Context, dir, ev string, members []string) ([]string, error) {
	if g.greenRerun {
		return nil, nil
	}
	return g.markerGate.Probe(ctx, dir, ev, members)
}

func (g *rewritingGate) Full(ctx context.Context, dir, ev string) (GateResult, error) {
	if g.hide != "" {
		if err := os.WriteFile(filepath.Join(dir, g.hide), []byte("hidden\n"), 0o644); err != nil {
			return GateResult{}, err
		}
		if _, err := (&gitRunner{}).run(ctx, dir, "update-index", "--skip-worktree", g.hide); err != nil {
			return GateResult{}, err
		}
	}
	for _, p := range g.paths {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return GateResult{}, err
		}
		f, err := os.OpenFile(full, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return GateResult{}, err
		}
		_, werr := f.WriteString("\n// the gate's own rewrite\n")
		_ = f.Close()
		if werr != nil {
			return GateResult{}, werr
		}
	}
	if g.stage {
		if _, err := (&gitRunner{}).run(ctx, dir, append([]string{"add", "--"}, g.paths...)...); err != nil {
			return GateResult{}, err
		}
	}
	return g.markerGate.Full(ctx, dir, ev)
}

// lotOn runs one pull request over files, with a gate that leaves paths
// rewritten, accepting the members of accept though they are red on main.
func lotOn(t *testing.T, files map[string]string, paths, accept []string) (*Report, error) {
	t.Helper()
	f := newFixture(t, files)
	pr := f.pr(1, map[string]string{"b.txt": "b\n"})
	tr := f.train(&rewritingGate{paths: paths})
	tr.AcceptBaseRed = accept
	return tr.Run(context.Background(), f.base, []PR{pr})
}

// A member red on main and accepted with -accept-base-red can be the mutating
// one. Red, ci:vendor-check leaves go.mod, go.sum and vendor/ rewritten, and
// the pristine check voided the verdict on that rewrite: the flag could never
// land over a red vendor-check. The rewrite is the gate's own doing, and the
// member runs last, so nothing judged the tree it left. Any other change
// still voids the verdict, and the acceptance is still the operator's.
func TestRunLandsOverAnAcceptedBaseRedThatRewroteTheTree(t *testing.T) {
	base := map[string]string{
		"a.txt":                     "a\n",
		"go.mod":                    "module example.com/m\n",
		"vendor/example.com/x/y.go": "package x\n",
		"bad-ci:vendor-check.txt":   "main is red\n",
		".github/ci-gate-map.yaml":  gateMapWithAMutatingMember,
	}
	lot := func(t *testing.T, paths, accept []string) (*Report, error) {
		return lotOn(t, base, paths, accept)
	}
	const vendorPath = "vendor/example.com/x/y.go"
	accepted := []string{"ci:vendor-check"}

	t.Run("the mutating member's own paths", func(t *testing.T) {
		for _, paths := range [][]string{{"go.mod"}, {"go.mod", vendorPath}} {
			rep, err := lot(t, paths, accepted)
			if err != nil || rep.Verdict != verdictGreen || !slices.Equal(rep.BaseRed, []string{"ci:vendor-check"}) {
				t.Fatalf("paths %q: verdict %s, base red %v, err %v — want green over the accepted red of ci:vendor-check", paths, rep.Verdict, rep.BaseRed, err)
			}
			tampered := rep.Rounds[0].Tampered
			if !strings.Contains(tampered, "the gate left tracked files changed") || !strings.Contains(tampered, "a rewrite under ci:vendor-check's paths, the member red on this round and on its rerun: read as its own, forgiven") {
				t.Fatalf("paths %q: round 1 tampered %q — want the rewrite named, and forgiven", paths, tampered)
			}
		}
	})
	t.Run("red in the full gate, green on the rerun", func(t *testing.T) {
		// go.mod moved while ci:vendor-check was red, and the member is green
		// on the clean rerun. A rewrite of its own repeats on a clean
		// checkout: this one is not shown to be only its own, and nothing is
		// forgiven — the round gets no verdict, as before the fix.
		f := newFixture(t, base)
		pr := f.pr(1, map[string]string{"b.txt": "b\n"})
		tr := f.train(&rewritingGate{paths: []string{"go.mod"}, greenRerun: true})
		tr.AcceptBaseRed = accepted
		rep, err := tr.Run(context.Background(), f.base, []PR{pr})
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "every red member was forgiven, but the gate left tracked files changed") {
			t.Fatalf("verdict %s, err %v — want no verdict: a flake's red does not make go.mod's rewrite the gate's own", rep.Verdict, err)
		}
	})
	t.Run("another member's red accepted, ci:vendor-check a flake", func(t *testing.T) {
		// docs is red on main and accepted, and go.mod moved while
		// ci:vendor-check was red for one full gate only. The lot lands over
		// docs's red; nothing shows go.mod's rewrite to be the gate's own.
		withDocs := map[string]string{}
		for k, v := range base {
			withDocs[k] = v
		}
		delete(withDocs, "bad-ci:vendor-check.txt")
		withDocs["bad-docs.txt"] = "main is red\n"
		f := newFixture(t, withDocs)
		pr := f.pr(1, map[string]string{"b.txt": "b\n"})
		g := &rewritingGate{markerGate: markerGate{flakeOnce: []string{"ci:vendor-check"}}, paths: []string{"go.mod"}}
		tr := f.train(g)
		tr.AcceptBaseRed = []string{"docs"}
		rep, err := tr.Run(context.Background(), f.base, []PR{pr})
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "the lot's red is main's, accepted, but the gate left tracked files changed") {
			t.Fatalf("verdict %s, base red %v, flakes %v, err %v — want no verdict: a flake of ci:vendor-check does not make go.mod's rewrite the gate's own", rep.Verdict, rep.BaseRed, rep.Flakes, err)
		}
	})
	t.Run("a hidden edit behind the rewrite", func(t *testing.T) {
		// go.mod is the gate's own rewrite. a.txt was edited too, and hidden
		// with a skip-worktree bit: git status lists neither the edit nor
		// the path. Forgiving the one must not forgive the other.
		f := newFixture(t, base)
		pr := f.pr(1, map[string]string{"b.txt": "b\n"})
		tr := f.train(&rewritingGate{paths: []string{"go.mod"}, hide: "a.txt"})
		tr.AcceptBaseRed = accepted
		rep, err := tr.Run(context.Background(), f.base, []PR{pr})
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "skip-worktree or assume-unchanged") {
			t.Fatalf("verdict %s, err %v — want no verdict, naming the hidden edit", rep.Verdict, err)
		}
	})
	t.Run("a staged rewrite", func(t *testing.T) {
		// go.mod alone moved, but the gate staged it: the index is no longer
		// the commit the gate checked out.
		f := newFixture(t, base)
		pr := f.pr(1, map[string]string{"b.txt": "b\n"})
		tr := f.train(&rewritingGate{paths: []string{"go.mod"}, stage: true})
		tr.AcceptBaseRed = accepted
		rep, err := tr.Run(context.Background(), f.base, []PR{pr})
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "the index different from HEAD") {
			t.Fatalf("verdict %s, err %v — want no verdict, naming the moved index", rep.Verdict, err)
		}
	})
	t.Run("another tracked file too", func(t *testing.T) {
		rep, err := lot(t, []string{"go.mod", "a.txt"}, accepted)
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "the gate left tracked files changed") {
			t.Fatalf("verdict %s, err %v — want no verdict on a change that is not the mutating member's", rep.Verdict, err)
		}
		if strings.Contains(fmt.Sprint(err, rep.Rounds[0].Tampered), "forgiven") {
			t.Fatalf("a rewrite outside the mutating member's paths was forgiven:\n%v\n%s", err, rep.Rounds[0].Tampered)
		}
	})
	t.Run("another member's red, not the mutating one's", func(t *testing.T) {
		// docs is red on main and accepted; ci:vendor-check is green. go.mod
		// moved anyway: a member other than the mutating one wrote it.
		other := map[string]string{}
		for k, v := range base {
			other[k] = v
		}
		delete(other, "bad-ci:vendor-check.txt")
		other["bad-docs.txt"] = "main is red\n"
		rep, err := lotOn(t, other, []string{"go.mod"}, []string{"docs"})
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "the gate left tracked files changed") {
			t.Fatalf("verdict %s, err %v — want no verdict: no mutating member went red, so go.mod is not the gate's own doing", rep.Verdict, err)
		}
		if strings.Contains(fmt.Sprint(err, rep.Rounds[0].Tampered), "forgiven") {
			t.Fatalf("a rewrite with no mutating member red was forgiven:\n%v\n%s", err, rep.Rounds[0].Tampered)
		}
	})
	t.Run("a green gate that rewrote go.mod", func(t *testing.T) {
		// No member is red, not even an accepted one, and go.mod moved: the
		// gate judged a tree that is not the one that would land.
		clean := map[string]string{}
		for k, v := range base {
			clean[k] = v
		}
		delete(clean, "bad-ci:vendor-check.txt")
		rep, err := lotOn(t, clean, []string{"go.mod"}, accepted)
		if err == nil || rep.Verdict == verdictGreen || !strings.Contains(err.Error(), "the gate exited 0, but the gate left tracked files changed") {
			t.Fatalf("verdict %s, err %v — want no verdict on a green gate that rewrote go.mod", rep.Verdict, err)
		}
	})
	t.Run("still the operator's acceptance", func(t *testing.T) {
		rep, err := lot(t, []string{"go.mod"}, nil)
		if err == nil || rep.Verdict != verdictRed || !strings.Contains(err.Error(), "red on main too") || !strings.Contains(err.Error(), "-accept-base-red") {
			t.Fatalf("verdict %s, err %v — want main's red held against the lot without the flag", rep.Verdict, err)
		}
	})
}

// The train's idea of the mutating member and of its paths is the gate's: the
// member is the row the gate map marks mutates, and the paths are those
// ci:vendor-check asks git about.
func TestTheMutatingMemberAndItsPathsAreTheGateS(t *testing.T) {
	// The repository's own gate map and ci:vendor-check's script, by their
	// paths from this package and through no root finder: a root finder
	// anchors every literal of this package at the repository root.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "ci-gate-map.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := parseGateMap(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Mutating, []string{"ci:vendor-check"}) {
		t.Fatalf("mutating members = %q, want ci:vendor-check alone", m.Mutating)
	}
	script, err := os.ReadFile(filepath.Join("..", "vendor-check.sh"))
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`git diff --exit-code ([^\n&;]+);`).FindStringSubmatch(string(script))
	if line == nil {
		t.Fatalf("scripts/ci/vendor-check.sh: no `git diff --exit-code …` line")
	}
	var paths []string
	for _, p := range strings.Fields(line[1]) {
		paths = append(paths, strings.TrimSuffix(p, "/"))
	}
	slices.Sort(paths)
	want := append([]string(nil), mutatingPaths...)
	for i, p := range want {
		want[i] = strings.TrimSuffix(p, "/")
	}
	slices.Sort(want)
	if !slices.Equal(paths, want) {
		t.Fatalf("ci:vendor-check asks git about %q, the train forgives %q", paths, want)
	}
}

// A generator process that dies of a signal is not a generator that fails on
// the tree, and the train reads no verdict from it. The production generator
// is a `go run`: when its child is the one that died — an out-of-memory kill
// hits the generator binary or a compiler — the go command reports the
// child's death and exits 1, which is told from a failure by its wording.
func TestARegeneratorCommandKilledByASignalSaysSo(t *testing.T) {
	regen := func(command ...string) commandRegen {
		return commandRegen{Commands: [][]string{command}, Log: io.Discard, EmptyDir: t.TempDir()}
	}
	dir := t.TempDir()
	killed := regen("sh", "-c", "kill -9 $$").Regenerate(context.Background(), dir)
	if !killedGenerator(killed) || !strings.Contains(fmt.Sprint(killed), "signal: killed") {
		t.Fatalf("a generator that killed itself: %v (killed: %v) — want a generatorKilled naming the signal", killed, killedGenerator(killed))
	}
	// selfKill is a program that kills itself with a signal; it runs as the
	// child of a real `go run`.
	const selfKill = "package main\n\nimport (\n\t\"os\"\n\t\"syscall\"\n)\n\nfunc main() {\n\tp, _ := os.FindProcess(os.Getpid())\n\t_ = p.Signal(syscall.%s)\n\tselect {}\n}\n"
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("no go command on PATH to run the production generator's shape: %v", err)
	}
	goRun := func(t *testing.T, body string) error {
		t.Helper()
		mod := t.TempDir()
		writeFiles(t, mod, map[string]string{"go.mod": "module selfkill\n\ngo 1.21\n", "main.go": body})
		return commandRegen{Commands: [][]string{{goBin, "run", "."}}, Log: io.Discard, EmptyDir: t.TempDir()}.Regenerate(context.Background(), mod)
	}
	for sig, wording := range map[string]string{"SIGKILL": "signal: killed", "SIGTERM": "signal: terminated"} {
		under := goRun(t, fmt.Sprintf(selfKill, sig))
		if !killedGenerator(under) || !strings.Contains(fmt.Sprint(under), wording) {
			t.Errorf("go run whose child died of %s: %v (killed: %v) — want a generatorKilled: the child is what an out-of-memory kill hits", sig, under, killedGenerator(under))
		}
	}
	// An interrupt is the operator's: the run is ending, the generator did
	// not die on its own.
	if interrupted := goRun(t, fmt.Sprintf(selfKill, "SIGINT")); killedGenerator(interrupted) {
		t.Errorf("a generator the operator interrupted: %v — want an ordinary error", interrupted)
	}
	if exited := goRun(t, "package main\n\nimport \"os\"\n\nfunc main() { os.Exit(7) }\n"); killedGenerator(exited) || !strings.Contains(fmt.Sprint(exited), "exit status 1") {
		t.Errorf("a generator under go run that fails: %v (killed: %v) — want an ordinary failure", exited, killedGenerator(exited))
	}
	// A process the context killed is the run ending too: it is not read as
	// a generator that died on its own. The process itself, through no
	// shell: a shell's child would hold the pipes after the context killed
	// the shell.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	start := time.Now()
	ctxErr := regen("sleep", "30").Regenerate(ctx, dir)
	cancel()
	if ctxErr == nil || killedGenerator(ctxErr) || time.Since(start) > 20*time.Second {
		t.Fatalf("a generator the context killed: %v (killed: %v, after %s) — want an ordinary error, promptly", ctxErr, killedGenerator(ctxErr), time.Since(start).Round(time.Millisecond))
	}
	failed := regen("sh", "-c", "echo broken >&2; exit 7").Regenerate(context.Background(), dir)
	if killedGenerator(failed) || !strings.Contains(fmt.Sprint(failed), "exit status 7") || !strings.Contains(fmt.Sprint(failed), "broken") {
		t.Fatalf("a failing generator: %v (killed: %v) — want an ordinary failure with its output", failed, killedGenerator(failed))
	}
}

// killedRegen is the golden stand-in plus a generator that dies of a signal,
// deathsLeft times in a row, on the trees where says so — a tree carrying
// kill-gen.txt when nil: it leaves a stray file behind it, as a process killed
// mid-write does. failAfterDeaths has it fail ordinarily on those trees once
// its deaths are spent.
type killedRegen struct {
	goldenRegen
	deathsLeft      int
	deaths          int
	where           func(dir string) bool
	failAfterDeaths bool
	// breakGit has each death leave the worktree without its .git: the tree
	// cannot be put back for a second run. deathDoes runs in the worktree at
	// each death, before the generator reports it: what the dying process
	// left behind.
	breakGit  bool
	deathDoes func(dir string) error
}

func (r *killedRegen) Regenerate(ctx context.Context, dir string) error {
	on := r.where
	if on == nil {
		on = func(dir string) bool { return carries(dir, "kill-gen.txt") }
	}
	if on(dir) {
		if r.deathsLeft > 0 {
			r.deathsLeft--
			r.deaths++
			_ = os.WriteFile(filepath.Join(dir, "stray.txt"), []byte("half-written"), 0o644)
			if r.breakGit {
				_ = os.Rename(filepath.Join(dir, ".git"), filepath.Join(dir, ".git-moved"))
			}
			if r.deathDoes != nil {
				if err := r.deathDoes(dir); err != nil {
					return fmt.Errorf("the dying generator's doing: %w", err)
				}
			}
			return &generatorKilled{command: "go run ./cmd/iterion map gen", err: fmt.Errorf("signal: killed"), output: "runtime: out of memory"}
		}
		if r.failAfterDeaths && r.deaths > 0 {
			return fmt.Errorf("go run ./cmd/iterion map gen: exit status 1: cmd/iterion: undefined: Foo")
		}
	}
	return r.goldenRegen.Regenerate(ctx, dir)
}

// carries reports whether the tree in dir holds every named file.
func carries(dir string, names ...string) bool {
	for _, n := range names {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			return false
		}
	}
	return true
}

// A generator killed by a signal on a pull request's head — an out-of-memory
// kill on a loaded machine — ejected that pull request as if its generators
// failed there. It said nothing about the head: it runs once more on a clean
// checkout, and the pull request rides.
func TestRunDoesNotEjectAPullRequestForAGeneratorKilledOnce(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	p1 := f.pr(1, map[string]string{"b.txt": "b\n"})
	p2 := f.pr(2, map[string]string{"kill-gen.txt": "k\n"})
	regen := &killedRegen{deathsLeft: 1}
	tr := f.train(&markerGate{})
	tr.Regen = regen
	rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
	if err != nil {
		t.Fatal(err)
	}
	if regen.deaths != 1 || rep.Verdict != verdictGreen || !slices.Equal(stepNumbers(rep.Steps), []int{1, 2}) || len(rep.Ejected) != 0 {
		t.Fatalf("deaths %d, verdict %s, steps %v, ejected %+v — want one death and both pull requests riding", regen.deaths, rep.Verdict, stepNumbers(rep.Steps), rep.Ejected)
	}
	// The second run was on a clean checkout: nothing the killed process
	// left is in a gated step.
	for _, s := range rep.Steps {
		if _, code, _ := (&gitRunner{}).runCode(context.Background(), f.dir, "cat-file", "-e", s.Commit+":stray.txt"); code == 0 {
			t.Fatalf("step #%d carries what the killed generator left", s.PR.Number)
		}
	}
}

// Killed twice, the generator still said nothing: the train has no verdict on
// that pull request's derived files, and gives none — it ejects nobody for
// the machine.
func TestRunGivesNoVerdictWhenAGeneratorIsKilledTwice(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	p1 := f.pr(1, map[string]string{"b.txt": "b\n"})
	p2 := f.pr(2, map[string]string{"kill-gen.txt": "k\n"})
	regen := &killedRegen{deathsLeft: 5}
	tr := f.train(&markerGate{})
	tr.Regen = regen
	rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
	if err == nil || !strings.Contains(err.Error(), "killed twice") || !strings.Contains(err.Error(), "no verdict") {
		t.Fatalf("err %v — want no verdict, naming the second death", err)
	}
	if regen.deaths != 2 || len(rep.Ejected) != 0 || rep.Verdict != "" || len(rep.Steps) != 0 {
		t.Fatalf("deaths %d, ejected %+v, verdict %q, steps %v — want two deaths, nobody ejected, no verdict", regen.deaths, rep.Ejected, rep.Verdict, stepNumbers(rep.Steps))
	}
}

// A generator killed while a pull request was squashed onto the lot said
// nothing about the lot with it, and the pull request was ejected as if its
// generators failed there: a machine failure is never a tree's. The lot is
// staged once more and judged again — an ordinary failure the second time is
// the pull request's to answer for — and a second death is no verdict.
func TestRunSquashesOnceMoreWhenAGeneratorIsKilledOnTheLot(t *testing.T) {
	run := func(t *testing.T, regen *killedRegen, log io.Writer) (*fixture, *Report, error) {
		t.Helper()
		f := newFixture(t, map[string]string{"a.txt": "a\n"})
		p1 := f.pr(1, map[string]string{"b.txt": "b\n"})
		p2 := f.pr(2, map[string]string{"kill-on-combo.txt": "k\n"})
		// b.txt comes with #1: the tree carrying both is the lot with #2
		// squashed onto it, never a pull request's own head nor main.
		regen.where = func(dir string) bool { return carries(dir, "b.txt", "kill-on-combo.txt") }
		tr := f.train(&markerGate{})
		tr.Regen = regen
		tr.Log = log
		rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
		return f, rep, err
	}
	t.Run("killed once", func(t *testing.T) {
		regen := &killedRegen{deathsLeft: 1}
		var log bytes.Buffer
		f, rep, err := run(t, regen, &log)
		if err != nil {
			t.Fatal(err)
		}
		// The operator reads which tree the generator died on.
		if said := log.String(); !strings.Contains(said, "ci:train: #2's squash onto the lot: a derived-file generator was killed (go run ./cmd/iterion map gen: signal: killed: runtime: out of memory): trying once more on a restored tree\n") {
			t.Fatalf("the log does not name the tree the generator died on:\n%s", said)
		}
		if regen.deaths != 1 || rep.Verdict != verdictGreen || !slices.Equal(stepNumbers(rep.Steps), []int{1, 2}) || len(rep.Ejected) != 0 {
			t.Fatalf("deaths %d, verdict %s, steps %v, ejected %+v — want one death and both pull requests riding", regen.deaths, rep.Verdict, stepNumbers(rep.Steps), rep.Ejected)
		}
		// The second squash was staged on a clean lot: nothing the killed
		// process left is in a gated step.
		for _, s := range rep.Steps {
			if _, code, _ := (&gitRunner{}).runCode(context.Background(), f.dir, "cat-file", "-e", s.Commit+":stray.txt"); code == 0 {
				t.Fatalf("step #%d carries what the killed generator left", s.PR.Number)
			}
		}
	})
	t.Run("fails for real the second time", func(t *testing.T) {
		_, rep, err := run(t, &killedRegen{deathsLeft: 1, failAfterDeaths: true}, io.Discard)
		if err != nil || rep.Verdict != verdictGreen || !slices.Equal(stepNumbers(rep.Steps), []int{1}) || len(rep.Ejected) != 1 || rep.Ejected[0].PR != 2 {
			t.Fatalf("verdict %s, steps %v, ejected %+v, err %v — want #2 alone ejected", rep.Verdict, stepNumbers(rep.Steps), rep.Ejected, err)
		}
		if reason := rep.Ejected[0].Reason; !strings.Contains(reason, "the derived-file generators fail on the lot with it: ") || !strings.Contains(reason, "undefined: Foo") || strings.Contains(reason, "signal: killed") {
			t.Fatalf("#2 ejected for %q — want its generators' real failure on the lot", reason)
		}
	})
	t.Run("killed twice", func(t *testing.T) {
		regen := &killedRegen{deathsLeft: 5}
		_, rep, err := run(t, regen, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "killed twice") || !strings.Contains(err.Error(), "no verdict") || !strings.Contains(err.Error(), "without #2") {
			t.Fatalf("err %v — want no verdict, naming the second death and how to go on", err)
		}
		if !strings.HasPrefix(err.Error(), "#2's squash onto the lot: ") {
			t.Fatalf("err %v — want it to open on the tree it names, once", err)
		}
		if regen.deaths != 2 || len(rep.Ejected) != 0 || rep.Verdict != "" || len(rep.Steps) != 0 {
			t.Fatalf("deaths %d, ejected %+v, verdict %q, steps %v — want two deaths, nobody ejected, no verdict", regen.deaths, rep.Ejected, rep.Verdict, stepNumbers(rep.Steps))
		}
	})
	// What the train returns when #2's lot cannot be staged again after the
	// kill: an error naming the death and the tree not put back, nobody
	// ejected, no verdict.
	notPutBack := func(t *testing.T, regen *killedRegen, want string) {
		t.Helper()
		_, rep, err := run(t, regen, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "#2's squash onto the lot: a derived-file generator was killed (") || !strings.Contains(err.Error(), "could not be put back to run it again") || !strings.Contains(err.Error(), want) {
			t.Fatalf("err %v — want no verdict, naming the death at #2's squash and what kept the lot from being staged again (%s)", err, want)
		}
		if regen.deaths != 1 || len(rep.Ejected) != 0 || rep.Verdict != "" || len(rep.Steps) != 0 {
			t.Fatalf("deaths %d, ejected %+v, verdict %q, steps %v — want one death, nobody ejected, no verdict", regen.deaths, rep.Ejected, rep.Verdict, stepNumbers(rep.Steps))
		}
	}
	t.Run("the lot cannot be staged again", func(t *testing.T) {
		// The dying process leaves the worktree where its next merge fails
		// alone: the checkout before that merge succeeds.
		notPutBack(t, &killedRegen{deathsLeft: 1, deathDoes: func(dir string) error {
			_, err := (&gitRunner{}).run(context.Background(), dir, "config", "pull.twoHead", "no-such-strategy")
			return err
		}}, "merge --squash exited 1 with no unmerged path")
	})
	t.Run("the lot head moved under the train", func(t *testing.T) {
		// Something commits on the lot's head while the generator lies dead:
		// a version of #2's file that #2 does not carry.
		notPutBack(t, &killedRegen{deathsLeft: 1, deathDoes: func(dir string) error {
			if err := os.WriteFile(filepath.Join(dir, "kill-on-combo.txt"), []byte("moved\n"), 0o644); err != nil {
				return err
			}
			_, err := (&gitRunner{}).run(context.Background(), dir, "commit", "--quiet", "--only", "-m", "moved under the train", "--", "kill-on-combo.txt")
			return err
		}}, "the lot's head moved under the train: #2 now conflicts")
	})
}

// The second run's word is the one the train reads, and only a death earns a
// second run. A pull request whose derived files are stale on its own head is
// still ejected when a generator was killed there first: the list the second
// run found is not lost. A generator that fails is judged once on its tree.
func TestTheSecondRunIsReadAndOnlyADeathGetsOne(t *testing.T) {
	t.Run("stale after a kill", func(t *testing.T) {
		f := newFixture(t, map[string]string{"a.txt": "a\n", "docs/one.md": "one\n"})
		p1 := f.pr(1, map[string]string{"b.txt": "b\n"})
		// #2 adds a page and does not re-pin its map: red on its own CI run.
		p2 := f.prRepin(2, map[string]string{"kill-gen.txt": "k\n", "docs/two.md": "two\n"}, false)
		regen := &killedRegen{deathsLeft: 1}
		tr := f.train(&markerGate{})
		tr.Regen = regen
		rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
		if err != nil || regen.deaths != 1 || rep.Verdict != verdictGreen || !slices.Equal(stepNumbers(rep.Steps), []int{1}) || len(rep.Ejected) != 1 || rep.Ejected[0].PR != 2 {
			t.Fatalf("deaths %d, verdict %s, steps %v, ejected %+v, err %v — want one death on #2's head and #2 alone ejected", regen.deaths, rep.Verdict, stepNumbers(rep.Steps), rep.Ejected, err)
		}
		if reason := rep.Ejected[0].Reason; !strings.Contains(reason, "its derived files are stale on its own head (docs/references/map-docs.md)") {
			t.Fatalf("#2 ejected for %q — want the stale map the second run found", reason)
		}
	})
	t.Run("a failing generator runs once", func(t *testing.T) {
		f := newFixture(t, map[string]string{"a.txt": "a\n"})
		// gen-a.txt and gen-b.txt break the golden stand-in together only:
		// the lot with #2, never a pull request's own head.
		p1 := f.pr(1, map[string]string{"gen-a.txt": "a\n"})
		p2 := f.pr(2, map[string]string{"gen-b.txt": "b\n"})
		tr := f.train(&markerGate{})
		before := f.regen.calls
		rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
		// Five trees are judged — main, two heads, two squashes — and the
		// generator runs once on each: the one it fails on earns no second run.
		if ran := f.regen.calls - before; err != nil || ran != 5 {
			t.Fatalf("the generator ran %d times, err %v — want once on each of the five trees judged", ran, err)
		}
		if rep.Verdict != verdictGreen || !slices.Equal(stepNumbers(rep.Steps), []int{1}) || len(rep.Ejected) != 1 || rep.Ejected[0].PR != 2 || !strings.Contains(rep.Ejected[0].Reason, "the derived-file generators fail on the lot with it: ") {
			t.Fatalf("verdict %s, steps %v, ejected %+v — want #2 alone ejected for its generators' failure on the lot", rep.Verdict, stepNumbers(rep.Steps), rep.Ejected)
		}
	})
}

// A generator killed on a squash whose conflict was a derived file loses
// nothing of its second run: the file is regenerated again and named in the
// step, and the committed map lists every page of the lot.
func TestAKilledGeneratorLosesNoResolvedFileOfTheSquash(t *testing.T) {
	// Each pull request re-pins the map with its own page, sorted before
	// docs/z.md: squashed together, both inserted a line at the same place
	// of the map — a conflict on a derived file, resolved by regeneration.
	f := newFixture(t, map[string]string{"a.txt": "a\n", "docs/z.md": "z\n"})
	p1 := f.pr(1, map[string]string{"docs/a.md": "a\n"})
	p2 := f.pr(2, map[string]string{"kill-on-combo.txt": "k\n", "docs/b.md": "b\n"})
	// docs/a.md comes with #1: the tree carrying it and kill-on-combo.txt is
	// the lot with #2 squashed onto it, never a pull request's own head nor
	// main.
	regen := &killedRegen{deathsLeft: 1, where: func(dir string) bool { return carries(dir, "kill-on-combo.txt", "docs/a.md") }}
	tr := f.train(&markerGate{})
	tr.Regen = regen
	rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
	if err != nil || regen.deaths != 1 || rep.Verdict != verdictGreen || !slices.Equal(stepNumbers(rep.Steps), []int{1, 2}) || len(rep.Ejected) != 0 {
		t.Fatalf("deaths %d, verdict %s, steps %v, ejected %+v, err %v — want one death at #2's squash and both pull requests riding", regen.deaths, rep.Verdict, stepNumbers(rep.Steps), rep.Ejected, err)
	}
	last := rep.Steps[1]
	if !slices.Equal(last.Regenerated, []string{"docs/references/map-docs.md"}) {
		t.Fatalf("step #2 regenerated %q — want the map its conflict was resolved by", last.Regenerated)
	}
	page, err := (&gitRunner{}).run(context.Background(), f.dir, "show", last.Commit+":docs/references/map-docs.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"docs/a.md", "docs/b.md", "docs/z.md"} {
		if !strings.Contains(page, want+" ") {
			t.Fatalf("the map committed for #2 lacks %s:\n%s", want, page)
		}
	}
}

// A generator killed on a head whose tree then cannot be put back — the
// checkout fails — gave no second run: the train says that, not a second
// death, and ejects nobody.
func TestRunGivesNoVerdictWhenAKilledGeneratorsTreeCannotBePutBack(t *testing.T) {
	f := newFixture(t, map[string]string{"a.txt": "a\n"})
	p1 := f.pr(1, map[string]string{"b.txt": "b\n"})
	p2 := f.pr(2, map[string]string{"kill-gen.txt": "k\n"})
	regen := &killedRegen{deathsLeft: 5, breakGit: true}
	tr := f.train(&markerGate{})
	tr.Regen = regen
	rep, err := tr.Run(context.Background(), f.base, []PR{p1, p2})
	if err == nil || !strings.Contains(err.Error(), "#2's head: a derived-file generator was killed (") || !strings.Contains(err.Error(), "could not be put back to run it again") || !strings.Contains(err.Error(), "no verdict") {
		t.Fatalf("err %v — want no verdict, naming the head, the death and the tree not put back", err)
	}
	if strings.Contains(err.Error(), "killed twice") || strings.Contains(err.Error(), "dies there again") {
		t.Fatalf("err %v — the generator died once: the tree is what failed the second time", err)
	}
	if regen.deaths != 1 || len(rep.Ejected) != 0 || rep.Verdict != "" || len(rep.Steps) != 0 {
		t.Fatalf("deaths %d, ejected %+v, verdict %q, steps %v — want one death, nobody ejected, no verdict", regen.deaths, rep.Ejected, rep.Verdict, stepNumbers(rep.Steps))
	}
}

// A generator killed on main itself, before any pull request is judged, ended
// the train with no verdict. It runs once more on a clean checkout of main
// and the train goes on; a second death is still no verdict.
func TestRunRegeneratesMainOnceMoreWhenAGeneratorIsKilledThere(t *testing.T) {
	run := func(t *testing.T, regen *killedRegen) (*Report, error) {
		t.Helper()
		f := newFixture(t, map[string]string{"a.txt": "a\n"})
		p1 := f.pr(1, map[string]string{"b.txt": "b\n"})
		// b.txt comes with the pull request: the tree without it is main.
		regen.where = func(dir string) bool { return !carries(dir, "b.txt") }
		tr := f.train(&markerGate{})
		tr.Regen = regen
		return tr.Run(context.Background(), f.base, []PR{p1})
	}
	t.Run("killed once", func(t *testing.T) {
		regen := &killedRegen{deathsLeft: 1}
		rep, err := run(t, regen)
		if err != nil || regen.deaths != 1 || rep.Verdict != verdictGreen || !slices.Equal(stepNumbers(rep.Steps), []int{1}) {
			t.Fatalf("deaths %d, verdict %s, steps %v, err %v — want one death on main and the lot riding", regen.deaths, rep.Verdict, stepNumbers(rep.Steps), err)
		}
	})
	t.Run("killed twice", func(t *testing.T) {
		regen := &killedRegen{deathsLeft: 5}
		rep, err := run(t, regen)
		if err == nil || !strings.Contains(err.Error(), "main: a derived-file generator was killed twice") || !strings.Contains(err.Error(), "no verdict — rerun the train") {
			t.Fatalf("err %v — want no verdict, naming main and the second death", err)
		}
		if regen.deaths != 2 || len(rep.Ejected) != 0 || rep.Verdict != "" || len(rep.Steps) != 0 {
			t.Fatalf("deaths %d, ejected %+v, verdict %q, steps %v — want two deaths, nobody ejected, no verdict", regen.deaths, rep.Ejected, rep.Verdict, stepNumbers(rep.Steps))
		}
	})
}
