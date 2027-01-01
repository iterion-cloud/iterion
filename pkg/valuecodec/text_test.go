package valuecodec

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"
)

// jsonReading is v as a reader of its encoding/json text gets it.
func jsonReading(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// brokenText draws a text of up to n pieces, most of which are no whole
// character.
func brokenText(r *rand.Rand, n int) string {
	pieces := []string{"a", "é", "€", "😀", "\ufffd", "\xff", "\xe9", "\xc3", "\xe2\x82", "\xf0\x9f\x98", "\x80", "\xed\xa0\x80", "\xc0\xaf", "\"", "\\", "<"}
	var b strings.Builder
	for range r.IntN(n + 1) {
		b.WriteString(pieces[r.IntN(len(pieces))])
	}
	return b.String()
}

func TestValidTextIsWhatAReaderOfItsJSONGets(t *testing.T) {
	if got := ValidText("caf\xe9 \xff\xff!"); got != "caf\ufffd \ufffd\ufffd!" {
		t.Fatalf("ValidText = %q, want one U+FFFD per byte", got)
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		s := brokenText(r, 8)
		if got, want := ValidText(s), jsonReading(t, s); got != want {
			t.Fatalf("ValidText(%q) = %q, encoding/json reads %q", s, got, want)
		}
	}
}

type textNote string

// Every string and every key of a value reads as encoding/json writes it,
// whatever Go type holds it, the value of two keys that read the same included,
// and the exact codec then encodes it.
func TestValidTextValueIsWhatAReaderOfItsJSONGets(t *testing.T) {
	bad := "caf\xe9"
	for name, v := range map[string]any{
		"string":                   bad,
		"nested":                   map[string]any{"a": []any{map[string]any{"b": bad, "n": 1.5}}, "ok": "yes"},
		"key":                      map[string]any{bad: "v", "ok": 1.0},
		"keys that read the same":  map[string]any{"k\xe8": "second", "k\xe9": "last", "k\xe7": "first"},
		"a key that reads as kept": map[string]any{"k\xff": "last", "k\ufffd": "first"},
		"typed map":                map[string]string{bad: bad, "ok": "yes"},
		"map of a named key":       map[textNote]any{textNote(bad): 1.0},
		"map of slices":            map[string][]string{"l": {"ok", bad}},
		"slice of strings":         map[string]any{"l": []string{"ok", bad}},
		"numbered map":             map[int]string{7: bad, 8: "ok"},
		"slice of maps":            []map[string]any{{"a": "ok"}, {"a": bad}},
		"array":                    [2]string{"ok", bad},
		"named string":             textNote(bad),
		"pointer":                  &bad,
		"pointer in a map":         map[string]any{"p": &bad},
	} {
		t.Run(name, func(t *testing.T) {
			before := fmt.Sprintf("%#v", v)
			got := ValidTextValue(v)
			frame, err := EncodeValue(t.Context(), got)
			if err != nil {
				t.Fatalf("the exact codec refuses the reading %#v: %v", got, err)
			}
			read, err := DecodeValue(t.Context(), frame)
			if err != nil {
				t.Fatal(err)
			}
			if want := jsonReading(t, v); !reflect.DeepEqual(read, want) {
				t.Errorf("ValidTextValue(%#v) = %#v, encoding/json reads %#v", v, read, want)
			}
			if after := fmt.Sprintf("%#v", v); after != before {
				t.Errorf("the value was changed: %s, given %s", after, before)
			}
		})
	}
	r := rand.New(rand.NewPCG(3, 4))
	for range 5000 {
		v := map[string]any{}
		for range r.IntN(6) {
			v[brokenText(r, 2)] = map[string]any{brokenText(r, 2): []any{brokenText(r, 2)}, brokenText(r, 1): 1.0}
		}
		if got, want := ValidTextValue(v), jsonReading(t, v); !reflect.DeepEqual(got, want) {
			t.Fatalf("ValidTextValue(%#v) = %#v, encoding/json reads %#v", v, got, want)
		}
	}
}

// A value that holds only valid text is the value itself, and a clean part of
// another keeps its type: nothing is copied for it.
func TestValidTextValueCopiesNothingThatIsClean(t *testing.T) {
	labels, at := []string{"a", "é"}, time.Now()
	clean := map[string]any{
		"s": "é", "n": json.Number("9007199254740993"), "f": 1.5, "nil": nil, "l": []any{"x", map[string]any{"k": true}},
		"labels": labels, "typed": map[string]int64{"a": 1}, "bytes": []byte("\xff"), "raw": json.RawMessage("\"\xff\""), "at": at,
	}
	if got := ValidTextValue(clean); reflect.ValueOf(got).UnsafePointer() != reflect.ValueOf(clean).UnsafePointer() {
		t.Error("a clean map was copied")
	}
	common := map[string]any{"s": "é", "n": json.Number("1"), "l": []any{"x", map[string]any{"k": true}}}
	if n := testing.AllocsPerRun(100, func() { ValidTextValue(common) }); n != 0 {
		t.Errorf("a clean value costs %v allocations, want none", n)
	}
	clean["bad"] = "\xff"
	got := ValidTextValue(clean).(map[string]any)
	if got["bad"] != "\ufffd" || clean["bad"] != "\xff" {
		t.Errorf("bad = %q in the reading and %q in the value given", got["bad"], clean["bad"])
	}
	for _, key := range []string{"labels", "typed", "bytes", "raw", "at"} {
		if !reflect.DeepEqual(got[key], clean[key]) {
			t.Errorf("%s = %#v, want it as given, %#v", key, got[key], clean[key])
		}
	}
}

// A cycle ends the reading, the codec's to refuse.
func TestValidTextValueLeavesACycleToTheCodec(t *testing.T) {
	loop := map[string]any{"bad": "\xff"}
	loop["one"], loop["two"] = loop, []any{loop}
	got := ValidTextValue(loop)
	if reflect.ValueOf(got).UnsafePointer() != reflect.ValueOf(loop).UnsafePointer() {
		t.Error("a cyclic value was copied")
	}
	if _, err := EncodeValue(t.Context(), got); !errors.Is(err, ErrUnsupportedValue) {
		t.Errorf("EncodeValue of a cycle = %v, want ErrUnsupportedValue", err)
	}
	deep := any("\xff")
	for range 3 * textCycleDepth {
		deep = []any{deep}
	}
	if _, err := EncodeValue(t.Context(), ValidTextValue(deep)); err != nil {
		t.Errorf("a deep value was taken for a cycle: %v", err)
	}
}

// JSON a program printed reads as encoding/json reads it, its numbers kept as
// their lexemes, and a name repeated as given stays refused.
func TestDecodeJSONTextReadsWhatAProgramPrinted(t *testing.T) {
	reading := func(raw string) any {
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, raw := range []string{
		`{"a":"é","n":9007199254740993}`,
		"{\"name\":\"caf\xe9\",\"n\":1.10}",
		"{\"caf\xe9\":[\"\xff\xff\",{\"\xc3\":1}]}",
		"{ \"\xe9\" : 1 , \"\xe8\":2,\n\"\xe7\"\t:3}",
		"{\"\xff\":1,\"\ufffd\":2}",
		"{\"\ufffd\":1,\"\xff\":2,\"a\":{\"\xff\":3}}",
		"\"\xe2\x82\"",
	} {
		got, err := DecodeJSONText(t.Context(), []byte(raw))
		if want := reading(raw); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("DecodeJSONText(%q) = %#v (%v), encoding/json reads %#v", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		`{"a":1,"a":2}`, "{\"a\":1,\"a\":2,\"b\":\"\xff\"}", "{\"a\":\"\xff\",\"n\":{\"b\":1,\"\\u0062\":2}}",
		"{\"\xff\":1,\"\xff\":2}", "{\"\xff\":1,\"\xfe\":2, \"\xff\":3}", "{\"\ufffd\":1,\"\xff\":2,\"\\ufffd\":3}",
		`{"a":"\ud800"}`, "{\"a\":\"\\ud800\xff\"}", "{\"a\":\"\xff\"", "\xff",
	} {
		if got, err := DecodeJSONText(t.Context(), []byte(raw)); got != nil || !errors.Is(err, ErrInvalidJSON) {
			t.Errorf("DecodeJSONText(%q) = %#v (%v), want ErrInvalidJSON", raw, got, err)
		}
	}
}
