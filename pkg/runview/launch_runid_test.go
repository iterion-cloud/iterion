package runview

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// teamBlindAssertStore watches the FIRST run read the service makes — a
// launch's taken-id lookup or a keyed submission's lookup of the run its key
// derives, each the first store read of its gesture, reaching the store
// first as the read door's header observation — and counts the ways its
// context is not team-blind. It counts rather than fails: a probe error would
// reach the code it probes as a lookup failure, which refuses the launch for
// another reason than the one judged, and the engine's own later loads
// (unstamped, unfiltered, by design) must pass through untouched.
type teamBlindAssertStore struct {
	store.RunStore
	seen    atomic.Bool
	badCtxs atomic.Int64
}

// judge counts ctx when it is the first run read's and not team-blind.
func (s *teamBlindAssertStore) judge(ctx context.Context) {
	if s.seen.CompareAndSwap(false, true) {
		if _, ok := store.TenantFromContext(ctx); ok {
			s.badCtxs.Add(1)
		}
		if !store.IsWithoutTenantFilter(ctx) {
			s.badCtxs.Add(1)
		}
	}
}

// ObserveRunDataHeader is the read door's first access to a run: the
// wrapped store's header observation, judged.
func (s *teamBlindAssertStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	s.judge(ctx)
	return store.ObserveRunDataHeader(ctx, s.RunStore, id)
}

func (s *teamBlindAssertStore) LoadRun(ctx context.Context, id string) (*store.Run, error) {
	s.judge(ctx)
	return s.RunStore.LoadRun(ctx, id)
}

// The launch's taken-id lookup runs team-blind: it must see every team's
// runs, which is what makes a taken id a conflict whatever team holds it.
// A filesystem store ignores the context entirely, so this counter is the
// only witness the wiring has.
func TestLaunch_TheTakenIDLookupIsTeamBlind(t *testing.T) {
	dir := t.TempDir()
	botPath := filepath.Join(dir, "demo.bot")
	if err := os.WriteFile(botPath, []byte("workflow demo:\n  entry: done\n"), 0o600); err != nil {
		t.Fatalf("write bot: %v", err)
	}
	fs, err := store.New(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	probe := &teamBlindAssertStore{RunStore: fs}
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithStore(probe), WithWorkDir(gittest.SourceRepo(t)))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	// A STAMPED parent: the lookup must shed the caller's stamp as well as
	// lift the filter. Launched from a bare context, this test cannot see a
	// wiring that keeps the stamp — which is the half that silently
	// re-scopes the check to the caller's team.
	res, err := svc.Launch(store.WithTenant(context.Background(), "team-a"), LaunchSpec{FilePath: botPath, RunID: "team-blind-fresh"})
	if err != nil {
		t.Fatalf("launch with an explicit fresh id: %v", err)
	}
	<-res.Done
	if !probe.seen.Load() {
		t.Fatal("the launch never performed its taken-id lookup")
	}
	if n := probe.badCtxs.Load(); n != 0 {
		t.Fatalf("the taken-id lookup was not team-blind (%d bad context(s))", n)
	}
}

// A keyed submission's lookup of the run its key derives runs team-blind
// like the taken-id lookup: the derived id is judged against the run that
// holds it in ANY team. The caller's context is stamped with a tenant, which
// the lookup must shed; a filesystem store ignores the context entirely, so
// the counter is the only witness the wiring has.
func TestAnswerSubmission_TheKeyedRunLookupIsTeamBlind(t *testing.T) {
	dir := t.TempDir()
	fs, err := store.New(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	probe := &teamBlindAssertStore{RunStore: fs}
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithStore(probe))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	spec := LaunchSpec{SubmissionKey: "team-blind-key"}
	res, err := svc.AnswerSubmission(store.WithIdentity(context.Background(), "team-a", "owner-1"), &spec)
	if err != nil || res != nil {
		t.Fatalf("AnswerSubmission over a key no run holds = %+v, %v; want the launch still owed (nil, nil)", res, err)
	}
	if !probe.seen.Load() {
		t.Fatal("the submission never looked up the run its key derives")
	}
	if n := probe.badCtxs.Load(); n != 0 {
		t.Fatalf("the keyed submission's run lookup was not team-blind (%d bad context(s))", n)
	}
}

