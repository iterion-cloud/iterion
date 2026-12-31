package mongo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/blob"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// mongoWriterFenceRefusals are rows whose call names an occupied run ID to
// create a historical run: the aborted insert answers, unchanged, with the
// filesystem's refusal of an occupied ID (fsWriterFenceRefusals).
var mongoWriterFenceRefusals = map[string]func(error) bool{
	"CreateRun": func(err error) bool {
		return errors.Is(err, fs.ErrExist) && strings.Contains(err.Error(), "run "+storetest.FenceRun+" already exists")
	},
}

// mongoWriterFenceTaggedRefusals are rows the iterion_exact build refuses
// with another class than the unbound refusal. Their snapshot claims
// protocol 0 for the protocol-1 document: once protocol 1 is storage, the
// replacement identity check (store.CheckRunDataReplacement) compares the two
// protocols before any binding is.
var mongoWriterFenceTaggedRefusals = map[string]struct {
	err    error
	reason string
}{
	"SaveParkedLaunchRun": {store.ErrRunDataIdentityChanged, "a protocol-0 snapshot cannot replace the protocol-1 document"},
	"SaveRun":             {store.ErrRunDataIdentityChanged, "a protocol-0 snapshot cannot replace the protocol-1 document"},
}

// mongoWriterFenceTaggedBirths are rows that create a run of their own under
// an explicit protocol-1 binding. A build without iterion_exact refuses them
// like every other row; the iterion_exact build honours an explicit binding
// while the store births legacy (docs/agents/engine/exact-qualification-lane.md),
// so there the row births storetest.FenceBirthRun under protocol 1 and leaves
// FenceRun untouched.
var mongoWriterFenceTaggedBirths = map[string]string{
	"CreateRunWithValueFormat": "an explicit protocol-1 binding is honoured while the store births legacy",
}

// TestWriterFenceMongoRefusesProtocolOne is the Mongo twin of
// TestWriterFenceFilesystemRefusesProtocolOne: every derived run-data mutator
// of Store, called without a data binding on a run whose document claims data
// protocol 1, is refused and leaves every document of every collection, every
// blob and the runner scratch tree byte-identical (so collection counts too).
// The refusal is the one each build gives (storetest.UnboundProtocolOneRefusal,
// and mongoWriterFenceTaggedRefusals under iterion_exact). Gated on
// ITERION_TEST_MONGO_URI like the conformance suite.
func TestWriterFenceMongoRefusesProtocolOne(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	mutators, err := storetest.RunDataMutators("..", storetest.Impl{Dir: "..", Receiver: "FilesystemRunStore"}, storetest.Impl{Dir: ".", Receiver: "Store"})
	if err != nil {
		t.Fatal(err)
	}
	methods, _, err := storetest.FenceReach(".", "Store", "store", nil)
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for _, m := range mutators {
		if _, ok := methods[m.Name]; ok {
			if _, exempt := storetest.WriterFenceExempt[m.Name]; !exempt {
				want = append(want, m.Name)
			}
		}
	}
	var rows []storetest.WriterFenceRow
	for _, row := range storetest.WriterFenceRows() {
		if _, ok := methods[row.Name]; ok {
			rows = append(rows, row)
			got = append(got, row.Name)
		}
	}
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("rows do not cover the derived Mongo mutators: want %v, got %v", want, got)
	}
	// The rows share one fixture: a row that holds leaves it unchanged, and a
	// row that changed it rebuilds it, so no verdict depends on row order.
	s, ctx := protocolOneMongoRun(t)
	for _, row := range rows {
		before := mongoDigest(t, s)
		err := row.Call(ctx, s)
		changed := diffMongoDigest(before, mongoDigest(t, s))
		t.Run(row.Name, func(t *testing.T) {
			want := storetest.UnboundProtocolOneRefusal
			if refusal, ok := mongoWriterFenceTaggedRefusals[row.Name]; ok && storetest.ProtocolOneStorage {
				want = refusal.err
			}
			match := func(err error) bool { return errors.Is(err, want) }
			if refusal, ok := mongoWriterFenceRefusals[row.Name]; ok {
				match = refusal
			}
			if birth, ok := mongoWriterFenceTaggedBirths[row.Name]; ok && storetest.ProtocolOneStorage {
				requireMongoTaggedBirth(t, ctx, s, row.Name, birth, err, changed)
				return
			}
			if len(changed) > 0 {
				t.Errorf("%s changed the store before or despite the fence (err=%v):\n  %s", row.Name, err, strings.Join(changed, "\n  "))
			}
			if !match(err) {
				t.Errorf("%s on a protocol-1 run = %v, want %v", row.Name, err, want)
			}
		})
		if len(changed) > 0 {
			s, ctx = protocolOneMongoRun(t)
		}
	}
}

// requireMongoTaggedBirth holds a mongoWriterFenceTaggedBirths row in the
// iterion_exact build: the call succeeds, only adds documents keyed by
// storetest.FenceBirthRun and births that run under protocol 1.
func requireMongoTaggedBirth(t *testing.T, ctx context.Context, s *Store, name, birth string, err error, changed []string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s in the iterion_exact build = %v, want a protocol-1 birth (%s)", name, err, birth)
	}
	if len(changed) == 0 {
		t.Fatalf("%s in the iterion_exact build changed nothing, want the birth of %s (%s)", name, storetest.FenceBirthRun, birth)
	}
	for _, c := range changed {
		if !strings.HasPrefix(c, "added ") || !strings.HasSuffix(c, fmt.Sprintf(" %q", storetest.FenceBirthRun)) {
			t.Errorf("%s changed %s, outside the run it births", name, c)
		}
	}
	header, err := s.ObserveRunDataHeader(ctx, storetest.FenceBirthRun)
	if err != nil || header.Protocol != store.IncarnationRunData {
		t.Fatalf("%s born header = %+v, %v; want protocol 1 (%s)", name, header, err, birth)
	}
}

// writerFenceApprovalClaim is the claim the tool-approval twins stage.
var writerFenceApprovalClaim = store.ToolApprovalClaim{InteractionID: "approval", Token: "token"}

