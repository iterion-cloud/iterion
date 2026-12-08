package mongo

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// headerVerdict names what a read answered for a run record: served, refused
// as deleted, refused for a schema version this binary does not know, or
// refused as a record it cannot read.
type headerVerdict string

const (
	verdictServe   headerVerdict = "serve"
	verdictDeleted headerVerdict = "deleted"
	verdictFuture  headerVerdict = "future"
	verdictRefused headerVerdict = "refused"
)

func classifyHeaderVerdict(err error) headerVerdict {
	switch {
	case err == nil:
		return verdictServe
	case errors.Is(err, store.ErrRunDeleted):
		return verdictDeleted
	case errors.Is(err, store.ErrRunMetadataUndecodable) && strings.Contains(err.Error(), "unknown, upgrade required"):
		return verdictFuture
	}
	return verdictRefused
}

// parityRecords builds raw run records on s, one shape per row.
type parityRecords struct {
	t      *testing.T
	s      *Store
	tenant string
	when   time.Time
}

func (p parityRecords) e(key string, value any) bson.E { return bson.E{Key: key, Value: value} }

// legacy inserts a protocol-0, format-1 record written by an older binary:
// no format, protocol or birth header, the fields a reader of a failed run
// reads, then fields.
func (p parityRecords) legacy(id string, fields ...bson.E) {
	p.t.Helper()
	doc := bson.D{p.e("_id", id), p.e("tenant_id", p.tenant), p.e("workflow_name", "wf"), p.e("status", string(store.RunStatusFailedResumable)), p.e("owner_id", "owner-raw")}
	if _, err := p.s.runs.InsertOne(p.t.Context(), append(doc, fields...)); err != nil {
		p.t.Fatal(err)
	}
}

// rewrite replaces the stored record of id with edit applied to its fields,
// in their stored order: a duplicate or an alias key survives the write.
func (p parityRecords) rewrite(id string, edit func(bson.D) bson.D) {
	p.t.Helper()
	ctx := p.t.Context()
	raw, err := p.s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		p.t.Fatal(err)
	}
	var doc bson.D
	if err := bson.Unmarshal(raw, &doc); err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.s.runs.DeleteOne(ctx, bson.M{"_id": id}); err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.s.runs.InsertOne(ctx, edit(doc)); err != nil {
		p.t.Fatal(err)
	}
}

func withoutKey(doc bson.D, key string) bson.D {
	out := bson.D{}
	for _, e := range doc {
		if e.Key != key {
			out = append(out, e)
		}
	}
	return out
}

