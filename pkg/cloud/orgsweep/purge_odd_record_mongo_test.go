package orgsweep

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

// The purge on the real Mongo run store. Gated on ITERION_TEST_MONGO_URI like
// the suite above; CI's mongo-conformance job runs this package with it. The
// filesystem store's door and load agree on every record shape, so only the
// real store holds what a raw document makes of the purge.

// purgeBlob is the blob client the real run store deletes a run's objects
// through. It answers every call and counts, per run, the object spaces it
// is asked to drop.
type purgeBlob struct {
	mu      sync.Mutex
	dropped map[string]int
	// refusing, armed, refuses a run's attachment sweep once: the delete
	// that meets the refusal stops after its tombstone transaction.
	refusing atomic.Bool
}

func newPurgeBlob() *purgeBlob { return &purgeBlob{dropped: map[string]int{}} }

// drop counts one object space dropped for runID.
func (b *purgeBlob) drop(runID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dropped[runID]++
	return nil
}

// dropCount is how many object spaces of runID the store was asked to drop.
func (b *purgeBlob) dropCount(runID string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped[runID]
}

func (b *purgeBlob) PutArtifact(context.Context, string, string, int, []byte) error { return nil }
func (b *purgeBlob) GetArtifact(context.Context, string, string, int) ([]byte, error) {
	return nil, blob.ErrArtifactNotFound
}
func (b *purgeBlob) ListArtifactVersions(context.Context, string, string) ([]int, error) {
	return nil, nil
}
func (b *purgeBlob) DeleteRun(ctx context.Context, runID string) error { return b.drop(runID) }
func (b *purgeBlob) Ping(context.Context) error                        { return nil }
func (b *purgeBlob) Close() error                                      { return nil }
func (b *purgeBlob) DeleteIRBlobKey(context.Context, string) error     { return nil }
func (b *purgeBlob) PutAttachment(context.Context, string, string, string, string, []byte) error {
	return nil
}
func (b *purgeBlob) GetAttachment(context.Context, string, string, string) (io.ReadCloser, blob.AttachmentMeta, error) {
	return nil, blob.AttachmentMeta{}, blob.ErrArtifactNotFound
}
func (b *purgeBlob) PresignAttachment(context.Context, string, string, string, time.Duration) (string, error) {
	return "", fmt.Errorf("purgeBlob: unsupported")
}
func (b *purgeBlob) DeleteAttachment(context.Context, string, string, string) error { return nil }
func (b *purgeBlob) DeleteRunAttachments(ctx context.Context, runID string) error {
	if b.refusing.CompareAndSwap(true, false) {
		return errors.New("purgeBlob: the attachment sweep was refused")
	}
	return b.drop(runID)
}
func (b *purgeBlob) PutToolBlob(context.Context, string, string, string, []byte) error {
	return nil
}
func (b *purgeBlob) GetToolBlobRange(context.Context, string, string, string, int64, int64) ([]byte, int64, bool, error) {
	return nil, 0, false, blob.ErrArtifactNotFound
}
func (b *purgeBlob) DeleteRunToolBlobs(ctx context.Context, runID string) error {
	return b.drop(runID)
}
func (b *purgeBlob) PutRunFile(context.Context, string, string, string, io.Reader, int64) error {
	return nil
}
func (b *purgeBlob) ListRunFiles(context.Context, string) ([]blob.RunFileObject, error) {
	return nil, nil
}
func (b *purgeBlob) GetRunFile(context.Context, string, string) (io.ReadCloser, blob.RunFileObject, error) {
	return nil, blob.RunFileObject{}, blob.ErrArtifactNotFound
}
func (b *purgeBlob) DeleteRunFiles(ctx context.Context, runID string) error { return b.drop(runID) }
func (b *purgeBlob) PutIRBlob(context.Context, string, []byte) error        { return nil }
func (b *purgeBlob) GetIRBlob(context.Context, string) ([]byte, error) {
	return nil, blob.ErrArtifactNotFound
}
func (b *purgeBlob) DeleteRunIR(ctx context.Context, runID string) error { return b.drop(runID) }
func (b *purgeBlob) PutBackendSession(context.Context, string, string, []byte) error {
	return nil
}
func (b *purgeBlob) GetBackendSession(context.Context, string, string) ([]byte, error) {
	return nil, blob.ErrArtifactNotFound
}
func (b *purgeBlob) DeleteBackendSession(context.Context, string, string) error { return nil }
func (b *purgeBlob) DeleteRunBackendSessions(ctx context.Context, runID string) error {
	return b.drop(runID)
}
func (b *purgeBlob) PutUpload(context.Context, string, string, string, io.ReadSeeker, int64) error {
	return nil
}
func (b *purgeBlob) GetUpload(context.Context, string, string) (io.ReadCloser, blob.AttachmentMeta, error) {
	return nil, blob.AttachmentMeta{}, blob.ErrArtifactNotFound
}
func (b *purgeBlob) DeleteUpload(context.Context, string) error { return nil }