// writerFenceApprovalWriters are the tool-approval compare-and-set writers,
// each with the document state its filter matches.
var writerFenceApprovalWriters = []struct {
	name  string
	state bson.M
	call  func(ctx context.Context, s *Store, id string) (bool, error)
}{
	{"ClaimToolApprovalResume", bson.M{"status": store.RunStatusPausedWaitingHuman, "version": int64(7), "checkpoint.interaction_id": writerFenceApprovalClaim.InteractionID},
		func(ctx context.Context, s *Store, id string) (bool, error) {
			return s.ClaimToolApprovalResume(ctx, id, writerFenceApprovalClaim, store.RunStatusPausedWaitingHuman, 7)
		}},
	{"GrantOwnedToolPermission", bson.M{"status": store.RunStatusRunning, "tool_approval_claim": writerFenceApprovalClaim},
		func(ctx context.Context, s *Store, id string) (bool, error) {
			return s.GrantOwnedToolPermission(ctx, id, writerFenceApprovalClaim, map[string][]string{"tool": {"x"}})
		}},
	{"SpendToolApproval", bson.M{"status": store.RunStatusRunning, "tool_approval_claim": writerFenceApprovalClaim},
		func(ctx context.Context, s *Store, id string) (bool, error) {
			return s.SpendToolApproval(ctx, id, writerFenceApprovalClaim)
		}},
}

// writerFenceLegacyRun is the protocol-0 run a twin seeds beside the
// protocol-1 fixture.
const writerFenceLegacyRun = "legacy-beside"

// TestWriterFenceMongoToolApprovalRefusesProtocolOne: the tool-approval
// writers, on a document whose state their filter matches, write a
// protocol-0 run and refuse a protocol-1 one with the refusal each build
// gives an unbound context, every document, blob and scratch path unchanged.
// The protocol-0 leg shows the staged state reaches the write, so the
// refusal is the fence's (runWriteFence), not a filter miss.
func TestWriterFenceMongoToolApprovalRefusesProtocolOne(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	for _, tc := range writerFenceApprovalWriters {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, ctx := protocolOneMongoRun(t)
			if _, err := s.CreateRun(ctx, writerFenceLegacyRun, "wf", nil); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{writerFenceLegacyRun, storetest.FenceRun} {
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": tc.state}); err != nil {
					t.Fatal(err)
				}
			}
			before := mongoDigest(t, s)
			wrote, err := tc.call(ctx, s, writerFenceLegacyRun)
			changed := diffMongoDigest(before, mongoDigest(t, s))
			if want := []string{fmt.Sprintf("changed runs %q", writerFenceLegacyRun)}; err != nil || !wrote || !slices.Equal(changed, want) {
				t.Fatalf("%s on the protocol-0 run: wrote=%v err=%v changed=%v; want a write of %v", tc.name, wrote, err, changed, want)
			}
			before = mongoDigest(t, s)
			wrote, err = tc.call(ctx, s, storetest.FenceRun)
			changed = diffMongoDigest(before, mongoDigest(t, s))
			if !errors.Is(err, storetest.UnboundProtocolOneRefusal) || wrote || len(changed) > 0 {
				t.Fatalf("%s on the protocol-1 run: wrote=%v err=%v changed=%v; want %v and no change", tc.name, wrote, err, changed, storetest.UnboundProtocolOneRefusal)
			}
		})
	}
}

// TestWriterFenceMongoToolApprovalWriteHoldsTheRunItRead: a tool-approval
// write is held to the run its fence read (runWriteFence). A successor that
// takes the run's ID between that read and the write, in the very state the
// writer's filter matches, is not written: unbound, a protocol-1 successor of
// the Exact value format; bound, a successor of another birth.
func TestWriterFenceMongoToolApprovalWriteHoldsTheRunItRead(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	for _, tc := range writerFenceApprovalWriters {
		for _, bound := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/bound=%t", tc.name, bound), func(t *testing.T) {
				t.Parallel()
				s, ctx := valueFormatMongo(t, false)
				const id = "held"
				if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
					t.Fatal(err)
				}
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": tc.state}); err != nil {
					t.Fatal(err)
				}
				call := ctx
				successor := bson.M{"format_version": 2, "data_protocol": 1, "birth_id": "successor"}
				if bound {
					call, _ = bindMongoRun(t, s, ctx, id)
					successor = bson.M{"birth_id": "successor"}
				}
				var swapped bson.Raw
				s.afterRunMetadataPrepare = func(runID string) {
					if runID != id || swapped != nil {
						return
					}
					if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": successor}); err != nil {
						t.Error(err)
					}
					swapped = rawRun(t, s, ctx, id)
				}
				wrote, err := tc.call(call, s, id)
				s.afterRunMetadataPrepare = nil
				if swapped == nil {
					t.Fatal("the seam never ran between the fence read and the write: the row is vacuous")
				}
				if after := rawRun(t, s, ctx, id); wrote || err != nil || !bytes.Equal(after, swapped) {
					t.Fatalf("%s wrote the successor %v: wrote=%v err=%v, document changed=%t", tc.name, successor, wrote, err, !bytes.Equal(after, swapped))
				}
			})
		}
	}
}

// TestWriterFenceMongoIRBlobPutReadsEachOwner: PutIRBlob reads every run its
// key belongs to (fenceIRBlobOwners). A put bound to its protocol-0 run, as
// the publisher binds every launch it births, writes its key: the whole
// logical id, which the read mediation tries as an owner first, names
// another run and is read without that binding. A protocol-1 owner of
// another tenant is refused, the store unchanged: the IR key space is not
// partitioned by tenant.
func TestWriterFenceMongoIRBlobPutReadsEachOwner(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	t.Run("bound protocol-0 owner", func(t *testing.T) {
		t.Parallel()
		s, ctx := valueFormatMongo(t, false)
		if _, err := s.CreateRun(ctx, writerFenceLegacyRun, "wf", nil); err != nil {
			t.Fatal(err)
		}
		bound, _ := bindMongoRun(t, s, ctx, writerFenceLegacyRun)
		before := mongoDigest(t, s)
		key, err := s.PutIRBlob(bound, blob.FrozenProgramLogicalKey(writerFenceLegacyRun, "d"), []byte("x"))
		changed := diffMongoDigest(before, mongoDigest(t, s))
		want := "ir/" + writerFenceLegacyRun + "-bundle-program-d.json"
		if err != nil || key != want || !slices.Equal(changed, []string{"added blob/" + want}) {
			t.Fatalf("bound PutIRBlob = %q, %v, changed %v; want %s written", key, err, changed, want)
		}
	})
	t.Run("protocol-1 owner of another tenant", func(t *testing.T) {
		t.Parallel()
		s, _ := protocolOneMongoRun(t)
		other := store.WithIdentity(t.Context(), "other-tenant", "tester")
		before := mongoDigest(t, s)
		_, err := s.PutIRBlob(other, blob.FrozenProgramLogicalKey(storetest.FenceRun, "d"), []byte("x"))
		if changed := diffMongoDigest(before, mongoDigest(t, s)); !errors.Is(err, storetest.UnboundProtocolOneRefusal) || len(changed) > 0 {
			t.Fatalf("PutIRBlob from another tenant = %v, changed %v; want %v and no change", err, changed, storetest.UnboundProtocolOneRefusal)
		}
	})
}

