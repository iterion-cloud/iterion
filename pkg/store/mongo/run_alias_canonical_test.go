package mongo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// aliasHeldAt is the instant every filled time of an alias-held value holds:
// whole milliseconds, which both BSON and JSON keep exactly.
var aliasHeldAt = time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)

// fillRunValue sets v to a value of its type with every exported field set,
// so a field a write loses reads back as a difference.
func fillRunValue(v reflect.Value, depth int) {
	if depth > 6 {
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		n := reflect.New(v.Type().Elem())
		fillRunValue(n.Elem(), depth+1)
		v.Set(n)
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			v.Set(reflect.ValueOf(aliasHeldAt))
			return
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).PkgPath == "" {
				fillRunValue(v.Field(i), depth+1)
			}
		}
	case reflect.String:
		v.SetString("stored")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.5)
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes([]byte("x"))
			return
		}
		s := reflect.MakeSlice(v.Type(), 1, 1)
		fillRunValue(s.Index(0), depth+1)
		v.Set(s)
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return
		}
		m := reflect.MakeMap(v.Type())
		e := reflect.New(v.Type().Elem()).Elem()
		fillRunValue(e, depth+1)
		m.SetMapIndex(reflect.ValueOf("k").Convert(v.Type().Key()), e)
		v.Set(m)
	case reflect.Interface:
		if v.NumMethod() == 0 {
			v.Set(reflect.ValueOf("iv"))
		}
	}
}

// aliasHeldGoValue is the Go value a stored run holds under the field key:
// override, or a filled value of the field's type.
func aliasHeldGoValue(t *testing.T, key string, override any) any {
	t.Helper()
	if override != nil {
		return override
	}
	typ, ok := bsonStructFields(reflect.TypeFor[store.Run]())[key]
	if !ok {
		t.Fatalf("%s is no field of store.Run", key)
	}
	v := reflect.New(typ).Elem()
	fillRunValue(v, 0)
	return v.Interface()
}

// bsonValueOf is value as one BSON value.
func bsonValueOf(t *testing.T, value any) bson.RawValue {
	t.Helper()
	raw, err := bson.Marshal(bson.D{{Key: "v", Value: value}})
	if err != nil {
		t.Fatal(err)
	}
	return bson.Raw(raw).Lookup("v")
}

// runField is r's field whose bson name is key.
func runField(t *testing.T, r *store.Run, key string) reflect.Value {
	t.Helper()
	v := reflect.ValueOf(r).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		name := strings.Split(f.Tag.Get("bson"), ",")[0]
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		if name == key {
			return v.Field(i)
		}
	}
	t.Fatalf("store.Run has no field %s", key)
	return reflect.Value{}
}

// runFieldValue is the value of r's field whose bson name is key.
func runFieldValue(t *testing.T, r *store.Run, key string) any {
	t.Helper()
	return runField(t, r, key).Interface()
}

// clearRunField sets r's field whose bson name is key to its zero value: the
// copy of a saver that does not carry it.
func clearRunField(t *testing.T, r *store.Run, key string) {
	t.Helper()
	field := runField(t, r, key)
	field.Set(reflect.Zero(field.Type()))
}

// aliasHeldRow is a stored run field saveRun's update pipeline reads by its
// own name (pipelineStoredReads), held by a run under another spelling only,
// as a writer this binary does not know would store it.
type aliasHeldRow struct {
	name   string
	key    string
	alias  string // default: key with its first letter upper case
	status store.RunStatus
	value  any // default: a filled value of the field's type
	// stored are the fields the same write stores under their own names.
	stored func(t *testing.T) bson.M
	// keeps are stored fields whose value the save must leave as stored:
	// the clauses that keep them read the aliased field.
	keeps []string
	// saverOwns: the save writes the saver's own value of the field (status,
	// queued_at), and the row witnesses the clauses that read it. Every other
	// field is the stored document's: the saver's copy is cleared before the
	// save, and the value survives whatever the copy carries.
	saverOwns bool
	// park saves through SaveParkedLaunchRun.
	park *store.CapacityPark
	// unserved: LoadRun's decode does not read the spelling (a long s, which
	// strings.ToLower leaves as it is).
	unserved bool
	// check replaces the comparison of the saved field with the stored value.
	check func(t *testing.T, saved bson.Raw)
}

