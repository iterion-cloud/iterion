package store_test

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
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// writerFenceImpls are the two run stores whose writers the protocol fence
// must cover.
var writerFenceImpls = []storetest.Impl{{Dir: ".", Receiver: "FilesystemRunStore"}, {Dir: "mongo", Receiver: "Store"}}

// fsWriterFenceRefusals are filesystem rows whose call names an occupied run
// ID to create a historical run, and the decided-only delete: the no-replace
// refusal and the refusal of a run whose deletion marker does not stand
// answer before any header read, and the tree stays identical. On a decided
// deletion (the marker beside the record) the delete holds the fence through
// checkDeletionHeaderLocked, as DeleteRun does (TestWriterFenceFilesystemFinishesADecidedDeletion).
var fsWriterFenceRefusals = map[string]struct {
	err    error
	reason string
}{
	"CreateQueuedRun":  {fs.ErrExist, "creates a historical run under an unused ID only"},
	"CreateRun":        {fs.ErrExist, "creates a historical run under an unused ID only"},
	"DeleteDecidedRun": {store.ErrRunNotFound, "a decided-only delete answers before any header read: no deletion marker stands under the run's ID, so nothing is removed"},
}

// writerFenceTaggedBirths are rows that create a run of their own under an
// explicit protocol-1 binding instead of writing FenceRun. A build without
// iterion_exact refuses them like every other row; the iterion_exact build
// honours an explicit binding while the store births legacy
// (docs/agents/engine/exact-qualification-lane.md), so there the row births
// storetest.FenceBirthRun under protocol 1 and leaves FenceRun untouched.
var writerFenceTaggedBirths = map[string]string{
	"CreateRunWithValueFormat": "an explicit protocol-1 binding is honoured while the store births legacy",
}

// unboundRefusalReason names the gate that answers a mutator called without
// the run's data binding, in this build.
func unboundRefusalReason() string {
	if storetest.ProtocolOneStorage {
		return "the binding gate: the iterion_exact build stores protocol 1 under its original binding only"
	}
	return "the protocol-1 capability fence of a build without iterion_exact"
}