// writerFenceIRShapes are the logical ids of run id's IR family PutIRBlob
// writes: a frozen program, a bundle snapshot, a compiled IR's content id and
// the run id itself.
func writerFenceIRShapes(t *testing.T, id string) map[string]string {
	t.Helper()
	digest := strings.Repeat("d", 64)
	content, err := store.IRContentLogicalID(id, digest, bytes.NewReader(make([]byte, 16)))
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"frozen program":  blob.FrozenProgramLogicalKey(id, "d"),
		"bundle snapshot": id + store.IRBlobFamilyInfix + digest,
		"compiled IR":     content,
		"run id":          id,
	}
}

// TestWriterFenceMongoBoundProtocolOneWrites: the iterion_exact build stores
// protocol 1, so the fenced Mongo writers write a protocol-1 run under its
// own binding: PutIRBlob each shape of the run's IR family (the bound owner
// read under the binding, fenceIRBlobOwners), and the tool-approval writers
// a document in the state their filter matches (runWriteFence read under
// the binding). The same calls without the binding are refused
// (storetest.UnboundProtocolOneRefusal), every document, blob and scratch
// path unchanged, for each value format a protocol-1 run is born under. A
// build without iterion_exact skips: it refuses protocol 1 to every caller.
func TestWriterFenceMongoBoundProtocolOneWrites(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	storetest.RequireIncarnation(t)
	for _, f := range []store.ValueFormat{store.LegacyValueFormat, store.ExactValueFormat} {
		t.Run(fmt.Sprintf("format %d", f), func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, f == store.ExactValueFormat)
			const id = "bound-protocol-one"
			bound := bornTransitionRun(t, ctx, s, id, f, store.IncarnationRunData)
			if header, err := s.ObserveRunDataHeader(bound, id); err != nil || header.Protocol != store.IncarnationRunData {
				t.Fatalf("fixture header = %+v, %v; want protocol 1", header, err)
			}
			for shape, logicalID := range writerFenceIRShapes(t, id) {
				before := mongoDigest(t, s)
				_, err := s.PutIRBlob(ctx, logicalID, []byte("x"))
				if changed := diffMongoDigest(before, mongoDigest(t, s)); !errors.Is(err, storetest.UnboundProtocolOneRefusal) || len(changed) > 0 {
					t.Errorf("unbound PutIRBlob of the %s = %v, changed %v; want %v and no change", shape, err, changed, storetest.UnboundProtocolOneRefusal)
				}
				want, err := blob.IRBlobKey(logicalID)
				if err != nil {
					t.Fatal(err)
				}
				key, err := s.PutIRBlob(bound, logicalID, []byte("x"))
				if changed := diffMongoDigest(before, mongoDigest(t, s)); err != nil || key != want || !slices.Contains(changed, "added blob/"+want) {
					t.Errorf("bound PutIRBlob of the %s = %q, %v, changed %v; want %s written", shape, key, err, changed, want)
				}
			}
			for _, w := range writerFenceApprovalWriters {
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": w.state}); err != nil {
					t.Fatal(err)
				}
				before := mongoDigest(t, s)
				wrote, err := w.call(ctx, s, id)
				if changed := diffMongoDigest(before, mongoDigest(t, s)); !errors.Is(err, storetest.UnboundProtocolOneRefusal) || wrote || len(changed) > 0 {
					t.Errorf("unbound %s = %v, %v, changed %v; want %v and no change", w.name, wrote, err, changed, storetest.UnboundProtocolOneRefusal)
				}
				wrote, err = w.call(bound, s, id)
				if changed, want := diffMongoDigest(before, mongoDigest(t, s)), []string{fmt.Sprintf("changed runs %q", id)}; err != nil || !wrote || !slices.Equal(changed, want) {
					t.Errorf("bound %s = %v, %v, changed %v; want a write of %v", w.name, wrote, err, changed, want)
				}
			}
		})
	}
}

// TestWriterFenceMongoBoundWriteOfAnAbsentRun: under the binding of a run
// whose document is gone, the tool-approval writers and PutIRBlob answer
// what a bound read of an absent run answers (store.CheckMissingRunDataParent),
// writing nothing: ErrRunDataIdentityChanged for a protocol-0 birth, and
// ErrRunNotFound for a protocol-1 one where the build stores protocol 1.
// Without a binding the absent run passes the fence: the tool-approval
// writers answer (false, nil) and PutIRBlob writes the key.
func TestWriterFenceMongoBoundWriteOfAnAbsentRun(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	protocols := []store.RunDataProtocol{store.HistoricalRunData}
	if storetest.ProtocolOneStorage {
		protocols = append(protocols, store.IncarnationRunData)
	}
	for _, p := range protocols {
		t.Run(fmt.Sprintf("protocol %d", p), func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, false)
			const id = "gone"
			bound := bornTransitionRun(t, ctx, s, id, store.LegacyValueFormat, p)
			if b, _ := store.RunDataBindingFrom(bound); b.Header().BirthID == "" {
				t.Fatal("fixture premise: the binding names no birth")
			}
			if _, err := s.runs.DeleteOne(ctx, bson.M{"_id": id}); err != nil {
				t.Fatal(err)
			}
			want := store.ErrRunDataIdentityChanged
			if p == store.IncarnationRunData {
				want = store.ErrRunNotFound
			}
			before := mongoDigest(t, s)
			for _, w := range writerFenceApprovalWriters {
				if wrote, err := w.call(bound, s, id); !errors.Is(err, want) || wrote {
					t.Errorf("bound %s on the absent run = %v, %v; want %v", w.name, wrote, err, want)
				}
				if wrote, err := w.call(ctx, s, id); err != nil || wrote {
					t.Errorf("unbound %s on the absent run = %v, %v; want false, nil", w.name, wrote, err)
				}
			}
			if _, err := s.PutIRBlob(bound, id, []byte("x")); !errors.Is(err, want) {
				t.Errorf("bound PutIRBlob of the absent run = %v, want %v", err, want)
			}
			if changed := diffMongoDigest(before, mongoDigest(t, s)); len(changed) > 0 {
				t.Errorf("the calls on the absent run changed %v", changed)
			}
			key, err := s.PutIRBlob(ctx, id, []byte("x"))
			if changed := diffMongoDigest(before, mongoDigest(t, s)); err != nil || !slices.Equal(changed, []string{"added blob/" + key}) {
				t.Errorf("unbound PutIRBlob of the absent run = %q, %v, changed %v; want it written", key, err, changed)
			}
		})
	}
}

