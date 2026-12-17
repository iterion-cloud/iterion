package runview

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	mrand "math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// conflictableRun is a finished local run whose storage branch conflicts
// with main on each of names (file.txt by default), not merged yet, and the
// service and store over it.
func conflictableRun(t *testing.T, names ...string) (svc *Service, st store.RunStore, runID string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	repoDir := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		return strings.TrimSpace(gittest.Run(t, repoDir, args...))
	}
	if len(names) == 0 {
		names = []string{"file.txt"}
	}
	write := func(content string) {
		t.Helper()
		for _, n := range names {
			if err := os.WriteFile(filepath.Join(repoDir, n), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "t@t.t")
	run("config", "user.name", "t")
	run("config", "commit.gpgsign", "false")
	write("alpha\nbravo\n")
	run("add", ".")
	run("commit", "-qm", "base")
	base := run("rev-parse", "HEAD")
	run("checkout", "-qb", "iterion/run/bound")
	write("alpha\nINCOMING\n")
	run("commit", "-qam", "feat")
	storage := run("rev-parse", "HEAD")
	run("checkout", "-q", "main")
	write("alpha\nMAIN\n")
	run("commit", "-qam", "main")
	fs, err := store.New(storeDir, store.WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	runID = "run-bound"
	if _, err := fs.CreateRun(ctx, runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	r, err := fs.LoadRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	r.Worktree, r.RepoRoot, r.WorkDir = true, repoDir, repoDir
	r.BaseCommit, r.FinalCommit, r.FinalBranch = base, storage, "iterion/run/bound"
	r.Status = store.RunStatusFinished
	if err := fs.SaveRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	svc, err = NewService(storeDir, WithLogger(iterlog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	return svc, fs, runID
}

// A merge request whose commit message is longer than a merge records
// (runtime.MaxSquashMessageBytes), or whose target is longer than a branch
// name takes, is refused before any claim: the run is left as found. A
// message of exactly the bound merges, and the conflict records it whole.
func TestPerformMerge_RefusesARequestOverItsBound(t *testing.T) {
	ctx := context.Background()
	for _, req := range []MergeRequest{
		{CommitMessage: strings.Repeat("m", runtime.MaxSquashMessageBytes+1)},
		{MergeInto: strings.Repeat("b", maxMergeTargetBytes+1)},
	} {
		svc, st, runID := conflictableRun(t)
		_, err := svc.PerformMergeCtx(ctx, runID, req)
		if !errors.Is(err, ErrMergeRequestOverBound) {
			t.Fatalf("PerformMergeCtx = %v, want ErrMergeRequestOverBound", err)
		}
		if r, _ := st.LoadRun(ctx, runID); r.MergeStatus != "" || r.PendingMergeMessage != "" {
			t.Fatalf("the refused request left merge_status %q, a %d-byte pending message; want the run as found", r.MergeStatus, len(r.PendingMergeMessage))
		}
	}
	svc, st, runID := conflictableRun(t)
	msg := strings.Repeat("m", runtime.MaxSquashMessageBytes)
	if _, err := svc.PerformMergeCtx(ctx, runID, MergeRequest{CommitMessage: msg}); err == nil || errors.Is(err, ErrMergeRequestOverBound) || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("PerformMergeCtx at the bound = %v, want the merge's conflict", err)
	}
	if r, _ := st.LoadRun(ctx, runID); r.MergeStatus != store.MergeStatusConflicted || r.PendingMergeMessage != msg {
		t.Fatalf("at the bound: merge_status %q, a %d-byte pending message; want conflicted with the whole message", r.MergeStatus, len(r.PendingMergeMessage))
	}
}

// A run whose record holds a pending message or target longer than a merge
// records (written before the bound) is refused by the conflict listing, by
// name: no response the listing's weight admits could carry it. At the
// bound it is served.
func TestGetMergeConflicts_RefusesAPendingFieldOverItsBound(t *testing.T) {
	ctx := context.Background()
	svc, st, runID := conflictableRun(t)
	if _, err := svc.PerformMergeCtx(ctx, runID, MergeRequest{}); err == nil {
		t.Fatal("the fixture merged without a conflict")
	}
	set := func(message, into string) {
		t.Helper()
		r, err := st.LoadRun(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		r.PendingMergeMessage, r.PendingMergeInto = message, into
		if err := st.SaveRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ message, into string }{
		{strings.Repeat("m", maxPendingMergeMessageBytes+1), "main"},
		{"msg", strings.Repeat("b", maxMergeTargetBytes+1)},
	} {
		set(c.message, c.into)
		if res, err := svc.GetMergeConflicts(ctx, runID); err == nil || !strings.Contains(err.Error(), "bytes, over the") {
			t.Fatalf("GetMergeConflicts with a %d-byte message and a %d-byte target = %v, %v; want the refusal", len(c.message), len(c.into), res, err)
		}
	}
	set(strings.Repeat("m", maxPendingMergeMessageBytes), strings.Repeat("b", maxMergeTargetBytes))
	res, err := svc.GetMergeConflicts(ctx, runID)
	if err != nil || len(res.Files) != 1 || len(res.PendingMessage) != maxPendingMergeMessageBytes {
		t.Fatalf("GetMergeConflicts at the bounds = %+v, %v; want file.txt and the whole message", res, err)
	}
}

// randomResponseText draws n pieces weighted toward what encoding/json
// escapes.
func randomResponseText(r *mrand.Rand, n int) string {
	pieces := []string{"a", " ", "\"", "\\", "<", ">", "&", "\n", "\t", "\x00", "\x1f", "\x7f", "é", "😀", " ", "\xff", "<<<<<<< ", "=======", ">>>>>>> "}
	var b strings.Builder
	for range n {
		b.WriteString(pieces[r.IntN(len(pieces))])
	}
	return b.String()
}

// MergeConflictsResponse.AppendJSON writes what encoding/json writes, byte
// for byte, and JSONLen bytes: empty and nil listings, absent and present
// pending fields, random files and hunks.
func TestMergeConflictsResponse_AppendJSONIsTheEncodersOutput(t *testing.T) {
	check := func(res *MergeConflictsResponse) {
		t.Helper()
		want, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if got := res.AppendJSON(nil); string(got) != string(want) {
			t.Fatalf("AppendJSON wrote\n%q\nencoding/json wrote\n%q", got, want)
		}
		if n := res.JSONLen(); n != int64(len(want)) {
			t.Fatalf("JSONLen = %d, encoding/json wrote %d bytes", n, len(want))
		}
	}
	check(&MergeConflictsResponse{})
	check(&MergeConflictsResponse{Files: []runtime.ConflictFile{}})
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	r := mrand.New(mrand.NewPCG(seed, 4))
	for range 500 {
		res := &MergeConflictsResponse{}
		if r.IntN(2) == 0 {
			res.PendingMessage = randomResponseText(r, r.IntN(10))
		}
		if r.IntN(2) == 0 {
			res.PendingMergeInto = randomResponseText(r, r.IntN(5))
		}
		switch r.IntN(3) {
		case 0:
			res.AgentSkipped = []AgentSkippedFile{}
		case 1:
			for range 1 + r.IntN(3) {
				res.AgentSkipped = append(res.AgentSkipped, AgentSkippedFile{Path: randomResponseText(r, r.IntN(4)), Reason: randomResponseText(r, r.IntN(8))})
			}
		}
		for range r.IntN(4) {
			f := runtime.ConflictFile{Path: randomResponseText(r, 1+r.IntN(4)), Content: randomResponseText(r, r.IntN(12)), Hunks: randomHunks(r)}
			if r.IntN(5) == 0 {
				f = runtime.ConflictFile{Path: f.Path, ReadErr: randomResponseText(r, 1+r.IntN(8))}
			}
			res.Files = append(res.Files, f)
		}
		check(res)
	}
}

// randomHunks draws hunks with every field present, absent, nil and empty.
func randomHunks(r *mrand.Rand) []runtime.ConflictHunk {
	if r.IntN(4) == 0 {
		return nil
	}
	lines := func() []string {
		switch r.IntN(4) {
		case 0:
			return nil
		case 1:
			return []string{}
		}
		var out []string
		for range 1 + r.IntN(3) {
			out = append(out, randomResponseText(r, r.IntN(5)))
		}
		return out
	}
	hunks := []runtime.ConflictHunk{}
	for range r.IntN(3) {
		h := runtime.ConflictHunk{StartLine: r.IntN(1 << 20), EndLine: r.IntN(1 << 30), OursLines: lines(), BaseLines: lines(),
			TheirsLines: lines(), ContextBefore: lines(), ContextAfter: lines()}
		if r.IntN(2) == 0 {
			h.OursLabel = randomResponseText(r, r.IntN(3))
		}
		if r.IntN(2) == 0 {
			h.TheirsLabel = randomResponseText(r, r.IntN(3))
		}
		hunks = append(hunks, h)
	}
	return hunks
}

// The resolver shows its model, in listing order, the files whose prompt
// fits its bound, and refuses the others by name with the variable that
// raises it: the prompt it builds stays within the bound.
func TestFitResolverPrompt_ShowsTheModelWhatFitsItsBound(t *testing.T) {
	const max = 64 << 10
	var readable []runtime.ConflictFile
	for _, n := range []struct {
		path string
		size int
	}{{"a.txt", 20 << 10}, {"big.txt", 60 << 10}, {"b.txt", 20 << 10}, {"c.txt", 24 << 10}, {"d.txt", 1 << 10}} {
		readable = append(readable, runtime.ConflictFile{Path: n.path, Content: strings.Repeat("x\n", n.size/2)})
	}
	shown, unread := fitResolverPrompt(readable, nil, max)
	var names []string
	for _, f := range shown {
		names = append(names, f.Path)
	}
	if got := strings.Join(names, ","); got != "a.txt,b.txt,d.txt" {
		t.Fatalf("shown %s, want a.txt,b.txt,d.txt", got)
	}
	if len(unread) != 2 || unread[0].Path != "big.txt" || !strings.HasPrefix(unread[0].Reason, "big.txt ") || unread[1].Path != "c.txt" || !strings.Contains(unread[1].Reason, EnvConflictAgentPromptMB) {
		t.Fatalf("unread = %+v, want big.txt and c.txt refused naming %s", unread, EnvConflictAgentPromptMB)
	}
	prompt, err := buildResolverPrompt(shown)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompt) > max {
		t.Fatalf("the prompt of the shown files is %d bytes, past its %d bound", len(prompt), max)
	}
}

// The weights never wrap: at the cap of every bound they stay positive, and
// the saturating arithmetic holds at math.MaxInt64.
func TestMergeConflictsWeight_NeverWraps(t *testing.T) {
	for _, env := range []string{runtime.EnvConflictMaxFileMB, runtime.EnvConflictMaxTotalMB, EnvConflictAgentPromptMB} {
		t.Setenv(env, "1048576")
	}
	w1, err1 := MergeConflictsWeight(1)
	wa, erra := MergeConflictsAgentWeight()
	if err1 != nil || erra != nil || w1 <= 0 || wa < w1 {
		t.Fatalf("weights at the caps: %d, %v; agent %d, %v; want positive, the agent's the larger", w1, err1, wa, erra)
	}
	if satAdd(math.MaxInt64, 1) != math.MaxInt64 || satMul(math.MaxInt64, 3) != math.MaxInt64 || satMul(3, math.MaxInt64/2) != math.MaxInt64 {
		t.Fatal("the saturating arithmetic wrapped")
	}
	if satAdd(2, 3) != 5 || satMul(0, math.MaxInt64) != 0 || satMul(4, 5) != 20 {
		t.Fatal("the saturating arithmetic is wrong under the limit")
	}
}