// A caller-supplied run id names a run in ANY team, so it must be refused
// when that id is already taken — before the launch reaches the credential
// pool, which acts on the id. A fresh id still launches.
func TestLaunch_RefusesARunIDAnotherRunAlreadyUses(t *testing.T) {
	dir := t.TempDir()
	botPath := filepath.Join(dir, "demo.bot")
	if err := os.WriteFile(botPath, []byte("workflow demo:\n  entry: done\n"), 0o600); err != nil {
		t.Fatalf("write bot: %v", err)
	}
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithWorkDir(gittest.SourceRepo(t)))

	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	res, err := svc.Launch(context.Background(), LaunchSpec{FilePath: botPath})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if res.RunID == "" {
		t.Fatal("generated run id is empty")
	}

	_, err = svc.Launch(context.Background(), LaunchSpec{FilePath: botPath, RunID: res.RunID})
	if !errors.Is(err, ErrRunIDTaken) {
		t.Fatalf("relaunch with the taken id %s = %v, want ErrRunIDTaken", res.RunID, err)
	}

	// A deleted run's id stays taken: its tombstone still conflicts at the
	// save, and the refusal says so before the pool acts on the id.
	del, err := store.New(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := del.DeleteRun(context.Background(), res.RunID); err != nil {
		t.Fatalf("delete run: %v", err)
	}
	if _, err := svc.Launch(context.Background(), LaunchSpec{FilePath: botPath, RunID: res.RunID}); !errors.Is(err, ErrRunIDTaken) {
		t.Fatalf("launch with a deleted run's id = %v, want ErrRunIDTaken", err)
	}

	fresh, err := svc.Launch(context.Background(), LaunchSpec{FilePath: botPath, RunID: "launch-runid-fresh"})
	if err != nil {
		t.Fatalf("launch with a fresh id: %v", err)
	}
	if fresh.RunID != "launch-runid-fresh" {
		t.Errorf("run id = %q, want the requested one", fresh.RunID)
	}
	<-res.Done
	<-fresh.Done
}

// headerBlindStore is a run store that observes no run header: the filesystem
// store held as a bare store.RunStore, without its header capability
// (store.RunDataHeaderStore) and unwrapping to nothing.
type headerBlindStore struct {
	store.RunStore
}

// A caller-chosen run id is free only when the taken-id lookup finds no run.
// A lookup that cannot tell — on a store that observes no run header, the
// read door refuses with store.ErrRunDataCapability — refuses the launch with
// that cause, before the launch acts on the id: the bot it names is never
// compiled, and no run is created under the id.
func TestLaunch_ATakenIDLookupThatCannotTellRefusesTheLaunch(t *testing.T) {
	dir := t.TempDir()
	fs, err := store.New(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	blind := headerBlindStore{RunStore: fs}
	if store.AsRunDataHeaderStore(blind) != nil {
		t.Fatal("fixture: the store observes run headers")
	}
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithStore(blind), WithWorkDir(t.TempDir()))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	missingBot := filepath.Join(dir, "missing.bot")
	res, err := svc.Launch(context.Background(), LaunchSpec{FilePath: missingBot, RunID: "header-blind"})
	if res != nil && res.Done != nil {
		<-res.Done
	}
	if !errors.Is(err, store.ErrRunDataCapability) || errors.Is(err, ErrRunIDTaken) {
		t.Fatalf("launch under a run id a header-blind store cannot look up = %v, want the lookup's %v", err, store.ErrRunDataCapability)
	}
	if _, err := fs.LoadRun(context.Background(), "header-blind"); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("the refused launch left a run under its id (LoadRun = %v)", err)
	}
}

