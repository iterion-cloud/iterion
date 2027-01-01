package secretguard

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

type opaqueText string

type opaqueTurn struct {
	Content string         `json:"content"`
	Verdict map[string]any `json:"verdict,omitempty"`
	Hidden  string         `json:"-"`
}

// everyPlace is said at each place a payload can hold a text: a value, a key at
// any level and of any kind of map, and what the JSON of a type the walk does not
// know shows, bytes included.
func everyPlace(t *testing.T, said string) map[string]any {
	t.Helper()
	quoted, err := json.Marshal(map[string]string{"note": said})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"a value":           map[string]any{"note": said},
		"a list":            []any{"ok", []string{said}},
		"a key":             map[string]any{said: true},
		"a nested key":      map[string]any{"in": []any{map[string]any{said: true}}},
		"a typed map's key": map[string]int{said: 1},
		"a struct":          opaqueTurn{Content: said},
		"raw JSON":          json.RawMessage(quoted),
		"bytes":             []byte(said),
		"bytes in a struct": struct{ B []byte }{[]byte("a" + said)},
	}
}

// shown is every text a reader of v gets, a line each: the strings and the keys
// of its JSON, and what those that are base64 decode to.
func shown(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var plain any
	if err := json.Unmarshal(raw, &plain); err != nil {
		t.Fatal(err)
	}
	var lines []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			lines = append(lines, t)
			if text, err := base64.StdEncoding.DecodeString(t); err == nil {
				lines = append(lines, string(text))
			}
		case []any:
			for _, item := range t {
				walk(item)
			}
		case map[string]any:
			for k, item := range t {
				walk(k)
				walk(item)
			}
		}
	}
	walk(plain)
	return strings.Join(lines, "\n")
}

// Whatever Go type carries a value into an event payload, the payload a reader
// sees holds no registered secret.
func TestRedactValueReachesEveryShape(t *testing.T) {
	// The quote is escaped in JSON: a search of the encoded text misses it.
	const secret = `hk-live-"9f8e7d6c5b4a3210"-FAKE`
	g := New([]Secret{{Name: "hook_key", Value: secret}}, DefaultConfig())
	said := "rotate " + secret
	quoted, err := json.Marshal(map[string]any{"note": said, "size": json.Number("9007199254740993")})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		v    any
	}{
		{"struct", opaqueTurn{Content: said}},
		{"pointer to a struct", &opaqueTurn{Content: said}},
		{"slice of structs", []opaqueTurn{{Content: "ok"}, {Verdict: map[string]any{"blockers": []any{said}}}}},
		{"typed map", map[string]string{"note": said}},
		{"map of slices", map[string][]string{"notes": {said}}},
		{"named string", opaqueText(said)},
		{"raw JSON", json.RawMessage(quoted)},
		{"bytes", []byte(said)},
		{"nested in a walked shape", map[string]any{"turns": []any{[]opaqueTurn{{Content: said}}}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := g.RedactMap(map[string]any{"v": c.v})["v"]
			b, isBytes := got.([]byte)
			if _, want := c.v.([]byte); isBytes != want {
				t.Errorf("a %T came back as a %T", c.v, got)
			}
			if isBytes {
				got = string(b) // JSON writes bytes as base64, which hides the text this test reads
			}
			text := fmt.Sprintf("%s", got)
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var plain any
			if err := json.Unmarshal(raw, &plain); err != nil {
				t.Fatal(err)
			}
			for _, seen := range []string{text, fmt.Sprint(plain)} {
				if strings.Contains(seen, "9f8e7d6c5b4a3210") {
					t.Errorf("the payload carries the secret: %s", seen)
				}
				if !strings.Contains(seen, PlaceholderForName("hook_key")) {
					t.Errorf("the payload lost the rest of the value: %s", seen)
				}
			}
			if c.name == "raw JSON" && !strings.Contains(string(raw), "9007199254740993") {
				t.Errorf("the redaction rounded a number: %s", raw)
			}
		})
	}
}