// writerFenceNoteAuthor is the author of the note the protocol-1 fixture seeds.
const writerFenceNoteAuthor = "alice"

// TestWriterFenceMongoFinishesADecidedDeletion is the Mongo twin of
// TestWriterFenceFilesystemFinishesADecidedDeletion. A protocol-1 run whose
// tombstone already decided its deletion is finished by an unbound DeleteRun
// and by the decided-only delete (DeleteDecidedRun), which is DeleteRun
// under its decided mark (a tombstone whose cleanup is still pending), and
// reaped by an unbound prune (a tombstone whose cleanup completed) in the
// iterion_exact build,
// which stores protocol 1: no read hands out a binding for a deleted run
// (ObserveRun answers ErrRunDeleted), so the writer fence holds the
// capability and the record's identity (decidedDeletion), not a binding. The
// deletion runs bound to the tombstone's own header: the run's events and
// notes in its incarnation namespace are swept. A birth under the
// tombstoned ID is refused, so no incarnation can take the ID before the
// reap; the protocol-0 tombstone beside it is reaped by the same prune,
// whatever the order the prune meets them in. A build without iterion_exact
// refuses both calls with the capability fence, every document, blob and
// scratch path unchanged.
func TestWriterFenceMongoFinishesADecidedDeletion(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	const legacy = "zzz-legacy-tombstone"
	for _, writer := range []string{"DeleteRun", "DeleteDecidedRun", "PruneDeletionMarkers"} {
		t.Run(writer, func(t *testing.T) {
			t.Parallel()
			pending := writer != "PruneDeletionMarkers"
			if !storetest.ProtocolOneStorage {
				s, ctx := protocolOneMongoRun(t)
				stageMongoTombstone(t, ctx, s, storetest.FenceRun, pending)
				before := mongoDigest(t, s)
				reaped, err := finishMongoDeletion(ctx, s, writer, storetest.FenceRun)
				if changed := diffMongoDigest(before, mongoDigest(t, s)); !errors.Is(err, store.ErrRunDataCapability) || reaped != 0 || len(changed) > 0 {
					t.Fatalf("%s on a decided protocol-1 deletion = %d, %v, changed %v; want %v and no change", writer, reaped, err, changed, store.ErrRunDataCapability)
				}
				return
			}
			s, ctx := valueFormatMongo(t, true)
			// The incarnation object namespaces a protocol-1 deletion sweeps.
			s.blob = &namespaceInboxBlob{&valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}}
			const id = "decided-protocol-one"
			bound := bornTransitionRun(t, ctx, s, id, store.LegacyValueFormat, store.IncarnationRunData)
			if _, err := s.AppendEvent(bound, id, store.Event{Type: store.EventRunStarted}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AppendRunNote(bound, id, store.RunNote{Author: writerFenceNoteAuthor, Body: "note"}); err != nil {
				t.Fatal(err)
			}
			if pending {
				stageMongoTombstone(t, ctx, s, id, true)
			} else {
				if err := s.DeleteRun(bound, id); err != nil {
					t.Fatal(err)
				}
				stageMongoTombstone(t, ctx, s, id, false)
				if _, err := s.CreateRun(ctx, legacy, "wf", nil); err != nil {
					t.Fatal(err)
				}
				if err := s.DeleteRun(ctx, legacy); err != nil {
					t.Fatal(err)
				}
				stageMongoTombstone(t, ctx, s, legacy, false)
			}
			if _, _, err := store.ObserveRun(ctx, s, id); !errors.Is(err, store.ErrRunDeleted) {
				t.Fatalf("fixture premise: ObserveRun of the decided deletion = %v, want %v (no binding to carry)", err, store.ErrRunDeleted)
			}
			tombstone := rawRun(t, s, ctx, id)
			for name, birth := range map[string]func() error{
				"CreateRun": func() error { _, err := s.CreateRun(ctx, id, "wf", nil); return err },
				"a protocol-1 birth": func() error {
					_, err := store.CreateRunWithValueFormat(ctx, s, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: store.LegacyValueFormat, DataProtocol: store.IncarnationRunData})
					return err
				},
			} {
				if err := birth(); !errors.Is(err, store.ErrRunDeleted) && !errors.Is(err, fs.ErrExist) {
					t.Fatalf("%s under the tombstoned ID = %v, want it refused", name, err)
				}
			}
			if after := rawRun(t, s, ctx, id); !bytes.Equal(after, tombstone) {
				t.Fatalf("the refused births under the tombstoned ID rewrote its tombstone:\n%v\nwas\n%v", after, tombstone)
			}
			namespaced := func() int64 {
				var n int64
				for _, name := range []string{colIncarnationEvents, colIncarnationNotes} {
					c, err := s.db.Collection(name).CountDocuments(ctx, bson.M{"run_id": id})
					if err != nil {
						t.Fatal(err)
					}
					n += c
				}
				return n
			}
			if pending && namespaced() == 0 {
				t.Fatal("fixture premise: the pending deletion holds no event or note in its namespace")
			}
			reaped, err := finishMongoDeletion(ctx, s, writer, id)
			if err != nil {
				t.Fatalf("%s on a decided protocol-1 deletion in the iterion_exact build = %v, want it finished", writer, err)
			}
			if n := namespaced(); n != 0 {
				t.Fatalf("%s left %d events and notes in the namespace of the decided deletion", writer, n)
			}
			if pending {
				state, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
				if err != nil {
					t.Fatal(err)
				}
				if v, ok := state.Lookup(valueCleanupPendingField).BooleanOK(); !ok || v {
					t.Fatalf("%s finishing a decided deletion left %s = %v", writer, valueCleanupPendingField, state.Lookup(valueCleanupPendingField))
				}
				return
			}
			for _, tombstone := range []string{id, legacy} {
				if n, err := s.runs.CountDocuments(ctx, bson.M{"_id": tombstone}); err != nil || n != 0 {
					t.Errorf("the prune kept tombstone %s: %d documents (%v)", tombstone, n, err)
				}
			}
			if reaped != 2 {
				t.Fatalf("PruneDeletionMarkers reaped %d, want both tombstones", reaped)
			}
		})
	}
}

// stageMongoTombstone writes the tombstone a deletion of id leaves: cleanup
// pending, as a delete that stopped after its tombstone transaction leaves
// it, or completed, aged past any prune cutoff the tests pass.
func stageMongoTombstone(t *testing.T, ctx context.Context, s *Store, id string, pending bool) {
	t.Helper()
	at := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Millisecond)
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"deleted_at": at, "status": "deleted", valueCleanupPendingField: pending}}); err != nil {
		t.Fatal(err)
	}
}

