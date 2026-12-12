package mongo

import (
	"errors"
	"fmt"
	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
	"testing"
)

func TestRunDataHeaderObservationDuplicateSelectors(t *testing.T) {
	s, ctx := valueFormatMongo(t, true)
	tenant, _ := store.TenantFromContext(ctx)
	for i, k := range []string{"birth_id", "format_version", "data_protocol", "v", "deleted_at"} {
		t.Run(k, func(t *testing.T) {
			var val any = int32(1)
			if k == "birth_id" {
				val = "b"
			}
			if k == "deleted_at" {
				val = nil
			}
			id := fmt.Sprint("duplicate-", i)
			doc := bson.D{{Key: "_id", Value: id}, {Key: "tenant_id", Value: tenant}, {Key: k, Value: val}, {Key: k, Value: val}}
			if _, e := s.runs.InsertOne(ctx, doc); e != nil {
				t.Fatal(e)
			}
			h, e := store.ObserveRunDataHeader(ctx, s, id)
			if k == "v" || k == "deleted_at" {
				// The schema version and the deletion mark of a protocol-0
				// record are decoded as LoadRun decodes them: two equal
				// entries serve the record, as LoadRun serves it.
				if _, le := s.LoadRun(ctx, id); e != nil || le != nil {
					t.Fatalf("duplicate %s of a protocol-0 record: observation %v, load %v", k, e, le)
				}
				return
			}
			if !errors.Is(e, store.ErrInvalidRunDataIdentity) {
				t.Fatalf("duplicate %s accepted: %+v %v", k, h, e)
			}
		})
	}
}
