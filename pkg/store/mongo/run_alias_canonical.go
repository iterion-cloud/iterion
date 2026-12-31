package mongo

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// runAliasCanonical is what a whole-document save adds for the stored run
// fields its update pipeline reads that the pre-image holds under another
// spelling of their name (bsonFieldAliases): stage, the update's first stage,
// sets the own key of each such field the pre-image holds only under other
// spellings from those keys, read on the server by their exact names, so the
// clauses that read the field by its own name find the value LoadRun read;
// pin, a filter clause, binds the update to the pre-image it was decided on.
// A pre-image holding no such field yields neither, and the update is the one
// it was; one whose such fields all hold their own key yields a pin alone.
type runAliasCanonical struct {
	stage bson.D
	pin   bson.M
}

// apply adds c to a save's update: stage before the pipeline's first stage,
// pin to the filter's $and clauses. It returns the pipeline.
func (c runAliasCanonical) apply(pipeline mongo.Pipeline, filter bson.M) mongo.Pipeline {
	if c.pin != nil {
		and, _ := filter["$and"].(bson.A)
		filter["$and"] = append(and, c.pin)
	}
	if c.stage != nil {
		pipeline = append(mongo.Pipeline{c.stage}, pipeline...)
	}
	return pipeline
}

// canonicalRunAliases decides runAliasCanonical for run id on preimage, the
// stored document the save read, format, the pre-image's value format
// (store.RunValueFormatFromBSON), and reads, the stored fields its pipeline
// reads (pipelineStoredReads).
//
// On a legacy record such a field's value is decided by the keys the driver
// decode LoadRun reads it with takes for it (bsonDecodedField: its own name,
// and a spelling strings.ToLower lowers to it) when the pre-image holds one,
// and by its other spellings otherwise (a long s, which that decode skips).
// The exact record codec refuses every other spelling of a field alike
// (strings.EqualFold), so on an Exact record the own key alone decides when
// the pre-image holds it, and every other spelling otherwise.
//
// The deciding keys must hold one value, a BSON null or "" counted as a value:
// the legacy decode takes the last key it matches, a null as the field's zero
// value, so keys holding different values leave the key order to pick the
// value, and the save refuses rather than pick one. A field whose own key
// holds that value keeps it: its other spellings are dropped, as the merge
// drops them, which repairs an Exact record LoadRun refused for them. A field
// held only under other spellings is set from the deciding ones; a value the
// field does not decode (the legacy decode's registry) refuses the save too,
// so no save writes a field LoadRun cannot read.
//
// The pin holds, for every such field, each deciding key still holding the
// pre-image's value, and its own key still absent when the pre-image held
// none: a writer that changed one of them since the read refuses the update,
// as a version moved since the read does, so the agreement holds on the
// document the update replaces and the stage sets exactly the value the save
// decided on.
func canonicalRunAliases(id string, preimage bson.Raw, format store.ValueFormat, reads []string) (runAliasCanonical, error) {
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
		if len(spellings) == 0 {
			continue
		}
		_, own := values[name]
		var held []string
		switch {
		case format == store.ExactValueFormat && own:
			held = []string{name}
		case format == store.ExactValueFormat:
			held = spellings
		default:
			if own {
				held = append(held, name)
			}
			for _, key := range spellings {
				if decoded, ok := bsonDecodedField(fields, key); ok && decoded == name {
					held = append(held, key)
				}
			}
			if len(held) == 0 {
				held = spellings
			}
		}
		value := values[held[0]][0]
		for _, key := range held {
			for _, stored := range values[key] {
				if !stored.Equal(value) {
					return runAliasCanonical{}, fmt.Errorf("store/mongo: run %s holds field %s under the keys %q, with different values: refusing to pick one", id, name, held)
				}
			}
			pin = append(pin, bson.M{"$eq": bson.A{storedRootField(key), bson.M{"$literal": value}}})
		}
		if own {
			continue
		}
		if err := value.UnmarshalWithRegistry(Registry(), reflect.New(fields[name]).Interface()); err != nil {
			return runAliasCanonical{}, fmt.Errorf("store/mongo: run %s holds field %s under no key of that name and under the keys %q, with a value the field does not decode: %w", id, name, held, err)
		}
		chain := bson.A{storedRootField(name)}
		for _, key := range held {
			chain = append(chain, storedRootField(key))
		}
		set = append(set, bson.E{Key: name, Value: bson.M{"$ifNull": append(chain, "$$REMOVE")}})
		pin = append(pin, bson.M{"$eq": bson.A{bson.M{"$type": storedRootField(name)}, "missing"}})
	}
	var canonical runAliasCanonical
	if len(set) > 0 {
		canonical.stage = bson.D{{Key: "$set", Value: set}}
	}
	if len(pin) > 0 {
		canonical.pin = bson.M{"$expr": bson.M{"$and": pin}}
	}
	return canonical, nil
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