// finishMongoDeletion calls writer, unbound, on the decided deletion of run
// id: DeleteRun names it, the prune reaps every aged tombstone.
func finishMongoDeletion(ctx context.Context, s *Store, writer, id string) (int, error) {
	switch writer {
	case "DeleteRun":
		return 0, s.DeleteRun(ctx, id)
	case "DeleteDecidedRun":
		finished, err := s.DeleteDecidedRun(ctx, id)
		if err == nil && !finished {
			return 0, fmt.Errorf("DeleteDecidedRun on a decided protocol-1 deletion removed nothing, want it finished")
		}
		return 0, err
	}
	return s.PruneDeletionMarkers(ctx, time.Now())
}

// TestWriterFenceMongoKeepsAnUndecidedDeletionRefused gives DeleteRun,
// unbound and bound to the run's header, and an unbound prune, on the
// protocol-1 fixture, a tombstone whose deletion they must not finish. A
// tombstone without its cleanup state (valueCleanupPendingField), the shape a
// binary blind to the data header leaves, is refused, the state named, by
// every one of them (valueCleanupPending): none takes its cleanup as complete
// or reaps it, and every document, blob and scratch path, the note in the
// run's incarnation namespace included, is unchanged. A record whose deletion
// mark LoadRun's decode refuses answers each DeleteRun with that decode's
// error, an unbound one with the unbound refusal too, both in the chain, and
// is skipped by the prune, as a protocol-0 record whose mark LoadRun refuses
// is, so the protocol-0 tombstone beside it is reaped and nothing else
// changes. A build without iterion_exact refuses every call with the
// capability fence, nothing changed.
func TestWriterFenceMongoKeepsAnUndecidedDeletionRefused(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	const legacy = "zzz-legacy-tombstone"
	at := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Millisecond)
	shapes := map[string]bson.M{
		"unrecorded cleanup": {"$set": bson.M{"deleted_at": at, "status": "deleted"}, "$unset": bson.M{valueCleanupPendingField: ""}},
		"undecodable mark":   {"$set": bson.M{"deleted_at": at, "Deleted_At": "not a date", "status": "deleted", valueCleanupPendingField: false}},
	}
	for shape, update := range shapes {
		for _, writer := range []string{"DeleteRun", "bound DeleteRun", "PruneDeletionMarkers"} {
			t.Run(shape+"/"+writer, func(t *testing.T) {
				t.Parallel()
				s, ctx := protocolOneMongoRun(t)
				// The incarnation object namespaces a protocol-1 delete resolves
				// before its tombstone transaction, so the call meets the state.
				s.blob = &namespaceInboxBlob{&valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}}
				bound := boundMongoFenceRun(t, ctx, s)
				strictMongoNote(t, ctx, s)
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": storetest.FenceRun}, update); err != nil {
					t.Fatal(err)
				}
				skipped := storetest.ProtocolOneStorage && shape == "undecodable mark" && writer == "PruneDeletionMarkers"
				if skipped {
					if _, err := s.CreateRun(ctx, legacy, "wf", nil); err != nil {
						t.Fatal(err)
					}
					if err := s.DeleteRun(ctx, legacy); err != nil {
						t.Fatal(err)
					}
					stageMongoTombstone(t, ctx, s, legacy, false)
				}
				tombstone := rawRun(t, s, ctx, storetest.FenceRun)
				before := mongoDigest(t, s)
				var reaped int
				var err error
				if writer == "bound DeleteRun" {
					err = s.DeleteRun(bound, storetest.FenceRun)
				} else {
					reaped, err = finishMongoDeletion(ctx, s, writer, storetest.FenceRun)
				}
				changed := diffMongoDigest(before, mongoDigest(t, s))
				if skipped {
					if err != nil || reaped != 1 {
						t.Fatalf("the prune over a protocol-1 record whose mark LoadRun refuses = %d, %v; want it skipped and the protocol-0 tombstone reaped", reaped, err)
					}
					for _, c := range changed {
						if !strings.Contains(c, legacy) {
							t.Errorf("the prune changed %s; want the protocol-0 tombstone %s removed and nothing else", c, legacy)
						}
					}
					if after := rawRun(t, s, ctx, storetest.FenceRun); !bytes.Equal(after, tombstone) {
						t.Fatalf("the prune rewrote the protocol-1 record it skips:\n%v\nwas\n%v", after, tombstone)
					}
					return
				}
				if err == nil || reaped != 0 || len(changed) > 0 {
					t.Fatalf("%s on the %s protocol-1 tombstone = %d, %v, changed %v; want it refused and no change", writer, shape, reaped, err, changed)
				}
				if !storetest.ProtocolOneStorage {
					if !errors.Is(err, store.ErrRunDataCapability) {
						t.Fatalf("%s on the %s protocol-1 tombstone in a build without iterion_exact = %v, want %v", writer, shape, err, store.ErrRunDataCapability)
					}
					return
				}
				switch shape {
				case "unrecorded cleanup":
					if !strings.Contains(err.Error(), "records no cleanup state ("+valueCleanupPendingField+")") {
						t.Errorf("%s on a protocol-1 tombstone without its cleanup state = %v; want the refusal to name %s", writer, err, valueCleanupPendingField)
					}
				case "undecodable mark":
					if !errors.Is(err, store.ErrRunMetadataUndecodable) || (writer == "DeleteRun") != errors.Is(err, store.ErrRunDataBindingRequired) {
						t.Errorf("%s on a protocol-1 record whose mark LoadRun refuses = %v; want the decode's %v in the chain, and %v for an unbound delete only", writer, err, store.ErrRunMetadataUndecodable, store.ErrRunDataBindingRequired)
					}
				}
			})
		}
	}
}

// boundMongoFenceRun returns ctx bound to the header of the protocol-1
// fixture as an observation of the live run gives it.
func boundMongoFenceRun(t *testing.T, ctx context.Context, s *Store) context.Context {
	t.Helper()
	header, err := s.ObserveRunDataHeader(ctx, storetest.FenceRun)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := store.CaptureRunDataBinding(header)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := store.WithRunDataBinding(ctx, binding)
	if err != nil {
		t.Fatal(err)
	}
	return bound
}

