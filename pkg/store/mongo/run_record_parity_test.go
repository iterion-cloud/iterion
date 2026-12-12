package mongo

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// runRecordShape is one raw shape of a run record's schema version and
// deletion mark. want is LoadRun's verdict on the record; mark is its verdict
// on the deletion mark alone, the one a path that never reads the schema
// version answers (the stream and turn reads, the writers that decide no
// schema version); version is the schema version LoadRun decodes for a served
// record. pr marks a record listed under its PR URL (prURL). incarnation
// marks a protocol-1 record: it is read only under the door's binding (a bare
// LoadRun answers ErrRunDataBindingRequired), so its reference verdict is the
// door's, the load it runs under that binding.
type runRecordShape struct {
	name        string
	build       func(id string)
	want        headerVerdict
	mark        headerVerdict
	version     int
	pr          bool
	incarnation bool
}

func prURL(id string) string { return "https://example.test/pr/" + id }

// runRecordShapes is every shape the parity invariant covers: the observation
// parity rows, the probe rows A to L, alias, repeated, null, date, string,
// empty-string and false variants of v and deleted_at, a running record, a
// format-2 record and a protocol-1 record.
//
// exact receives the ID of every format-2 record built.
func runRecordShapes(t *testing.T, s *Store, ctx context.Context, p parityRecords, exactIDs map[string]bool) []runRecordShape {
	e := p.e
	when := p.when
	legacy := func(fields ...bson.E) func(string) {
		return func(id string) {
			p.legacy(id, append(bson.D{e("inputs", bson.M{"pr_url": prURL(id)})}, fields...)...)
		}
	}
	exact := func(edit func(bson.D) bson.D) func(string) {
		return func(id string) {
			exactIDs[id] = true
			if _, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: store.ExactValueFormat}); err != nil {
				t.Fatal(err)
			}
			if edit != nil {
				p.rewrite(id, edit)
			}
		}
	}
	running := func(edit func(bson.D) bson.D) func(string) {
		return func(id string) {
			if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
				t.Fatal(err)
			}
			if err := s.UpdateRunStatus(ctx, id, store.RunStatusRunning, ""); err != nil {
				t.Fatal(err)
			}
			if edit != nil {
				p.rewrite(id, edit)
			}
		}
	}
	incarnation := func(fields ...bson.E) func(string) {
		return func(id string) {
			p.legacy(id, append(bson.D{e("format_version", int32(1)), e("data_protocol", int32(1)), e("birth_id", "birth-"+id)}, fields...)...)
		}
	}
	future := int32(SchemaVersion + 1)
	const (
		serve   = verdictServe
		deleted = verdictDeleted
		refused = verdictRefused
		ahead   = verdictFuture
	)
	return []runRecordShape{
		{"v int32", legacy(e("v", int32(1))), serve, serve, 1, true, false},
		{"v int64", legacy(e("v", int64(1))), serve, serve, 1, true, false},
		{"v whole double", legacy(e("v", 1.0)), serve, serve, 1, true, false},
		{"v fractional double", legacy(e("v", 1.5)), refused, serve, 0, true, false},
		{"v future double", legacy(e("v", 2.0)), ahead, serve, 0, true, false},
		{"v string", legacy(e("v", "1")), refused, serve, 0, true, false},
		{"v null", legacy(e("v", nil)), serve, serve, 0, true, false},
		{"v absent", legacy(), serve, serve, 0, true, false},
		{"v future int32", legacy(e("v", future)), ahead, serve, 0, true, false},
		{"V alias", legacy(e("V", int32(1))), serve, serve, 1, true, false},
		{"V alias future", legacy(e("V", future)), ahead, serve, 0, true, false},
		{"v then V", legacy(e("v", int32(1)), e("V", int32(1))), serve, serve, 1, true, false},
		{"two v, future last", legacy(e("v", int32(1)), e("v", future)), ahead, serve, 0, true, false},
		{"J two v, future first", legacy(e("v", future), e("v", int32(1))), serve, serve, 1, true, false},
		{"v then V future", legacy(e("v", int32(1)), e("V", future)), ahead, serve, 0, true, false},
		{"V future then v", legacy(e("V", future), e("v", int32(1))), serve, serve, 1, true, false},
		{"K v future then V 1", legacy(e("v", future), e("V", int32(1))), serve, serve, 1, true, false},
		{"L v 1 then v null", legacy(e("v", int32(1)), e("v", nil)), serve, serve, 0, true, false},
		{"v string then v 1", legacy(e("v", "1"), e("v", int32(1))), refused, serve, 0, true, false},
		{"E deleted_at null", legacy(e("v", int32(1)), e("deleted_at", nil)), serve, serve, 1, true, false},
		{"deleted_at undefined", legacy(e("v", int32(1)), e("deleted_at", bson.Undefined{})), serve, serve, 1, true, false},
		{"deleted_at date", legacy(e("v", int32(1)), e("deleted_at", when)), deleted, deleted, 0, true, false},
		{"deleted_at timestamp", legacy(e("v", int32(1)), e("deleted_at", bson.Timestamp{T: 1767323045})), deleted, deleted, 0, true, false},
		{"deleted_at empty string", legacy(e("v", int32(1)), e("deleted_at", "")), refused, refused, 0, true, false},
		{"deleted_at RFC 3339 string", legacy(e("v", int32(1)), e("deleted_at", "2026-01-02T03:04:05Z")), deleted, deleted, 0, true, false},
		{"deleted_at int64", legacy(e("v", int32(1)), e("deleted_at", int64(0))), deleted, deleted, 0, true, false},
		{"deleted_at int32", legacy(e("v", int32(1)), e("deleted_at", int32(0))), refused, refused, 0, true, false},
		{"deleted_at false", legacy(e("v", int32(1)), e("deleted_at", false)), refused, refused, 0, true, false},
		{"deleted_at [null]", legacy(e("v", int32(1)), e("deleted_at", bson.A{nil})), refused, refused, 0, true, false},
		{"deleted_at absent", legacy(e("v", int32(1))), serve, serve, 1, true, false},
		{"Deleted_At date", legacy(e("v", int32(1)), e("Deleted_At", when)), deleted, deleted, 0, true, false},
		{"Deleted_At null", legacy(e("v", int32(1)), e("Deleted_At", nil)), serve, serve, 1, true, false},
		{"deleted_at null then date", legacy(e("v", int32(1)), e("deleted_at", nil), e("deleted_at", when)), deleted, deleted, 0, true, false},
		{"A deleted_at date then null", legacy(e("v", int32(1)), e("deleted_at", when), e("deleted_at", nil)), serve, serve, 1, true, false},
		{"deleted_at date then Deleted_At null", legacy(e("v", int32(1)), e("deleted_at", when), e("Deleted_At", nil)), serve, serve, 1, true, false},
		{"B deleted_at null, date, null", legacy(e("v", int32(1)), e("deleted_at", nil), e("deleted_at", when), e("deleted_at", nil)), serve, serve, 1, true, false},
		{"C deleted_at null, date, Deleted_At null", legacy(e("v", int32(1)), e("deleted_at", nil), e("deleted_at", when), e("Deleted_At", nil)), serve, serve, 1, true, false},
		{"D deleted_at null, date, version, null", legacy(e("v", int32(1)), e("deleted_at", nil), e("deleted_at", when), e("version", int64(1)), e("deleted_at", nil)), serve, serve, 1, true, false},
		{"deleted_at null then Deleted_At date", legacy(e("v", int32(1)), e("deleted_at", nil), e("Deleted_At", when)), deleted, deleted, 0, true, false},
		{"F Deleted_At date then deleted_at null", legacy(e("v", int32(1)), e("Deleted_At", when), e("deleted_at", nil)), serve, serve, 1, true, false},
		{"G v twice then deleted_at date, null", legacy(e("v", int32(1)), e("v", int32(1)), e("deleted_at", when), e("deleted_at", nil)), serve, serve, 1, true, false},
		{"H status twice then deleted_at null, date, null", legacy(e("status", string(store.RunStatusFailedResumable)), e("v", int32(1)), e("deleted_at", nil), e("deleted_at", when), e("deleted_at", nil)), serve, serve, 1, true, false},
		{"I deleted_at null, date, DELETED_AT null", legacy(e("v", int32(1)), e("deleted_at", nil), e("deleted_at", when), e("DELETED_AT", nil)), serve, serve, 1, true, false},
		{"deleted_at null twice", legacy(e("v", int32(1)), e("deleted_at", nil), e("deleted_at", nil)), serve, serve, 1, true, false},
		{"deleted_at date twice", legacy(e("v", int32(1)), e("deleted_at", when), e("deleted_at", when)), deleted, deleted, 0, true, false},
		{"deleted_at false then null", legacy(e("v", int32(1)), e("deleted_at", false), e("deleted_at", nil)), refused, refused, 0, true, false},
		{"Deleted_At empty string then deleted_at null", legacy(e("v", int32(1)), e("Deleted_At", ""), e("deleted_at", nil)), refused, refused, 0, true, false},
		{"Deleted_At RFC 3339 string then deleted_at null", legacy(e("v", int32(1)), e("Deleted_At", "2026-01-02T03:04:05Z"), e("deleted_at", nil)), serve, serve, 1, true, false},
		{"future and deleted", legacy(e("v", future), e("deleted_at", when)), deleted, deleted, 0, true, false},
		{"running record", running(nil), serve, serve, 1, false, false},
		{"running record, v whole double", running(func(d bson.D) bson.D { return append(withoutKey(d, "v"), e("v", 1.0)) }), serve, serve, 1, false, false},
		{"running record, Deleted_At null", running(func(d bson.D) bson.D { return append(d, e("Deleted_At", nil)) }), serve, serve, 1, false, false},
		{"format 2", exact(nil), serve, serve, 1, false, false},
		{"format 2, v whole double", exact(func(d bson.D) bson.D { return append(withoutKey(d, "v"), e("v", 1.0)) }), serve, serve, 1, false, false},
		{"format 2, v absent", exact(func(d bson.D) bson.D { return withoutKey(d, "v") }), serve, serve, 0, false, false},
		{"format 2, V alias", exact(func(d bson.D) bson.D { return append(withoutKey(d, "v"), e("V", int32(1))) }), refused, serve, 0, false, false},
		{"format 2, two v", exact(func(d bson.D) bson.D { return append(d, e("v", int32(1))) }), refused, serve, 0, false, false},
		{"format 2, deleted_at null", exact(func(d bson.D) bson.D { return append(d, e("deleted_at", nil)) }), serve, serve, 1, false, false},
		{"format 2, deleted_at date", exact(func(d bson.D) bson.D { return append(d, e("deleted_at", when)) }), deleted, deleted, 0, false, false},
		{"format 2, Deleted_At null", exact(func(d bson.D) bson.D { return append(d, e("Deleted_At", nil)) }), refused, refused, 0, false, false},
		{"protocol 1", incarnation(e("v", int32(1))), serve, serve, 1, false, true},
		{"protocol 1, deleted_at date", incarnation(e("v", int32(1)), e("deleted_at", when)), deleted, deleted, 0, false, true},
	}
}