// TestWriterFenceNegativeSpace pins the v7 writer fence on the AST: every
// exported run-data mutator of the filesystem and Mongo run stores, derived
// from the pkg/store interface types, reaches RequireRunDataStorage — through
// valueRecordFormatLocked / lockRunMetadataMutation (filesystem, both reach
// loadRunRawContext) or withValueRecordWrite / readRunFormatObservation
// (Mongo) — unless it is an exemption that writes no run data. The walk is
// closed: an exported non-observer interface method the stores declare that
// names no run must be recorded in storetest.WriterFenceNotRunScoped. Reachability
// is path-insensitive: a method that meets the fence on one branch only passes
// here, and the runtime rows below catch it.
func TestWriterFenceNegativeSpace(t *testing.T) {
	mutators, err := storetest.RunDataMutators(".", writerFenceImpls...)
	if err != nil {
		t.Fatal(err)
	}
	fsMethods, storeFuncs, err := storetest.FenceReach(".", "FilesystemRunStore", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	mongoMethods, _, err := storetest.FenceReach("mongo", "Store", "store", storeFuncs)
	if err != nil {
		t.Fatal(err)
	}
	if len(mutators) < 80 {
		t.Fatalf("derived %d run-data mutators; the interface walk lost its input", len(mutators))
	}
	isMutator := map[string]bool{}
	var unfenced []string
	for _, m := range mutators {
		isMutator[m.Name] = true
		for _, impl := range []struct {
			name    string
			methods map[string]bool
		}{{"filesystem", fsMethods}, {"mongo", mongoMethods}} {
			fenced, implemented := impl.methods[m.Name]
			_, exempt := storetest.WriterFenceExempt[m.Name]
			if implemented && !fenced && !exempt {
				unfenced = append(unfenced, fmt.Sprintf("%s.%s %v writes run data without reaching %s", impl.name, m.Name, m.Interfaces, storetest.FenceFunc))
			}
		}
	}
	for name := range storetest.WriterFenceExempt {
		if !isMutator[name] {
			unfenced = append(unfenced, name+" is listed as an exemption but is no longer a derived run-data mutator")
		}
	}
	unscoped, err := storetest.NotRunScopedMethods(".", writerFenceImpls...)
	if err != nil {
		t.Fatal(err)
	}
	isUnscoped := map[string]bool{}
	for _, m := range unscoped {
		isUnscoped[m.Name] = true
		if _, ok := storetest.WriterFenceNotRunScoped[m.Name]; !ok {
			unfenced = append(unfenced, fmt.Sprintf("%s %v names no run the derivation recognizes: record what it writes in storetest.WriterFenceNotRunScoped, or name its run parameter id, runID or parentRunID", m.Name, m.Interfaces))
		}
	}
	for name := range storetest.WriterFenceNotRunScoped {
		if !isUnscoped[name] {
			unfenced = append(unfenced, name+" is listed in storetest.WriterFenceNotRunScoped but is no longer a declared, non-observer, not-run-scoped interface method")
		}
	}
	var want, got []string
	for _, m := range mutators {
		_, fsImpl := fsMethods[m.Name]
		_, mongoImpl := mongoMethods[m.Name]
		if _, exempt := storetest.WriterFenceExempt[m.Name]; !exempt && (fsImpl || mongoImpl) {
			want = append(want, m.Name)
		}
	}
	for _, row := range storetest.WriterFenceRows() {
		got = append(got, row.Name)
	}
	slices.Sort(got)
	if !slices.Equal(want, got) {
		unfenced = append(unfenced, fmt.Sprintf("storetest.WriterFenceRows does not cover the derived mutators: missing %v, extra %v", difference(want, got), difference(got, want)))
	}
	sort.Strings(unfenced)
	if len(unfenced) > 0 {
		t.Fatalf("protocol-1 writer fence:\n  %s", strings.Join(unfenced, "\n  "))
	}
	for _, m := range mutators {
		t.Logf("mutator %s %v", m.Name, m.Interfaces)
	}
}

// TestWriterFenceBirthPublication: a birth reservation is exempt only because
// its publication checks the RunCreateSpec protocol.
func TestWriterFenceBirthPublication(t *testing.T) {
	_, storeFuncs, err := storetest.FenceReach(".", "FilesystemRunStore", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, impl := range []struct {
		dir, receiver, qualifier string
	}{{".", "filesystemRunBirth", ""}, {"mongo", "runBirth", "store"}} {
		methods, _, err := storetest.FenceReach(impl.dir, impl.receiver, impl.qualifier, storeFuncs)
		if err != nil {
			t.Fatal(err)
		}
		fenced, ok := methods["Publish"]
		if !ok || !fenced {
			t.Fatalf("%s.Publish implemented=%v reaches %s=%v", impl.receiver, ok, storetest.FenceFunc, fenced)
		}
	}
}

// TestWriterFenceFilesystemRefusesProtocolOne pins the filesystem writer
// fence: every derived run-data mutator of FilesystemRunStore, called without
// a data binding on a run whose header claims protocol 1, is refused and
// leaves the store tree byte-identical. The refusal is the one each build
// gives (storetest.UnboundProtocolOneRefusal): ErrRunDataCapability without
// iterion_exact, ErrRunDataBindingRequired under it. The rows must cover
// exactly the derived mutator set minus its exemptions, so a new mutator fails
// here until its row exists.
func TestWriterFenceFilesystemRefusesProtocolOne(t *testing.T) {
	mutators, err := storetest.RunDataMutators(".", writerFenceImpls...)
	if err != nil {
		t.Fatal(err)
	}
	fsMethods, _, err := storetest.FenceReach(".", "FilesystemRunStore", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var want, got []string
	for _, m := range mutators {
		if _, ok := fsMethods[m.Name]; ok {
			if _, exempt := storetest.WriterFenceExempt[m.Name]; !exempt {
				want = append(want, m.Name)
			}
		}
	}
	var rows []storetest.WriterFenceRow
	for _, row := range storetest.WriterFenceRows() {
		if _, ok := fsMethods[row.Name]; ok {
			rows = append(rows, row)
			got = append(got, row.Name)
		}
	}
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("rows do not cover the derived filesystem mutators:\n missing %v\n extra   %v", difference(want, got), difference(got, want))
	}
	for _, row := range rows {
		t.Run(row.Name, func(t *testing.T) {
			t.Parallel()
			s, ctx := protocolOneFilesystemRun(t)
			before := treeDigest(t, s.Root())
			err := row.Call(ctx, s)
			changed := diffDigest(before, treeDigest(t, s.Root()))
			wantErr, why := storetest.UnboundProtocolOneRefusal, unboundRefusalReason()
			if refusal, ok := fsWriterFenceRefusals[row.Name]; ok {
				wantErr, why = refusal.err, refusal.reason
			}
			if birth, ok := writerFenceTaggedBirths[row.Name]; ok && storetest.ProtocolOneStorage {
				requireFilesystemTaggedBirth(t, s, row.Name, birth, err, changed)
				return
			}
			if len(changed) > 0 {
				t.Errorf("%s changed the store before or despite the fence (err=%v):\n  %s", row.Name, err, strings.Join(changed, "\n  "))
			}
			if !errors.Is(err, wantErr) {
				t.Errorf("%s on a protocol-1 run = %v, want %v (%s)", row.Name, err, wantErr, why)
			}
		})
	}
}

// requireFilesystemTaggedBirth holds a writerFenceTaggedBirths row in the
// iterion_exact build: the call succeeds, only adds paths named after
// storetest.FenceBirthRun (its run directory and its write lock) and births
// that run under protocol 1.
func requireFilesystemTaggedBirth(t *testing.T, s *store.FilesystemRunStore, name, birth string, err error, changed []string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s in the iterion_exact build = %v, want a protocol-1 birth (%s)", name, err, birth)
	}
	for _, c := range changed {
		op, path, _ := strings.Cut(c, " ")
		if op != "added" || !slices.Contains(strings.Split(path, string(filepath.Separator)), storetest.FenceBirthRun) {
			t.Errorf("%s changed %s, outside the run it births", name, c)
		}
	}
	header, err := s.ObserveRunDataHeader(t.Context(), storetest.FenceBirthRun)
	if err != nil || header.Protocol != store.IncarnationRunData {
		t.Fatalf("%s born header = %+v, %v; want protocol 1 (%s)", name, header, err, birth)
	}
}

// TestWriterFenceFilesystemBoundDeleteRefusesProtocolOne: a delete carrying
// the run's data binding compares the strict header under the run lock and
// meets the fence (the unbound delete is a row of
// TestWriterFenceFilesystemRefusesProtocolOne). Without
// iterion_exact the fence is the capability gate, and the delete is refused
// with the tree unchanged. The iterion_exact build stores protocol 1, so a
// delete bound to a stale birth of the run is refused with
// ErrRunDataIdentityChanged, the tree unchanged, and the delete bound to the
// run's own birth deletes it.
func TestWriterFenceFilesystemBoundDeleteRefusesProtocolOne(t *testing.T) {
	s, ctx := protocolOneFilesystemRun(t)
	header, err := s.ObserveRunDataHeader(ctx, storetest.FenceRun)
	if err != nil {
		t.Fatal(err)
	}
	bind := func(h store.RunDataHeader) context.Context {
		t.Helper()
		binding, err := store.CaptureRunDataBinding(h)
		if err != nil {
			t.Fatal(err)
		}
		bound, err := store.WithRunDataBinding(ctx, binding)
		if err != nil {
			t.Fatal(err)
		}
		return bound
	}
	if storetest.ProtocolOneStorage {
		stale := header
		stale.BirthID += "-stale"
		before := treeDigest(t, s.Root())
		err = s.DeleteRun(bind(stale), storetest.FenceRun)
		if changed := diffDigest(before, treeDigest(t, s.Root())); len(changed) > 0 {
			t.Errorf("DeleteRun bound to a stale birth changed the store (err=%v):\n  %s", err, strings.Join(changed, "\n  "))
		}
		if !errors.Is(err, store.ErrRunDataIdentityChanged) {
			t.Fatalf("DeleteRun of a protocol-1 run bound to a stale birth = %v, want %v", err, store.ErrRunDataIdentityChanged)
		}
		if err = s.DeleteRun(bind(header), storetest.FenceRun); err != nil {
			t.Fatalf("bound DeleteRun of a protocol-1 run in the iterion_exact build = %v, want the run deleted", err)
		}
		if _, err = s.ObserveRunDataHeader(ctx, storetest.FenceRun); !errors.Is(err, store.ErrRunDeleted) && !errors.Is(err, store.ErrRunNotFound) {
			t.Fatalf("header of the deleted protocol-1 run = %v, want the run deleted", err)
		}
		return
	}
	before := treeDigest(t, s.Root())
	err = s.DeleteRun(bind(header), storetest.FenceRun)
	if changed := diffDigest(before, treeDigest(t, s.Root())); len(changed) > 0 {
		t.Errorf("bound DeleteRun changed the store (err=%v):\n  %s", err, strings.Join(changed, "\n  "))
	}
	if !errors.Is(err, store.ErrRunDataCapability) {
		t.Fatalf("bound DeleteRun of a protocol-1 run = %v, want %v", err, store.ErrRunDataCapability)
	}
}

// writerFenceNoteAuthor is the author of the note the protocol-1 fixture seeds.
const writerFenceNoteAuthor = "alice"

// fsWriterFenceCrossRunWriters are the methods of
// storetest.WriterFenceNotRunScoped that reach a run's data on the filesystem
// store and hold the writer fence on a protocol-1 run.
// TestWriterFenceFilesystemCrossRunWritersHoldProtocolOne gives each its
// runtime twin.
var fsWriterFenceCrossRunWriters = map[string]string{
	"PruneDeletionMarkers": "the reap of an aged tombstone whose run.json survived beside its marker meets the writer fence of a decided deletion (checkDeletionHeaderLocked): a build without iterion_exact refuses the call at a protocol-1 tombstone before it is reaped; the iterion_exact build, which stores protocol 1, reaps it",
}

// TestWriterFenceFilesystemCrossRunWritersHoldProtocolOne gives each fenced
// filesystem cross-run writer its runtime twin on the protocol-1 fixture: the
// call answers the refusal an unbound load gets in this build
// (storetest.UnboundProtocolOneRefusal), names the protocol-1 run and leaves
// the store byte-identical. A twin that finishes a deletion its marker
// already decided is refused that way in a build without iterion_exact only:
// the iterion_exact build finishes it (requireRunJSONStorage).
func TestWriterFenceFilesystemCrossRunWritersHoldProtocolOne(t *testing.T) {
	type twin struct {
		setup func(s *store.FilesystemRunStore) error
		call  func(ctx context.Context, s *store.FilesystemRunStore) (int, error)
		// decided is a call on a run whose deletion marker exists.
		decided bool
	}
	cases := map[string]twin{
		"PruneDeletionMarkers": {
			// A delete whose cleanup kept run.json leaves its marker beside it.
			setup: func(s *store.FilesystemRunStore) error {
				marker := filepath.Join(s.Root(), "runs", storetest.FenceRun, ".deleted")
				aged := time.Now().Add(-48 * time.Hour)
				return errors.Join(os.WriteFile(marker, nil, 0o600), os.Chtimes(marker, aged, aged))
			},
			call: func(ctx context.Context, s *store.FilesystemRunStore) (int, error) {
				return s.PruneDeletionMarkers(ctx, time.Now())
			},
			decided: true,
		},
	}
	var want, got []string
	for name := range fsWriterFenceCrossRunWriters {
		want = append(want, name)
		if _, ok := storetest.WriterFenceNotRunScoped[name]; !ok {
			t.Errorf("%s is a cross-run writer but not in storetest.WriterFenceNotRunScoped", name)
		}
		if _, ok := storetest.WriterFenceProtocolOneExceptions[name]; ok {
			t.Errorf("%s is both a fenced cross-run writer and a named exception of the fence", name)
		}
	}
	for name := range cases {
		got = append(got, name)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("twins %v do not cover the fenced cross-run writers %v", got, want)
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, ctx := protocolOneFilesystemRun(t)
			if err := tc.setup(s); err != nil {
				t.Fatal(err)
			}
			before := treeDigest(t, s.Root())
			n, err := tc.call(ctx, s)
			changed := diffDigest(before, treeDigest(t, s.Root()))
			if tc.decided && storetest.ProtocolOneStorage {
				if _, statErr := os.Stat(filepath.Join(s.Root(), "runs", storetest.FenceRun)); err != nil || n != 1 || !errors.Is(statErr, fs.ErrNotExist) {
					t.Errorf("%s on the decided protocol-1 deletion = %d, %v (run directory: %v); want it reaped (%s)", name, n, err, statErr, fsWriterFenceCrossRunWriters[name])
				}
				return
			}
			if !errors.Is(err, storetest.UnboundProtocolOneRefusal) || !strings.Contains(fmt.Sprint(err), storetest.FenceRun) {
				t.Errorf("%s on the protocol-1 run = %v, want %v naming %s (%s)", name, err, storetest.UnboundProtocolOneRefusal, storetest.FenceRun, unboundRefusalReason())
			}
			if n != 0 || len(changed) > 0 {
				t.Errorf("%s = %d, changed %v; want 0 and no change (%s)", name, n, changed, fsWriterFenceCrossRunWriters[name])
			}
		})
	}
}