// TestWriterFenceMongoDecidedDeletionJudgesAnUnboundRefusalOnly witnesses,
// one scenario each, the two guards of decidedDeletion on a decided
// protocol-1 tombstone, its cleanup completed: a refusal other than
// store.ErrRunDataBindingRequired, and a refusal met under a binding (here
// the tombstone's own), come back as they were, ctx unchanged and no run,
// though the second decode under the tombstone's header accepts the record
// in the iterion_exact build. A re-bind that ctx refuses answers the unbound
// refusal and that refusal's cause, ctx unchanged and no run, in both builds,
// one scenario per refusing site: a cancelled ctx fails the projection of the
// header (projectedRunDataHeader), a ctx whose value format intent names
// another run fails the binding (store.WithRunDataBinding). The unbound
// binding refusal itself is judged again: the iterion_exact build answers the
// tombstone and ctx bound to its header; a build without it, that refusal and
// the capability fence's.
func TestWriterFenceMongoDecidedDeletionJudgesAnUnboundRefusalOnly(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	s, ctx := protocolOneMongoRun(t)
	stageMongoTombstone(t, ctx, s, storetest.FenceRun, false)
	_, raw, err := s.readRunFormatMetadata(ctx, storetest.FenceRun)
	if !errors.Is(err, storetest.UnboundProtocolOneRefusal) || raw == nil {
		t.Fatalf("fixture premise: the unbound read of the decided tombstone = %v, want %v and the record", err, storetest.UnboundProtocolOneRefusal)
	}
	header, err := projectedRunDataHeader(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := store.CaptureRunDataBinding(header)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := store.WithRunDataBinding(ctx, binding)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		ctx     context.Context
		refusal error
	}{
		"another refusal":         {ctx, fmt.Errorf("%w: another refusal", store.ErrRunDataIdentityChanged)},
		"a refusal under binding": {bound, store.ErrRunDataBindingRequired},
	} {
		c, r, err := decidedDeletion(tc.ctx, s.runs, raw, tc.refusal)
		if c != tc.ctx || r != nil || err != tc.refusal {
			t.Errorf("decidedDeletion of %s = ctx kept %t, run %v, %v; want ctx, no run and %v as they were", name, c == tc.ctx, r, err, tc.refusal)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	anotherIntent, err := store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: storetest.FenceRun + "-another", Format: header.Format})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		ctx   context.Context
		cause error
	}{
		"a cancelled ctx":                       {cancelled, context.Canceled},
		"another run's value format intent ctx": {anotherIntent, store.ErrRunDataIdentityChanged},
	} {
		c, r, err := decidedDeletion(tc.ctx, s.runs, raw, store.ErrRunDataBindingRequired)
		if c != tc.ctx || r != nil || !errors.Is(err, store.ErrRunDataBindingRequired) || !errors.Is(err, tc.cause) {
			t.Errorf("decidedDeletion of the unbound refusal under %s = ctx kept %t, run %v, %v; want ctx, no run, the refusal and %v", name, c == tc.ctx, r, err, tc.cause)
		}
	}
	c, r, err := decidedDeletion(ctx, s.runs, raw, store.ErrRunDataBindingRequired)
	if !storetest.ProtocolOneStorage {
		if c != ctx || r != nil || !errors.Is(err, store.ErrRunDataBindingRequired) || !errors.Is(err, store.ErrRunDataCapability) {
			t.Fatalf("decidedDeletion of the unbound refusal in a build without iterion_exact = ctx kept %t, run %v, %v; want ctx, no run, the refusal and %v", c == ctx, r, err, store.ErrRunDataCapability)
		}
		return
	}
	if err != nil || r == nil || r.DeletedAt == nil {
		t.Fatalf("decidedDeletion of the unbound refusal = %v, %v; want the decided tombstone", r, err)
	}
	if b, ok := store.RunDataBindingFrom(c); !ok || b.Header() != header {
		t.Fatalf("decidedDeletion bound ctx to %+v (%t), want the tombstone's own header %+v", b.Header(), ok, header)
	}
}

// mongoWriterFenceCrossRunWriters are the methods of
// storetest.WriterFenceNotRunScoped that reach a run's data on the Mongo
// store and hold the writer fence on a protocol-1 run.
// TestWriterFenceMongoCrossRunWritersHoldProtocolOne gives each its runtime
// twin.
var mongoWriterFenceCrossRunWriters = map[string]string{
	"PruneDeletionMarkers": "the reap of an aged tombstone reads its record through decodeRunFormatRecord and the writer fence of a decided deletion (decidedDeletion): a build without iterion_exact refuses the call at a protocol-1 tombstone before it is reaped; the iterion_exact build, which stores protocol 1, reaps it once its tombstone records its cleanup completed",
	"PutIRBlob":            "every run the key belongs to meets the writer fence first (fenceIRBlobOwners): a protocol-1 owner is refused before the ledger record and the object, for each shape of the run's IR family",
}