// irBlobSeamStore is a filesystem run store that also offers the IR blob
// seam (store.AsIRBlobStore), the capability that gives a store an IR blob
// key space, as the cloud store has.
type irBlobSeamStore struct {
	store.RunStore
}

func (irBlobSeamStore) PutIRBlob(context.Context, string, []byte) (string, error) {
	return "", errors.New("irBlobSeamStore: no IR blob is stored in this test")
}

func (irBlobSeamStore) GetIRBlob(context.Context, string) ([]byte, error) {
	return nil, os.ErrNotExist
}

func (irBlobSeamStore) IRBlobBackend() string { return "s3" }

// On a store with an IR blob key space, a caller-chosen run id carrying the
// IR blob infix would name another run's IR object — its compiled IR's
// content id, its bundle snapshot — as its own legacy key: its tenant could
// read the object and its deletion would delete it. One ending with
// "-bundle" would have its IR objects swept by the deletion of the run named
// before that ending. The launch refuses both as reserved, before any run
// exists under them.
func TestLaunch_RefusesARunIDCarryingTheIRBlobInfix(t *testing.T) {
	dir := t.TempDir()
	botPath := filepath.Join(dir, "demo.bot")
	if err := os.WriteFile(botPath, []byte("workflow demo:\n  entry: done\n"), 0o600); err != nil {
		t.Fatalf("write bot: %v", err)
	}
	fs, err := store.New(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	seam := irBlobSeamStore{RunStore: fs}
	if store.AsIRBlobStore(seam) == nil {
		t.Fatal("the test store offers no IR blob seam")
	}
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithStore(seam), WithWorkDir(gittest.SourceRepo(t)))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	const victim = "019ac3d2-7f1e-7c4b-9a0e-2b5c8d1e4f60"
	digest := strings.Repeat("ab", 32)
	contentID, err := store.IRContentLogicalID(victim, digest, rand.Reader)
	if err != nil {
		t.Fatalf("IRContentLogicalID: %v", err)
	}
	for _, id := range []string{contentID, victim + "-bundle-" + digest, victim + "-bundle", "x-bundle"} {
		res, err := svc.Launch(context.Background(), LaunchSpec{FilePath: botPath, RunID: id})
		if res != nil && res.Done != nil {
			<-res.Done
		}
		if !errors.Is(err, ErrRunIDReserved) {
			t.Fatalf("launch with the run id %q = %v, want ErrRunIDReserved", id, err)
		}
		if _, err := fs.LoadRun(context.Background(), id); !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("the refused launch left a run under %q (LoadRun = %v)", id, err)
		}
	}
}

// A local store has no IR blob key space, so no run id of it can name
// another run's IR object: a local launch takes a run id that carries the
// IR blob infix or ends with "-bundle", as `iterion run --run-id` does.
func TestLaunch_LocalStoreTakesARunIDCarryingTheIRBlobInfix(t *testing.T) {
	dir := t.TempDir()
	botPath := filepath.Join(dir, "demo.bot")
	if err := os.WriteFile(botPath, []byte("workflow demo:\n  entry: done\n"), 0o600); err != nil {
		t.Fatalf("write bot: %v", err)
	}
	fs, err := store.New(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if store.AsIRBlobStore(fs) != nil {
		t.Fatal("the filesystem store offers an IR blob seam")
	}
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithStore(fs), WithWorkDir(gittest.SourceRepo(t)))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	for _, id := range []string{"nightly-bundle-a", "nightly-bundle"} {
		res, err := svc.Launch(context.Background(), LaunchSpec{FilePath: botPath, RunID: id})
		if err != nil {
			t.Fatalf("local launch with the run id %q = %v, want it launched", id, err)
		}
		<-res.Done
		if res.RunID != id {
			t.Fatalf("run id = %q, want the requested %q", res.RunID, id)
		}
		if _, err := fs.LoadRun(context.Background(), id); err != nil {
			t.Fatalf("the local launch left no run under %q: %v", id, err)
		}
	}
}