// TestRunDataHeaderObservationLoadParity is the parity table of the Mongo
// store's two reads of a protocol-0 run record: for every raw shape of its
// schema version and its deletion mark, ObserveRunDataHeader answers what
// LoadRun answers (both serve, both refuse it as deleted, both refuse its
// schema version, or both refuse the record), and the read door
// (store.ObserveRun) answers as the observation. version is the schema version
// LoadRun decodes for a served record.
//
// The exception is observed: a record LoadRun serves while the stream reads
// find it deleted (its first deleted_at entry marks the run deleted, its last
// does not) is refused by the observation and the door. Every record the door
// serves is read under the door's binding by the stream reads (LoadEvents) and
// the turn reads (ListTurns); every record LoadRun serves and the observation
// refuses is one an unbound LoadEvents answers as deleted.
func TestRunDataHeaderObservationLoadParity(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	tenant, _ := store.TenantFromContext(ctx)
	p := parityRecords{t: t, s: s, tenant: tenant, when: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	e := p.e
	exact := func(id string, edit func(bson.D) bson.D) {
		if _, err := s.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: id, WorkflowName: "wf", Format: store.ExactValueFormat}); err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			p.rewrite(id, edit)
		}
	}
	running := func(id string, edit func(bson.D) bson.D) {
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
	rows := []struct {
		name    string
		record  func(id string)
		want    headerVerdict
		version int
	}{
		{"v int32", func(id string) { p.legacy(id, e("v", int32(1))) }, verdictServe, 1},
		{"v int64", func(id string) { p.legacy(id, e("v", int64(1))) }, verdictServe, 1},
		{"v whole double", func(id string) { p.legacy(id, e("v", 1.0)) }, verdictServe, 1},
		{"v fractional double", func(id string) { p.legacy(id, e("v", 1.5)) }, verdictRefused, 0},
		{"v future double", func(id string) { p.legacy(id, e("v", 2.0)) }, verdictFuture, 0},
		{"v string", func(id string) { p.legacy(id, e("v", "1")) }, verdictRefused, 0},
		{"v null", func(id string) { p.legacy(id, e("v", nil)) }, verdictServe, 0},
		{"v absent", func(id string) { p.legacy(id) }, verdictServe, 0},
		{"v future int32", func(id string) { p.legacy(id, e("v", int32(SchemaVersion+1))) }, verdictFuture, 0},
		{"V alias", func(id string) { p.legacy(id, e("V", int32(1))) }, verdictServe, 1},
		{"V alias future", func(id string) { p.legacy(id, e("V", int32(SchemaVersion+1))) }, verdictFuture, 0},
		{"v then V", func(id string) { p.legacy(id, e("v", int32(1)), e("V", int32(1))) }, verdictServe, 1},
		{"two v, future last", func(id string) { p.legacy(id, e("v", int32(1)), e("v", int32(SchemaVersion+1))) }, verdictFuture, 0},
		{"two v, future first", func(id string) { p.legacy(id, e("v", int32(SchemaVersion+1)), e("v", int32(1))) }, verdictServe, 1},
		{"v then V future", func(id string) { p.legacy(id, e("v", int32(1)), e("V", int32(SchemaVersion+1))) }, verdictFuture, 0},
		{"V future then v", func(id string) { p.legacy(id, e("V", int32(SchemaVersion+1)), e("v", int32(1))) }, verdictServe, 1},
		{"deleted_at null", func(id string) { p.legacy(id, e("v", int32(1)), e("deleted_at", nil)) }, verdictServe, 1},
		{"deleted_at date", func(id string) { p.legacy(id, e("v", int32(1)), e("deleted_at", p.when)) }, verdictDeleted, 0},
		{"deleted_at empty string", func(id string) { p.legacy(id, e("v", int32(1)), e("deleted_at", "")) }, verdictRefused, 0},
		{"deleted_at RFC 3339 string", func(id string) { p.legacy(id, e("v", int32(1)), e("deleted_at", "2026-01-02T03:04:05Z")) }, verdictDeleted, 0},
		{"deleted_at int64", func(id string) { p.legacy(id, e("v", int32(1)), e("deleted_at", int64(0))) }, verdictDeleted, 0},
		{"deleted_at false", func(id string) { p.legacy(id, e("v", int32(1)), e("deleted_at", false)) }, verdictRefused, 0},
		{"deleted_at absent", func(id string) { p.legacy(id, e("v", int32(1))) }, verdictServe, 1},
		{"Deleted_At date", func(id string) { p.legacy(id, e("v", int32(1)), e("Deleted_At", p.when)) }, verdictDeleted, 0},
		{"Deleted_At null", func(id string) { p.legacy(id, e("v", int32(1)), e("Deleted_At", nil)) }, verdictServe, 1},
		{"deleted_at null then date", func(id string) {
			p.legacy(id, e("v", int32(1)), e("deleted_at", nil), e("deleted_at", p.when))
		}, verdictDeleted, 0},
		{"deleted_at date then null", func(id string) {
			p.legacy(id, e("v", int32(1)), e("deleted_at", p.when), e("deleted_at", nil))
		}, verdictServe, 1},
		{"deleted_at date then Deleted_At null", func(id string) {
			p.legacy(id, e("v", int32(1)), e("deleted_at", p.when), e("Deleted_At", nil))
		}, verdictServe, 1},
		{"deleted_at null, date, null", func(id string) {
			p.legacy(id, e("v", int32(1)), e("deleted_at", nil), e("deleted_at", p.when), e("deleted_at", nil))
		}, verdictServe, 1},
		{"deleted_at null then Deleted_At date", func(id string) {
			p.legacy(id, e("v", int32(1)), e("deleted_at", nil), e("Deleted_At", p.when))
		}, verdictDeleted, 0},
		{"Deleted_At date then deleted_at null", func(id string) {
			p.legacy(id, e("v", int32(1)), e("Deleted_At", p.when), e("deleted_at", nil))
		}, verdictServe, 1},
		{"future and deleted", func(id string) {
			p.legacy(id, e("v", int32(SchemaVersion+1)), e("deleted_at", p.when))
		}, verdictDeleted, 0},
		{"running record", func(id string) { running(id, nil) }, verdictServe, 1},
		{"running record, v whole double", func(id string) {
			running(id, func(d bson.D) bson.D { return append(withoutKey(d, "v"), e("v", 1.0)) })
		}, verdictServe, 1},
		{"running record, Deleted_At null", func(id string) {
			running(id, func(d bson.D) bson.D { return append(d, e("Deleted_At", nil)) })
		}, verdictServe, 1},
		{"format 2", func(id string) { exact(id, nil) }, verdictServe, 1},
		{"format 2, v whole double", func(id string) {
			exact(id, func(d bson.D) bson.D { return append(withoutKey(d, "v"), e("v", 1.0)) })
		}, verdictServe, 1},
		{"format 2, v absent", func(id string) { exact(id, func(d bson.D) bson.D { return withoutKey(d, "v") }) }, verdictServe, 0},
		{"format 2, V alias", func(id string) {
			exact(id, func(d bson.D) bson.D { return append(withoutKey(d, "v"), e("V", int32(1))) })
		}, verdictRefused, 0},
		{"format 2, two v", func(id string) { exact(id, func(d bson.D) bson.D { return append(d, e("v", int32(1))) }) }, verdictRefused, 0},
		{"format 2, deleted_at null", func(id string) { exact(id, func(d bson.D) bson.D { return append(d, e("deleted_at", nil)) }) }, verdictServe, 1},
		{"format 2, deleted_at date", func(id string) { exact(id, func(d bson.D) bson.D { return append(d, e("deleted_at", p.when)) }) }, verdictDeleted, 0},
		{"format 2, Deleted_At null", func(id string) { exact(id, func(d bson.D) bson.D { return append(d, e("Deleted_At", nil)) }) }, verdictRefused, 0},
	}
	// The rows LoadRun serves and the stream reads find deleted: the
	// observation and the door refuse them.
	streamDeleted := map[string]bool{
		"deleted_at date then null":            true,
		"deleted_at date then Deleted_At null": true,
	}
	matched := 0
	for i, row := range rows {
		id := fmt.Sprintf("parity-%02d", i)
		row.record(id)
		_, observeErr := s.ObserveRunDataHeader(ctx, id)
		loaded, loadErr := s.LoadRun(ctx, id)
		bound, read, doorErr := store.ObserveRun(ctx, s, id)
		observe, load, door := classifyHeaderVerdict(observeErr), classifyHeaderVerdict(loadErr), classifyHeaderVerdict(doorErr)
		observed := row.want
		if streamDeleted[row.name] {
			observed = verdictRefused
			matched++
		}
		if load != row.want || observe != observed || door != observed {
			t.Errorf("%s: observation %s (%v), load %s (%v), door %s (%v); want load %s, observation and door %s", row.name, observe, observeErr, load, loadErr, door, doorErr, row.want, observed)
		}
		if door == verdictServe {
			if _, err := s.LoadEvents(bound, id); err != nil {
				t.Errorf("%s: the door served the record, LoadEvents under its binding: %v", row.name, err)
			}
			if _, err := s.ListTurns(bound, id, "n", 0); err != nil {
				t.Errorf("%s: the door served the record, ListTurns under its binding: %v", row.name, err)
			}
		}
		if load == verdictServe && observe != verdictServe {
			if _, err := s.LoadEvents(ctx, id); !errors.Is(err, store.ErrRunDeleted) {
				t.Errorf("%s: LoadRun serves the record the observation refuses (%v), an unbound LoadEvents: %v; want ErrRunDeleted", row.name, observeErr, err)
			}
		}
		if load != verdictServe || door != verdictServe {
			continue
		}
		if loaded.SchemaVersion != row.version || read.SchemaVersion != row.version {
			t.Errorf("%s: load decoded schema version %d, door %d; want %d", row.name, loaded.SchemaVersion, read.SchemaVersion, row.version)
		}
		if loaded.DeletedAt != nil || read.DeletedAt != nil {
			t.Errorf("%s: a served record carries a deletion mark: load %v, door %v", row.name, loaded.DeletedAt, read.DeletedAt)
		}
	}
	if matched != len(streamDeleted) {
		t.Errorf("%d of the %d stream-deleted rows name a row of the table", matched, len(streamDeleted))
	}
}