func (row aliasHeldRow) spelling() string {
	if row.alias != "" {
		return row.alias
	}
	return strings.ToUpper(row.key[:1]) + row.key[1:]
}

// ownedRefusal is a pre-engine refusal stored under its own name, owned by
// the run's status and queued marker: a same-status save keeps it.
func ownedRefusal(t *testing.T) bson.M {
	return bson.M{"pre_engine_refusal": aliasHeldGoValue(t, "pre_engine_refusal", nil)}
}

// aliasHeldRows holds one row per stored run field saveRun's update
// pipeline reads (pipelineStoredReads of its replacement stage), and the
// spellings bsonKnownKey takes for a field: the U+212A KELVIN SIGN, which
// strings.ToLower lowers to k, and the U+017F LATIN SMALL LETTER LONG S,
// which strings.EqualFold folds to s.
func aliasHeldRows() []aliasHeldRow {
	retryHeld := store.RunRetryState{Attempts: 2, Reason: "stored", LastProbeAt: &aliasHeldAt}
	return []aliasHeldRow{
		// $status decides the computed clauses: an owned refusal is kept on
		// the status it was recorded for.
		{key: "status", status: store.RunStatusFailed, value: string(store.RunStatusFailed), stored: ownedRefusal, keeps: []string{"pre_engine_refusal"}, saverOwns: true},
		// $queued_at decides whether the attempt is the one the refusal and
		// the execution epoch belong to.
		{key: "queued_at", status: store.RunStatusQueued, value: aliasHeldAt, stored: ownedRefusal, keeps: []string{"pre_engine_refusal", "execution_epoch"}, saverOwns: true},
		{key: "pre_engine_refusal", status: store.RunStatusFailed},
		{key: "pending_model_effects", status: store.RunStatusFailed},
		{key: "spent_tool_approvals", status: store.RunStatusFailed},
		{key: "unresolved_tool_approval", status: store.RunStatusFailed},
		{key: "tool_approval_claim", status: store.RunStatusRunning},
		{key: "execution_epoch", status: store.RunStatusFailed, value: "stored-epoch"},
		{key: "outcome_seq", status: store.RunStatusFailed, value: int64(7)},
		{key: "continuation_state", status: store.RunStatusFailed, value: string(store.ContinuationFinal)},
		{key: "continuation_until", status: store.RunStatusFailed},
		{key: "failure_code", status: store.RunStatusFailed, value: "STORED_CODE"},
		{key: "frozen_program", status: store.RunStatusFailed},
		{key: "trust", status: store.RunStatusFailed, value: string(store.RunTrustFork)},
		{key: "repo_sha_expected", status: store.RunStatusFailed},
		{key: "fork_author_subject", status: store.RunStatusFailed},
		{key: "git_push", status: store.RunStatusFailed},
		{key: "clone_forge_provider", status: store.RunStatusFailed},
		{key: "routing_policy", status: store.RunStatusFailed},
		{key: "resume_pause_handoff", status: store.RunStatusRunning},
		// The park's arming lands on the stored retry state: the attempt it
		// charges follows the stored ones, and the probe pace stays.
		{
			key: "retry_state", status: store.RunStatusFailedResumable, value: retryHeld,
			stored: func(*testing.T) bson.M { return bson.M{"failure_code": string(store.FailureCredSlotWait)} },
			park: &store.CapacityPark{
				Code: store.FailureCredSlotWait, Reason: store.RetryReasonCredSlot,
				RetryAfter: time.Now().UTC().Add(store.CredSlotProbeInterval), Charge: true, MaxAttempts: 5,
			},
			check: func(t *testing.T, saved bson.Raw) {
				var got store.RunRetryState
				value, err := saved.LookupErr("retry_state")
				if err != nil {
					t.Fatalf("the parked save leaves no retry_state: %v", err)
				}
				if err := value.Unmarshal(&got); err != nil {
					t.Fatal(err)
				}
				if got.Attempts != retryHeld.Attempts+1 || got.LastProbeAt == nil || !got.LastProbeAt.Equal(aliasHeldAt) {
					t.Fatalf("the parked save holds retry_state attempts %d, last probe %v: want the stored %d attempts plus the one charged, the stored probe pace %v", got.Attempts, got.LastProbeAt, retryHeld.Attempts, aliasHeldAt)
				}
			},
		},
		{name: "kelvin sign", key: "fork_author_subject", alias: "for\u212A_author_subject", status: store.RunStatusFailed},
		{name: "long s", key: "outcome_seq", alias: "outcome_\u017Feq", status: store.RunStatusFailed, value: int64(7), unserved: true},
	}
}

