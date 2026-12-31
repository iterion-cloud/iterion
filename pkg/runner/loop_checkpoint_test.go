package runner

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// checkpointRunner is a Runner with a real store, so the timeline event
// every checkpoint writes is exercised rather than stubbed: the ref name
// lives in that event and nowhere else.
func checkpointRunner(t *testing.T, runID string) *Runner {
	t.Helper()
	st, err := store.New(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if serr := st.SaveRun(context.Background(), &store.Run{ID: runID, TenantID: "team-a"}); serr != nil {
		t.Fatalf("seed run: %v", serr)
	}
	return &Runner{cfg: Config{Logger: iterlog.Nop(), Store: st}}
}

// podRun fakes a copy-based driver (kubernetes) over a real directory: the
// sandbox's copy of the run's clone. Every exec runs there for real — the
// checkpoint script, the pack it streams out — and is recorded, so a test
// can say what the sandbox was asked to do. It holds no credential: its
// origin is the forge, unauthenticated, as a pod's would be.
type podRun struct {
	sandbox.Run
	dir   string
	mu    sync.Mutex
	execs [][]string
}

func (p *podRun) Driver() string { return "fake-k8s" }

// ExportWorkspace makes this driver copy-based in the eyes of the observer.
func (p *podRun) ExportWorkspace(context.Context) error { return nil }

func (p *podRun) ExportRunFiles(context.Context) error { return nil }

func (p *podRun) Exec(ctx context.Context, cmd []string, opts sandbox.ExecOpts) (sandbox.ExecResult, error) {
	p.mu.Lock()
	p.execs = append(p.execs, append([]string(nil), cmd...))
	p.mu.Unlock()
	var c *exec.Cmd
	if cmd[0] == "git" {
		c = gittest.Cmd(p.dir, cmd[1:]...)
	} else {
		c = exec.CommandContext(ctx, cmd[0], cmd[1:]...)
		c.Dir = p.dir
		c.Env = gittest.Env()
	}
	var stdout, stderr bytes.Buffer
	c.Stdin = opts.Stdin
	c.Stdout, c.Stderr = io.Writer(&stdout), io.Writer(&stderr)
	if opts.Stdout != nil {
		c.Stdout = opts.Stdout
	}
	if opts.Stderr != nil {
		c.Stderr = opts.Stderr
	}
	err := c.Run()
	res := sandbox.ExecResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if c.ProcessState != nil {
		res.ExitCode = c.ProcessState.ExitCode()
	}
	if _, isExit := err.(*exec.ExitError); isExit {
		err = nil
	}
	return res, err
}

// networkExecs is every exec that asked the sandbox's git to reach a remote.
func (p *podRun) networkExecs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, c := range p.execs {
		joined := strings.Join(c, " ")
		for _, sub := range []string{"push", "fetch", "ls-remote", "clone", "pull"} {
			if isGitSubcommand(joined, sub) || strings.Contains(joined, "git "+sub) || strings.Contains(joined, " "+sub+" origin") {
				out = append(out, joined)
				break
			}
		}
	}
	return out
}

// checkpointFixture is a run whose sandbox is a copy-based pod: a private
// https forge, the host clone as prepareRepoWorkspace leaves it (cloned with
// the forge header in git's environment, no credential kept), and the pod's
// copy of it.
type checkpointFixture struct {
	forge *gittest.Forge
	host  string
	pod   *podRun
	r     *Runner
	o     sandboxObserverOpts
	ctx   context.Context
	logs  *bytes.Buffer
}