// A clean scalar, whatever its kind, and a clean value of a shape payloads use
// come back as they are. Any other clean value comes back as its JSON: a store
// that does not encode with encoding/json would write more of it than was
// searched.
func TestRedactValueOfACleanValue(t *testing.T) {
	g := New([]Secret{{Name: "hook_key", Value: "hk-live-9f8e7d6c5b4a3210-FAKE"}}, DefaultConfig())
	at := time.Date(2026, 6, 23, 12, 0, 0, 0, time.UTC)
	for _, v := range []any{
		nil, true, 3, int64(4), 1.5, float32(2), uint(7), uint64(1 << 63), json.Number("9007199254740993"), opaqueText("ok"),
		"ok", []byte("abc"), []string{"a"}, []any{"a", 1}, []map[string]any{{"a": "b"}}, map[string]any{"a": []any{true}},
	} {
		if got := g.RedactValue(v); !reflect.DeepEqual(got, v) {
			t.Errorf("RedactValue(%T %v) = %T %v, want it unchanged", v, v, got, got)
		}
	}
	for _, v := range []any{math.NaN(), float32(math.Inf(1))} {
		if got := g.RedactValue(v); fmt.Sprintf("%T %v", got, got) != fmt.Sprintf("%T %v", v, v) {
			t.Errorf("RedactValue(%T %v) = %T %v, want it unchanged", v, v, got, got)
		}
	}
	for _, c := range []struct{ v, want any }{
		{at, "2026-06-23T12:00:00Z"},
		{&at, "2026-06-23T12:00:00Z"},
		{(*time.Time)(nil), nil},
		{json.RawMessage(`{"a":1,"a":2.50}`), map[string]any{"a": json.Number("2.50")}},
		{opaqueTurn{Content: "ok", Hidden: "not in its JSON"}, map[string]any{"content": "ok"}},
		{[]opaqueTurn{{Content: "ok"}}, []any{map[string]any{"content": "ok"}}},
		{map[string]string{"a": "b"}, map[string]any{"a": "b"}},
		{map[string][]byte{"a": []byte("abc")}, map[string]any{"a": "YWJj"}},
	} {
		if got := g.RedactValue(c.v); !reflect.DeepEqual(got, c.want) {
			t.Errorf("RedactValue(%T %v) = %#v, want %#v", c.v, c.v, got, c.want)
		}
	}
}

// What a store writes of a redacted value holds no secret, where its encoder is
// not encoding/json: a field JSON skips, a value JSON overwrites, bytes at
// whatever offset the secret starts.
func TestRedactValueLeavesNoSecretItsJSONHides(t *testing.T) {
	const secret = "hk-live-9f8e7d6c5b4a3210-FAKE"
	g := New([]Secret{{Name: "hook_key", Value: secret}}, DefaultConfig())
	for _, v := range []any{
		opaqueTurn{Content: "ok", Hidden: secret},
		&opaqueTurn{Content: "ok", Hidden: secret},
		[]opaqueTurn{{Content: "ok", Hidden: secret}},
		json.RawMessage(`{"key":"` + secret + `","key":"ok"}`),
	} {
		got := g.RedactMap(map[string]any{"v": v})
		if shown := fmt.Sprintf("%s %+v", got["v"], got["v"]); strings.Contains(shown, "9f8e7d6c5b4a3210") {
			t.Errorf("a %T still carries the secret: %s", v, shown)
		}
	}
	for _, before := range []string{"", "a", "ab", "abc", "é"} {
		blob := []byte(before + secret + " tail")
		for _, v := range []any{struct{ Blob []byte }{blob}, map[string][]byte{"Blob": blob}, []any{[][]byte{blob}}} {
			if got := shown(t, g.RedactValue(v)); strings.Contains(got, "9f8e7d6c5b4a3210") || !strings.Contains(got, before+PlaceholderForName("hook_key")+" tail") {
				t.Errorf("%d bytes before the secret, a %T shows %q, want the placeholder in its place", len(before), v, got)
			}
		}
	}
}

