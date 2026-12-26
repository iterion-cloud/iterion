//go:build iterion_exact

package mongo

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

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

// TestMongoSaveRunDecidesAnExactRecordByItsOwnKey: an Exact × Incarnation
// record holding a kept field under its own key beside another spelling (an
// ASCII case, before or after it, the KELVIN SIGN, a long s) holding another
// value does not read: the exact record codec refuses each such spelling
// alike. A save of a copy read before the spelling landed keeps the own
// key's value, drops the spelling, and the record reads that value back. With
// no own key, an ASCII case and a long s holding different values refuse the
// save and leave the record as stored, as a legacy record holding its own key
// beside an ASCII case with another value does.
func TestMongoSaveRunDecidesAnExactRecordByItsOwnKey(t *testing.T) {
	es, ectx := exactCompletionMongo(t)
	ls, lctx := valueFormatMongo(t, true)
	const (
		fc     = "failure_code"
		fs     = "fork_author_subject"
		kelvin = "for\u212A_author_subject"
		longS  = "fork_author_\u017Fubject"
	)
	d := func(key string, value any) bson.D { return bson.D{{Key: key, Value: value}} }
	for i, row := range []struct {
		name    string
		legacy  bool
		unset   string
		writes  []bson.D
		field   string
		refused bool
	}{
		{name: "exact own A, ASCII B after", field: fc, writes: []bson.D{d(fc, "A"), d("Failure_code", "B")}},
		{name: "exact ASCII B, own A after", field: fc, unset: fc, writes: []bson.D{d("Failure_code", "B"), d(fc, "A")}},
		{name: "exact own A, KELVIN SIGN B after", field: fs, writes: []bson.D{d(fs, "A"), d(kelvin, "B")}},
		{name: "exact own A, long s B after", field: fs, writes: []bson.D{d(fs, "A"), d(longS, "B")}},
		{name: "exact no own, ASCII A and long s B", field: fs, unset: fs, writes: []bson.D{d("Fork_author_subject", "A"), d(longS, "B")}, refused: true},
		{name: "legacy own A, ASCII B after", legacy: true, field: fc, writes: []bson.D{d(fc, "A"), d("Failure_code", "B")}, refused: true},
	} {
		t.Run(row.name, func(t *testing.T) {
			id := fmt.Sprintf("decided-%d", i)
			s, ctx := es, ectx
			var bound context.Context
			var stale *store.Run
			if row.legacy {
				s, ctx = ls, lctx
				if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
					t.Fatal(err)
				}
				var err error
				if bound, stale, err = store.ObserveRun(ctx, s, id); err != nil {
					t.Fatal(err)
				}
				if store.ValueFormat(stale.FormatVersion) != store.LegacyValueFormat {
					t.Fatalf("run %s is born format %d, want legacy", id, stale.FormatVersion)
				}
			} else {
				bound, stale = mongoBornKeyed(t, ctx, s, store.Run{ID: id, WorkflowName: "wf"})
			}
			if row.unset != "" {
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$unset": bson.M{row.unset: ""}}); err != nil {
					t.Fatal(err)
				}
			}
			var keys []string
			for _, write := range row.writes {
				if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": write}); err != nil {
					t.Fatal(err)
				}
				keys = append(keys, write[0].Key)
			}
			stored, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			err = s.SaveRun(bound, stale)
			after, ferr := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
			if ferr != nil {
				t.Fatal(ferr)
			}
			if row.refused {
				if err == nil || !strings.Contains(err.Error(), "with different values") {
					t.Fatalf("the save: %v, want the refusal of keys holding different values", err)
				}
				if !bytes.Equal(after, stored) {
					t.Fatalf("the refused save changed the record: keys %q, then %q", storedKeyOrder(t, stored, keys...), storedKeyOrder(t, after, keys...))
				}
				return
			}
			if err != nil {
				t.Fatalf("the save: %v, want the own key's value kept", err)
			}
			if got := storedKeyOrder(t, after, keys...); !slices.Equal(got, []string{row.field}) {
				t.Fatalf("the save left the keys %q, want %q alone", got, row.field)
			}
			_, reloaded, err := store.ObserveRun(ctx, s, id)
			if err != nil {
				t.Fatalf("the saved record does not read: %v", err)
			}
			got := string(reloaded.FailureCode)
			if row.field == fs {
				got = reloaded.ForkAuthorSubject
			}
			if got != "A" {
				t.Fatalf("the saved record reads %s = %q, want the own key's %q", row.field, got, "A")
			}
		})
	}
}
