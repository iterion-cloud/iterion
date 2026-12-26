package mongo

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestLegacyOutcomeRequiresObservedMissingEpoch(t *testing.T) {
	t.Parallel()
	s := correctionMongoStore(t)
	ctx := retryCtx()
	for _, tc := range []struct {
		id    string
		patch bson.M
	}{
		{"untouched", nil},
		{"metadata", bson.M{"version": 1}},
		{"acquired", bson.M{"execution_epoch": "new-owner"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			if _, err := s.runs.InsertOne(ctx, bson.M{"_id": tc.id, "tenant_id": retryTenant, "status": store.RunStatusQueued}); err != nil {
				t.Fatal(err)
			}
			settle := func(e store.RunOutcomeExpectation) (bool, error) {
				changed, _, err := s.UpdateRunOutcomeIf(ctx, tc.id, e, store.RunStatusFailedResumable, "lost", store.RunOutcomeMeta{Code: store.FailureProcessOrphaned}, []store.RunStatus{store.RunStatusQueued})
				return changed, err
			}
			if ok, err := settle(store.RunOutcomeExpectation{}); ok || err == nil {
				t.Fatal("implicit empty expectation authorized an outcome")
			}
			if tc.patch != nil {
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": tc.id}, bson.M{"$set": tc.patch}); err != nil {
					t.Fatal(err)
				}
			}
			if ok, err := settle(store.RunOutcomeExpectation{ExpectMissingEpoch: true}); ok != (tc.patch == nil) || err != nil {
				t.Fatalf("settled stale observation: %v %v", ok, err)
			}
			got, err := s.LoadRun(ctx, tc.id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.patch == nil {
				if got.Status != store.RunStatusFailedResumable || got.FailureCode != store.FailureProcessOrphaned {
					t.Fatal("unchanged historic run was not settled")
				}
			} else if got.Status != store.RunStatusQueued {
				t.Fatal("overwrote a newer revision")
			}
		})
	}
}