// A known secret is redacted in a map key as in a value, at every level and
// whatever the map's type. Where that makes two keys one, the one that sorts
// last as given holds the value.
func TestRedactValueHidesAKnownSecretInAKey(t *testing.T) {
	const secret = "hk-live-9f8e7d6c5b4a3210-FAKE"
	g := New([]Secret{{Name: "hook_key", Value: secret}}, DefaultConfig())
	ph := PlaceholderForName("hook_key")
	in := map[string]any{
		secret:   "top",
		"nested": map[string]any{"for " + secret: 1, "list": []any{map[string]any{secret: true}}},
		"maps":   []map[string]any{{secret: "in a list"}},
		"typed":  map[string]int{secret: 2},
	}
	want := map[string]any{
		ph:       "top",
		"nested": map[string]any{"for " + ph: 1, "list": []any{map[string]any{ph: true}}},
		"maps":   []map[string]any{{ph: "in a list"}},
		"typed":  map[string]any{ph: json.Number("2")},
	}
	if got := g.RedactMap(in); !reflect.DeepEqual(got, want) {
		t.Errorf("RedactMap = %#v, want %#v", got, want)
	}
	if _, untouched := in[secret]; !untouched {
		t.Error("the input map was changed")
	}
	if ph >= secret {
		t.Fatalf("scenario broken: %q sorts after the secret", ph)
	}
	for range 50 {
		got := g.RedactMap(map[string]any{secret: "sorts last", ph: "sorts first"})
		if want := map[string]any{ph: "sorts last"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("two keys that become one: RedactMap = %#v, want %#v", got, want)
		}
	}
}

// A token no one registered is hidden in a text of any type.
func TestRedactValueSearchesEveryTextForTokens(t *testing.T) {
	const token = "AKIAIOSFODNN7EXAMPLQ"
	g := New(nil, DefaultConfig())
	for _, v := range []any{token, opaqueText(token), []opaqueText{token}, opaqueTurn{Content: token}, map[string]string{"k": token}, [][]byte{[]byte(token)}} {
		raw, err := json.Marshal(g.RedactValue(v))
		if err != nil {
			t.Fatal(err)
		}
		if shown := string(raw); strings.Contains(shown, token) || strings.Contains(shown, base64.StdEncoding.EncodeToString([]byte(token))) {
			t.Errorf("RedactValue(%T) = %s, want the token hidden", v, shown)
		}
	}
}

// A placeholder of a registered secret stays whole wherever a payload holds it,
// though the name in it holds the value of another: a payload read again is the
// same. That value is hidden beside it.
func TestAPayloadKeepsAPlaceholderWhole(t *testing.T) {
	g := New([]Secret{{Name: "env", Value: "staging"}, {Name: "staging_token", Value: "tok-9f2c71aa"}}, DefaultConfig())
	ph, env := PlaceholderForName("staging_token"), PlaceholderForName("env")
	for _, token := range []string{ph, redactOnlyPlaceholder(ph)} {
		for place, v := range everyPlace(t, token+" on staging") {
			red := g.RedactValue(v)
			if got := shown(t, red); !strings.Contains(got, token+" on "+env) {
				t.Errorf("%s: the payload shows %q, want %s whole", place, got, token)
			}
			if again := g.RedactValue(red); !reflect.DeepEqual(again, red) {
				t.Errorf("%s: read again, %#v is %#v", place, red, again)
			}
		}
	}
}

// The value of an ambient variable is hidden in what a run records, at every
// place. Where the run holds that value too, the placeholder is the run's,
// whichever was registered first. The copy a model reads keeps an ambient value.
func TestAPayloadHidesAnAmbientValueFromTheRecordOnly(t *testing.T) {
	const value = "tok-9f2c71aa"
	ambient := Secret{Name: "env_GH_TOKEN", Value: value, RedactOnly: true, Ambient: true}
	minted := Secret{Name: "publish", Value: value, RedactOnly: true, EnvOnly: true}
	for name, c := range map[string]struct {
		secrets []Secret
		ph      string
	}{
		"ambient only":               {[]Secret{ambient}, PlaceholderForName("env_GH_TOKEN")},
		"held, registered after it":  {[]Secret{ambient, minted}, PlaceholderForName("publish")},
		"held, registered before it": {[]Secret{minted, ambient}, PlaceholderForName("publish")},
	} {
		for place, v := range everyPlace(t, "use "+value) {
			if got := shown(t, New(c.secrets, DefaultConfig()).RedactValue(v)); strings.Contains(got, value) || !strings.Contains(got, "use "+c.ph) {
				t.Errorf("%s, %s: the record shows %q, want %s", name, place, got, c.ph)
			}
		}
	}
	g := New([]Secret{ambient, {Name: "db", Value: "db-5b7d19ee"}}, DefaultConfig())
	for place, v := range everyPlace(t, "use "+value) {
		if got := shown(t, g.DefuseAllValue(v)); !strings.Contains(got, "use "+value) {
			t.Errorf("%s: the model reads %q, want the ambient value", place, got)
		}
	}
}

