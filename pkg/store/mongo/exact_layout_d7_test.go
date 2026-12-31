package mongo

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// The Mongo half of ADR-181 D7's frozen layout appendix
// (storetest.ExactLayoutAppendix): the collections each domain lives in
// under protocol 0 and protocol 1, the keys a protocol-1 row carries, the
// unique and TTL indexes EnsureSchema creates and the run-files scratch
// roots. A change to any of them changes the appendix, in review.

func exactLayoutMongoCells(t *testing.T) map[string]map[string]string {
	t.Helper()
	return storetest.ExactLayoutCells(t, filepath.Join("..", "testdata", "exact-layout-d7.tsv"))
}

// exactLayoutMongoDomains are the domains whose documents live in Mongo
// collections: the historical collection, then the incarnation one.
var exactLayoutMongoDomains = []struct {
	domain     string
	historical string
	incarnated string
}{
	{"run document", colRuns, colRuns},
	{"events", colEvents, colIncarnationEvents},
	{"logs", colRunLogs, colIncarnationLogs},
	{"seq", colRunSeq, colIncarnationSeq},
	{"plans", colRunPlans, colIncarnationPlans},
	{"notes", colRunNotes, colIncarnationNotes},
	{"inbox", colUserMessages, colIncarnationUserMessages},
}

// TestExactLayoutAppendixMongoCollections holds the collection names to the
// appendix's cloud columns.
func TestExactLayoutAppendixMongoCollections(t *testing.T) {
	t.Parallel()
	cells := exactLayoutMongoCells(t)
	for _, d := range exactLayoutMongoDomains {
		if got := cells[d.domain]["cloud protocol 0"]; got != d.historical {
			t.Errorf("%s, cloud protocol 0: the appendix says %q, the store writes %q", d.domain, got, d.historical)
		}
		if got := cells[d.domain]["cloud protocol 1"]; got != d.incarnated {
			t.Errorf("%s, cloud protocol 1: the appendix says %q, the store writes %q", d.domain, got, d.incarnated)
		}
	}
}

// exactLayoutRowKeys renders the keys a stream namespace stamps on a row,
// sorted: the historical row carries its run, the incarnation row its data
// namespace, run and tenant.
func exactLayoutRowKeys(n streamDataNamespace) string {
	doc := bson.M{}
	n.stamp(doc)
	keys := make([]string, 0, len(doc))
	for k := range doc {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return strings.Join(keys, ", ")
}

// exactLayoutIDKeys renders a compound _id as the appendix spells it.
func exactLayoutIDKeys(d bson.D) string {
	keys := make([]string, len(d))
	for i, e := range d {
		keys[i] = e.Key
	}
	return "_id (" + strings.Join(keys, ", ") + ")"
}

// exactLayoutStructIDKeys renders a compound _id struct by its BSON names.
func exactLayoutStructIDKeys(v any, withNamespace bool) string {
	typ := reflect.TypeOf(v)
	var keys []string
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("bson"), ",")
		if name == "namespace" && !withNamespace {
			continue
		}
		keys = append(keys, name)
	}
	return "_id (" + strings.Join(keys, ", ") + ")"
}

// exactLayoutIndexes reads the unique and TTL indexes of a collection,
// rendered as the appendix spells them.
func exactLayoutIndexes(t *testing.T, ctx context.Context, s *Store, collection string) (unique, ttl []string) {
	t.Helper()
	specs, err := s.db.Collection(collection).Indexes().ListSpecifications(ctx)
	if err != nil {
		t.Fatalf("list the indexes of %s: %v", collection, err)
	}
	for _, spec := range specs {
		var keys bson.D
		if err := bson.Unmarshal(spec.KeysDocument, &keys); err != nil {
			t.Fatal(err)
		}
		names := make([]string, len(keys))
		for i, k := range keys {
			names[i] = k.Key
		}
		switch {
		case spec.Unique != nil && *spec.Unique:
			unique = append(unique, spec.Name+" ("+strings.Join(names, ", ")+")")
		case spec.ExpireAfterSeconds != nil:
			ttl = append(ttl, spec.Name+" on "+strings.Join(names, ", "))
		}
	}
	slices.Sort(unique)
	slices.Sort(ttl)
	return unique, ttl
}

