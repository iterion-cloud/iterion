package cloudpublisher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The acknowledged path of a keyed submission (ADR-181 D3, Exact P8b): a
// submission whose run was already handed on (claimed by a runner, parked by
// its admission) is answered from that run, and the answer writes nothing:
// no run store write, no sealed credential bundle, no recorded credential
// use, no queue message. Each witness snapshots everything the run store
// holds, arms a tripwire on every other write the publisher can make, replays
// the keys, and compares.

// replayTripwire fails the test on the first write the publisher makes
// through a surface it wraps once armed: the run-secrets store, the
// credential-use recorder and the queue.
type replayTripwire struct {
	t     *testing.T
	mu    sync.Mutex
	armed bool
	seen  []string
}

// installReplayTripwire wraps p's run-secrets store, credential-use recorder
// and queue publication with a disarmed tripwire.
func installReplayTripwire(t *testing.T, p *Publisher) *replayTripwire {
	t.Helper()
	w := &replayTripwire{t: t}
	p.runSecrets = tripwireRunSecrets{RunSecretsStore: p.runSecrets, w: w}
	p.uses = tripwireUses{UseRecorder: p.credentialUses(), w: w}
	publish := p.publishRun
	p.publishRun = func(ctx context.Context, m *queue.RunMessage) error {
		w.hit("queue message of run " + m.RunID)
		return publish(ctx, m)
	}
	return w
}

func (w *replayTripwire) arm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.armed = true
}

func (w *replayTripwire) disarm() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.armed = false
	return slices.Clone(w.seen)
}

func (w *replayTripwire) hit(what string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.armed {
		return
	}
	w.seen = append(w.seen, what)
	w.t.Errorf("a submission that writes nothing wrote: %s", what)
}

type tripwireRunSecrets struct {
	secrets.RunSecretsStore
	w *replayTripwire
}

func (s tripwireRunSecrets) Put(ctx context.Context, rec secrets.RunSecretsRecord) error {
	s.w.hit("sealed credential bundle " + rec.ID)
	return s.RunSecretsStore.Put(ctx, rec)
}

func (s tripwireRunSecrets) Delete(ctx context.Context, id string) error {
	s.w.hit("deletion of sealed credential bundle " + id)
	return s.RunSecretsStore.Delete(ctx, id)
}

type tripwireUses struct {
	secrets.UseRecorder
	w *replayTripwire
}

func (u tripwireUses) RecordUse(ctx context.Context, use secrets.CredentialUse) {
	u.w.hit(fmt.Sprintf("credential use %+v", use))
	u.UseRecorder.RecordUse(ctx, use)
}

// acknowledgedReplay is the scenario on one run store: a capped key with one
// slot, a keyed launch a runner claimed, and a keyed launch the full key
// parked. durable digests everything the store holds.
type acknowledgedReplay struct {
	ctx       context.Context
	pub       *Publisher
	runs      store.RunStore
	published *publishedRuns
	keyID     string
	durable   func(t *testing.T) string
}

func (a acknowledgedReplay) submit(key string) (runview.LaunchSubmission, error) {
	spec := launchSpec(map[string]string{"anthropic": a.keyID})
	spec.SubmissionKey = key
	return a.pub.SubmitLaunch(a.ctx, runview.SubmissionRunID(cappedTeam, key), spec, cappedWorkflow(), &runview.CompiledSource{Hash: "hash"})
}

// observe reads run id through store.ObserveRun: protocol 0 or 1.
func (a acknowledgedReplay) observe(t *testing.T, id string) (context.Context, *store.Run) {
	t.Helper()
	bound, r, err := store.ObserveRun(a.ctx, a.runs, id)
	if err != nil {
		t.Fatalf("ObserveRun %s: %v", id, err)
	}
	return bound, r
}

// handOn launches the key "claimed" and has a runner claim its run, then
// launches the key "parked", which the full key parks. It returns the two runs
// as the replay must find them.
func (a acknowledgedReplay) handOn(t *testing.T) (claimed, parked *store.Run) {
	t.Helper()
	if sub, err := a.submit("claimed"); err != nil || sub.Status != store.RunStatusQueued {
		t.Fatalf("the keyed launch: %+v, %v: want queued", sub, err)
	}
	id := runview.SubmissionRunID(cappedTeam, "claimed")
	bound, _ := a.observe(t, id)
	if ok, err := a.runs.UpdateRunStatusIf(bound, id, store.RunStatusRunning, "", []store.RunStatus{store.RunStatusQueued}); err != nil || !ok {
		t.Fatalf("a runner's claim of %s: ok=%v err=%v", id, ok, err)
	}
	sub, err := a.submit("parked")
	if err != nil || sub.Status != store.RunStatusFailedResumable || sub.FailureCode != store.FailureCredSlotWait {
		t.Fatalf("the keyed launch on the full key: %+v, %v: want failed_resumable/%s", sub, err, store.FailureCredSlotWait)
	}
	_, claimed = a.observe(t, id)
	_, parked = a.observe(t, runview.SubmissionRunID(cappedTeam, "parked"))
	return claimed, parked
}