// TestMongoSaveRunKeepsAFieldHeldUnderAnotherSpellingOnly: a run holding a
// field its save reads under another spelling only keeps the value through
// a same-status save of the copy LoadRun read: the value under the field's
// own name, the other spelling gone. A clause that reads the field decides
// on the stored value, so the fields it keeps stay as stored.
func TestMongoSaveRunKeepsAFieldHeldUnderAnotherSpellingOnly(t *testing.T) {
	for _, row := range aliasHeldRows() {
		name := row.name
		if name == "" {
			name = row.key
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, true)
			const id = "aliased"
			if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
				t.Fatal(err)
			}
			value := bsonValueOf(t, aliasHeldGoValue(t, row.key, row.value))
			set := bson.M{"status": string(row.status), row.spelling(): value}
			if row.stored != nil {
				for key, stored := range row.stored(t) {
					set[key] = stored
				}
			}
			if row.key == "status" {
				delete(set, "status")
				set[row.spelling()] = value
			}
			if res, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": set, "$unset": bson.M{row.key: ""}}); err != nil || res.ModifiedCount != 1 {
				t.Fatalf("store %s as %q only: %+v, %v", row.key, row.spelling(), res, err)
			}
			before, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			bound, loaded, err := store.ObserveRun(ctx, s, id)
			if err != nil {
				t.Fatalf("LoadRun of the run holding %q: %v", row.spelling(), err)
			}
			read := bsonValueOf(t, runFieldValue(t, loaded, row.key))
			if !row.unserved && !read.Equal(value) {
				t.Fatalf("LoadRun reads %s = %v from %q, want the stored %v", row.key, read, row.spelling(), value)
			}
			if !row.saverOwns {
				clearRunField(t, loaded, row.key)
			}
			if row.park != nil {
				err = s.SaveParkedLaunchRun(bound, loaded, *row.park)
			} else {
				err = s.SaveRun(bound, loaded)
			}
			if err != nil {
				t.Fatalf("the save: %v", err)
			}
			saved, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			if got, err := saved.LookupErr(row.spelling()); err == nil {
				t.Fatalf("the save left %q = %v, another spelling of %s", row.spelling(), got, row.key)
			}
			if row.check != nil {
				row.check(t, saved)
			} else {
				got, err := saved.LookupErr(row.key)
				if err != nil || !got.Equal(value) {
					t.Fatalf("the save holds %s = %v (%v), want the value stored as %q: %v", row.key, got, err, row.spelling(), value)
				}
				_, reloaded, err := store.ObserveRun(ctx, s, id)
				if err != nil {
					t.Fatal(err)
				}
				if got := bsonValueOf(t, runFieldValue(t, reloaded, row.key)); !got.Equal(value) {
					t.Fatalf("after the save LoadRun reads %s = %v, want %v", row.key, got, value)
				}
			}
			for _, key := range row.keeps {
				want, got := before.Lookup(key), saved.Lookup(key)
				if want.Type == 0 || !got.Equal(want) {
					t.Errorf("the save holds %s = %v, want it kept as stored: %v", key, got, want)
				}
			}
		})
	}
}

// TestMongoSaveRunKeepsTheFieldsOwnNameOverAnotherSpelling: a run holding a
// field under its own name and another spelling keeps the value of its own
// name, whatever LoadRun read; the other spelling is dropped.
func TestMongoSaveRunKeepsTheFieldsOwnNameOverAnotherSpelling(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	const id = "both"
	if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"status": string(store.RunStatusFailed), "failure_code": "OWN"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"Failure_code": "OTHER"}}); err != nil {
		t.Fatal(err)
	}
	bound, loaded, err := store.ObserveRun(ctx, s, id)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.FailureCode != "OTHER" {
		t.Fatalf("LoadRun reads failure_code %q, want OTHER: the driver reads the last spelling", loaded.FailureCode)
	}
	if err := s.SaveRun(bound, loaded); err != nil {
		t.Fatalf("the save: %v", err)
	}
	saved, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := saved.LookupErr("failure_code"); err != nil || got.StringValue() != "OWN" {
		t.Fatalf("the save holds failure_code %v (%v), want OWN, the value of the field's own name", got, err)
	}
	if got, err := saved.LookupErr("Failure_code"); err == nil {
		t.Fatalf("the save left Failure_code = %v", got)
	}
}