func newCheckpointFixture(t *testing.T, runID string) *checkpointFixture {
	t.Helper()
	forge := noStoreForge(t)
	root := t.TempDir()
	host := filepath.Join(root, "host")
	gittest.Run(t, "", "-c", "http.extraHeader=AUTHORIZATION: "+gitlib.BasicAuthorization(cloneCredTestToken),
		"clone", "--quiet", forge.URL(), host)
	pod := filepath.Join(root, "pod")
	gittest.Run(t, "", "clone", "--quiet", host, pod)
	gittest.Run(t, pod, "remote", "set-url", "origin", forge.URL())
	r := checkpointRunner(t, runID)
	var logs bytes.Buffer
	r.cfg.Logger = iterlog.New(iterlog.LevelInfo, &logs)
	return &checkpointFixture{
		forge: forge, host: host, pod: &podRun{dir: pod}, r: r, logs: &logs,
		ctx: cloneCredCtx(t, "forge_token", forge.URL()),
		o: sandboxObserverOpts{runID: runID, tenantID: "team-a", checkpoint: true,
			hostClone: host, repoURL: forge.URL()},
	}
}

func (f *checkpointFixture) ref() string {
	return "refs/heads/iterion/run-" + f.o.runID + "-checkpoint"
}

func (f *checkpointFixture) tick(last string) string {
	return f.r.checkpointWorkspaceOnce(f.ctx, f.o, f.pod, last)
}

// write puts content at name in the pod's working tree, uncommitted.
func (f *checkpointFixture) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.pod.dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// pushes counts the pushes the forge received.
func (f *checkpointFixture) pushes() int {
	n := 0
	for _, req := range f.forge.Requests() {
		if strings.HasPrefix(req, "POST ") && strings.HasSuffix(req, "/git-receive-pack") {
			n++
		}
	}
	return n
}