// A secret that is not UTF-8 is hidden at every place, held as its bytes or as
// the text a record holds of them. A request that carries either is refused. An
// ambient one stays in the text a model reads, but for a value of the run that
// reads the same there.
func TestAPayloadHidesASecretThatIsNotUTF8(t *testing.T) {
	const value, twin = "tok-\xff\xfe-9f8e7d6c5b4a", "tok-\xfd\xfc-9f8e7d6c5b4a"
	raw := Secret{Name: "raw", Value: value, Hosts: []string{"api.example"}}
	g := New([]Secret{raw}, DefaultConfig())
	for _, said := range []string{value, valuecodec.ValidText(value)} {
		for place, v := range everyPlace(t, "use "+said) {
			if got := shown(t, g.RedactValue(v)); strings.Contains(got, "9f8e7d6c5b4a") || !strings.Contains(got, "use "+PlaceholderForName("raw")) {
				t.Errorf("%s: the record shows %q for %q", place, got, said)
			}
		}
		if !g.ExfiltratesTo("k="+said, "model.example") || g.ExfiltratesTo("k="+said, "api.example") {
			t.Errorf("a request that carries %q leaves for a host its secret does not name", said)
		}
	}
	ambient := Secret{Name: "env_RAW", Value: value, RedactOnly: true, Ambient: true}
	minted := Secret{Name: "publish", Value: twin, RedactOnly: true, EnvOnly: true}
	text := "use " + valuecodec.ValidText(value)
	if got := New([]Secret{ambient}, DefaultConfig()).RedactForModel(text); got != text {
		t.Errorf("the model reads an ambient value as %q", got)
	}
	for _, secrets := range [][]Secret{{ambient, minted}, {minted, ambient}} {
		if got := New(secrets, DefaultConfig()).RedactForModel(text); got != "use "+PlaceholderForName("publish") {
			t.Errorf("%s first: the model reads %q, want the run's value hidden", secrets[0].Name, got)
		}
	}
}

// Only the known values are searched in a key: an id that looks like a token
// stays itself, or nothing finds the value under it again.
func TestRedactValueKeepsAnIDUsedAsAKey(t *testing.T) {
	const id = "AKIAIOSFODNN7EXAMPLQ"
	g := New([]Secret{{Name: "hook_key", Value: "hk-live-9f8e7d6c5b4a3210-FAKE"}}, DefaultConfig())
	if g.Redact(id) == id {
		t.Fatalf("scenario broken: the heuristic pass does not take %s for a token", id)
	}
	if got := g.RedactMap(map[string]any{id: "v"}); got[id] != "v" {
		t.Errorf("RedactMap = %v, want the id kept as the key", got)
	}
}

// With nothing to search for (the kill switch, or neither a registered secret
// nor the heuristic pass) a value goes through untouched, one JSON cannot
// encode included.
func TestRedactValueIsIdleWithNothingToSearch(t *testing.T) {
	const secret = "hk-live-9f8e7d6c5b4a3210-FAKE"
	off := DefaultConfig()
	off.RedactKnown, off.Heuristic = false, false
	bare := DefaultConfig()
	bare.Heuristic = false
	for name, g := range map[string]*Guard{
		"both passes off":              New([]Secret{{Name: "hook_key", Value: secret}}, off),
		"no secret, no heuristic pass": New(nil, bare),
		"no guard":                     nil,
	} {
		t.Run(name, func(t *testing.T) {
			in := map[string]any{
				secret: secret, "rates": map[string]float64{"r": math.Inf(1)}, "turn": opaqueTurn{Content: secret, Hidden: secret},
				"raw": json.RawMessage(`{"a":1,"a":2}`), "list": []any{map[string]any{"at": time.Unix(0, 0)}},
			}
			if got := g.RedactMap(in); !reflect.DeepEqual(got, in) {
				t.Errorf("RedactMap = %#v, want %#v", got, in)
			}
			if got := g.RedactValue(in); !reflect.DeepEqual(got, any(in)) {
				t.Errorf("RedactValue = %#v, want %#v", got, in)
			}
		})
	}
}