// TestMongoSaveRunRefusesSpellingsHoldingDifferentValues: a run holding a
// field under two other spellings with different values and not under its
// own name refuses the save, naming the run, the field and the spellings:
// no key order picks the value. The run is left as stored. Two spellings
// holding one value are that value.
func TestMongoSaveRunRefusesSpellingsHoldingDifferentValues(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name    string
		other   string
		refused bool
	}{{"different values", "B", true}, {"one value", "A", false}} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			s, ctx := valueFormatMongo(t, true)
			const id = "spelled-twice"
			if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"status": string(store.RunStatusFailed), "Failure_code": "A", "FAILURE_CODE": row.other}}); err != nil {
				t.Fatal(err)
			}
			before, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			bound, loaded, err := store.ObserveRun(ctx, s, id)
			if err != nil {
				t.Fatal(err)
			}
			err = s.SaveRun(bound, loaded)
			saved, ferr := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
			if ferr != nil {
				t.Fatal(ferr)
			}
			if !row.refused {
				if err != nil {
					t.Fatalf("the save of two spellings holding one value: %v", err)
				}
				if got, err := saved.LookupErr("failure_code"); err != nil || got.StringValue() != "A" {
					t.Fatalf("the save holds failure_code %v (%v), want A", got, err)
				}
				for _, key := range []string{"Failure_code", "FAILURE_CODE"} {
					if got, err := saved.LookupErr(key); err == nil {
						t.Fatalf("the save left %s = %v", key, got)
					}
				}
				return
			}
			if err == nil {
				t.Fatalf("the save of two spellings holding different values succeeded, holding failure_code %v: want it refused", saved.Lookup("failure_code"))
			}
			for _, named := range []string{id, "failure_code", `"FAILURE_CODE"`, `"Failure_code"`} {
				if !strings.Contains(err.Error(), named) {
					t.Errorf("the refusal %q does not name %s", err, named)
				}
			}
			if !bytes.Equal(saved, before) {
				t.Fatalf("the refused save changed the run:\n%s\nwant it as stored:\n%s", saved, before)
			}
		})
	}
}

// TestMongoSaveRunRefusesASpellingItsFieldDoesNotDecode: a run holding a
// field under a spelling LoadRun's decode does not read (a long s), with a
// value of a type the field does not decode, refuses the save: the save
// writes no field LoadRun cannot read. The run is left as stored and reads.
func TestMongoSaveRunRefusesASpellingItsFieldDoesNotDecode(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	const id = "undecodable"
	if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
		t.Fatal(err)
	}
	const spelling = "outcome_\u017Feq"
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"status": string(store.RunStatusFailed), spelling: "seven"}}); err != nil {
		t.Fatal(err)
	}
	before, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	bound, loaded, err := store.ObserveRun(ctx, s, id)
	if err != nil {
		t.Fatal(err)
	}
	err = s.SaveRun(bound, loaded)
	saved, ferr := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if ferr != nil {
		t.Fatal(ferr)
	}
	if err == nil {
		t.Fatalf("the save of %q holding a string succeeded, holding outcome_seq %v: want it refused", spelling, saved.Lookup("outcome_seq"))
	}
	if !strings.Contains(err.Error(), "outcome_seq") || !strings.Contains(err.Error(), spelling) {
		t.Errorf("the refusal %q does not name outcome_seq and %q", err, spelling)
	}
	if !bytes.Equal(saved, before) {
		t.Fatalf("the refused save changed the run:\n%s\nwant it as stored:\n%s", saved, before)
	}
	if _, _, err := store.ObserveRun(ctx, s, id); err != nil {
		t.Fatalf("the run no longer reads after the refused save: %v", err)
	}
}

