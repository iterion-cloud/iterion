package mongo

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// runAliasCanonical is what a whole-document save adds for the stored run
// fields its update pipeline reads that the pre-image holds only under
// another spelling of their name (bsonFieldAliases): stage, the update's first
// stage, sets each such field's own key from those keys, read on the server by
// their exact names, so the clauses that read the field by its own name find
// the value LoadRun read; pin, a filter clause, binds that stage to the
// pre-image it was decided on. A pre-image holding no such field yields
// neither, and the update is the one it was.
type runAliasCanonical struct {
	stage bson.D
	pin   bson.M
}

// canonicalRunAliases decides runAliasCanonical for run id on preimage, the
// stored document the save read, and reads, the stored fields its pipeline
// reads (pipelineStoredReads). A field whose own key the pre-image holds keeps
// that key's value: its other spellings are dropped, as the merge drops them.
// A field held only under other spellings is set from them when they hold one
// value; spellings holding different values refuse the save, as does a value
// the field does not decode (the legacy decode's registry): no key order
// decides which one the field holds, and no save writes a field LoadRun
// cannot read.
//
// The pin holds, for every such field, its own key still absent and each of
// its spellings still holding the pre-image's value: a writer that changed one
// of them since the read refuses the update, as a version moved since the read
// does, and the stage sets exactly the value the save decided on.
func canonicalRunAliases(id string, preimage bson.Raw, reads []string) (runAliasCanonical, error) {
	elements, err := preimage.Elements()
	if err != nil {
		return runAliasCanonical{}, fmt.Errorf("store/mongo: read the keys of run %s: %w", id, err)
	}
	values := make(map[string][]bson.RawValue, len(elements))
	keys := make([]string, 0, len(elements))
	for _, element := range elements {
		key := element.Key()
		if _, seen := values[key]; !seen {
			keys = append(keys, key)
		}
		values[key] = append(values[key], element.Value())
	}
	fields := bsonStructFields(reflect.TypeFor[store.Run]())
	aliases := bsonFieldAliases(fields, keys)
	var set bson.D
	var pin bson.A
	for _, name := range reads {
		spellings := aliases[name]
		if _, own := values[name]; own || len(spellings) == 0 {
			continue
		}
		value := values[spellings[0]][0]
		for _, key := range spellings {
			for _, held := range values[key] {
				if !held.Equal(value) {
					return runAliasCanonical{}, fmt.Errorf("store/mongo: run %s holds field %s under no key of that name and under the keys %q, with different values: refusing to pick one", id, name, spellings)
				}
			}
		}
		if err := value.UnmarshalWithRegistry(Registry(), reflect.New(fields[name]).Interface()); err != nil {
			return runAliasCanonical{}, fmt.Errorf("store/mongo: run %s holds field %s under no key of that name and under the keys %q, with a value the field does not decode: %w", id, name, spellings, err)
		}
		chain := bson.A{storedRootField(name)}
		for _, key := range spellings {
			chain = append(chain, storedRootField(key))
			pin = append(pin, bson.M{"$eq": bson.A{storedRootField(key), bson.M{"$literal": value}}})
		}
		set = append(set, bson.E{Key: name, Value: bson.M{"$ifNull": append(chain, "$$REMOVE")}})
		pin = append(pin, bson.M{"$eq": bson.A{bson.M{"$type": storedRootField(name)}, "missing"}})
	}
	if len(set) == 0 {
		return runAliasCanonical{}, nil
	}
	return runAliasCanonical{
		stage: bson.D{{Key: "$set", Value: set}},
		pin:   bson.M{"$expr": bson.M{"$and": pin}},
	}, nil
}

// storedRootField is the value of the stored document's root key, named
// exactly: a key holding '$' or '.' is read as that key, never as a field path
// or a variable. A key the document does not hold reads missing.
func storedRootField(key string) bson.M {
	return bson.M{"$getField": bson.M{"field": bson.M{"$literal": key}, "input": "$$ROOT"}}
}

// pipelineStoredReads lists, sorted, the root of every field path stage
// reads: a string value "$name" or "$name.sub" outside a $literal ("$$" opens a
// variable). Applied to a save's replacement stage, they are the stored fields
// the save decides on.
func pipelineStoredReads(stage any) []string {
	reads := map[string]bool{}
	addStoredReads(stage, reads)
	return slices.Sorted(maps.Keys(reads))
}

func addStoredReads(expr any, reads map[string]bool) {
	switch expr := expr.(type) {
	case bson.D:
		for _, element := range expr {
			if element.Key != "$literal" {
				addStoredReads(element.Value, reads)
			}
		}
	case bson.M:
		for key, value := range expr {
			if key != "$literal" {
				addStoredReads(value, reads)
			}
		}
	case map[string]any:
		addStoredReads(bson.M(expr), reads)
	case bson.A:
		for _, value := range expr {
			addStoredReads(value, reads)
		}
	case []any:
		addStoredReads(bson.A(expr), reads)
	default:
		value := reflect.ValueOf(expr)
		if value.Kind() != reflect.String {
			return
		}
		path := value.String()
		if strings.HasPrefix(path, "$") && !strings.HasPrefix(path, "$$") {
			root, _, _ := strings.Cut(path[1:], ".")
			reads[root] = true
		}
	}
}
