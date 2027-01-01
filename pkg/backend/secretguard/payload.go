package secretguard

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

// payloadTexts rewrites the texts of a payload value: text its strings, key the
// keys of its maps. RedactValue and DefuseAllValue are this one walk.
type payloadTexts struct {
	text func(string) string
	key  func(string) string
	// idle says neither changes any text: there is nothing to search for, and a
	// type the walk does not know goes through as it is.
	idle bool
}

// value returns v rewritten. The shapes payloads use (nested maps, []any,
// []map[string]any, []string) keep their type and never alias v's: they are
// copied. Bytes are searched as the text they hold.
func (p payloadTexts) value(v any) any {
	switch t := v.(type) {
	case string:
		return p.text(t)
	case map[string]any:
		return p.object(t)
	case []any:
		out := make([]any, len(t))
		for i, vv := range t {
			out[i] = p.value(vv)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(t))
		for i, vv := range t {
			out[i] = p.object(vv)
		}
		return out
	case []string:
		out := make([]string, len(t))
		for i, vv := range t {
			out[i] = p.text(vv)
		}
		return out
	case []byte:
		text := string(t)
		if rewritten := p.text(text); rewritten != text {
			return []byte(rewritten)
		}
		return v
	case nil, bool, int, int64, float64, json.Number:
		return v
	default:
		return p.opaque(v)
	}
}

// object rewrites a map. Keys are read in sorted order: where two become one
// (a secret beside its own placeholder, a live placeholder beside its
// redact-only form), the one that sorts last holds the value, whatever the
// map's iteration order.
func (p payloadTexts) object(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		out[p.key(k)] = p.value(m[k])
	}
	return out
}

// opaque rewrites a value of a type the walk does not know. A number or a
// boolean of any kind holds no text. A named string is searched as a string,
// and comes back as it is when nothing is found. Any other value (a struct, a
// typed map or slice, a value with its own codec) comes back as its rewritten
// JSON, whether or not anything was found: the store then keeps what was
// searched. The value itself may hold more than its JSON shows, and an encoder
// that is not encoding/json may write it: BSON writes a field tagged json:"-",
// and raw JSON keeps every value of a repeated key. A value JSON cannot encode is
// replaced by a marker naming its type: nothing shows it free of secrets.
func (p payloadTexts) opaque(v any) any {
	if p.idle {
		return v
	}
	rv := reflect.ValueOf(v)
	if !hasCodec(rv.Type()) {
		switch kind := rv.Kind(); {
		case kind <= reflect.Float64:
			return v
		case kind == reflect.String:
			if text := p.text(rv.String()); text != rv.String() {
				return text
			}
			return v
		}
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("[unredactable %T]", v)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var plain any
	if err := dec.Decode(&plain); err != nil {
		return fmt.Sprintf("[unredactable %T]", v)
	}
	p.text = jsonText(p.text)
	return p.value(plain)
}

// jsonText is rewrite for a string of a value's JSON, where encoding/json
// writes bytes as base64: a string that is base64 is searched decoded too, and
// encoded again when that finds something. Whether the encoded text shows a
// secret depends on where in the bytes it starts.
func jsonText(rewrite func(string) string) func(string) string {
	return func(s string) string {
		if raw, err := base64.StdEncoding.DecodeString(s); err == nil {
			if text := rewrite(string(raw)); text != string(raw) {
				return base64.StdEncoding.EncodeToString([]byte(text))
			}
		}
		return rewrite(s)
	}
}

// redactName is the redaction of a map key: the known values it holds become
// their placeholders, and nothing else does, so an id used as a key stays
// itself whatever it looks like.
//
// A field name is left as it is unless the value it holds is distinctive. Events
// are read back by name: a parent takes its sub-bot's output from the child's
// event, and the studio draws a gate's form from the questions of its event. A
// declared secret can be a word (a weak password, an environment's name), and a
// name that holds a word is no leak of it.
func (g *Guard) redactName(k string) string {
	red := g.Unmaterialize(k)
	if red == k || !isFieldName(k) {
		return red
	}
	st := g.load()
	for i, s := range st.secrets {
		if distinctive(s.Value) && slices.ContainsFunc(st.encodings[i], func(enc string) bool { return strings.Contains(k, enc) }) {
			return red
		}
	}
	return k
}

// isFieldName reports whether k is a name a workflow can address: an identifier.
func isFieldName(k string) bool {
	for i, r := range k {
		letter := r == '_' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z'
		if !letter && (i == 0 || r < '0' || '9' < r) {
			return false
		}
	}
	return k != ""
}

// distinctive reports whether a secret value is no word a name could hold: 12
// characters or more with a digit among them, or 24 or more.
func distinctive(value string) bool {
	n := utf8.RuneCountInString(strings.TrimRight(value, "\r\n"))
	return n >= 24 || n >= 12 && strings.ContainsAny(value, "0123456789")
}

// hasCodec reports whether encoding/json writes a value of type t through a
// method of its own.
func hasCodec(t reflect.Type) bool {
	for _, codec := range []reflect.Type{reflect.TypeFor[json.Marshaler](), reflect.TypeFor[interface{ MarshalText() ([]byte, error) }]()} {
		if t.Implements(codec) {
			return true
		}
	}
	return false
}