var _ blob.Client = (*purgeBlob)(nil)

// oddRecordOrg is an org past its grace with one team, on the real Mongo run
// store: the purge of raw run documents.
type oddRecordOrg struct {
	ctx      context.Context
	runs     *mongostore.Store
	blobs    *purgeBlob
	purger   *Purger
	team     string
	cascaded bool
}

func newOddRecordOrg(t *testing.T) *oddRecordOrg {
	t.Helper()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping Mongo orgsweep suite")
	}
	ctx, cancel := mongotest.Ctx(t)
	t.Cleanup(cancel)
	nonce := make([]byte, 4)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	o := &oddRecordOrg{ctx: ctx, blobs: newPurgeBlob(), team: "team-odd"}
	runs, err := mongostore.New(ctx, mongostore.Config{
		URI:                uri,
		Database:           "iterion_orgsweep_odd_" + hex.EncodeToString(nonce),
		Blob:               o.blobs,
		RunFilesScratchDir: filepath.Join(t.TempDir(), "runfiles"),
	})
	if err != nil {
		t.Fatalf("mongostore.New: %v", err)
	}
	o.runs = runs
	t.Cleanup(func() {
		teardown, teardownCancel := mongotest.TeardownCtx()
		defer teardownCancel()
		_ = runs.DB().Drop(teardown)
		_ = runs.Close(teardown)
	})
	const org = "org-odd"
	idst := identity.NewMemoryStore()
	past := time.Now().UTC().Add(-time.Hour)
	if _, err := idst.CreateOrg(ctx, identity.Org{ID: org, Name: "Org odd", Slug: org, Status: identity.TeamStatusPendingDeletion, PurgeAfter: &past}); err != nil {
		t.Fatal(err)
	}
	if _, err := idst.CreateTeam(ctx, identity.Team{ID: o.team, OrgID: org, Name: "Team odd", Slug: o.team}); err != nil {
		t.Fatal(err)
	}
	o.purger = &Purger{
		DB:      runs.DB(),
		Store:   idst,
		Cascade: func(context.Context, string) error { o.cascaded = true; return nil },
		Runs:    runs,
	}
	return o
}

// rawRun inserts one run document of the team as an import, a restore or a
// hand edit can leave it, and returns the store's own verdict on it: the
// load's, so a test states the premise it relies on. The fields follow the
// default entries in their order, a key repeated among them included; a
// default entry whose key the fields spell is left out.
func (o *oddRecordOrg) rawRun(t *testing.T, id string, fields bson.D) error {
	t.Helper()
	spelled := map[string]bool{}
	for _, e := range fields {
		spelled[e.Key] = true
	}
	var doc bson.D
	for _, e := range (bson.D{{Key: "_id", Value: id}, {Key: "tenant_id", Value: o.team}, {Key: "workflow_name", Value: "wf"}, {Key: "status", Value: "finished"}, {Key: "birth_id", Value: "birth-" + id}}) {
		if !spelled[e.Key] {
			doc = append(doc, e)
		}
	}
	doc = append(doc, fields...)
	if _, err := o.runs.DB().Collection("runs").InsertOne(o.ctx, doc); err != nil {
		t.Fatalf("insert the raw run %s: %v", id, err)
	}
	_, err := o.runs.LoadRun(store.WithTenant(o.ctx, o.team), id)
	return err
}