// TestWriterFenceFilesystemExceptionsRewriteProtocolOne gives each named
// exception of the protocol-1 writer fence
// (storetest.WriterFenceProtocolOneExceptions) its filesystem twin on the
// protocol-1 fixture, in every build: account erasure
// (docs/agents/engine/account-erasure.md) rewrites the erased author of the
// run's note in the legacy domain (runs/<id>/notes) and in the strict domain
// (.run-data-v1, under the run's birth), with no binding and in a build that
// refuses every other unbound write of the run. The test fails once the
// exception stops rewriting either domain: the exception is then stale.
func TestWriterFenceFilesystemExceptionsRewriteProtocolOne(t *testing.T) {
	cases := map[string]func(ctx context.Context, s *store.FilesystemRunStore) (int64, error){
		"ReattributeRunNotes": func(ctx context.Context, s *store.FilesystemRunStore) (int64, error) {
			return s.ReattributeRunNotes(ctx, writerFenceNoteAuthor, "erased")
		},
	}
	var want, got []string
	for name := range storetest.WriterFenceProtocolOneExceptions {
		want = append(want, name)
		if _, ok := storetest.WriterFenceNotRunScoped[name]; !ok {
			t.Errorf("%s is a named exception but not in storetest.WriterFenceNotRunScoped", name)
		}
	}
	for name := range cases {
		got = append(got, name)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("twins %v do not cover the named exceptions %v", got, want)
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, ctx := protocolOneFilesystemRun(t)
			if _, err := s.AppendRunNote(ctx, storetest.FenceRun, store.RunNote{Body: "x"}); !errors.Is(err, storetest.UnboundProtocolOneRefusal) {
				t.Fatalf("fixture premise: AppendRunNote on the protocol-1 run = %v, want %v (%s)", err, storetest.UnboundProtocolOneRefusal, unboundRefusalReason())
			}
			notes := []string{filepath.Join(s.Root(), "runs", storetest.FenceRun, "notes", "0000.json"), strictFilesystemNote(t, ctx, s)}
			before := treeDigest(t, s.Root())
			n, err := call(ctx, s)
			changed := diffDigest(before, treeDigest(t, s.Root()))
			exception := storetest.WriterFenceProtocolOneExceptions[name]
			if !s.AtomicExactBirth() {
				// Without the atomic birth publication (ADR-181 D2) the store
				// opens no strict domain: the exception rewrites the legacy note
				// and the erasure is answered incomplete, refused typed, with
				// the strict note left as it was.
				if !errors.Is(err, store.ErrRunDataCapability) || n != 1 {
					t.Fatalf("%s on the protocol-1 run without the atomic birth publication = %d, %v; want the legacy note rewritten and %v (%s)", name, n, err, store.ErrRunDataCapability, exception)
				}
				raw, err := os.ReadFile(notes[1])
				if err != nil {
					t.Fatal(err)
				}
				var strict store.RunNote
				if err := json.Unmarshal(raw, &strict); err != nil {
					t.Fatal(err)
				}
				if strict.Author != writerFenceNoteAuthor {
					t.Fatalf("%s rewrote the strict note to %q on a platform that refuses the strict domain", name, strict.Author)
				}
				notes = notes[:1]
			} else if err != nil || n != int64(len(notes)) {
				t.Fatalf("%s on the protocol-1 run = %d, %v; want both note domains rewritten, the named exception of the writer fence (%s)", name, n, err, exception)
			}
			for _, path := range notes {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var note store.RunNote
				if err := json.Unmarshal(raw, &note); err != nil {
					t.Fatal(err)
				}
				if note.Author != "erased" {
					t.Errorf("%s left %s authored %q: the named exception of the writer fence (%s) no longer holds", name, path, note.Author, exception)
				}
			}
			t.Logf("named exception %s rewrote the protocol-1 run:\n  %s", name, strings.Join(changed, "\n  "))
		})
	}
}