// TestExactLayoutAppendixMongoIndexes reads the indexes EnsureSchema creates,
// with a retention set, and holds each stream domain's key and TTL cells to
// them and to the keys its rows and counters carry. The run document, the
// counters and the inbox carry no TTL index, as their rows say.
func TestExactLayoutAppendixMongoIndexes(t *testing.T) {
	t.Parallel()
	uri := os.Getenv("ITERION_TEST_MONGO_URI")
	if uri == "" {
		storetest.MissingInfrastructure(t, "ITERION_TEST_MONGO_URI")
	}
	ctx := store.WithIdentity(t.Context(), "layout-tenant", "tester")
	s, err := New(ctx, Config{URI: uri, Database: "exact_layout_" + bsonNonce(t), Blob: newInMemoryBlob(), RunFilesScratchDir: filepath.Join(t.TempDir(), "runfiles"), EventsTTLDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.db.Drop(c)
		_ = s.Close(c)
	})
	cells := exactLayoutMongoCells(t)
	historical := streamDataNamespace{runID: "r"}
	incarnated := streamDataNamespace{runID: "r", namespace: "n", tenant: "t"}
	for _, d := range []struct{ domain, historical, incarnated string }{
		{"events", colEvents, colIncarnationEvents},
		{"logs", colRunLogs, colIncarnationLogs},
		{"plans", colRunPlans, colIncarnationPlans},
		{"notes", colRunNotes, colIncarnationNotes},
	} {
		u0, ttl0 := exactLayoutIndexes(t, ctx, s, d.historical)
		u1, ttl1 := exactLayoutIndexes(t, ctx, s, d.incarnated)
		key := "protocol 0: " + exactLayoutRowKeys(historical) + ", unique " + strings.Join(u0, ", ") +
			"; protocol 1: " + exactLayoutRowKeys(incarnated) + ", unique " + strings.Join(u1, ", ")
		if got := cells[d.domain]["key and unique index"]; got != key {
			t.Errorf("%s, key and unique index:\n  appendix %q\n  store    %q", d.domain, got, key)
		}
		ttl := "none"
		if len(ttl0)+len(ttl1) > 0 {
			ttl = "protocol 0: " + exactLayoutOrNone(ttl0) + "; protocol 1: " + exactLayoutOrNone(ttl1)
		}
		if got := cells[d.domain]["TTL"]; got != ttl {
			t.Errorf("%s, TTL:\n  appendix %q\n  store    %q", d.domain, got, ttl)
		}
	}
	seq := "protocol 0: " + exactLayoutIDKeys(historical.counterKey(ctx)) + "; protocol 1: " + exactLayoutIDKeys(incarnated.counterKey(ctx))
	if got := cells["seq"]["key and unique index"]; got != seq {
		t.Errorf("seq, key and unique index:\n  appendix %q\n  store    %q", got, seq)
	}
	inbox := "protocol 0: " + exactLayoutStructIDKeys(userMessageID{}, false) + "; protocol 1: " + exactLayoutStructIDKeys(userMessageID{}, true)
	if got := cells["inbox"]["key and unique index"]; got != inbox {
		t.Errorf("inbox, key and unique index:\n  appendix %q\n  store    %q", got, inbox)
	}
	for _, d := range []struct{ domain, historical, incarnated string }{
		{"run document", colRuns, colRuns},
		{"seq", colRunSeq, colIncarnationSeq},
		{"inbox", colUserMessages, colIncarnationUserMessages},
	} {
		_, ttl0 := exactLayoutIndexes(t, ctx, s, d.historical)
		_, ttl1 := exactLayoutIndexes(t, ctx, s, d.incarnated)
		if len(ttl0)+len(ttl1) > 0 || cells[d.domain]["TTL"] != "none" {
			t.Errorf("%s, TTL: the appendix says %q, the store indexes %q and %q", d.domain, cells[d.domain]["TTL"], ttl0, ttl1)
		}
	}
}

func exactLayoutOrNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// TestExactLayoutAppendixMongoScratch holds the run-files scratch cells to
// the roots the store derives: the historical root, and the incarnation root
// beside it, never inside the -v2 root a format 2 × protocol 0 run would use.
func TestExactLayoutAppendixMongoScratch(t *testing.T) {
	t.Parallel()
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scratch = filepath.Join(scratch, "scratch")
	s := &Store{runFilesScratch: scratch}
	render := func(p string) string {
		p = strings.Replace(filepath.ToSlash(p), filepath.ToSlash(scratch), "<scratch>", 1)
		p = strings.ReplaceAll(p, "RUNX", "<run>")
		return strings.ReplaceAll(p, "BIRTHX", "<birth>")
	}
	cells := exactLayoutMongoCells(t)
	if got, want := render(s.runFilesScratchDir("RUNX")), cells["scratch"]["cloud protocol 0"]; got != want {
		t.Errorf("scratch, cloud protocol 0: the store derives %q, the appendix says %q", got, want)
	}
	h := store.RunDataHeader{RunID: "RUNX", Format: store.ExactValueFormat, Protocol: store.IncarnationRunData, BirthID: "BIRTHX"}
	b, err := store.CaptureRunDataBinding(h)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := store.WithRunDataBinding(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	root, err := s.runFilesScratchForBinding(ctx, "RUNX", store.ExactValueFormat)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := render(root), cells["scratch"]["cloud protocol 1"]; got != want {
		t.Errorf("scratch, cloud protocol 1: the store derives %q, the appendix says %q", got, want)
	}
	exact, err := s.runFilesScratchDirForFormat("RUNX", store.ExactValueFormat)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := render(exact), "<scratch>-v2/<run>"; got != want || !strings.Contains(cells["scratch"]["archive (L6-16)"], "<scratch>-v2/") {
		t.Errorf("scratch: format 2 × protocol 0 derives %q (want %q), and the appendix's archive cell must name the -v2 root: %q", got, want, cells["scratch"]["archive (L6-16)"])
	}
}

// exactLayoutRunDocumentKey is the run document's key cell: Mongo keys the
// document by its run ID, every birth carries its birth identity, and only
// protocol 1 carries its data protocol.
const exactLayoutRunDocumentKey = "_id run ID, birth_id on every birth; protocol 1 adds data_protocol 1"

// checkMongoRunDocumentKeys holds the run document's key cell to the document
// a birth of protocol wrote in s under id: keyed by its run ID, birth_id on
// every birth, data_protocol 1 on protocol 1 only.
func checkMongoRunDocumentKeys(t *testing.T, ctx context.Context, s *Store, id string, protocol store.RunDataProtocol) {
	t.Helper()
	if got := exactLayoutMongoCells(t)["run document"]["key and unique index"]; got != exactLayoutRunDocumentKey {
		t.Errorf("run document, key and unique index: the D7 appendix says %q, the store keys %q", got, exactLayoutRunDocumentKey)
	}
	raw, err := s.runs.FindOne(ctx, bson.M{"_id": id}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	elements, err := raw.Elements()
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, e := range elements {
		keys[e.Key()] = true
	}
	if !keys["_id"] || raw.Lookup("_id").StringValue() != id {
		t.Errorf("the run document is keyed %v, want its run ID %q", raw.Lookup("_id"), id)
	}
	if !keys["birth_id"] || raw.Lookup("birth_id").StringValue() == "" {
		t.Errorf("a protocol %d run document carries no birth_id: %v", protocol, raw.Lookup("birth_id"))
	}
	if keys["data_protocol"] != (protocol == store.IncarnationRunData) {
		t.Errorf("a protocol %d run document carries data_protocol: %v", protocol, raw.Lookup("data_protocol"))
	}
	header, err := store.RunDataHeaderFromBSON(ctx, raw)
	if err != nil || header.RunID != id || header.Protocol != protocol {
		t.Errorf("the run document's header %+v (%v), want run %q on protocol %d", header, err, id, protocol)
	}
}

// TestExactLayoutAppendixMongoRunDocumentProtocol0 holds the run document's
// key cell to a protocol-0 document, in every build: a legacy birth carries
// its birth identity and no data protocol.
func TestExactLayoutAppendixMongoRunDocumentProtocol0(t *testing.T) {
	t.Parallel()
	s, ctx := valueFormatMongo(t, false)
	if _, err := s.CreateRun(ctx, "layout-run", "wf", nil); err != nil {
		t.Fatal(err)
	}
	checkMongoRunDocumentKeys(t, ctx, s, "layout-run", store.HistoricalRunData)
}