// plantOnForge writes a commit that neither the host clone nor the pod holds
// straight into the forge's repository, at ref, and returns it: what a
// previous runner generation left there.
func (f *checkpointFixture) plantOnForge(t *testing.T, ref, content string) string {
	t.Helper()
	work := t.TempDir()
	gittest.Run(t, work, "clone", "--quiet", f.forge.Bare(), "w")
	w := filepath.Join(work, "w")
	if err := os.WriteFile(filepath.Join(w, "previous-generation.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, w, "add", "-A")
	gittest.Run(t, w, "commit", "--quiet", "-m", "a previous generation's checkpoint")
	sha := gittest.Run(t, w, "rev-parse", "HEAD")
	gittest.Run(t, w, "push", "--quiet", "--force", "origin", "HEAD:"+ref)
	return sha
}

// supersededRefs lists the forge's -superseded- copies.
func (f *checkpointFixture) supersededRefs(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(gittest.Run(t, f.forge.Bare(), "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/"), "\n") {
		if strings.Contains(line, "-superseded-") {
			out = append(out, line)
		}
	}
	return out
}

// The checkpoint is built in the sandbox and pushed from the host: the
// commit's objects cross the exec stream into the host clone, and the host
// clone pushes them with the run's clone credential presented through
// git's environment. The sandbox is never asked to reach a remote — it holds
// no credential, and the run's git gateway refuses `iterion/run-*` refs to
// the agent by design.
func TestCheckpointIsPushedFromTheHostNeverFromTheSandbox(t *testing.T) {
	f := newCheckpointFixture(t, "R1")
	f.write(t, "uncommitted.txt", "eight hours of work\n")

	last := f.tick("")
	if last == "" {
		t.Fatalf("the checkpoint did not land; the runner said:\n%s", f.logs.String())
	}
	sha := f.forge.Ref(f.ref())
	if sha == "" {
		t.Fatalf("the forge holds no %s; the runner said:\n%s", f.ref(), f.logs.String())
	}
	if got := gittest.Run(t, f.forge.Bare(), "show", sha+":uncommitted.txt"); got != "eight hours of work" {
		t.Fatalf("the pushed checkpoint does not carry the uncommitted work: %q", got)
	}
	if net := f.pod.networkExecs(); len(net) != 0 {
		t.Fatalf("the sandbox was asked to reach a remote: %q", net)
	}
	// The host clone gained the objects, and no credential.
	if _, err := os.Stat(filepath.Join(f.host, ".git", gitlib.CredentialStoreFile)); !os.IsNotExist(err) {
		t.Fatalf("the host clone carries a credential store (stat: %v)", err)
	}
	assertNoTokenBytes(t, f.host, cloneCredTestToken)
}

// TestCheckpointOncePushesOnlyWhatMoved pins the cadence's cost: a tick
// that finds the same work as the last one pushes nothing, so a run that
// sits idle for hours costs one exec per tick and no network.
func TestCheckpointOncePushesOnlyWhatMoved(t *testing.T) {
	f := newCheckpointFixture(t, "R1")
	f.write(t, "work.txt", "one\n")
	last := f.tick("")
	if last == "" || f.pushes() != 1 {
		t.Fatalf("first checkpoint must push: last=%q pushes=%d\n%s", last, f.pushes(), f.logs.String())
	}
	if last = f.tick(last); f.pushes() != 1 {
		t.Fatalf("an unchanged tree must not push again: %d pushes", f.pushes())
	}
	f.write(t, "work.txt", "two\n")
	moved := f.tick(last)
	if moved == last || f.pushes() != 2 {
		t.Fatalf("a moved tree must push: last=%q -> %q, pushes=%d", last, moved, f.pushes())
	}
}

// TestCheckpointOnceComparesTheWorkNotTheCommit pins what "nothing moved"
// means. A checkpoint commit embeds a timestamp, so a dirty tree that has
// STOPPED changing still yields a fresh sha every tick. Comparing the commit
// force-pushed the target repository every ten minutes for identical content
// — and, worse, emitted an event each time: every event re-arms stall
// detection, so a run stuck with a dirty workspace would have read as alive
// forever, the safety net blinding the alarm it was laid beside. And a new
// HEAD over the SAME tree — the run committed exactly what was checkpointed —
// must push: the history that carries the content is what a resume reads.
func TestCheckpointOnceComparesTheWorkNotTheCommit(t *testing.T) {
	f := newCheckpointFixture(t, "R1")
	f.write(t, "work.txt", "dirty\n")
	last := f.tick("")
	for i := 0; i < 2; i++ {
		last = f.tick(last)
	}
	if n := f.pushes(); n != 1 {
		t.Fatalf("an unchanged workspace pushed %d times — the comparison is on the commit, not the work", n)
	}
	gittest.Run(t, f.pod.dir, "add", "-A")
	gittest.Run(t, f.pod.dir, "commit", "--quiet", "-m", "the run commits what was checkpointed")
	if f.tick(last); f.pushes() != 2 {
		t.Fatalf("a new commit over an unchanged tree must be preserved: %d pushes", f.pushes())
	}
	if got, want := f.forge.Ref(f.ref()), gittest.Run(t, f.pod.dir, "rev-parse", "HEAD"); got != want {
		t.Fatalf("the checkpoint ref is at %s, want the run's new HEAD %s (a clean tree checkpoints HEAD itself)", got, want)
	}
}

// TestCheckpointOnceKeepsTheLastGoodOnAFailedPush: a failed push must not
// record the work as preserved, or the next tick would skip it and the work
// would be lost with the pod anyway — silently, which is the failure mode
// this whole file exists against.
func TestCheckpointOnceKeepsTheLastGoodOnAFailedPush(t *testing.T) {
	f := newCheckpointFixture(t, "R1")
	f.write(t, "work.txt", "one\n")
	f.forge.Refuse("git-receive-pack", true)
	if last := f.tick(""); last != "" {
		t.Fatalf("a failed push must not read as preserved, got %q", last)
	}
	if !strings.Contains(f.logs.String(), "FAILED") {
		t.Fatalf("a failed push must be said:\n%s", f.logs.String())
	}
	f.forge.Refuse("git-receive-pack", false)
	if last := f.tick(""); last == "" || f.forge.Ref(f.ref()) == "" {
		t.Fatalf("the next tick must try again and land: last=%q\n%s", last, f.logs.String())
	}
}

// isGitSubcommand matches the subcommand of a logged git invocation the way
// git reads it: after `git` and any number of `-c <name>=<value>` global
// options. The checkpoint's git runs hookless, so its argv opens with the
// two options.
func isGitSubcommand(script, sub string) bool {
	fields := strings.Fields(script)
	if len(fields) == 0 || fields[0] != "git" {
		return false
	}
	i := 1
	for i+1 < len(fields) && fields[i] == "-c" {
		i += 2
	}
	return i < len(fields) && fields[i] == sub
}

// TestCheckpointOnceIsQuietWhenThereIsNothingToHold: exit 3 is the script
// saying "no repository, or no commit to parent a checkpoint on" — a state,
// not a failure, and it must not push or warn every tick for a whole run.
func TestCheckpointOnceIsQuietWhenThereIsNothingToHold(t *testing.T) {
	var buf bytes.Buffer
	r := checkpointRunner(t, "R1")
	r.cfg.Logger = iterlog.New(iterlog.LevelWarn, &buf)
	run := &nothingToHoldRun{}
	o := sandboxObserverOpts{runID: "R1", tenantID: "team-a"}
	last := r.checkpointWorkspaceOnce(context.Background(), o, run, "")
	if last != "" || run.pushed {
		t.Fatalf("nothing to hold must be a quiet no-op: last=%q pushed=%v", last, run.pushed)
	}
	if buf.Len() != 0 {
		t.Fatalf("a state is not a failure: warning every tick for a whole run would bury the ticks that matter, got %q", buf.String())
	}
	// A real failure to READ the tree, by contrast, is said: that one is
	// the operator's signal that the net is not being laid.
	run.exitCode = 1
	r.checkpointWorkspaceOnce(context.Background(), o, run, "")
	if !strings.Contains(buf.String(), "cannot read the sandbox tree") {
		t.Fatalf("a failed read must be reported, got %q", buf.String())
	}
}

type nothingToHoldRun struct {
	sandbox.Run
	pushed   bool
	exitCode int // 0 = the script's "nothing to hold" (3)
}

func (f *nothingToHoldRun) Driver() string                        { return "fake-k8s" }
func (f *nothingToHoldRun) ExportWorkspace(context.Context) error { return nil }
func (f *nothingToHoldRun) ExportRunFiles(context.Context) error  { return nil }
func (f *nothingToHoldRun) Exec(_ context.Context, cmd []string, _ sandbox.ExecOpts) (sandbox.ExecResult, error) {
	var joined string
	if len(cmd) > 1 && cmd[0] == "sh" {
		joined = cmd[2]
	} else {
		joined = strings.Join(cmd, " ")
	}
	if isGitSubcommand(joined, "push") {
		f.pushed = true
	}
	if f.exitCode != 0 {
		return sandbox.ExecResult{ExitCode: f.exitCode, Stderr: []byte("fatal: not a git repository")}, nil
	}
	return sandbox.ExecResult{ExitCode: 3, Stderr: []byte("no-commit-yet")}, nil
}

// TestCheckpointScriptPreservesTheTreeAndTouchesNothing is the one that
// matters: the script runs against a REAL repository, and the run's own
// history must come out of it byte-identical. A checkpoint that moved HEAD,
// wrote the index, or staged the agent's work would be a runner committing
// on behalf of the party a gate judges.
func TestCheckpointScriptPreservesTheTreeAndTouchesNothing(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	ws := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		return gittest.Run(t, ws, args...)
	}
	git("init", "-q", "-b", "main")
	git("config", "user.email", "lot@run")
	git("config", "user.name", "the lot")
	if err := os.WriteFile(filepath.Join(ws, "committed.txt"), []byte("landed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-qm", "the lot's own commit")
	head := git("rev-parse", "HEAD")

	// Eight hours of uncommitted work, in one file and one staged change.
	if err := os.WriteFile(filepath.Join(ws, "uncommitted.txt"), []byte("the work that would be lost\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "committed.txt"), []byte("landed, then edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "committed.txt")
	statusBefore := git("status", "--porcelain")
	indexBefore := git("rev-parse", ":committed.txt")

	sh := exec.Command("sh", "-c", checkpointScript)
	sh.Dir = ws
	sh.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := sh.Output()
	if err != nil {
		t.Fatalf("checkpoint script: %v (%s)", err, out)
	}
	state, sha := checkpointState(string(out))
	if sha == head || state == "" {
		t.Fatalf("a dirty tree must produce a checkpoint commit, not HEAD: state=%q sha=%q", state, sha)
	}
	if state != head+" "+git("rev-parse", sha+"^{tree}") {
		t.Fatalf("the state must be (HEAD, tree) — what a second tick compares: %q", state)
	}
	// The property the comparison rests on: over an UNCHANGED dirty tree the
	// state is stable while the commit is not (commit-tree stamps a time).
	sh2 := exec.Command("sh", "-c", checkpointScript)
	sh2.Dir = ws
	// git stamps a commit to the SECOND, so two back-to-back ticks land on
	// the same sha and the property would be invisible. Production ticks are
	// ten minutes apart; here the second one's date is pinned, so the
	// difference is deterministic instead of clock-dependent. It was a
	// t.Skip — which calls runtime.Goexit and took the NINE assertions below
	// with it, on essentially every run (measured: 3/3 skipped), turning the
	// guard this test exists for into a green no-op (review finding).
	sh2.Env = append(append([]string(nil), sh.Env...),
		"GIT_AUTHOR_DATE=2023-11-14T22:23:20+00:00",
		"GIT_COMMITTER_DATE=2023-11-14T22:23:20+00:00")
	out2, err2 := sh2.Output()
	if err2 != nil {
		t.Fatalf("second tick: %v (%s)", err2, out2)
	}
	state2, sha2 := checkpointState(string(out2))
	if state2 != state {
		t.Fatalf("an unchanged workspace changed state: %q -> %q", state, state2)
	}
	if sha2 == sha {
		t.Fatalf("a second tick over an unchanged workspace must still yield a NEW commit sha — the state, not the commit, is what a tick may compare")
	}

	// The run's own state: untouched, in all three places it lives.
	if got := git("rev-parse", "HEAD"); got != head {
		t.Fatalf("the checkpoint moved HEAD: %s -> %s", head, got)
	}
	if got := git("status", "--porcelain"); got != statusBefore {
		t.Fatalf("the checkpoint changed the working tree state:\n%s\n---\n%s", statusBefore, got)
	}
	if got := git("rev-parse", ":committed.txt"); got != indexBefore {
		t.Fatalf("the checkpoint wrote the run's index: %s -> %s", indexBefore, got)
	}
	if got := git("branch", "--contains", sha); got != "" {
		t.Fatalf("the checkpoint commit is reachable from a branch: %q", got)
	}

	// And it holds what would have been lost, under iterion's name.
	if got := git("show", sha+":uncommitted.txt"); got != "the work that would be lost" {
		t.Fatalf("the checkpoint does not carry the uncommitted file: %q", got)
	}
	if got := git("show", sha+":committed.txt"); got != "landed, then edited" {
		t.Fatalf("the checkpoint does not carry the edit: %q", got)
	}
	if got := git("log", "-1", "--format=%ae", sha); got != "checkpoint@iterion.invalid" {
		t.Fatalf("a checkpoint must not wear the run's identity, got %q", got)
	}
	if got := git("rev-parse", sha+"^"); got != head {
		t.Fatalf("the checkpoint must be parented on the run's HEAD, got %s", got)
	}

	// A clean tree has nothing uncommitted to hold: the script prints HEAD,
	// so the commits still leave the pod and no empty commit is created.
	git("add", "-A")
	git("commit", "-qm", "the lot commits its work")
	head2 := git("rev-parse", "HEAD")
	sh3 := exec.Command("sh", "-c", checkpointScript)
	sh3.Dir = ws
	sh3.Env = sh.Env
	out3, err := sh3.Output()
	if err != nil {
		t.Fatalf("checkpoint script on a clean tree: %v (%s)", err, out3)
	}
	if _, got := checkpointState(string(out3)); got != head2 {
		t.Fatalf("a clean tree must checkpoint HEAD itself, got %q want %q", got, head2)
	}
}

// TestCheckpointsWorkspaceOnlyWhereWorkCanBeLost pins both gates. The
// first: a bind-mount driver's work is already on the host disk, which
// outlives the container — a checkpoint there preserves nothing and costs
// a push every ten minutes. The second: a subbot child under a SHARED
// sandbox is handed its parent's handle, so a second loop would push the
// same tree under a second name and tell two stories about one workspace.
// And a run with no host clone has nowhere to push from: the checkpoint is
// pushed from the host, never from the sandbox.
func TestCheckpointsWorkspaceOnlyWhereWorkCanBeLost(t *testing.T) {
	copyBased := &podRun{}
	bindMount := fakeSandboxRun{}
	owner := sandboxObserverOpts{runID: "R1", checkpoint: true, hostClone: "/host/clone", repoURL: "https://forge.example/o/r.git"}
	child := sandboxObserverOpts{runID: "R2"}
	noClone := sandboxObserverOpts{runID: "R3", checkpoint: true}

	if !checkpointsWorkspace(copyBased, owner) {
		t.Fatal("a copy-based sandbox owned by this run must be checkpointed: its work is unreachable until teardown")
	}
	if checkpointsWorkspace(bindMount, owner) {
		t.Fatal("a bind-mount workspace lives on the host and survives the container — nothing to preserve")
	}
	if checkpointsWorkspace(copyBased, child) {
		t.Fatal("a shared child must not open a second loop on its parent's pod")
	}
	if checkpointsWorkspace(copyBased, noClone) {
		t.Fatal("a run with no host clone has nowhere to push a checkpoint from")
	}
}

// A checkpoint ref is force-pushed to ONE name per run, so the first push of a
// new runner generation destroys what the previous one left. That is harmless
// when the resume continued the same tree and irreversible when it did not —
// measured 08/09: a sandbox died mid-gate, the workspace export died with it,
// the resume reset the tree to the run's LAUNCH ref, and ten minutes later the
// checkpoint of that reset tree replaced the pre-crash one. The dead attempt's
// work survived only because it was fetched by hand in the gap, out of an
// object already unreferenced and waiting for GC.
func TestCheckpointPreservesWhatANewGenerationWouldErase(t *testing.T) {
	t.Run("a differing ref is copied aside FIRST, then overwritten", func(t *testing.T) {
		f := newCheckpointFixture(t, "R1")
		prev := f.plantOnForge(t, f.ref(), "the pre-crash work\n")
		f.write(t, "work.txt", "the reset tree's work\n")

		// last == "" is the generation's first push: the destructive one.
		if last := f.tick(""); last == "" {
			t.Fatalf("the checkpoint did not land:\n%s", f.logs.String())
		}
		// The copy names the previous commit by a name of its own. It could
		// only be fetched while the ref still pointed at it — the forge
		// serves no unreferenced sha — so its presence proves the copy came
		// BEFORE the force-push.
		keep := "refs/heads/iterion/run-R1-checkpoint-superseded-" + shortSHA(prev)
		if got := f.forge.Ref(keep); got != prev {
			t.Fatalf("the previous generation's checkpoint was not preserved at %s (got %q):\n%s", keep, got, f.logs.String())
		}
		if got := f.forge.Ref(f.ref()); got == "" || got == prev {
			t.Fatalf("the checkpoint ref was not overwritten with the new work: %q", got)
		}
		if net := f.pod.networkExecs(); len(net) != 0 {
			t.Fatalf("the sandbox was asked to reach a remote: %q", net)
		}
	})

	t.Run("nothing is copied when there is nothing to lose", func(t *testing.T) {
		// First generation: the ref does not exist.
		f := newCheckpointFixture(t, "R2")
		f.write(t, "work.txt", "first\n")
		f.tick("")
		if got := f.supersededRefs(t); len(got) != 0 {
			t.Fatalf("first generation: preserved a ref that was not at risk: %v", got)
		}
		// The ref already holds what this generation writes: a clean tree
		// checkpoints HEAD itself, so a second generation over the same
		// HEAD writes the very commit the ref holds.
		g := newCheckpointFixture(t, "R3")
		g.write(t, "work.txt", "committed\n")
		gittest.Run(t, g.pod.dir, "add", "-A")
		gittest.Run(t, g.pod.dir, "commit", "--quiet", "-m", "the run's commit")
		g.tick("")
		g.tick("")
		if got := g.supersededRefs(t); len(got) != 0 {
			t.Fatalf("the ref held the commit about to be written, and was copied aside anyway: %v", got)
		}
	})

	t.Run("only the FIRST push of a generation pays for it", func(t *testing.T) {
		f := newCheckpointFixture(t, "R4")
		f.plantOnForge(t, f.ref(), "generation one\n")
		f.write(t, "work.txt", "a\n")
		last := f.tick("")
		// Something else moves the ref between two ticks of this
		// generation: the copy is a per-generation cost, not a per-tick one.
		f.plantOnForge(t, f.ref(), "moved meanwhile\n")
		f.write(t, "work.txt", "b\n")
		f.tick(last)
		if got := f.supersededRefs(t); len(got) != 1 {
			t.Fatalf("want the one copy of the first tick, got %v", got)
		}
	})

	t.Run("a failed copy does not stop the checkpoint", func(t *testing.T) {
		f := newCheckpointFixture(t, "R5")
		f.plantOnForge(t, f.ref(), "generation one\n")
		hook := filepath.Join(f.forge.Bare(), "hooks", "pre-receive")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nwhile read old new ref; do case $ref in *-superseded-*) echo refused >&2; exit 1;; esac; done\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		f.write(t, "work.txt", "a\n")
		// Best-effort by construction: a run's outcome is decided by its
		// nodes, never by whether its safety net could be laid.
		if last := f.tick(""); last == "" {
			t.Fatalf("the checkpoint must still land when the copy fails:\n%s", f.logs.String())
		}
		if !strings.Contains(f.logs.String(), "could NOT preserve") {
			t.Fatalf("a failed copy must be said:\n%s", f.logs.String())
		}
	})
}

// An UNREADABLE ref is not an ABSENT one, and conflating them destroys the
// very checkpoint this preservation exists to save: a failed read of the ref
// must SAY so — a silent one is indistinguishable from "the ref does not
// exist, the force-push destroys nothing" — and the checkpoint still lands,
// because refusing to preserve the new work when the old could not be read
// trades one loss for another.
func TestCheckpointDoesNotReadAFailedProbeAsAnEmptyRef(t *testing.T) {
	f := newCheckpointFixture(t, "R6")
	f.plantOnForge(t, f.ref(), "unreadable generation\n")
	f.forge.Refuse("git-upload-pack", true)
	f.write(t, "work.txt", "a\n")

	if last := f.tick(""); last == "" {
		t.Fatalf("the checkpoint must still land:\n%s", f.logs.String())
	}
	if !strings.Contains(f.logs.String(), "cannot read") {
		t.Fatalf("a failed read must SAY so:\n%s", f.logs.String())
	}
}
