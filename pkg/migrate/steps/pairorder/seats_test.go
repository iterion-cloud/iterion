package pairorder

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/llmroute"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// bsonName is the document key of a struct field: its bson tag's name, or
// the field name lowercased as the codec spells an untagged one; "-" is
// never stored.
func bsonName(f reflect.StructField) string {
	tag, ok := f.Tag.Lookup("bson")
	if !ok {
		return strings.ToLower(f.Name)
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		return strings.ToLower(f.Name)
	}
	return name
}

// keys are the top-level document keys of a holder, with their fields.
func keys(holder reflect.Type) map[string]reflect.StructField {
	out := map[string]reflect.StructField{}
	for i := range holder.NumField() {
		f := holder.Field(i)
		if !f.IsExported() {
			continue
		}
		if n := bsonName(f); n != "-" {
			out[n] = f
		}
	}
	return out
}

var policyType = reflect.TypeFor[llmroute.Policy]()

// keyType is the type stored at a dotted document path of holder, nil
// when nothing is.
func keyType(holder reflect.Type, path string) reflect.Type {
	t := holder
	for _, k := range strings.Split(path, ".") {
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return nil
		}
		f, ok := keys(t)[k]
		if !ok {
			return nil
		}
		t = f.Type
	}
	return t
}

// policyPaths walks t through its stored fields — pointers, slices, maps
// and nested structs — and returns the document path of every field
// holding a routing policy.
func policyPaths(t reflect.Type, prefix string, seen map[reflect.Type]bool, out *[]string) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || seen[t] || t == reflect.TypeFor[time.Time]() {
		return
	}
	seen[t] = true
	defer delete(seen, t)
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		n := bsonName(f)
		if n == "-" {
			continue
		}
		inline := strings.Contains(f.Tag.Get("bson"), ",inline")
		path := prefix + n
		if inline {
			path = strings.TrimSuffix(prefix, ".")
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array || ft.Kind() == reflect.Map {
			ft = ft.Elem()
		}
		if ft == policyType {
			*out = append(*out, path)
			continue
		}
		next := path + "."
		if inline {
			next = prefix
		}
		policyPaths(f.Type, next, seen, out)
	}
}

// Each seat names, by its bson path, the field of its document type that
// holds the policy, and that is the one stored policy the document holds:
// the write's path is the type's own spelling, and a second policy added
// to a seat's document has no seat yet. A seat's tenant path is a string
// of its document.
func TestEachSeatIsItsDocumentsOnePolicyByItsBsonPath(t *testing.T) {
	if len(seats) != 8 {
		t.Fatalf("%d seats, want the eight", len(seats))
	}
	for _, s := range seats {
		f, ok := s.holder.FieldByName(s.field)
		if top, _, _ := strings.Cut(s.path, "."); !ok || bsonName(f) != top {
			t.Errorf("%s: %s.%s is stored as %q, the seat's path %q starts elsewhere", s.name, s.holder, s.field, bsonName(f), s.path)
		}
		var paths []string
		policyPaths(s.holder, "", map[reflect.Type]bool{}, &paths)
		if !slices.Equal(paths, []string{s.path}) {
			t.Errorf("%s: %s stores a policy at %v, the seat names %q alone", s.name, s.holder, paths, s.path)
		}
		if s.tenant != "" && keyType(s.holder, s.tenant) != reflect.TypeFor[string]() {
			t.Errorf("%s: its tenant path %q is not a string of %s", s.name, s.tenant, s.holder)
		}
	}
}