// A value JSON cannot encode, or whose JSON nests deeper than its reader goes,
// is never shown: its text cannot be searched.
func TestRedactValueHidesWhatItCannotSearch(t *testing.T) {
	const secret = "hk-live-9f8e7d6c5b4a3210-FAKE"
	g := New([]Secret{{Name: "hook_key", Value: secret}}, DefaultConfig())
	type mixed struct {
		Rate float64
		Note string
	}
	type nested struct {
		In   *nested
		Note string
	}
	deep := nested{Note: secret}
	for range 10001 {
		in := deep
		deep = nested{In: &in}
	}
	for _, v := range []any{mixed{Rate: math.Inf(1), Note: secret}, deep} {
		if got, want := g.RedactValue(v), fmt.Sprintf("[unredactable %T]", v); got != want {
			t.Errorf("RedactValue of a %T it cannot search = %.200v, want %s", v, got, want)
		}
	}
}

// A key a workflow addresses by name keeps it: events are read back by name.
// Every other key is searched as a text is, and a value no word could be is
// hidden in a name too.
func TestAFieldNameKeepsItselfUnlessTheValueIsDistinctive(t *testing.T) {
	for _, c := range []struct {
		name, value, key string
		hidden           bool
	}{
		{"a word in a field name", "shopfront", "shopfront_version", false},
		{"a word that is the field name", "shopfront", "shopfront", false},
		{"a word in a key that is no field name", "shopfront", "shopfront-ui", true},
		{"a word in a sentence", "shopfront", "the shopfront door", true},
		{"a key that starts with a digit", "shopfront", "1shopfront", true},
		{"11 characters with a digit", "abcdefghij1", "abcdefghij1_url", false},
		{"12 characters with a digit", "abcdefghijk1", "abcdefghijk1_url", true},
		{"12 characters with a digit, the rest a line end", "abcdefghij1\n", "abcdefghij1_url", false},
		{"23 letters", "abcdefghijklmnopqrstuvw", "abcdefghijklmnopqrstuvw_url", false},
		{"24 letters", "abcdefghijklmnopqrstuvwx", "abcdefghijklmnopqrstuvwx_url", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := New([]Secret{{Name: "other", Value: "tok-9f2c71aa-5b7d19ee"}, {Name: "s", Value: c.value}}, DefaultConfig())
			red := g.RedactMap(map[string]any{"in": map[string]any{c.key: "1.4.2"}})["in"].(map[string]any)
			_, kept := red[c.key]
			if kept == c.hidden || len(red) != 1 {
				t.Errorf("the key %q reads %v, want hidden=%v", c.key, red, c.hidden)
			}
			if got := g.Redact(c.key); strings.Contains(got, strings.TrimSpace(c.value)) {
				t.Errorf("the same text as a value reads %q: the rule is for names alone", got)
			}
		})
	}
}

type maskedText string

func (maskedText) MarshalJSON() ([]byte, error) { return []byte(`"masked"`), nil }

type spelledNumber int

func (spelledNumber) MarshalText() ([]byte, error) {
	return []byte("hk-live-9f8e7d6c5b4a3210-FAKE"), nil
}

// A value with its own codec is what that codec writes, whatever its kind: a
// store may write the value itself.
func TestRedactValueReadsAValueThroughItsOwnCodec(t *testing.T) {
	g := New([]Secret{{Name: "hook_key", Value: "hk-live-9f8e7d6c5b4a3210-FAKE"}}, DefaultConfig())
	if got := g.RedactValue(maskedText("hk-live-9f8e7d6c5b4a3210-FAKE")); got != "masked" {
		t.Errorf("a named string with a codec reads %#v, want what the codec writes", got)
	}
	if got := g.RedactValue(spelledNumber(7)); got != PlaceholderForName("hook_key") {
		t.Errorf("a number that spells a secret reads %#v, want its placeholder", got)
	}
}

// A secret that is not UTF-8 is searched in the text a record holds of it from
// five characters that text shows: fewer would match unrelated text.
func TestTheRecordedFormOfASecretNeedsFiveCharacters(t *testing.T) {
	if got := recordedForms("ab\xffcd"); got != nil {
		t.Errorf("four characters shown: %q, want no form", got)
	}
	if got := recordedForms("ab\xffcde"); len(got) == 0 || got[0] != "ab\uFFFDcde" {
		t.Errorf("five characters shown: %q, want the text a record holds", got)
	}
}