// TestWriterFenceMongoCrossRunWritersHoldProtocolOne gives each fenced Mongo
// cross-run writer its runtime twin on the protocol-1 fixture: the call
// answers the refusal an unbound read gets in this build
// (storetest.UnboundProtocolOneRefusal) and leaves every document, blob and
// scratch path unchanged. A twin that finishes a deletion its tombstone
// already decided is refused that way in a build without iterion_exact only:
// the iterion_exact build finishes it (decidedDeletion), so there the prune
// reaps the protocol-1 tombstone.
func TestWriterFenceMongoCrossRunWritersHoldProtocolOne(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	// named is whether the refusal names the protocol-1 run; decided is a
	// call on a run whose tombstone records its cleanup completed.
	type twin struct {
		writer  string
		setup   func(ctx context.Context, s *Store) error
		call    func(ctx context.Context, s *Store) (int64, error)
		named   bool
		decided bool
	}
	putIR := func(logicalID func() (string, error)) func(ctx context.Context, s *Store) (int64, error) {
		return func(ctx context.Context, s *Store) (int64, error) {
			id, err := logicalID()
			if err != nil {
				return 0, err
			}
			_, err = s.PutIRBlob(ctx, id, []byte("x"))
			return 0, err
		}
	}
	digest := strings.Repeat("d", 64)
	cases := map[string]twin{
		"PruneDeletionMarkers": {
			writer: "PruneDeletionMarkers",
			setup: func(ctx context.Context, s *Store) error {
				_, err := s.runs.UpdateOne(ctx, bson.M{"_id": storetest.FenceRun}, bson.M{"$set": bson.M{"deleted_at": time.Now().Add(-48 * time.Hour), valueCleanupPendingField: false}})
				return err
			},
			call: func(ctx context.Context, s *Store) (int64, error) {
				n, err := s.PruneDeletionMarkers(ctx, time.Now())
				return int64(n), err
			},
			decided: true,
		},
		"PutIRBlob/frozen program": {writer: "PutIRBlob", named: true, call: putIR(func() (string, error) {
			return blob.FrozenProgramLogicalKey(storetest.FenceRun, "d"), nil
		})},
		"PutIRBlob/bundle snapshot": {writer: "PutIRBlob", named: true, call: putIR(func() (string, error) {
			return storetest.FenceRun + store.IRBlobFamilyInfix + digest, nil
		})},
		"PutIRBlob/compiled IR": {writer: "PutIRBlob", named: true, call: putIR(func() (string, error) {
			return store.IRContentLogicalID(storetest.FenceRun, digest, bytes.NewReader(make([]byte, 16)))
		})},
		"PutIRBlob/run id": {writer: "PutIRBlob", named: true, call: putIR(func() (string, error) {
			return storetest.FenceRun, nil
		})},
	}
	covered := map[string]bool{}
	for _, tc := range cases {
		covered[tc.writer] = true
	}
	for name := range mongoWriterFenceCrossRunWriters {
		if _, ok := storetest.WriterFenceNotRunScoped[name]; !ok {
			t.Errorf("%s is a cross-run writer but not in storetest.WriterFenceNotRunScoped", name)
		}
		if !covered[name] {
			t.Errorf("cross-run writer %s has no runtime twin", name)
		}
		if _, ok := storetest.WriterFenceProtocolOneExceptions[name]; ok {
			t.Errorf("%s is both a fenced cross-run writer and a named exception of the fence", name)
		}
	}
	for name, tc := range cases {
		if _, ok := mongoWriterFenceCrossRunWriters[tc.writer]; !ok {
			t.Errorf("twin %s names %s, which is not a cross-run writer", name, tc.writer)
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, ctx := protocolOneMongoRun(t)
			if tc.setup != nil {
				if err := tc.setup(ctx, s); err != nil {
					t.Fatal(err)
				}
			}
			before := mongoDigest(t, s)
			n, err := tc.call(ctx, s)
			changed := diffMongoDigest(before, mongoDigest(t, s))
			if tc.decided && storetest.ProtocolOneStorage {
				if left, cerr := s.runs.CountDocuments(ctx, bson.M{"_id": storetest.FenceRun}); err != nil || n != 1 || cerr != nil || left != 0 {
					t.Errorf("%s on the decided protocol-1 deletion = %d, %v (documents left: %d, %v); want it reaped (%s)", name, n, err, left, cerr, mongoWriterFenceCrossRunWriters[tc.writer])
				}
				return
			}
			if !errors.Is(err, storetest.UnboundProtocolOneRefusal) || (tc.named && !strings.Contains(fmt.Sprint(err), storetest.FenceRun)) {
				t.Errorf("%s on the protocol-1 run = %v, want %v (naming %s: %t)", name, err, storetest.UnboundProtocolOneRefusal, storetest.FenceRun, tc.named)
			}
			if n != 0 || len(changed) > 0 {
				t.Errorf("%s = %d, changed %v; want 0 and no change (%s)", name, n, changed, mongoWriterFenceCrossRunWriters[tc.writer])
			}
		})
	}
}

// TestWriterFenceMongoExceptionsRewriteProtocolOne is the Mongo twin of
// TestWriterFenceFilesystemExceptionsRewriteProtocolOne: each named exception
// of the protocol-1 writer fence (storetest.WriterFenceProtocolOneExceptions)
// rewrites the protocol-1 fixture in every build. Account erasure
// (docs/agents/engine/account-erasure.md) rewrites the erased author of the
// run's note in the legacy note collection and in the strict one
// (run_data_v1_notes, under the run's birth namespace), with no binding and
// in a build that refuses every other unbound write of the run. The test
// fails once the exception stops rewriting either domain.
func TestWriterFenceMongoExceptionsRewriteProtocolOne(t *testing.T) {
	if os.Getenv("ITERION_TEST_MONGO_URI") == "" {
		t.Skip("ITERION_TEST_MONGO_URI not set; skipping the Mongo writer fence")
	}
	cases := map[string]func(ctx context.Context, s *Store) (int64, error){
		"ReattributeRunNotes": func(ctx context.Context, s *Store) (int64, error) {
			return s.ReattributeRunNotes(ctx, writerFenceNoteAuthor, "erased")
		},
	}
	for name := range storetest.WriterFenceProtocolOneExceptions {
		if _, ok := storetest.WriterFenceNotRunScoped[name]; !ok {
			t.Errorf("%s is a named exception but not in storetest.WriterFenceNotRunScoped", name)
		}
		if _, ok := cases[name]; !ok {
			t.Errorf("named exception %s has no runtime twin", name)
		}
	}
	for name := range cases {
		if _, ok := storetest.WriterFenceProtocolOneExceptions[name]; !ok {
			t.Errorf("twin %s names no exception of storetest.WriterFenceProtocolOneExceptions", name)
		}
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, ctx := protocolOneMongoRun(t)
			if _, err := s.AppendRunNote(ctx, storetest.FenceRun, store.RunNote{Body: "x"}); !errors.Is(err, storetest.UnboundProtocolOneRefusal) {
				t.Fatalf("fixture premise: AppendRunNote on the protocol-1 run = %v, want %v", err, storetest.UnboundProtocolOneRefusal)
			}
			strict := strictMongoNote(t, ctx, s)
			domains := map[string]bson.M{
				s.runNotes.Name():   {"run_id": storetest.FenceRun},
				colIncarnationNotes: {"run_id": storetest.FenceRun, "data_namespace": strict},
			}
			for coll, filter := range domains {
				if n, err := s.db.Collection(coll).CountDocuments(ctx, bson.M{"$and": bson.A{filter, bson.M{"author": writerFenceNoteAuthor}}}); err != nil || n != 1 {
					t.Fatalf("fixture premise: %s holds %d notes of %s (%v), want 1", coll, n, writerFenceNoteAuthor, err)
				}
			}
			before := mongoDigest(t, s)
			n, err := call(ctx, s)
			changed := diffMongoDigest(before, mongoDigest(t, s))
			exception := storetest.WriterFenceProtocolOneExceptions[name]
			if err != nil || n != int64(len(domains)) {
				t.Fatalf("%s on the protocol-1 run = %d, %v; want both note domains rewritten, the named exception of the writer fence (%s)", name, n, err, exception)
			}
			for coll, filter := range domains {
				if n, err := s.db.Collection(coll).CountDocuments(ctx, bson.M{"$and": bson.A{filter, bson.M{"author": "erased"}}}); err != nil || n != 1 {
					t.Errorf("%s rewrote %d notes of the protocol-1 run in %s (%v), want 1: the named exception of the writer fence (%s) no longer holds", name, n, coll, err, exception)
				}
			}
			t.Logf("named exception %s rewrote the protocol-1 run: %v", name, changed)
		})
	}
}