// Each seat writes what its document carries and fences on what its own
// writers commit against: the version is bumped where the document has
// one and is then the fence, updated_at and updated_by are stamped where
// it has them, and the seal and the reviewed installation are fields of
// the document they are read from.
func TestEachSeatWritesTheStampsItsDocumentCarries(t *testing.T) {
	for _, s := range seats {
		k := keys(s.holder)
		version, hasVersion := k["version"]
		if s.bumpVersion != hasVersion || (hasVersion && version.Type != reflect.TypeFor[int64]()) {
			t.Errorf("%s: bumps its version %v, its document has an int64 version: %v", s.name, s.bumpVersion, hasVersion)
		}
		if hasVersion && s.fence != "version" {
			t.Errorf("%s: its document carries a version and the write fences on %q", s.name, s.fence)
		}
		at, hasAt := k["updated_at"]
		if s.stampUpdatedAt != hasAt || (hasAt && at.Type != reflect.TypeFor[time.Time]()) {
			t.Errorf("%s: stamps updated_at %v, its document has one: %v", s.name, s.stampUpdatedAt, hasAt)
		}
		if _, hasBy := k["updated_by"]; s.stampUpdatedBy != hasBy {
			t.Errorf("%s: stamps updated_by %v, its document has one: %v", s.name, s.stampUpdatedBy, hasBy)
		}
		if s.fence != "" {
			if _, ok := k[s.fence]; !ok {
				t.Errorf("%s: fences on %q, which its document does not carry", s.name, s.fence)
			}
		}
		if s.sealed != "" {
			if f, ok := k[s.sealed]; !ok || f.Type.Kind() != reflect.Bool {
				t.Errorf("%s: sealed by %q, which is not a bool of its document", s.name, s.sealed)
			}
		}
		if s.sealedBy != "" {
			if f, ok := k[s.sealedBy]; s.sealed == "" || !ok || f.Type.Kind() != reflect.String {
				t.Errorf("%s: names who sealed it by %q, which is not a string of its sealed document", s.name, s.sealedBy)
			}
		}
		if s.expected != "" {
			if f, ok := k[s.expected]; !ok || f.Type != reflect.TypeFor[*forge.ProvisionExpectation]() {
				t.Errorf("%s: reads %q as a reviewed installation, which its document does not carry", s.name, s.expected)
			}
		}
	}
	// The routing-policy records commit against updated_at
	// (platformcfg.MongoStore.PutIfUnchanged): it is their fence.
	if s := seats[1]; s.fence != "updated_at" {
		t.Errorf("%s fences on %q, want updated_at", s.name, s.fence)
	}
}

// The reviewed installation the report reads is forge's own, key for key.
func TestTheExpectationIsForgesProvisionExpectation(t *testing.T) {
	ours, theirs := keys(reflect.TypeFor[expectation]()), keys(reflect.TypeFor[forge.ProvisionExpectation]())
	if len(ours) != len(theirs) {
		t.Fatalf("expectation keys %v, forge.ProvisionExpectation keys %v", ours, theirs)
	}
	for n, f := range theirs {
		if o, ok := ours[n]; !ok || o.Type != f.Type {
			t.Errorf("forge.ProvisionExpectation stores %s as %v, the step reads %v", n, f.Type, o.Type)
		}
	}
}

// Each seat opens, on both handles, the collection it names: its read and
// its write reach the documents the report and the guard name.
func TestEachSeatOpensItsCollection(t *testing.T) {
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	db := client.Database("pairorder_names")
	h, err := migrate.ForMongo(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range seats {
		if r, w := s.read(h.Source().Mongo).Name(), s.write(db).Name(); r != s.collection || w != s.collection {
			t.Errorf("%s: reads %s and writes %s, names %s", s.name, r, w, s.collection)
		}
	}
}

// Seats is the seat list, in order, for the seat guard.
func TestSeatsNamesEachHolder(t *testing.T) {
	got := Seats()
	if len(got) != len(seats) {
		t.Fatalf("Seats() = %d seats, want %d", len(got), len(seats))
	}
	for i, s := range seats {
		if g := got[i]; g.PkgPath != s.holder.PkgPath() || g.Type != s.holder.Name() || g.Field != s.field || g.Collection != s.collection || g.Path != s.path {
			t.Errorf("Seats()[%d] = %+v, want %s.%s.%s", i, g, s.holder.PkgPath(), s.holder.Name(), s.field)
		}
	}
}
