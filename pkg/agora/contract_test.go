package agora

import (
	"bytes"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"strings"
	"testing"
)

// vector is one case of testdata/relay.json. The files of testdata are copies
// of iterion-cloud/agora's (testdata/README.md).
type vector struct {
	Name     string          `json:"name"`
	Type     string          `json:"type"`
	Document json.RawMessage `json:"document"`
	Text     *string         `json:"text"`
	Base64   []byte          `json:"base64"`
	Verdict  string          `json:"verdict"`
	// ReadsAs is there when the document has more than its reader keeps.
	ReadsAs json.RawMessage `json:"reads_as"`
}

func (v vector) bytes() []byte {
	switch {
	case v.Text != nil:
		return []byte(*v.Text)
	case v.Base64 != nil:
		return v.Base64
	}
	return v.Document
}

func vectors(t *testing.T) []vector {
	t.Helper()
	data, err := os.ReadFile("testdata/relay.json")
	if err != nil {
		t.Fatal(err)
	}
	var out []vector
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func parsed[T any](read func([]byte) (T, error)) func([]byte) error {
	return func(data []byte) error { _, err := read(data); return err }
}

func TestBodiesAgainstTheVectors(t *testing.T) {
	requests := map[string]func([]byte) error{
		"Append": parsed(ParseAppend), "CreateLog": parsed(ParseCreateLog), "Wait": parsed(ParseWait),
		"Grant": parsed(ParseGrant), "Publish": parsed(ParsePublish), "Take": parsed(ParseTake),
	}
	judged := map[string]map[string]int{}
	for _, v := range vectors(t) {
		read, request := requests[v.Type]
		if !request {
			continue
		}
		if judged[v.Type] == nil {
			judged[v.Type] = map[string]int{}
		}
		judged[v.Type][v.Verdict]++
		err := read(v.bytes())
		switch {
		case v.Verdict == "ok" && err != nil:
			t.Errorf("%s: refused: %v", v.Name, err)
		case v.Verdict == "malformed" && !isRefusal(err, CodeMalformed):
			t.Errorf("%s: want malformed, got %v", v.Name, err)
		case v.Verdict != "ok" && v.Verdict != "malformed":
			t.Errorf("%s: the verdict %q is not one this test knows", v.Name, v.Verdict)
		}
	}
	for name := range requests {
		if judged[name]["ok"] == 0 || judged[name]["malformed"] == 0 {
			t.Errorf("the vectors judge %s with %v: both verdicts are needed", name, judged[name])
		}
	}
}

// Every answer of the vectors goes through this package's type and comes out
// as it was: the names, what is left out, and the spelling of the values.
func TestAnswersAgainstTheVectors(t *testing.T) {
	answers := map[string]any{
		"Versions": Versions{}, "Relay": Hello{}, "Log": LogView{}, "Logs": Logs{}, "Appended": Appended{},
		"Page": Page{}, "Ready": Ready{}, "Access": Access{}, "Stock": Stock{}, "Taken": Taken{}, "Refusal": Refusal{},
	}
	seen := map[string]int{}
	for _, v := range vectors(t) {
		model, answer := answers[v.Type]
		if !answer || v.Verdict != "ok" || v.ReadsAs != nil {
			continue
		}
		var want map[string]any
		if err := json.Unmarshal(v.bytes(), &want); err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		into := reflect.New(reflect.TypeOf(model))
		d := json.NewDecoder(bytes.NewReader(v.bytes()))
		d.DisallowUnknownFields()
		if err := d.Decode(into.Interface()); err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		seen[v.Type]++
		out, err := json.Marshal(into.Interface())
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		var got map[string]any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %s\nwant %s", v.Name, out, v.bytes())
		}
	}
	for name := range answers {
		if seen[name] == 0 {
			t.Errorf("no vector judges the answer %s", name)
		}
	}
}

// The table of refusals in the contract's page. The vectors know the codes,
// and not their statuses.
func TestEveryRefusalHasTheStatusOfTheContract(t *testing.T) {
	want := map[Code]int{
		"malformed": 400, "token_refused": 401, "not_enabled": 403, "not_allowed": 403,
		"unknown_log": 404, "unknown_device": 404, "no_key_package": 404,
		"request_reused": 409, "stale_note": 409, "log_closed": 409, "entry_too_large": 413,
		"rate_exceeded": 429, "draining": 503, "volume_exceeded": 507,
	}
	if !maps.Equal(statuses, want) {
		t.Errorf("the statuses are %v, want %v", statuses, want)
	}
	seen := map[Code]bool{}
	for _, v := range vectors(t) {
		if v.Type == "Refusal" && v.Verdict == "ok" {
			var r Refusal
			if err := json.Unmarshal(v.bytes(), &r); err != nil {
				t.Fatalf("%s: %v", v.Name, err)
			}
			seen[r.Code] = true
		}
	}
	for code := range want {
		if !seen[code] {
			t.Errorf("the vectors do not know the code %q", code)
		}
	}
}

func TestIdentifiersHaveTheirExactLength(t *testing.T) {
	for _, c := range []struct {
		id, digest int
		ok         bool
	}{{32, 96, true}, {31, 96, false}, {33, 96, false}, {32, 95, false}, {32, 97, false}} {
		body := fmt.Sprintf(`{"request":%q,"kind":"note","cites":{"number":0,"digest":%q},"payload":"AA=="}`,
			strings.Repeat("a", c.id), strings.Repeat("0", c.digest))
		if _, err := ParseAppend([]byte(body)); (err == nil) != c.ok {
			t.Errorf("an identifier of %d digits and a digest of %d: %v", c.id, c.digest, err)
		}
	}
}

