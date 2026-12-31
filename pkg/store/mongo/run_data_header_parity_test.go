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