// strictMongoNote inserts, in the strict note collection under the
// protocol-1 fixture's birth namespace, a note authored by
// writerFenceNoteAuthor, and returns that namespace.
func strictMongoNote(t *testing.T, ctx context.Context, s *Store) string {
	t.Helper()
	header, err := s.ObserveRunDataHeader(ctx, storetest.FenceRun)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := store.CaptureRunDataBinding(header)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := store.WithRunDataBinding(ctx, binding)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := store.ResolveIncarnationDataScope(bound, header)
	if err != nil {
		t.Fatal(err)
	}
	namespace, err := scope.BlobPrefix()
	if err != nil {
		t.Fatal(err)
	}
	tenant, _ := store.TenantFromContext(ctx)
	row := bson.M{"run_id": storetest.FenceRun, "seq": 0, "tenant_id": tenant, "data_namespace": namespace, "author": writerFenceNoteAuthor, "body": "strict"}
	if _, err := s.db.Collection(colIncarnationNotes).InsertOne(ctx, row); err != nil {
		t.Fatal(err)
	}
	return namespace
}

// protocolOneMongoRun seeds a historical run with one record of every
// sidecar the rows touch, then sets data_protocol 1 on its document.
func protocolOneMongoRun(t *testing.T) (*Store, context.Context) {
	t.Helper()
	s, ctx := valueFormatMongo(t, false)
	run := storetest.FenceRun
	r, err := s.CreateRun(ctx, run, "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	seed := []func() error{
		func() error { _, err := s.AppendEvent(ctx, run, store.Event{Type: store.EventRunStarted}); return err },
		func() error {
			return s.WriteArtifact(ctx, &store.Artifact{RunID: run, NodeID: "node", Version: 1, Data: map[string]any{"v": 1}})
		},
		func() error {
			return s.WriteInteraction(ctx, &store.Interaction{ID: "interaction", RunID: run, NodeID: "node"})
		},
		func() error { return s.AppendQueuedMessage(ctx, run, store.QueuedUserMessage{ID: "m1", Text: "x"}) },
		func() error { return s.AppendRunLog(ctx, run, 0, []byte("log\n")) },
		func() error {
			return s.WriteAttachment(ctx, run, store.AttachmentRecord{Name: "a.txt", MIME: "text/plain", Size: 1}, bytes.NewReader([]byte("a")))
		},
		func() error { _, err := s.AddWatchedIssues(ctx, run, []string{"watched"}); return err },
		func() error {
			_, err := s.AppendRunNote(ctx, run, store.RunNote{Author: writerFenceNoteAuthor, Body: "note"})
			return err
		},
		func() error { return s.WriteTurn(ctx, &store.TurnCheckpoint{RunID: run, NodeID: "node", TurnIndex: 1}) },
		func() error { return s.PutBackendSession(ctx, run, "session", []byte("old")) },
		func() error { return s.PutScratchBank(ctx, run, bytes.NewReader([]byte("old")), 3) },
		func() error {
			_, _, err := s.ClaimRouteDecision(ctx, store.RouteDecision{RunID: run, OutcomeSeq: 1}, time.Now().UTC())
			return err
		},
		func() error {
			return s.PutCodemodeScratch(ctx, run, "seed", json.RawMessage(`0`), store.CodemodeScratchLimits{Entries: 8, Bytes: 4096})
		},
	}
	for i, step := range seed {
		if err := step(); err != nil {
			t.Fatalf("seed step %d: %v", i, err)
		}
	}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": run}, bson.M{"$set": bson.M{"data_protocol": 1}}); err != nil {
		t.Fatal(err)
	}
	header, err := s.ObserveRunDataHeader(ctx, run)
	if err != nil || header.Protocol != store.IncarnationRunData || header.BirthID != r.BirthID {
		t.Fatalf("fixture header = %+v, %v; want protocol 1 under birth %q", header, err, r.BirthID)
	}
	return s, ctx
}

// mongoDigest maps every document of every collection and every blob to a
// content hash, and every path of the run-files scratch roots to its kind,
// mode and content hash.
func mongoDigest(t *testing.T, s *Store) map[string]string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := map[string]string{}
	names, err := s.db.ListCollectionNames(ctx, bson.D{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		cur, err := s.db.Collection(name).Find(ctx, bson.D{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
		if err != nil {
			t.Fatal(err)
		}
		for cur.Next(ctx) {
			out[fmt.Sprintf("%s %s", name, cur.Current.Lookup("_id"))] = fmt.Sprintf("%x", sha256.Sum256(cur.Current))
		}
		if err := errors.Join(cur.Err(), cur.Close(ctx)); err != nil {
			t.Fatal(err)
		}
	}
	spaces := map[string]*inMemoryBlob{}
	switch b := s.blob.(type) {
	case *inMemoryBlob:
		spaces["blob/"] = b
	case *valueFormatTestBlob:
		spaces["blob/"], spaces["blob-exact/"] = b.inMemoryBlob, b.exact
	case *namespaceInboxBlob:
		spaces["blob/"], spaces["blob-exact/"] = b.inMemoryBlob, b.exact
	default:
		t.Fatalf("writer fence digest needs an in-memory blob, got %T", s.blob)
	}
	for prefix, space := range spaces {
		for key, body := range space.data {
			out[prefix+key] = fmt.Sprintf("%x", sha256.Sum256(body))
		}
	}
	if s.runFilesScratch == "" {
		t.Fatal("writer fence digest needs a run-files scratch root")
	}
	// The legacy root and its -v2 / -incarnations siblings
	// (runFilesScratchDirForFormat, runFilesScratchIncarnation).
	for _, root := range []string{s.runFilesScratch, s.runFilesScratch + "-v2", s.runFilesScratch + "-incarnations"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) && path == root {
				return filepath.SkipDir
			}
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			switch {
			case d.Type()&fs.ModeSymlink != 0:
				target, err := os.Readlink(path)
				if err != nil {
					return err
				}
				out["scratch/"+path] = "symlink " + target
			case d.IsDir():
				out["scratch/"+path] = fmt.Sprintf("dir %v", info.Mode())
			default:
				body, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				out["scratch/"+path] = fmt.Sprintf("file %v %x", info.Mode(), sha256.Sum256(body))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func diffMongoDigest(before, after map[string]string) []string {
	var out []string
	for key, b := range before {
		if a, ok := after[key]; !ok {
			out = append(out, "removed "+key)
		} else if a != b {
			out = append(out, "changed "+key)
		}
	}
	for key := range after {
		if _, ok := before[key]; !ok {
			out = append(out, "added "+key)
		}
	}
	sort.Strings(out)
	return out
}