// field appends a field as the digest of a log hashes it.
func field(to, bytes []byte) []byte {
	return append(binary.BigEndian.AppendUint64(to, uint64(len(bytes))), bytes...)
}

func number(to []byte, n uint64) []byte {
	return field(to, binary.BigEndian.AppendUint64(nil, n))
}

// chain computes the digest of a log from what a page shows, as a client does.
func chain(t *testing.T, log string, entries []EntryView) []Position {
	t.Helper()
	at := sha512.Sum384(field(field(nil, []byte("agora.relay/0 log")), []byte(log)))
	out := []Position{{Digest: hex.EncodeToString(at[:])}}
	for _, e := range entries {
		cited, err := hex.DecodeString(e.Cites.Digest)
		if err != nil {
			t.Fatal(err)
		}
		b := field(field(nil, []byte("agora.relay/0 entry")), at[:])
		b = number(number(b, e.Number), *e.Time)
		b = field(field(field(b, []byte(e.Device)), []byte(e.Request)), []byte(e.Kind))
		b = field(field(number(b, e.Cites.Number), cited), e.Payload)
		at = sha512.Sum384(b)
		out = append(out, Position{Number: e.Number, Digest: hex.EncodeToString(at[:])})
	}
	return out
}

func TestTheChainOfTheVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/chain.json")
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Log     string      `json:"log"`
		Origin  string      `json:"origin"`
		Entries []EntryView `json:"entries"`
		Digests []string    `json:"digests"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	got := chain(t, c.Log, c.Entries)
	want := append([]string{c.Origin}, c.Digests...)
	if len(got) != len(want) || len(got) < 2 {
		t.Fatalf("%d digests, want %d", len(got), len(want))
	}
	for i, p := range got {
		if p.Digest != want[i] {
			t.Errorf("the digest at %d is %s, want %s", i, p.Digest, want[i])
		}
	}
}

func TestQueries(t *testing.T) {
	for query, want := range map[string]uint64{"": 0, "after=0": 0, "after=12": 12, "after=9007199254740991": maxNumber} {
		if n, err := ParseAfter(query); err != nil || n != want {
			t.Errorf("%q: %d, %v, want %d", query, n, err, want)
		}
	}
	for _, query := range []string{
		"after=", "after", "after=x", "after=-1", "after=+1", "after=1.0", "after=1e0", "after=0x1", "after=%201",
		"after=9007199254740992", "after=1&after=2", "after=1&", "After=1", "all=true", "&after=1",
	} {
		if _, err := ParseAfter(query); !isRefusal(err, CodeMalformed) {
			t.Errorf("%q: want malformed, got %v", query, err)
		}
	}
	for query, want := range map[string]bool{"": false, "all=true": true} {
		if all, err := ParseAll(query); err != nil || all != want {
			t.Errorf("%q: %v, %v, want %v", query, all, err, want)
		}
	}
	for _, query := range []string{"all", "all=false", "all=TRUE", "all=true&all=true", "after=1"} {
		if _, err := ParseAll(query); !isRefusal(err, CodeMalformed) {
			t.Errorf("%q: want malformed, got %v", query, err)
		}
	}
}

// What encoding/json alone would let through, one by one.
func TestStrictReader(t *testing.T) {
	deep := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	for name, c := range map[string]struct {
		text string
		ok   bool
	}{
		"32 levels":                     {deep(32), true},
		"33 levels":                     {deep(33), false},
		"a pair":                        {`"\ud83d\ude00"`, true},
		"half a pair, high":             {`"\ud83d"`, false},
		"half a pair, high, then text":  {`"\ud83dabcdef"`, false},
		"half a pair, low":              {`"\ude00"`, false},
		"two high halves":               {`"\ud83d\ud83d"`, false},
		"a high half, then no half":     {`"\ud83d\ue000"`, false},
		"an escaped backslash before u": {`"\\ud83d"`, true},
		"a field twice, deep":           {`{"a":[{"b":1,"b":1}]}`, false},
		"a field twice, escaped":        {`{"a":1,"\u0061":1}`, false},
		"two documents":                 {`{} {}`, false},
		"trailing space":                {"{}\n", true},
		"nothing":                       {"", false},
		"a byte order mark":             {"\xef\xbb\xbf{}", false},
		"another encoding":              {"\"\xe9\"", false},
		"minus zero":                    {"-0", false},
		"an exponent":                   {"1e0", false},
		"a fraction":                    {"1.0", false},
		"the largest number":            {"9007199254740991", true},
		"one more":                      {"9007199254740992", false},
	} {
		_, err := parseStrict([]byte(c.text))
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAPayloadHasOneSpelling(t *testing.T) {
	good := base64.StdEncoding.EncodeToString([]byte{0xfb, 0xff})
	for payload, ok := range map[string]bool{
		good: true, "": false, "+/8": false, "-_8=": false, "+/9=": false, "+/8=\\n": false,
	} {
		body := `{"packages":[{"package":"` + payload + `","expires":1,"last_resort":false}]}`
		_, err := ParsePublish([]byte(body))
		if ok != (err == nil) {
			t.Errorf("%q: %v", payload, err)
		}
		var r *Refusal
		if err != nil && !errors.As(err, &r) {
			t.Errorf("%q: %T is not a refusal", payload, err)
		}
	}
}