// runRecordWrite is a write of the invariant, run on a record of its own.
// schema marks a write that reads the schema version (its verdict is
// LoadRun's whole verdict, not the deletion mark's).
type runRecordWrite struct {
	name   string
	schema bool
	write  func(ctx context.Context, s *Store, id string) error
}

func runRecordWrites() []runRecordWrite {
	return []runRecordWrite{
		{"WriteTurn", false, func(ctx context.Context, s *Store, id string) error {
			return s.WriteTurn(ctx, &store.TurnCheckpoint{RunID: id, NodeID: "n", Backend: "claw"})
		}},
		{"AppendEvent", false, func(ctx context.Context, s *Store, id string) error {
			_, err := s.AppendEvent(ctx, id, store.Event{Type: store.EventNodeStarted, RunID: id})
			return err
		}},
		{"UpdateRunStatus", false, func(ctx context.Context, s *Store, id string) error {
			return s.UpdateRunStatus(ctx, id, store.RunStatusRunning, "")
		}},
		{"SaveCheckpoint", false, func(ctx context.Context, s *Store, id string) error {
			return s.SaveCheckpoint(ctx, id, &store.Checkpoint{NodeID: "n"})
		}},
		{"PutCodemodeScratch", true, func(ctx context.Context, s *Store, id string) error {
			// The put retries until its write lands: a read that serves a
			// record its write's filter refuses would spin, so the
			// deadline turns that disagreement into an answer.
			bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			return s.PutCodemodeScratch(bounded, id, "k", json.RawMessage(`1`), store.CodemodeScratchLimits{Entries: 8, Bytes: 4096})
		}},
	}
}

