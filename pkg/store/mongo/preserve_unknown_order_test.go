package mongo

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// orderedMergeRuns is how many merges each determinism witness compares: a
// merge that read a nested bson.D through a map would come out of Go's map
// order, and fifty draws of an eight-key document are never all in place.
const orderedMergeRuns = 50

// orderedMergeFormats are the record formats a completion seals a run in.
var orderedMergeFormats = []struct {
	name   string
	format store.ValueFormat
}{{"legacy", store.LegacyValueFormat}, {"exact", store.ExactValueFormat}}

// orderedMergeSealed is the document a completion seals in format for a run
// whose execution context fills its eight keys: the record codec's encoding
// through runDocumentBytes, as SealRunLaunchCompletion encodes it.
func orderedMergeSealed(t *testing.T, format store.ValueFormat) []byte {
	t.Helper()
	at := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	r := &store.Run{
		ID: "ordered", WorkflowName: "wf", Status: store.RunStatusQueued, CreatedAt: at, UpdatedAt: at, QueuedAt: &at,
		Inputs: map[string]any{"b": "two", "a": "one"},
		ExecutionContext: &store.ExecutionContext{
			Version: store.ExecutionContextVersion, Policy: store.ContextPolicyReport,
			RunStore:       store.ContextRef{ID: "runs", Kind: "mongo", Namespace: "ns", Revision: "r1", Required: true},
			BusinessStores: []store.ContextRef{{ID: "b1", Kind: "kv", Namespace: "one"}, {ID: "b2", Kind: "kv", Namespace: "two"}},
			Workspace:      store.WorkspaceContext{Mode: store.WorkspaceIsolated, DeclaredMode: "isolated", WorkspaceID: "w", DeclaredRoot: "/w"},
			Workflow:       store.WorkflowContext{WorkflowRevision: "rev", WorkflowRoot: "/wf", BundleRevision: "bundle"},
			Lineage:        store.LineageContext{RootRunID: "root", ParentRunID: "parent", ParentNodeID: "node"},
			LaunchSurface:  "api",
		},
		Budget: &store.RunBudget{MaxCostUSD: 1.5, MaxTokens: 10, WarnTokens: 5, MaxIterations: 3, MaxDuration: "30m", MaxParallelBranches: 2},
	}
	if format == store.ExactValueFormat {
		r.FormatVersion, r.DataProtocol, r.BirthID = int(format), 1, "birth"
	}
	raw, err := store.EncodeValueRecordBSON(t.Context(), format, store.ExactRun, r)
	if err != nil {
		t.Fatal(err)
	}
	var doc bson.M
	if err := bson.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	sealed, err := runDocumentBytes(doc)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

// orderedMerge merges sealed over stored as a launch completion's Write
// does: the stored document prepared by runPreimageForMerge, the sealed one
// decoded as the driver decodes it, the result encoded by runDocumentBytes.
func orderedMerge(t *testing.T, stored, sealed []byte) []byte {
	t.Helper()
	previous, err := runPreimageForMerge(stored)
	if err != nil {
		t.Fatal(err)
	}
	var next bson.M
	if err := bson.Unmarshal(sealed, &next); err != nil {
		t.Fatal(err)
	}
	merged, err := preserveUnknownBSON(previous, next, reflect.TypeFor[store.Run]())
	if err != nil {
		t.Fatal(err)
	}
	out, err := runDocumentBytes(merged.(bson.M))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPreserveUnknownBSONKeepsTheSealedBytes: a sealed run document merged
// with a stored one that holds nothing this binary does not know encodes to
// the sealed bytes, every time, its nested documents in their own key order.
func TestPreserveUnknownBSONKeepsTheSealedBytes(t *testing.T) {
	for _, f := range orderedMergeFormats {
		t.Run(f.name, func(t *testing.T) { requireMergeKeepsTheSealedBytes(t, orderedMergeSealed(t, f.format)) })
	}
}

// requireMergeKeepsTheSealedBytes is TestPreserveUnknownBSONKeepsTheSealedBytes
// on one sealed document.
func requireMergeKeepsTheSealedBytes(t *testing.T, sealed []byte) {
	ec, ok := bson.Raw(sealed).Lookup("execution_context").DocumentOK()
	if !ok {
		t.Fatal("the sealed document holds no execution_context document")
	}
	if elements, err := ec.Elements(); err != nil || len(elements) < 8 {
		t.Fatalf("the sealed execution_context holds %d keys (%v), want 8 or more", len(elements), err)
	}
	for i := range orderedMergeRuns {
		if got := orderedMerge(t, sealed, sealed); !bytes.Equal(got, sealed) {
			t.Fatalf("merge %d of the sealed document with itself:\n%s\nwant the sealed bytes:\n%s", i, bson.Raw(got), bson.Raw(sealed))
		}
	}
}

// TestPreserveUnknownBSONOrdersTheKeptFields: the fields this binary does
// not know, at the root, in a nested document and in a list item, follow the
// sealed ones in key byte order, the same bytes on every merge.
func TestPreserveUnknownBSONOrdersTheKeptFields(t *testing.T) {
	for _, f := range orderedMergeFormats {
		t.Run(f.name, func(t *testing.T) { requireMergeOrdersTheKeptFields(t, orderedMergeSealed(t, f.format)) })
	}
}

// requireMergeOrdersTheKeptFields is TestPreserveUnknownBSONOrdersTheKeptFields
// on one sealed document.
func requireMergeOrdersTheKeptFields(t *testing.T, sealed []byte) {
	var stored bson.D
	if err := bson.Unmarshal(sealed, &stored); err != nil {
		t.Fatal(err)
	}
	unknown := bson.D{{Key: "zeta", Value: int64(9007199254740993)}, {Key: "Mid", Value: "m"}, {Key: "alpha", Value: bson.Binary{Subtype: 0x80, Data: []byte{0, 255}}}, {Key: "beta", Value: bson.D{{Key: "z", Value: 1}, {Key: "a", Value: 2}}}}
	unknownKeys := []string{"Mid", "alpha", "beta", "zeta"}
	var contextKeys, storeKeys []string
	for i, element := range stored {
		if element.Key != "execution_context" {
			continue
		}
		ec := element.Value.(bson.D)
		for j, field := range ec {
			contextKeys = append(contextKeys, field.Key)
			if field.Key != "business_stores" {
				continue
			}
			item := field.Value.(bson.A)[1].(bson.D)
			for _, k := range item {
				storeKeys = append(storeKeys, k.Key)
			}
			item = append(slices.Clone(item), unknown...)
			list := slices.Clone(field.Value.(bson.A))
			list[1] = item
			ec[j].Value = list
		}
		stored[i].Value = append(slices.Clone(ec), unknown...)
	}
	stored = append(stored, unknown...)
	storedRaw, err := bson.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	first := orderedMerge(t, storedRaw, sealed)
	for i := range orderedMergeRuns {
		if got := orderedMerge(t, storedRaw, sealed); !bytes.Equal(got, first) {
			t.Fatalf("merge %d wrote other bytes than the first:\n%s\nwant:\n%s", i, bson.Raw(got), bson.Raw(first))
		}
	}
	merged := bson.Raw(first)
	keysOf := func(doc bson.Raw) []string {
		elements, err := doc.Elements()
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, e := range elements {
			keys = append(keys, e.Key())
		}
		return keys
	}
	ec := merged.Lookup("execution_context").Document()
	if got, want := keysOf(ec), append(slices.Clone(contextKeys), unknownKeys...); !slices.Equal(got, want) {
		t.Fatalf("the merged execution_context holds keys %v, want the sealed ones then the kept ones in key byte order %v", got, want)
	}
	items, err := ec.Lookup("business_stores").Array().Values()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := keysOf(items[1].Document()), append(slices.Clone(storeKeys), unknownKeys...); !slices.Equal(got, want) {
		t.Fatalf("the merged business store holds keys %v, want %v", got, want)
	}
	if got := keysOf(items[0].Document()); slices.Contains(got, "zeta") {
		t.Fatalf("the unknown fields of one list item reached another: %v", got)
	}
	for _, e := range unknown {
		want, err := bson.Marshal(bson.D{e})
		if err != nil {
			t.Fatal(err)
		}
		if got := merged.Lookup(e.Key); !got.Equal(bson.Raw(want).Lookup(e.Key)) {
			t.Fatalf("the merged root %s is %v, want %v as stored", e.Key, got, e.Value)
		}
	}
}

// TestRunPreimageForMergeDropsWhatTheReplacementDecides: the stored document
// a merge reads holds no spelling of v or deleted_at and no codemode scratch
// bank, and every other field with its BSON type.
func TestRunPreimageForMergeDropsWhatTheReplacementDecides(t *testing.T) {
	at := bson.NewDateTimeFromTime(time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC))
	kept := bson.D{
		{Key: "_id", Value: "r"},
		{Key: "future", Value: int64(9007199254740993)},
		{Key: "future_at", Value: at},
		{Key: "future_bin", Value: bson.Binary{Subtype: 0x80, Data: []byte{0, 255}}},
		{Key: "vv", Value: int32(1)},
		{Key: "deleted", Value: true},
	}
	dropped := bson.D{
		{Key: "v", Value: int32(SchemaVersion)},
		{Key: "V", Value: int32(SchemaVersion + 1)},
		{Key: "deleted_at", Value: nil},
		{Key: "Deleted_At", Value: at},
		{Key: "DELETED_AT", Value: at},
		{Key: codemodeScratchField, Value: bson.Binary{Data: []byte("bank")}},
	}
	raw, err := bson.Marshal(append(slices.Clone(kept), dropped...))
	if err != nil {
		t.Fatal(err)
	}
	got, err := runPreimageForMerge(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range dropped {
		if _, held := got[e.Key]; held {
			t.Errorf("the prepared stored document holds %s", e.Key)
		}
	}
	for _, e := range kept {
		if !reflect.DeepEqual(got[e.Key], e.Value) {
			t.Errorf("the prepared stored document holds %s = %#v, want %#v", e.Key, got[e.Key], e.Value)
		}
	}
}

// otherSpellings are keys a reader of this binary takes for a known run
// field, each where the stored document holds it: an ASCII case of the
// field's name, a name whose strings.ToLower is it (U+212A KELVIN SIGN and
// U+0130 LATIN CAPITAL LETTER I WITH DOT ABOVE lowercase to k and i), which
// the driver decodes as the field, and a name strings.EqualFold to it alone
// (U+017F LATIN SMALL LETTER LONG S folds to s), which the exact record codec
// refuses. orderedMergeSealed supplies workflow_name, status, launch_surface
// and the namespace, and omits error and work_dir.
var otherSpellings = []struct {
	at, key string
	value   any
}{
	{"", "wor\u212Aflow_name", "wf-stored"},
	{"", "Error", "stored error"},
	{"", "work_d\u0130r", "/stored"},
	{"", "\u017Ftatus", "stored status"},
	{"execution_context", "Launch_Surface", "stored surface"},
	// The item keeps its namespace: a list item merges with the stored one
	// whose known value it equals.
	{"execution_context.business_stores.1", "Namespace", "two"},
}

// withOtherSpellings is the document sealed holding every otherSpellings key.
func withOtherSpellings(t *testing.T, sealed []byte) []byte {
	t.Helper()
	var stored bson.D
	if err := bson.Unmarshal(sealed, &stored); err != nil {
		t.Fatal(err)
	}
	for _, row := range otherSpellings {
		e := bson.E{Key: row.key, Value: row.value}
		switch row.at {
		case "":
			stored = append(stored, e)
		case "execution_context", "execution_context.business_stores.1":
			i := slices.IndexFunc(stored, func(e bson.E) bool { return e.Key == "execution_context" })
			ec := slices.Clone(stored[i].Value.(bson.D))
			if row.at == "execution_context" {
				stored[i].Value = append(ec, e)
				continue
			}
			j := slices.IndexFunc(ec, func(e bson.E) bool { return e.Key == "business_stores" })
			list := slices.Clone(ec[j].Value.(bson.A))
			list[1] = append(slices.Clone(list[1].(bson.D)), e)
			ec[j].Value = list
			stored[i].Value = ec
		default:
			t.Fatalf("no document at %q", row.at)
		}
	}
	raw, err := bson.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestPreserveUnknownBSONDropsOtherSpellingsOfKnownFields: a stored key a
// reader of this binary takes for a known field is no unknown field to keep.
// The merge drops each otherSpellings key, at the root, nested and in a list
// item, whether the seal supplies the field or omits it: the merged document
// is the sealed bytes, and it decodes to the seal's values.
func TestPreserveUnknownBSONDropsOtherSpellingsOfKnownFields(t *testing.T) {
	for _, f := range orderedMergeFormats {
		t.Run(f.name, func(t *testing.T) { requireMergeDropsOtherSpellings(t, f.format) })
	}
}

// requireMergeDropsOtherSpellings is
// TestPreserveUnknownBSONDropsOtherSpellingsOfKnownFields in one format.
func requireMergeDropsOtherSpellings(t *testing.T, format store.ValueFormat) {
	sealed := orderedMergeSealed(t, format)
	stored := withOtherSpellings(t, sealed)
	var read struct {
		WorkflowName     string `bson:"workflow_name"`
		Error            string `bson:"error"`
		WorkDir          string `bson:"work_dir"`
		Status           string `bson:"status"`
		ExecutionContext struct {
			LaunchSurface string `bson:"launch_surface"`
		} `bson:"execution_context"`
	}
	if err := bson.Unmarshal(stored, &read); err != nil {
		t.Fatal(err)
	}
	if read.WorkflowName != "wf-stored" || read.Error != "stored error" || read.WorkDir != "/stored" || read.ExecutionContext.LaunchSurface != "stored surface" || read.Status != string(store.RunStatusQueued) {
		t.Fatalf("the driver decodes the stored document as %+v: want every lowercasing spelling read as its field, the long s one not", read)
	}
	merged := bson.Raw(orderedMerge(t, stored, sealed))
	for _, row := range otherSpellings {
		doc := merged
		if row.at != "" {
			doc = merged.Lookup(strings.Split(row.at, ".")...).Document()
		}
		if _, err := doc.LookupErr(row.key); err == nil {
			t.Errorf("the merged document holds %q at %q, another spelling of a known field", row.key, row.at)
		}
	}
	if !bytes.Equal(merged, sealed) {
		t.Errorf("the merged document:\n%s\nwant the sealed bytes:\n%s", merged, bson.Raw(sealed))
	}
	var r store.Run
	if format == store.ExactValueFormat {
		codec, err := store.ExactRecordCodec(store.ExactRun)
		if err != nil {
			t.Fatal(err)
		}
		var longS bson.D
		if err := bson.Unmarshal(sealed, &longS); err != nil {
			t.Fatal(err)
		}
		raw, err := bson.Marshal(append(longS, bson.E{Key: "\u017Ftatus", Value: "stored status"}))
		if err != nil {
			t.Fatal(err)
		}
		var refused store.Run
		if err := codec.DecodeBSON(t.Context(), raw, &refused); err == nil {
			t.Fatal("the exact record codec decodes a record holding the long s spelling of status, want it refused")
		}
		if err := codec.DecodeBSON(t.Context(), merged, &r); err != nil {
			t.Fatalf("decode the merged exact record: %v", err)
		}
	} else if err := bson.Unmarshal(merged, &r); err != nil {
		t.Fatalf("decode the merged legacy record: %v", err)
	}
	if r.WorkflowName != "wf" || r.Error != "" || r.WorkDir != "" || r.Status != store.RunStatusQueued || r.ExecutionContext == nil || r.ExecutionContext.LaunchSurface != "api" {
		t.Fatalf("the merged record decodes workflow_name %q, error %q, work_dir %q, status %q, execution context %+v: want the seal's wf, none, none, queued, launch surface api", r.WorkflowName, r.Error, r.WorkDir, r.Status, r.ExecutionContext)
	}
}