// doorVerdict is the read door's verdict on the run id of the team, the read
// the purge judges a run through (store.ObserveRunFrom): a test states the
// premise it relies on.
func (o *oddRecordOrg) doorVerdict(id string) error {
	_, _, err := store.ObserveRunFrom(store.WithTenant(o.ctx, o.team), o.runs, id)
	return err
}

// liveRunDocuments names the run documents of tenant that carry no tombstone.
func liveRunDocuments(ctx context.Context, db *mongo.Database, tenant string) ([]string, error) {
	filter := bson.M{
		"$or":        bson.A{bson.M{"tenant_id": tenant}, bson.M{"team_id": tenant}},
		"deleted_at": nil,
	}
	cur, err := db.Collection("runs").Find(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("read the run documents of %s: %w", tenant, err)
	}
	defer cur.Close(ctx)
	var ids []string
	for cur.Next(ctx) {
		var doc struct {
			ID string `bson:"_id"`
		}
		if err := cur.Decode(&doc); err != nil {
			return nil, fmt.Errorf("decode a run document of %s: %w", tenant, err)
		}
		ids = append(ids, doc.ID)
	}
	return ids, cur.Err()
}

// TestPurgeOrg_Mongo_DeletesARecordTheDoorServesUnderAnOddHeader: beside one
// well-formed finished run, the org holds raw documents whose header is
// spelled oddly (a schema version stored as a double, under a noncanonical
// key or repeated, a deletion mark under a noncanonical key or repeated). The
// read door decodes them as the store's own load does and serves them, so the
// purge judges each one (store.RunDeletable decides), deletes it through the
// run store, objects and all, then sweeps.
func TestPurgeOrg_Mongo_DeletesARecordTheDoorServesUnderAnOddHeader(t *testing.T) {
	o := newOddRecordOrg(t)
	tctx := store.WithTenant(o.ctx, o.team)
	if _, err := o.runs.CreateRun(tctx, "ok-finished", "wf", nil); err != nil {
		t.Fatal(err)
	}
	if err := o.runs.UpdateRunStatus(tctx, "ok-finished", store.RunStatusFinished, ""); err != nil {
		t.Fatal(err)
	}
	raw := map[string]bson.D{
		"odd-vdouble":      {{Key: "v", Value: 1.0}},
		"odd-upperV":       {{Key: "V", Value: 1}},
		"odd-v-both":       {{Key: "v", Value: 1}, {Key: "V", Value: 1}},
		"odd-v-repeated":   {{Key: "v", Value: 1}, {Key: "v", Value: 1.0}},
		"odd-delalias":     {{Key: "Deleted_At", Value: nil}},
		"odd-del-repeated": {{Key: "deleted_at", Value: nil}, {Key: "deleted_at", Value: nil}},
	}
	for id, fields := range raw {
		if err := o.rawRun(t, id, fields); err != nil {
			t.Fatalf("fixture: the store's load refuses the raw record %s: %v", id, err)
		}
		// Not fatal: the purge below is judged on the same records, so a
		// refusal by the door shows what the purge makes of it.
		if err := o.doorVerdict(id); err != nil {
			t.Errorf("the read door refuses the raw record %s the load serves: %v", id, err)
		}
	}

	if n, err := o.purger.PurgeOrg(o.ctx, "org-odd"); err != nil || !o.cascaded {
		t.Fatalf("PurgeOrg = (%d, %v), cascaded %v; want the purge to delete the records the door serves and to sweep", n, err, o.cascaded)
	}
	live, err := liveRunDocuments(o.ctx, o.runs.DB(), o.team)
	if err != nil || len(live) != 0 {
		t.Fatalf("live run documents of %s after the purge: %v (%v); want none", o.team, live, err)
	}
	for id := range raw {
		if o.blobs.dropCount(id) == 0 {
			t.Fatalf("the objects of run %s were not deleted through the run store", id)
		}
	}
}