// TestMongoSaveRunBirthIDSpellingNeverReachesThePipeline: the save's
// pipeline reads birth_id too, but the data header parser refuses a run
// holding another spelling of it before any write, as LoadRun does.
func TestMongoSaveRunBirthIDSpellingNeverReachesThePipeline(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	const id = "birth-spelled"
	if _, err := s.CreateRun(ctx, id, "wf", nil); err != nil {
		t.Fatal(err)
	}
	bound, loaded, err := store.ObserveRun(ctx, s, id)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.BirthID == "" {
		t.Fatal("the run is born without a birth identity")
	}
	if _, err := s.runs.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"Birth_id": loaded.BirthID}, "$unset": bson.M{"birth_id": ""}}); err != nil {
		t.Fatal(err)
	}
	before, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRun(bound, loaded); !errors.Is(err, store.ErrInvalidRunDataIdentity) {
		t.Fatalf("the save of a run holding Birth_id: %v, want ErrInvalidRunDataIdentity", err)
	}
	if saved, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw(); err != nil || !bytes.Equal(saved, before) {
		t.Fatalf("the refused save changed the run (%v):\n%s\nwant it as stored:\n%s", err, saved, before)
	}
}

// TestRunAliasCanonicalPinsThePreimage: the stage canonicalRunAliases
// decides on a pre-image applies only to a document that still holds that
// pre-image's spellings with their values and not the field's own name: a
// spelling changed or removed since, or the own name written since, matches
// nothing. Without the pin, a document that lost the spelling reads no value
// and no error.
func TestRunAliasCanonicalPinsThePreimage(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, true)
	stored := bson.D{{Key: "_id", Value: "pinned"}, {Key: "status", Value: "failed"}, {Key: "Failure_code", Value: "A"}}
	preimage, err := bson.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := canonicalRunAliases("pinned", preimage, []string{"failure_code", "status"})
	if err != nil {
		t.Fatal(err)
	}
	if canonical.stage == nil || canonical.pin == nil {
		t.Fatalf("no stage for a pre-image holding Failure_code only: %+v", canonical)
	}
	for _, row := range []struct {
		name    string
		change  bson.M
		pinned  bool
		applied bool
		want    any
	}{
		{"as read", nil, true, true, "A"},
		{"spelling changed", bson.M{"$set": bson.M{"Failure_code": "B"}}, true, false, nil},
		{"spelling removed", bson.M{"$unset": bson.M{"Failure_code": ""}}, true, false, nil},
		{"own name written", bson.M{"$set": bson.M{"failure_code": "OWN"}}, true, false, nil},
		{"spelling removed, unpinned", bson.M{"$unset": bson.M{"Failure_code": ""}}, false, true, nil},
	} {
		t.Run(row.name, func(t *testing.T) {
			runs := s.db.Collection("pin_" + strings.ReplaceAll(row.name, " ", "_"))
			if _, err := runs.InsertOne(ctx, stored); err != nil {
				t.Fatal(err)
			}
			if row.change != nil {
				if _, err := runs.UpdateOne(ctx, bson.M{"_id": "pinned"}, row.change); err != nil {
					t.Fatal(err)
				}
			}
			filter := bson.M{"_id": "pinned"}
			if row.pinned {
				filter["$and"] = bson.A{canonical.pin}
			}
			res, err := runs.UpdateOne(ctx, filter, bson.A{canonical.stage})
			if err != nil {
				t.Fatalf("the canonical stage: %v", err)
			}
			if (res.MatchedCount == 1) != row.applied {
				t.Fatalf("the stage matched %d documents, want applied=%v", res.MatchedCount, row.applied)
			}
			if !row.applied {
				return
			}
			got, err := runs.FindOne(ctx, bson.M{"_id": "pinned"}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			value, lerr := got.LookupErr("failure_code")
			switch {
			case row.want == nil && lerr == nil:
				t.Fatalf("the stage wrote failure_code = %v from a spelling the document no longer holds", value)
			case row.want != nil && (lerr != nil || value.StringValue() != row.want):
				t.Fatalf("the stage wrote failure_code = %v (%v), want %v", value, lerr, row.want)
			}
		})
	}
}

