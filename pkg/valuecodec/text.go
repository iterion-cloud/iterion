package valuecodec

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ValidText is s as a reader of its JSON gets it: s itself when it is UTF-8,
// else s with each byte that starts no UTF-8 sequence read as U+FFFD, one per
// byte, as encoding/json writes it. EncodeValue refuses any other text, so a
// producer whose text starts as bytes (what a program printed, an answer given
// on a command line) reads it here on its way into an exact record.
func ValidText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + utf8.UTFMax)
	for _, r := range s {
		b.WriteRune(r)
	}
	return b.String()
}

// ValidTextValue is v with every string and every object key it holds read by
// ValidText. Of keys that read the same, the later in byte order as given
// holds the value: encoding/json writes them in that order, and a reader keeps
// the last. It answers for the values EncodeValue takes: a struct, a value
// with its own codec, bytes and a cycle are left as they are, the codec's to
// encode or refuse.
//
// v is never changed. What holds only valid text is returned as it is, not
// copied; a container that holds other text comes back as the map[string]any
// or []any EncodeValue encodes alike.
func ValidTextValue(v any) any {
	if holdsValidText(v, 0) {
		return v
	}
	var r textReader
	if read, differs := r.value(v); differs && !r.cyclic {
		return read
	}
	return v
}

// textCycleDepth is the depth past which a value may be a cycle.
const textCycleDepth = 1000

// holdsValidText reports whether v's text is valid throughout, without a copy
// of the shapes decoded JSON takes. False may also be a value too deep to say.
func holdsValidText(v any, depth int) bool {
	if depth > textCycleDepth {
		return false
	}
	switch t := v.(type) {
	case nil, bool, int, int64, float64, json.Number:
		return true
	case string:
		return utf8.ValidString(t)
	case map[string]any:
		for key, child := range t {
			if !utf8.ValidString(key) || !holdsValidText(child, depth+1) {
				return false
			}
		}
		return true
	case []any:
		for _, child := range t {
			if !holdsValidText(child, depth+1) {
				return false
			}
		}
		return true
	case []string:
		for _, text := range t {
			if !utf8.ValidString(text) {
				return false
			}
		}
		return true
	}
	var r textReader
	_, differs := r.value(v)
	return !differs
}

// textReader reads one value for ValidTextValue.
type textReader struct {
	depth int
	// active holds the containers of the current path past textCycleDepth.
	active map[valueIdentity]bool
	// cyclic ends the reading: a cycle has no encoding.
	cyclic bool
}

// value returns v read, and whether the reading differs from v: v itself when
// it does not.
func (r *textReader) value(v any) (any, bool) {
	rv := reflect.ValueOf(v)
	if r.cyclic || !rv.IsValid() || rv.Type() == jsonNumberType || hasCustomCodec(rv.Type()) {
		return v, false
	}
	switch rv.Kind() {
	case reflect.String:
		text := ValidText(rv.String())
		return text, text != rv.String()
	case reflect.Pointer, reflect.Map, reflect.Slice:
		r.depth++
		defer func() { r.depth-- }()
		if r.depth > textCycleDepth {
			id := valueIdentity{typ: rv.Type(), ptr: uintptr(rv.UnsafePointer())}
			if rv.Kind() == reflect.Slice {
				id.length = rv.Len()
			}
			if r.active[id] {
				r.cyclic = true
				return v, false
			}
			if r.active == nil {
				r.active = make(map[valueIdentity]bool)
			}
			r.active[id] = true
			defer delete(r.active, id)
		}
	}
	switch rv.Kind() {
	case reflect.Pointer:
		if !rv.IsNil() {
			if read, differs := r.value(rv.Elem().Interface()); differs {
				return read, true
			}
		}
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() <= reflect.Complex128 {
			return v, false // numbers, booleans or bytes: no text
		}
		items, differs := make([]any, rv.Len()), false
		for i := range items {
			read, changed := r.value(rv.Index(i).Interface())
			items[i], differs = read, differs || changed
		}
		if differs {
			return items, true
		}
	case reflect.Map:
		name := mapKeyText(rv.Type().Key())
		if name == nil {
			return v, false
		}
		given, differs := make(map[string]any, rv.Len()), false
		for entry := rv.MapRange(); entry.Next(); {
			key := name(entry.Key())
			read, changed := r.value(entry.Value().Interface())
			given[key], differs = read, differs || changed || !utf8.ValidString(key)
		}
		if differs {
			object := make(map[string]any, len(given))
			for _, key := range slices.Sorted(maps.Keys(given)) {
				object[ValidText(key)] = given[key]
			}
			return object, true
		}
	}
	return v, false
}

// mapKeyText is how EncodeValue names the keys of a map of type t, nil for a
// key it refuses.
func mapKeyText(t reflect.Type) func(reflect.Value) string {
	if hasCustomCodec(t) {
		return nil
	}
	switch t.Kind() {
	case reflect.String:
		return reflect.Value.String
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return func(k reflect.Value) string { return strconv.FormatInt(k.Int(), 10) }
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return func(k reflect.Value) string { return strconv.FormatUint(k.Uint(), 10) }
	}
	return nil
}
