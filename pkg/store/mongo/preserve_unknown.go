package mongo

import (
	"bytes"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var bsonFieldTypes sync.Map // reflect.Type -> map[bson field name]reflect.Type

func bsonStructFields(typ reflect.Type) map[string]reflect.Type {
	if fields, ok := bsonFieldTypes.Load(typ); ok {
		return fields.(map[string]reflect.Type)
	}
	fields := make(map[string]reflect.Type, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if field.PkgPath != "" {
			continue
		}
		tag := strings.Split(field.Tag.Get("bson"), ",")
		if tag[0] == "-" {
			continue
		}
		name := tag[0]
		if name == "" {
			name = strings.ToLower(field.Name)
		}
		fields[name] = field.Type
	}
	bsonFieldTypes.Store(typ, fields)
	return fields
}

// bsonKnownKey reports whether a stored key spells a field of fields, a
// struct's bson field names: the name itself; a key whose strings.ToLower is
// one, which the driver's struct codec decodes as that field; or a key
// strings.EqualFold to one, which the exact record codec refuses in a record
// it plans (a noncanonical structural key). Such a key is no unknown field
// to keep: the driver reads it in the field's place, or the exact record
// codec refuses a record holding it.
func bsonKnownKey(fields map[string]reflect.Type, key string) bool {
	if _, decoded := bsonDecodedField(fields, key); decoded {
		return true
	}
	for name := range fields {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

// bsonDecodedField is the field of fields, a struct's bson field names, that
// the driver's struct codec decodes a stored key as: the key itself when it
// is a name, else its strings.ToLower when that is one. A key strings.EqualFold
// to a name and lowering to none (a long s) decodes as no field.
func bsonDecodedField(fields map[string]reflect.Type, key string) (string, bool) {
	if _, known := fields[key]; known {
		return key, true
	}
	lower := strings.ToLower(key)
	if _, known := fields[lower]; known {
		return lower, true
	}
	return "", false
}

// bsonFieldAliases lists, for each field name of fields that stored keys
// spell another way, those keys in key byte order: a key that is no field name
// of fields and spells the name by bsonKnownKey's rule, asked of a schema
// holding that one field. The merge drops such a key (preserveUnknownBSON); a
// write that reads a field's stored value finds it under the same keys, so the
// two decide one set. A key that spells two names is listed under both.
func bsonFieldAliases(fields map[string]reflect.Type, keys []string) map[string][]string {
	aliases := map[string][]string{}
	for _, key := range keys {
		if _, field := fields[key]; field || !bsonKnownKey(fields, key) {
			continue
		}
		for name, typ := range fields {
			if bsonKnownKey(map[string]reflect.Type{name: typ}, key) {
				aliases[name] = append(aliases[name], key)
			}
		}
	}
	for _, keys := range aliases {
		slices.Sort(keys)
	}
	return aliases
}

// bsonDocument is value as a map of its entries: a map as it is, a bson.D
// read into one (the last entry of a repeated key wins).
func bsonDocument(value any) (bson.M, bool) {
	switch value := value.(type) {
	case bson.M:
		return value, true
	case map[string]any:
		return bson.M(value), true // the public store registry's document shape
	case bson.D:
		doc := make(bson.M, len(value))
		for _, element := range value {
			doc[element.Key] = element.Value
		}
		return doc, true
	default:
		return nil, false
	}
}

// runPreimageForMerge is a stored run document, raw, as a whole-document
// write merges it (preserveUnknownBSON): decoded without the public payload
// registry, so a field this binary does not know keeps its BSON type, and
// without what the replacement alone decides. LoadRun's decode reads every
// ASCII case of v and deleted_at as the field the replacement writes
// (runRecordMetadataKey): another spelling is no unknown field to keep, it
// would decide the record's schema version or deletion mark in the
// replacement's place. The codemode scratch bank never goes through a writer
// of the whole document: the write carries the live one itself.
func runPreimageForMerge(raw bson.Raw) (bson.M, error) {
	var stored bson.M
	if err := bson.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	for key := range stored {
		if runRecordMetadataKey(key) || key == codemodeScratchField {
			delete(stored, key)
		}
	}
	return stored, nil
}

// preserveUnknownBSON keeps fields absent from this writer's Go schema.
// Known fields remain authoritative: omission clears an omitempty field,
// dropping a map key deletes that entry, and clearing a subtree deletes its
// extensions too. A previous key that spells a known field another way
// (bsonKnownKey) is that field's, never kept. Maps of arbitrary
// output/inputs are payload, not schemas.
// A replacement document that is a bson.D stays one, in its own key order
// at every depth, the kept unknown keys after its own in key byte order: a
// replacement merged with a previous document holding nothing unknown
// encodes to its own bytes, and every merge of the same two documents to the
// same bytes.
func preserveUnknownBSON(previous, replacement any, typ reflect.Type) (any, error) {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Struct, reflect.Map:
		old, oldOK := bsonDocument(previous)
		if !oldOK {
			return replacement, nil
		}
		if ordered, ok := replacement.(bson.D); ok {
			return preserveUnknownOrdered(old, ordered, typ)
		}
		next, nextOK := bsonDocument(replacement)
		if !nextOK {
			return replacement, nil
		}
		if typ.Kind() == reflect.Struct {
			fields := bsonStructFields(typ)
			for key, value := range old {
				if !bsonKnownKey(fields, key) {
					if _, supplied := next[key]; !supplied {
						next[key] = value
					}
				}
			}
			for key, value := range next {
				fieldType, known := fields[key]
				oldValue, existed := old[key]
				if known && existed {
					merged, err := preserveUnknownBSON(oldValue, value, fieldType)
					if err != nil {
						return nil, fmt.Errorf("field %s: %w", key, err)
					}
					next[key] = merged
				}
			}
		} else {
			for key, value := range next {
				if oldValue, existed := old[key]; existed {
					merged, err := preserveUnknownBSON(oldValue, value, typ.Elem())
					if err != nil {
						return nil, fmt.Errorf("map entry %s: %w", key, err)
					}
					next[key] = merged
				}
			}
		}
		return next, nil
	case reflect.Slice, reflect.Array:
		old, oldOK := previous.(bson.A)
		next, nextOK := replacement.(bson.A)
		if !oldOK || !nextOK {
			return replacement, nil // binary/scalar values are not documents
		}
		elem := typ.Elem()
		for elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		if elem.Kind() != reflect.Struct && elem.Kind() != reflect.Map {
			return replacement, nil
		}
		// Match retained records by their complete known value, not by index:
		// reordering/deleting edges must not move a future edge field onto a
		// different edge. Changed records are replacements; their opaque
		// extension's meaning cannot safely be inferred by this older writer.
		knownOld := make([]any, len(old))
		used := make([]bool, len(old))
		for i, value := range old {
			var err error
			knownOld[i], err = knownBSONValue(value, elem)
			if err != nil {
				return nil, err
			}
		}
		for i, value := range next {
			known, err := knownBSONValue(value, elem)
			if err != nil {
				return nil, err
			}
			// The common rename/save keeps order: avoid a quadratic scan
			// over a long unchanged list just to skip already-used entries.
			match := -1
			if i < len(old) && !used[i] && reflect.DeepEqual(knownOld[i], known) {
				match = i
			}
			for j, candidate := range knownOld {
				if match >= 0 {
					break
				}
				if used[j] || !reflect.DeepEqual(candidate, known) {
					continue
				}
				match = j
			}
			if match >= 0 {
				used[match] = true
				next[i], err = preserveUnknownBSON(old[match], value, elem)
				if err != nil {
					return nil, err
				}
			}
		}
		return next, nil
	}
	return replacement, nil
}

// preserveUnknownOrdered is preserveUnknownBSON of a replacement document
// that is a bson.D, typ a struct or a map: a new bson.D holding next's
// entries in next's order, each known one merged with old's entry of its key,
// then, for a struct, old's keys that spell no field of typ (bsonKnownKey)
// and next does not supply, in key byte order.
func preserveUnknownOrdered(old bson.M, next bson.D, typ reflect.Type) (bson.D, error) {
	var fields map[string]reflect.Type
	if typ.Kind() == reflect.Struct {
		fields = bsonStructFields(typ)
	}
	out := make(bson.D, 0, len(next))
	supplied := make(map[string]bool, len(next))
	for _, element := range next {
		supplied[element.Key] = true
		oldValue, existed := old[element.Key]
		if !existed {
			out = append(out, element)
			continue
		}
		var valueType reflect.Type
		entry := "map entry"
		if fields == nil {
			valueType = typ.Elem()
		} else {
			fieldType, known := fields[element.Key]
			if !known {
				out = append(out, element)
				continue
			}
			valueType, entry = fieldType, "field"
		}
		merged, err := preserveUnknownBSON(oldValue, element.Value, valueType)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", entry, element.Key, err)
		}
		out = append(out, bson.E{Key: element.Key, Value: merged})
	}
	if fields == nil {
		return out, nil
	}
	for _, key := range slices.Sorted(maps.Keys(old)) {
		if !bsonKnownKey(fields, key) && !supplied[key] {
			out = append(out, bson.E{Key: key, Value: old[key]})
		}
	}
	return out, nil
}

// knownBSONValue normalizes a record through this binary's actual codec,
// including omitted/zero fields, before comparing collection identities.
func knownBSONValue(value any, typ reflect.Type) (any, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := bson.Marshal(value)
	if err != nil {
		return nil, err
	}
	known := reflect.New(typ).Interface()
	if err := bson.Unmarshal(raw, known); err != nil {
		return nil, err
	}
	raw, err = bson.Marshal(known)
	if err != nil {
		return nil, err
	}
	decoder := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(raw)))
	decoder.DefaultDocumentM()
	var normalized bson.M
	if err := decoder.Decode(&normalized); err != nil {
		return nil, err
	}
	return normalized, nil
}