// strictFilesystemNote writes, in the strict domain of the protocol-1
// fixture's birth (.run-data-v1), a note authored by writerFenceNoteAuthor,
// and returns its path.
func strictFilesystemNote(t *testing.T, ctx context.Context, s *store.FilesystemRunStore) string {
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
	root, err := scope.FilesystemRoot(s.Root())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "notes", "0000.json")
	raw, err := json.Marshal(store.RunNote{Author: writerFenceNoteAuthor, Body: "strict"})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, raw, 0o600)); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestWriterFenceFilesystemFinishesADecidedDeletion: a protocol-1 run whose
// deletion stopped after its marker, run.json kept beside it, is finished by
// an unbound DeleteRun and by the decided-only delete (DeleteDecidedRun), and
// reaped by the prune, in the iterion_exact build, which stores protocol 1:
// the marker already decided the deletion, so the writer fence holds the
// capability and the run's identity (requireRunJSONStorage), not a binding no
// read hands out for a deleted run. The protocol-0 tombstone sorting after it
// is reaped by the same prune. A build without iterion_exact refuses every
// call with the capability fence, the tree unchanged.
func TestWriterFenceFilesystemFinishesADecidedDeletion(t *testing.T) {
	const legacy = "zzz-legacy-tombstone"
	for _, writer := range []string{"DeleteRun", "DeleteDecidedRun", "PruneDeletionMarkers"} {
		t.Run(writer, func(t *testing.T) {
			t.Parallel()
			s, ctx := protocolOneFilesystemRun(t)
			if _, err := s.CreateRun(ctx, legacy, "wf", nil); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteRun(ctx, legacy); err != nil {
				t.Fatal(err)
			}
			runs := filepath.Join(s.Root(), "runs")
			aged := time.Now().Add(-48 * time.Hour)
			marker := filepath.Join(runs, storetest.FenceRun, ".deleted")
			if err := errors.Join(os.WriteFile(marker, nil, 0o600), os.Chtimes(marker, aged, aged), os.Chtimes(filepath.Join(runs, legacy, ".deleted"), aged, aged)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.ObserveRun(ctx, s, storetest.FenceRun); !errors.Is(err, store.ErrRunDeleted) {
				t.Fatalf("fixture premise: ObserveRun of the decided deletion = %v, want %v (no binding to carry)", err, store.ErrRunDeleted)
			}
			before := treeDigest(t, s.Root())
			reaped := 0
			var err error
			if writer == "PruneDeletionMarkers" {
				reaped, err = s.PruneDeletionMarkers(ctx, time.Now())
			} else if writer == "DeleteDecidedRun" {
				var finished bool
				finished, err = s.DeleteDecidedRun(ctx, storetest.FenceRun)
				if err == nil && !finished {
					t.Fatalf("DeleteDecidedRun on a decided protocol-1 deletion in the iterion_exact build removed nothing, want it finished")
				}
			} else {
				err = s.DeleteRun(ctx, storetest.FenceRun)
			}
			changed := diffDigest(before, treeDigest(t, s.Root()))
			if !storetest.ProtocolOneStorage {
				if !errors.Is(err, store.ErrRunDataCapability) || reaped != 0 || len(changed) > 0 {
					t.Fatalf("%s on a decided protocol-1 deletion = %d, %v, changed %v; want %v and no change", writer, reaped, err, changed, store.ErrRunDataCapability)
				}
				return
			}
			if err != nil {
				t.Fatalf("%s on a decided protocol-1 deletion in the iterion_exact build = %v, want it finished", writer, err)
			}
			if _, err := os.Stat(filepath.Join(runs, storetest.FenceRun, "run.json")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s kept the run.json of a decided deletion: %v", writer, err)
			}
			if writer != "PruneDeletionMarkers" {
				if _, err := os.Stat(marker); err != nil {
					t.Fatalf("%s finishing a deletion lost its marker: %v", writer, err)
				}
				return
			}
			for _, id := range []string{storetest.FenceRun, legacy} {
				if _, err := os.Stat(filepath.Join(runs, id)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("the prune kept tombstone %s: %v", id, err)
				}
			}
			if reaped != 2 {
				t.Fatalf("PruneDeletionMarkers reaped %d, want both tombstones", reaped)
			}
		})
	}
}

// TestWriterFenceFilesystemUnboundDeleteReadsTheProtocolClaim: an unbound
// delete holds run.json to the writer fence only when it claims a data
// protocol (requireRunJSONStorage). A run.json that claims none is a
// protocol-0 run, deleted in every shape the format read accepts, a shape
// the strict header parser refuses included. One that claims a protocol
// under a spelling the strict parser folds to data_protocol is read by that
// parser and refused, the tree unchanged; so is one that claims protocol 0
// under another run's ID, its deletion decided by a marker or not.
func TestWriterFenceFilesystemUnboundDeleteReadsTheProtocolClaim(t *testing.T) {
	otherID := func(doc map[string]json.RawMessage) {
		doc["data_protocol"], doc["id"] = json.RawMessage(`0`), json.RawMessage(`"another-run"`)
	}
	for _, tc := range []struct {
		name  string
		patch func(doc map[string]json.RawMessage)
		// strict is whether the strict header parser reads the patched run.json.
		strict bool
		// decided writes the deletion marker beside run.json first.
		decided bool
		// refusal is the delete's answer; nil deletes the run.
		refusal error
	}{
		{"no claim and no id", func(doc map[string]json.RawMessage) { delete(doc, "id") }, false, false, nil},
		{"claim spelled Data_Protocol", func(doc map[string]json.RawMessage) { doc["Data_Protocol"] = json.RawMessage(`1`) }, false, false, store.ErrInvalidRunDataIdentity},
		{"protocol 0 under another id", otherID, true, false, store.ErrRunDataIdentityChanged},
		{"protocol 0 under another id, deletion decided", otherID, true, true, store.ErrRunDataIdentityChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			s, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreateRun(ctx, storetest.FenceRun, "wf", nil); err != nil {
				t.Fatal(err)
			}
			// The delete takes the store-wide scratch lock, whose inode exists
			// once any scratch call ran.
			if err := s.PutCodemodeScratch(ctx, storetest.FenceRun, "seed", json.RawMessage(`0`), store.CodemodeScratchLimits{Entries: 8, Bytes: 4096}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(s.Root(), "runs", storetest.FenceRun, "run.json")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]json.RawMessage
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			tc.patch(doc)
			patched, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, patched, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.RunDataHeaderFromJSON(ctx, patched); (err == nil) != tc.strict {
				t.Fatalf("fixture premise: the strict header parser reads %s = %v, want read %t", patched, err, tc.strict)
			}
			if tc.decided {
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), ".deleted"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := treeDigest(t, s.Root())
			err = s.DeleteRun(ctx, storetest.FenceRun)
			changed := diffDigest(before, treeDigest(t, s.Root()))
			if tc.refusal != nil {
				if !errors.Is(err, tc.refusal) || len(changed) > 0 {
					t.Fatalf("DeleteRun = %v, changed %v; want %v and no change", err, changed, tc.refusal)
				}
				return
			}
			if err != nil {
				t.Fatalf("DeleteRun of a protocol-0 run the strict parser refuses = %v, want it deleted", err)
			}
			if _, err := os.Stat(filepath.Join(s.Root(), "runs", storetest.FenceRun, ".deleted")); err != nil {
				t.Fatalf("DeleteRun left no tombstone: %v", err)
			}
		})
	}
}

