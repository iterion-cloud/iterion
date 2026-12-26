//go:build iterion_exact

package mongo

import (
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The test of this file holds the process-wide exact-births grant: it does
// not call t.Parallel (storetest.GrantExactBirths).

// TestMongoSaveRunCanonicalizesTheSpellingsOfAnExactRecord: an Exact ×
// Incarnation record holding kept fields under other spellings only (an
// ASCII case, the U+212A KELVIN SIGN, the U+017F LATIN SMALL LETTER LONG S)
// does not read: the exact record codec refuses a noncanonical structural
// key. A same-status save of a copy read before those keys landed writes the
// values under the fields' own names, and the record reads them back.
func TestMongoSaveRunCanonicalizesTheSpellingsOfAnExactRecord(t *testing.T) {
	s, ctx := exactCompletionMongo(t)
	bound, born := mongoBornKeyed(t, ctx, s, store.Run{ID: "keyed", WorkflowName: "wf"})
	spellings := bson.M{
		"Failure_code":             "STORED_CODE",
		"for\u212A_author_subject": "stored subject",
		"outcome_\u017Feq":         int64(7),
	}
	if res, err := s.runs.UpdateOne(ctx, bson.M{"_id": "keyed"}, bson.M{"$set": spellings}); err != nil || res.ModifiedCount != 1 {
		t.Fatalf("store the spellings: %+v, %v", res, err)
	}
	if _, _, err := store.ObserveRun(ctx, s, "keyed"); err == nil {
		t.Fatal("the exact record holding other spellings of its fields reads, want the exact record codec's refusal")
	}
	if err := s.SaveRun(bound, born); err != nil {
		t.Fatalf("the save: %v", err)
	}
	saved, err := s.runs.FindOne(ctx, bson.M{"_id": "keyed"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	for key := range spellings {
		if got, err := saved.LookupErr(key); err == nil {
			t.Errorf("the save left %q = %v", key, got)
		}
	}
	_, reloaded, err := store.ObserveRun(ctx, s, "keyed")
	if err != nil {
		t.Fatalf("the saved exact record does not read: %v", err)
	}
	if reloaded.FailureCode != "STORED_CODE" || reloaded.ForkAuthorSubject != "stored subject" || reloaded.OutcomeSeq != 7 {
		t.Fatalf("the saved record reads failure_code %q, fork_author_subject %q, outcome_seq %d: want the values stored under the other spellings", reloaded.FailureCode, reloaded.ForkAuthorSubject, reloaded.OutcomeSeq)
	}
}