// requireReplaysWriteNothing replays both keys of handOn with the tripwire
// armed: each is answered from its run (claimed, parked), acknowledged, and
// nothing the store holds moves.
func (a acknowledgedReplay) requireReplaysWriteNothing(t *testing.T, w *replayTripwire, claimed, parked *store.Run) {
	t.Helper()
	before, messages := a.durable(t), len(a.published.ids())
	w.arm()
	for _, c := range []struct {
		key  string
		want *store.Run
	}{{"claimed", claimed}, {"parked", parked}} {
		sub, err := a.submit(c.key)
		if err != nil || !sub.AlreadySubmitted || sub.Status != c.want.Status || sub.FailureCode != c.want.FailureCode {
			t.Errorf("the replay of key %q: %+v, %v: want it acknowledged, %s/%s", c.key, sub, err, c.want.Status, c.want.FailureCode)
		}
	}
	if seen := w.disarm(); len(seen) != 0 {
		t.Fatalf("the acknowledged replays wrote %d times: %v", len(seen), seen)
	}
	if after := a.durable(t); after != before {
		t.Fatalf("the acknowledged replays moved what the run store holds:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if n := len(a.published.ids()); n != messages {
		t.Fatalf("the acknowledged replays published %d queue messages, want none", n-messages)
	}
}

// filesystemDigest lists every file under root with the SHA-256 of its
// bytes, and every directory, in path order: a write anywhere in the store
// moves it.
func filesystemDigest(t *testing.T, root string) string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			lines = append(lines, rel+"/")
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		lines = append(lines, rel+" "+hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatalf("digest the store under %s: %v", root, err)
	}
	return strings.Join(lines, "\n")
}

// retrySpyDigest lists the retries the spy armed, by run, in run order.
func retrySpyDigest(s *ledgerRetrySpy) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.armed))
	for id := range s.armed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var lines []string
	for _, id := range ids {
		lines = append(lines, fmt.Sprintf("retry %s %+v", id, s.armed[id]))
	}
	return strings.Join(lines, "\n")
}

// mongoDigest lists every document of every collection of db, in collection
// then _id order, as canonical extended JSON: a write anywhere in the
// database moves it.
func mongoDigest(t *testing.T, ctx context.Context, db *mongo.Database) string {
	t.Helper()
	names, err := db.ListCollectionNames(ctx, bson.M{})
	if err != nil {
		t.Fatalf("list the collections of %s: %v", db.Name(), err)
	}
	slices.Sort(names)
	var lines []string
	for _, name := range names {
		cur, err := db.Collection(name).Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
		if err != nil {
			t.Fatalf("read collection %s: %v", name, err)
		}
		for cur.Next(ctx) {
			doc, err := bson.MarshalExtJSON(cur.Current, true, false)
			if err != nil {
				t.Fatalf("encode a document of %s: %v", name, err)
			}
			lines = append(lines, name+" "+string(doc))
		}
		if err := cur.Err(); err != nil {
			t.Fatalf("read collection %s: %v", name, err)
		}
		_ = cur.Close(ctx)
	}
	return strings.Join(lines, "\n")
}

// TestALegacyAcknowledgedReplayWritesNothing is the acknowledged path on the
// filesystem store, which births legacy in every release build.
func TestALegacyAcknowledgedReplayWritesNothing(t *testing.T) {
	f := newCappedFixture(t, 1)
	p := f.publisher()
	w := installReplayTripwire(t, p)
	root := f.spy.RunStore.(*store.FilesystemRunStore).Root()
	a := acknowledgedReplay{ctx: f.ctx, pub: p, runs: f.spy, published: f.published, keyID: f.keyID, durable: func(t *testing.T) string {
		return filesystemDigest(t, root) + "\n" + retrySpyDigest(f.spy)
	}}
	claimed, parked := a.handOn(t)
	a.requireReplaysWriteNothing(t, w, claimed, parked)
}

// TestMongoLegacyAcknowledgedReplayWritesNothing is the acknowledged path on
// a Mongo store whose birth policy is legacy.
func TestMongoLegacyAcknowledgedReplayWritesNothing(t *testing.T) {
	f := newMongoCappedFixture(t, 1)
	p := f.publisher()
	w := installReplayTripwire(t, p)
	a := acknowledgedReplay{ctx: f.ctx, pub: p, runs: f.rst, published: f.published, keyID: f.keyID, durable: func(t *testing.T) string {
		return mongoDigest(t, f.ctx, f.rst.DB())
	}}
	claimed, parked := a.handOn(t)
	a.requireReplaysWriteNothing(t, w, claimed, parked)
}