// protocolOneFilesystemRun seeds a historical run with one record of every
// sidecar the rows touch, then rewrites its run.json so the data binding
// claims protocol 1 with an otherwise valid header.
func protocolOneFilesystemRun(t *testing.T) (*store.FilesystemRunStore, context.Context) {
	t.Helper()
	ctx := t.Context()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.CreateRun(ctx, storetest.FenceRun, "wf", nil)
	if err != nil {
		t.Fatal(err)
	}
	seed := []func() error{
		func() error {
			_, err := s.AppendEvent(ctx, storetest.FenceRun, store.Event{Type: store.EventRunStarted})
			return err
		},
		func() error {
			return s.WriteArtifact(ctx, &store.Artifact{RunID: storetest.FenceRun, NodeID: "node", Version: 1, Data: map[string]any{"v": 1}})
		},
		func() error {
			return s.WriteInteraction(ctx, &store.Interaction{ID: "interaction", RunID: storetest.FenceRun, NodeID: "node"})
		},
		func() error {
			return s.AppendQueuedMessage(ctx, storetest.FenceRun, store.QueuedUserMessage{ID: "m1", Text: "x"})
		},
		func() error { return s.AppendRunLog(ctx, storetest.FenceRun, 0, []byte("log\n")) },
		func() error {
			return s.WriteAttachment(ctx, storetest.FenceRun, store.AttachmentRecord{Name: "a.txt", MIME: "text/plain", Size: 1}, bytes.NewReader([]byte("a")))
		},
		func() error { _, err := s.AddWatchedIssues(ctx, storetest.FenceRun, []string{"watched"}); return err },
		func() error {
			_, err := s.AppendRunNote(ctx, storetest.FenceRun, store.RunNote{Author: writerFenceNoteAuthor, Body: "note"})
			return err
		},
		func() error { return s.WritePIDFile(storetest.FenceRun, os.Getpid()) },
		func() error {
			return s.WriteTurn(ctx, &store.TurnCheckpoint{RunID: storetest.FenceRun, NodeID: "node", TurnIndex: 1})
		},
		func() error { return s.PutBackendSession(ctx, storetest.FenceRun, "session", []byte("old")) },
		func() error { return s.PutScratchBank(ctx, storetest.FenceRun, bytes.NewReader([]byte("old")), 3) },
		func() error {
			_, _, err := s.ClaimRouteDecision(ctx, store.RouteDecision{RunID: storetest.FenceRun, OutcomeSeq: 1}, time.Now().UTC())
			return err
		},
		func() error { lock, err := s.LockRun(ctx, storetest.FenceRun); return errors.Join(err, lock.Unlock()) },
		// The store-wide scratch lock inode exists once any scratch call ran.
		func() error {
			return s.PutCodemodeScratch(ctx, storetest.FenceRun, "seed", json.RawMessage(`0`), store.CodemodeScratchLimits{Entries: 8, Bytes: 4096})
		},
	}
	for i, step := range seed {
		if err := step(); err != nil {
			t.Fatalf("seed step %d: %v", i, err)
		}
	}
	path := filepath.Join(s.Root(), "runs", storetest.FenceRun, "run.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if r.BirthID == "" {
		t.Fatal("historical run has no birth ID to keep")
	}
	doc["data_protocol"] = json.RawMessage(`1`)
	patched, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, patched, 0o600); err != nil {
		t.Fatal(err)
	}
	header, err := s.ObserveRunDataHeader(ctx, storetest.FenceRun)
	if err != nil || header.Protocol != store.IncarnationRunData || header.BirthID != r.BirthID {
		t.Fatalf("fixture header = %+v, %v; want protocol 1 under birth %q", header, err, r.BirthID)
	}
	return s, ctx
}

// treeDigest maps every path under root to its kind, mode and content hash.
func treeDigest(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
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
			out[rel] = "symlink " + target
		case d.IsDir():
			out[rel] = fmt.Sprintf("dir %v", info.Mode())
		default:
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[rel] = fmt.Sprintf("file %v %x", info.Mode(), sha256.Sum256(data))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func diffDigest(before, after map[string]string) []string {
	var out []string
	for path, b := range before {
		if a, ok := after[path]; !ok {
			out = append(out, "removed "+path)
		} else if a != b {
			out = append(out, "changed "+path)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			out = append(out, "added "+path)
		}
	}
	sort.Strings(out)
	return out
}

func difference(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}