// TestPipelineStoredReads: the stored fields a pipeline stage reads are the
// roots of its field paths, outside a $literal and apart from variables.
func TestPipelineStoredReads(t *testing.T) {
	t.Parallel()
	stage := bson.D{{Key: "$replaceWith", Value: bson.M{"$mergeObjects": bson.A{
		bson.M{
			"a": bson.M{"$ifNull": bson.A{"$a", "$$REMOVE"}},
			"b": bson.M{"$cond": bson.A{bson.M{"$eq": bson.A{"$c.sub", store.RunStatus("$typed")}}, "$d", "$$ROOT"}},
			"e": map[string]any{"$add": []any{"$f", 1}},
			"g": bson.D{{Key: "$literal", Value: "$not_read"}},
		},
		bson.M{"$literal": bson.M{"h": "$not_read_either"}},
	}}}}
	got := pipelineStoredReads(stage)
	want := []string{"a", "c", "d", "f", "typed"}
	if !slices.Equal(got, want) {
		t.Fatalf("pipelineStoredReads = %v, want %v", got, want)
	}
}

// TestFilesystemSaveRunKeepsAFieldHeldUnderAnotherSpellingOnly is the
// filesystem twin: its save decodes the stored file with encoding/json,
// which matches a key to a field case-insensitively (Unicode simple folding,
// the Kelvin sign and the long s included), keeps the fields it keeps from
// that decode and writes them under their own names. A run holding a field
// under another spelling only keeps the value through a same-status save.
func TestFilesystemSaveRunKeepsAFieldHeldUnderAnotherSpellingOnly(t *testing.T) {
	for _, row := range aliasHeldRows() {
		name := row.name
		if name == "" {
			name = row.key
		}
		if row.key == "frozen_program" || row.park != nil {
			// The frozen program is no field of the filesystem record
			// (json:"-"), and the filesystem store arms no retry.
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			fs, err := store.New(root)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			const id = "aliased"
			if _, err := fs.CreateRun(ctx, id, "wf", nil); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "runs", id, "run.json")
			doc := readRunJSON(t, path)
			value, err := json.Marshal(aliasHeldGoValue(t, row.key, row.value))
			if err != nil {
				t.Fatal(err)
			}
			status, err := json.Marshal(row.status)
			if err != nil {
				t.Fatal(err)
			}
			doc["status"] = status
			if row.stored != nil {
				for key, stored := range row.stored(t) {
					if doc[key], err = json.Marshal(stored); err != nil {
						t.Fatal(err)
					}
				}
			}
			delete(doc, row.key)
			doc[row.spelling()] = value
			writeRunJSON(t, path, doc)
			before := readRunJSON(t, path)
			bound, loaded, err := store.ObserveRun(ctx, fs, id)
			if err != nil {
				t.Fatalf("LoadRun of the run holding %q: %v", row.spelling(), err)
			}
			read, err := json.Marshal(runFieldValue(t, loaded, row.key))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(read, value) {
				t.Fatalf("LoadRun reads %s = %s from %q, want the stored %s", row.key, read, row.spelling(), value)
			}
			if !row.saverOwns {
				clearRunField(t, loaded, row.key)
			}
			if err := fs.SaveRun(bound, loaded); err != nil {
				t.Fatalf("the save: %v", err)
			}
			saved := readRunJSON(t, path)
			if got, held := saved[row.spelling()]; held {
				t.Fatalf("the save left %q = %s, another spelling of %s", row.spelling(), got, row.key)
			}
			_, reloaded, err := store.ObserveRun(ctx, fs, id)
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(runFieldValue(t, reloaded, row.key))
			if err != nil {
				t.Fatal(err)
			}
			if _, held := saved[row.key]; !held || !bytes.Equal(got, value) {
				t.Fatalf("the save holds %s = %s (held under its own name: %v), want the value stored as %q: %s", row.key, got, held, row.spelling(), value)
			}
			for _, key := range row.keeps {
				if !jsonValuesEqual(t, saved[key], before[key]) {
					t.Errorf("the save holds %s = %s, want it kept as stored: %s", key, saved[key], before[key])
				}
			}
		})
	}
}

func readRunJSON(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func writeRunJSON(t *testing.T, path string, doc map[string]json.RawMessage) {
	t.Helper()
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// jsonValuesEqual compares two JSON values as decoded, so the layout of the
// file does not count.
func jsonValuesEqual(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	if a == nil || b == nil {
		return false
	}
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(av, bv)
}