// TestRunDataHeaderObservationFencesProtocolOne keeps the writer fence's rules
// on a protocol-1 record: one canonical v stored as an integer and one
// canonical deleted_at, whatever a struct decode of the same record would
// accept. The identity selectors stay strict for both protocols
// (TestRunDataHeaderObservationDuplicateSelectors).
func TestRunDataHeaderObservationFencesProtocolOne(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	tenant, _ := store.TenantFromContext(ctx)
	p := parityRecords{t: t, s: s, tenant: tenant, when: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	e := p.e
	incarnation := func(id string, fields ...bson.E) {
		p.legacy(id, append(bson.D{e("format_version", int32(1)), e("data_protocol", int32(1)), e("birth_id", "birth-"+id)}, fields...)...)
	}
	rows := []struct {
		name   string
		fields []bson.E
		want   error
	}{
		{"v whole double", []bson.E{e("v", 1.0)}, store.ErrInvalidRunDataIdentity},
		{"v null", []bson.E{e("v", nil)}, store.ErrInvalidRunDataIdentity},
		{"V alias", []bson.E{e("V", int32(1))}, store.ErrInvalidRunDataIdentity},
		{"two v", []bson.E{e("v", int32(1)), e("v", int32(1))}, store.ErrInvalidRunDataIdentity},
		{"Deleted_At null", []bson.E{e("v", int32(1)), e("Deleted_At", nil)}, store.ErrInvalidRunDataIdentity},
		{"two deleted_at", []bson.E{e("v", int32(1)), e("deleted_at", p.when), e("deleted_at", nil)}, store.ErrInvalidRunDataIdentity},
		{"deleted_at empty string", []bson.E{e("v", int32(1)), e("deleted_at", "")}, store.ErrRunDeleted},
		{"future and deleted", []bson.E{e("v", int32(SchemaVersion+1)), e("deleted_at", p.when)}, store.ErrRunMetadataUndecodable},
		{"v int64", []bson.E{e("v", int64(1))}, nil},
		{"deleted_at null", []bson.E{e("v", int32(1)), e("deleted_at", nil)}, nil},
	}
	for i, row := range rows {
		id := fmt.Sprintf("fence-%02d", i)
		incarnation(id, row.fields...)
		h, err := s.ObserveRunDataHeader(ctx, id)
		if row.want == nil {
			if err != nil || h.Protocol != store.IncarnationRunData || h.BirthID != "birth-"+id {
				t.Errorf("%s: header %+v, error %v; want the protocol-1 header served", row.name, h, err)
			}
			continue
		}
		if !errors.Is(err, row.want) {
			t.Errorf("%s: error %v; want %v", row.name, err, row.want)
		}
	}
}

// TestRunDataHeaderObservationRepeatedKeyReadsTheRecord covers the read of a
// record whose header projection repeats a schema version key: the version
// LoadRun takes (the last entry) decides the verdict, and the tenant a
// binding observed is compared with the canonical tenant of that same read.
func TestRunDataHeaderObservationRepeatedKeyReadsTheRecord(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	tenant, _ := store.TenantFromContext(ctx)
	p := parityRecords{t: t, s: s, tenant: tenant, when: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	p.legacy("repeated", p.e("v", int32(SchemaVersion+1)), p.e("v", int32(1)))
	header := store.RunDataHeader{RunID: "repeated", Format: store.LegacyValueFormat, Protocol: store.HistoricalRunData}
	for _, tc := range []struct {
		observed string
		want     error
	}{
		{tenant, nil},
		{"another-tenant", store.ErrRunDataIdentityChanged},
	} {
		o, err := store.CaptureRunObservation(header, tc.observed, true)
		if err != nil {
			t.Fatal(err)
		}
		b, err := store.CaptureRunDataObservation(o)
		if err != nil {
			t.Fatal(err)
		}
		bound, err := store.WithRunDataBinding(ctx, b)
		if err != nil {
			t.Fatal(err)
		}
		h, err := s.ObserveRunDataHeader(bound, "repeated")
		if tc.want == nil {
			if err != nil || h != header {
				t.Errorf("binding that observed tenant %q: header %+v, error %v; want %+v served", tc.observed, h, err, header)
			}
			continue
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("binding that observed tenant %q: error %v; want %v", tc.observed, err, tc.want)
		}
	}
}