// runRecordWriteExceptions is every write whose answer on a shape is decided
// outside this invariant, with the verdict it gives. Row H repeats status: the
// server refuses a pipeline update that sets a key the record repeats
// ("Document already has a field named 'status'"), whatever the record's
// schema version and deletion mark, and UpdateRunStatus sets status through
// one.
var runRecordWriteExceptions = map[string]headerVerdict{
	"H status twice then deleted_at null, date, null/UpdateRunStatus": verdictRefused,
}

// TestRunRecordParityInvariant is the invariant of a run record's schema
// version and deletion mark on the Mongo store: for every raw shape
// (runRecordShapes), every read and write of the run answers LoadRun's
// verdict, in the same class (serve, deleted, future schema, refused).
//   - The read door (store.ObserveRun) answers LoadRun's verdict.
//   - Under the door's binding, the stream reads (LoadEvents), the turn reads
//     (ListTurns) and the codemode scratch read serve what the door serves.
//   - Unbound, LoadEvents answers LoadRun's verdict on the deletion mark (it
//     reads no schema version) and LoadCodemodeScratch LoadRun's verdict.
//   - Each write (runRecordWrites), on a record of its own, under the door's
//     binding when the door serves it: WriteTurn, AppendEvent,
//     UpdateRunStatus and SaveCheckpoint answer LoadRun's verdict on the
//     deletion mark,
//     PutCodemodeScratch LoadRun's verdict; none changes LoadRun's verdict.
//   - A record LoadRun serves is saved by SaveRun and still served, and
//     deleted by DeleteRun into a record LoadRun reads as deleted; DeleteRun
//     refuses a record whose deletion mark LoadRun refuses.
//   - The window listing (ObserveRunWindow) lists exactly the records LoadRun
//     serves and reports none whose deletion mark it does not serve as
//     skipped; ListRunsForPR lists exactly those whose deletion mark it
//     serves.
//
// A protocol-1 record is read and written under the door's binding only, in
// the build that admits protocol 1 (store.RequireRunDataStorage).
func TestRunRecordParityInvariant(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	tenant, _ := store.TenantFromContext(ctx)
	p := parityRecords{t: t, s: s, tenant: tenant, when: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	exactIDs := map[string]bool{}
	shapes := runRecordShapes(t, s, ctx, p, exactIDs)
	var failures []string
	fail := func(row, path string, got headerVerdict, err error, want headerVerdict) {
		failures = append(failures, fmt.Sprintf("%s: %s %s (%v); want %s", row, path, got, err, want))
	}
	check := func(row, path string, err error, want headerVerdict) {
		if got := classifyHeaderVerdict(err); got != want {
			fail(row, path, got, err, want)
		}
	}
	door := func(id string) (context.Context, *store.Run, error) { return store.ObserveRun(ctx, s, id) }
	base := map[string]runRecordShape{}
	incarnations := store.RequireRunDataStorage(store.IncarnationRunData) == nil
	for i, row := range shapes {
		if row.incarnation && !incarnations {
			continue
		}
		id := fmt.Sprintf("inv-%02d", i)
		base[id] = row
		row.build(id)
		if row.incarnation {
			checkIncarnationParity(ctx, s, id, row, door, check)
			continue
		}
		loaded, loadErr := s.LoadRun(ctx, id)
		check(row.name, "LoadRun", loadErr, row.want)
		bound, read, doorErr := door(id)
		check(row.name, "door", doorErr, row.want)
		if doorErr == nil && loadErr == nil && (loaded.SchemaVersion != row.version || read.SchemaVersion != row.version) {
			failures = append(failures, fmt.Sprintf("%s: LoadRun decoded schema version %d, the door %d; want %d", row.name, loaded.SchemaVersion, read.SchemaVersion, row.version))
		}
		_, err := s.LoadEvents(ctx, id)
		check(row.name, "LoadEvents", err, row.mark)
		_, _, err = s.LoadCodemodeScratch(ctx, id, "k")
		check(row.name, "LoadCodemodeScratch", err, row.want)
		if doorErr == nil {
			_, err = s.LoadEvents(bound, id)
			check(row.name, "LoadEvents under the door's binding", err, verdictServe)
			_, err = s.ListTurns(bound, id, "n", 0)
			check(row.name, "ListTurns under the door's binding", err, verdictServe)
			_, _, err = s.LoadCodemodeScratch(bound, id, "k")
			check(row.name, "LoadCodemodeScratch under the door's binding", err, verdictServe)
		}
		for _, w := range runRecordWrites() {
			wid := id + "-" + strings.ToLower(w.name)
			row.build(wid)
			wctx, _, derr := door(wid)
			if derr != nil {
				// A write of a format-2 record carries its format, which
				// the door would have bound.
				wctx = ctx
				if exactIDs[wid] {
					if wctx, err = store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: wid, Format: store.ExactValueFormat}); err != nil {
						t.Fatal(err)
					}
				}
			}
			want := row.mark
			if w.schema {
				want = row.want
			}
			if exception, ok := runRecordWriteExceptions[row.name+"/"+w.name]; ok {
				want = exception
			}
			check(row.name, w.name, w.write(wctx, s, wid), want)
			_, err := s.LoadRun(ctx, wid)
			check(row.name, "LoadRun after "+w.name, err, row.want)
		}
		if row.want == verdictServe {
			sid := id + "-save"
			row.build(sid)
			run, err := s.LoadRun(ctx, sid)
			check(row.name, "LoadRun before SaveRun", err, verdictServe)
			if err == nil {
				check(row.name, "SaveRun", s.SaveRun(ctx, run), verdictServe)
			}
			saved, err := s.LoadRun(ctx, sid)
			check(row.name, "LoadRun after SaveRun", err, verdictServe)
			if err == nil && saved.SchemaVersion != SchemaVersion {
				failures = append(failures, fmt.Sprintf("%s: LoadRun after SaveRun decoded schema version %d; want %d", row.name, saved.SchemaVersion, SchemaVersion))
			}
		}
		did := id + "-delete"
		row.build(did)
		deleteWant := verdictServe
		if row.mark == verdictRefused {
			deleteWant = verdictRefused
		}
		check(row.name, "DeleteRun", s.DeleteRun(ctx, did), deleteWant)
		if deleteWant == verdictServe {
			// The tombstone's deletion mark, read as LoadRun's decode reads
			// it by a read of no schema version and no payload (a format-2
			// tombstone holds no payload the exact codec decodes).
			_, err := s.LoadEvents(ctx, did)
			check(row.name, "LoadEvents after DeleteRun", err, verdictDeleted)
		}
	}
	listed, skipped, err := s.ObserveRunWindow(ctx, store.RunWindow{})
	if err != nil {
		t.Fatal(err)
	}
	inWindow := map[string]bool{}
	for _, l := range listed {
		inWindow[l.Run.ID] = true
	}
	skippedByWindow := map[string]error{}
	for _, sk := range skipped {
		skippedByWindow[sk.ID] = sk.Err
	}
	for id, row := range base {
		if inWindow[id] != (row.want == verdictServe) {
			failures = append(failures, fmt.Sprintf("%s: listed by the window %v; want %v (LoadRun %s)", row.name, inWindow[id], row.want == verdictServe, row.want))
		}
		// A run LoadRun reads as deleted, or whose deletion mark it refuses,
		// is no member of the window: neither listed nor reported skipped.
		if skipErr, ok := skippedByWindow[id]; ok && row.mark != verdictServe {
			failures = append(failures, fmt.Sprintf("%s: reported skipped by the window (%v); want left out (LoadRun's deletion mark %s)", row.name, skipErr, row.mark))
		}
		if !row.pr {
			continue
		}
		ids, err := s.ListRunsForPR(ctx, prURL(id))
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: ListRunsForPR: %v", row.name, err))
			continue
		}
		if (len(ids) == 1) != (row.mark == verdictServe) {
			failures = append(failures, fmt.Sprintf("%s: listed under its PR URL %v; want %v (LoadRun's deletion mark %s)", row.name, ids, row.mark == verdictServe, row.mark))
		}
	}
	for _, f := range failures {
		t.Error(f)
	}
}

// checkIncarnationParity is TestRunRecordParityInvariant on a protocol-1
// record: the door's verdict, then the reads and writes under its binding.
func checkIncarnationParity(ctx context.Context, s *Store, id string, row runRecordShape, door func(string) (context.Context, *store.Run, error), check func(row, path string, err error, want headerVerdict)) {
	bound, _, err := door(id)
	check(row.name, "door", err, row.want)
	if err != nil {
		return
	}
	_, err = s.LoadEvents(bound, id)
	check(row.name, "LoadEvents under the door's binding", err, verdictServe)
	_, err = s.ListTurns(bound, id, "n", 0)
	check(row.name, "ListTurns under the door's binding", err, verdictServe)
	_, _, err = s.LoadCodemodeScratch(bound, id, "k")
	check(row.name, "LoadCodemodeScratch under the door's binding", err, verdictServe)
	for _, w := range runRecordWrites() {
		check(row.name, w.name, w.write(bound, s, id), verdictServe)
	}
}