// TestPurgeOrg_Mongo_WithholdsThePassOnARecordTheStoreRefuses: a raw record
// the read door and the store's load both refuse is a failed step that names
// the door's refusal. The pass is withheld and the org stays pending: the
// purge judges a run only through the door, and a refusal is no verdict that
// the run is gone.
func TestPurgeOrg_Mongo_WithholdsThePassOnARecordTheStoreRefuses(t *testing.T) {
	for _, c := range []struct {
		name   string
		fields func(team string) bson.D
		want   error
	}{
		// A tenant key under two spellings: the door's load refuses it (the
		// strict tenant rule), as LoadRun does.
		{"tenant key under two spellings", func(team string) bson.D { return bson.D{{Key: "Tenant_ID", Value: team}} }, store.ErrInvalidRunDataIdentity},
		// The schema version: the door decodes it as the load does and
		// answers the load's refusal.
		{"schema version stored as a string", func(string) bson.D { return bson.D{{Key: "v", Value: "1"}} }, store.ErrRunMetadataUndecodable},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := newOddRecordOrg(t)
			if err := o.rawRun(t, "odd-refused", c.fields(o.team)); !errors.Is(err, c.want) {
				t.Fatalf("fixture: the store's load answers %v on the raw record; want a refusal wrapping %v", err, c.want)
			}
			if err := o.doorVerdict("odd-refused"); !errors.Is(err, c.want) {
				t.Fatalf("fixture: the read door answers %v on the raw record; want a refusal wrapping %v", err, c.want)
			}
			if n, err := o.purger.PurgeOrg(o.ctx, "org-odd"); !errors.Is(err, c.want) || !strings.Contains(err.Error(), "odd-refused") || o.cascaded {
				t.Fatalf("PurgeOrg = (%d, %v), cascaded %v; want the pass withheld on odd-refused by %v", n, err, o.cascaded, c.want)
			}
			if live, err := liveRunDocuments(o.ctx, o.runs.DB(), o.team); err != nil || len(live) != 1 || live[0] != "odd-refused" {
				t.Fatalf("live run documents of %s after the withheld pass: %v (%v); want odd-refused alone", o.team, live, err)
			}
			if o.blobs.dropCount("odd-refused") != 0 {
				t.Fatalf("the objects of the refused record were dropped: %d", o.blobs.dropCount("odd-refused"))
			}
		})
	}
}

// TestPurgeOrg_Mongo_WithholdsThePassOnARunningRecordTheDoorServes: a raw
// record with its schema version stored as a double, still running, is served
// by the read door as the load serves it, and refused by the lifecycle guard
// every delete crosses (store.RunDeletable): the pass is withheld on
// ErrRunNotDeletable, the record stays.
func TestPurgeOrg_Mongo_WithholdsThePassOnARunningRecordTheDoorServes(t *testing.T) {
	o := newOddRecordOrg(t)
	if err := o.rawRun(t, "odd-vdouble-running", bson.D{{Key: "v", Value: 1.0}, {Key: "status", Value: "running"}}); err != nil {
		t.Fatalf("fixture: the store's load refuses the raw running record: %v", err)
	}
	_, err := o.purger.PurgeOrg(o.ctx, "org-odd")
	if !errors.Is(err, store.ErrRunNotDeletable) || !strings.Contains(err.Error(), "odd-vdouble-running") || o.cascaded {
		t.Fatalf("PurgeOrg = %v, cascaded %v; want the pass withheld on odd-vdouble-running by ErrRunNotDeletable", err, o.cascaded)
	}
	if live, err := liveRunDocuments(o.ctx, o.runs.DB(), o.team); err != nil || len(live) != 1 || live[0] != "odd-vdouble-running" {
		t.Fatalf("live run documents of %s after the withheld pass: %v (%v); want odd-vdouble-running alone", o.team, live, err)
	}
	if o.blobs.dropCount("odd-vdouble-running") != 0 {
		t.Fatalf("the objects of the running record were dropped: %d", o.blobs.dropCount("odd-vdouble-running"))
	}
	if err := o.doorVerdict("odd-vdouble-running"); err != nil {
		t.Fatalf("the read door refuses the running record the pass was withheld on: %v", err)
	}
}
