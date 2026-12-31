package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/fakeprovider"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// clawRequest has every field claw's chat wire can write.
const clawRequest = `{"model":"qwen","messages":[` +
	`{"role":"system","content":"You are <b>brief</b>."},` +
	`{"role":"user","content":"hé\n\ud83d\ude00"},` +
	`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{\"path\":\"a.go\"}"}}]},` +
	`{"role":"tool","content":"ok","tool_call_id":"c1"},` +
	`{"role":"assistant"}],` +
	`"tools":[{"type":"function","function":{"name":"read","description":"","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}],` +
	`"tool_choice":{"function":{"name":"read"},"type":"function"},` +
	`"response_format":{"type":"json_schema","json_schema":{"name":"out","strict":false,"schema":{"type":"object"}}},` +
	`"stream":true,"stream_options":{"include_usage":true},"max_tokens":512,"temperature":0.2,"top_p":1,` +
	`"frequency_penalty":0,"presence_penalty":-0.5,"stop":["END"],"reasoning_effort":"high"}`

func parse(t testing.TB, body string) *Request {
	t.Helper()
	r, p := ParseRequest([]byte(body))
	if p != nil {
		t.Fatalf("refused: %v", p)
	}
	return r
}

// chat is a minimal request with more fields, each preceded by a comma.
func chat(more string) string {
	return `{"model":"m","messages":[{"role":"user","content":"hi"}]` + more + `}`
}

// withMessage is a request whose only message is m.
func withMessage(m string) string { return `{"model":"m","messages":[` + m + `]}` }

func TestParseRequestReadsWhatClawSends(t *testing.T) {
	r := parse(t, clawRequest)
	if r.Model != "qwen" || !r.Stream || !r.WantsUsage || r.Images || r.Output != 512 || r.Items != 6 || r.Size != len(clawRequest) {
		t.Fatalf("read %+v", r)
	}
	r = parse(t, withMessage(`{"role":"user","content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}`))
	if !r.Images {
		t.Fatal("the image was not seen")
	}
}

func TestParseRequestAccepts(t *testing.T) {
	for name, body := range map[string]string{
		"spaces around":        " \n" + chat("") + "\r\n\t ",
		"spaces inside":        `{ "model" : "m" , "messages" : [ { "role" : "user" , "content" : [ { "type" : "text" , "text" : "a" } , {"type":"text","text":"b"} ] } ] , "stop" : [ ] }`,
		"null optional fields": chat(`,"max_tokens":null,"n":null,"stream":null,"stream_options":null,"tools":null,"stop":null,"temperature":null`),
		"sampling": chat(`,"top_k":-1,"min_p":0.1,"repetition_penalty":1.1,"seed":-7,"logit_bias":{"50256":-100},"logprobs":true,` +
			`"top_logprobs":5,"parallel_tool_calls":false,"user":"u","store":false,"n":1,"stop":"x","tool_choice":"required"`),
		"a message echoed as vLLM returned it": withMessage(`{"role":"assistant","content":null,"refusal":null,"annotations":null,"audio":null,` +
			`"function_call":null,"tool_calls":[],"reasoning_content":"because","reasoning":null}`),
		"a refusal part":               withMessage(`{"role":"assistant","content":[{"type":"refusal","refusal":"no"}]}`),
		"a key again inside and after": chat(`,"tools":[{"type":"function","function":{"name":"f","parameters":{"b":{"a":1,"b":2},"a":{"c":1}}}}]`),
		"an escaped known key":         `{"\u006dodel":"m","messages":[{"role":"developer","content":"x"}]}`,
		"the same key in two":          withMessage(`{"role":"user","content":"a"},{"role":"user","content":"a"}`),
		"arguments that are no JSON":   withMessage(`{"role":"assistant","tool_calls":[{"id":"","type":"function","index":0,"function":{"name":"f","arguments":"{\"a"}}]}`),
	} {
		if _, p := ParseRequest([]byte(body)); p != nil {
			t.Errorf("%s: %v", name, p)
		}
	}
}

func TestParseRequestRefuses(t *testing.T) {
	part := func(p string) string { return withMessage(`{"role":"user","content":[` + p + `]}`) }
	nested := func(n int) string {
		return chat(`,"tools":[{"type":"function","function":{"name":"f","parameters":{"a":` + strings.Repeat("[", n) + strings.Repeat("]", n) + `}}}]`)
	}
	if _, p := ParseRequest([]byte(nested(maxNesting - 5))); p != nil {
		t.Errorf("the deepest allowed: %v", p)
	}
	many := `"k0":0`
	for i := 1; i < 40; i++ {
		many += fmt.Sprintf(`,"k%d":0`, i)
	}
	schema := func(s string) string {
		return chat(`,"tools":[{"type":"function","function":{"name":"f","parameters":` + s + `}}]`)
	}
	if _, p := ParseRequest([]byte(schema(`{` + many + `}`))); p != nil {
		t.Errorf("many keys: %v", p)
	}
	for _, c := range []struct{ name, body, code, param string }{
		{"empty", ``, "invalid_json", ""},
		{"array", `[]`, "invalid_json", ""},
		{"cut", `{"model":"m"`, "invalid_json", ""},
		{"cut in a string", `{"model":"m`, "invalid_json", ""},
		{"cut in an escape", `{"model":"\u00`, "invalid_json", ""},
		{"two objects", chat("") + `{}`, "invalid_json", ""},
		{"byte order mark", "\ufeff" + chat(""), "invalid_json", ""},
		{"trailing comma", chat(`,`), "invalid_json", ""},
		{"trailing comma in array", chat(`,"stop":["a",]`), "invalid_json", ""},
		{"leading zero", chat(`,"max_tokens":016`), "invalid_json", ""},
		{"NaN", chat(`,"temperature":NaN`), "invalid_json", ""},
		{"number out of range", chat(`,"temperature":1e999`), "invalid_json", ""},
		{"comment", chat(`/**/`), "invalid_json", ""},
		{"control character", withMessage("{\"role\":\"user\",\"content\":\"a\nb\"}"), "invalid_json", ""},
		{"invalid UTF-8", withMessage("{\"role\":\"user\",\"content\":\"\xff\"}"), "invalid_json", ""},
		{"surrogate in UTF-8", withMessage("{\"role\":\"user\",\"content\":\"\xed\xa0\x80\"}"), "invalid_json", ""},
		{"lone high surrogate", withMessage(`{"role":"user","content":"\ud800"}`), "invalid_json", ""},
		{"lone low surrogate", withMessage(`{"role":"user","content":"\udc00"}`), "invalid_json", ""},
		{"two high surrogates", withMessage(`{"role":"user","content":"\ud800\ud800"}`), "invalid_json", ""},
		{"unknown escape", withMessage(`{"role":"user","content":"\x41"}`), "invalid_json", ""},
		{"too deep", nested(maxNesting - 4), "invalid_json", ""},

		{"duplicate cap", chat(`,"max_tokens":1,"max_tokens":9`), "invalid_json", ""},
		{"duplicate cap, escaped", chat(`,"max_tokens":1,"max\u005ftokens":9`), "invalid_json", ""},
		{"duplicate in a message", withMessage(`{"role":"user","content":"a","content":"b"}`), "invalid_json", ""},
		{"duplicate in a schema", schema(`{"a":{"b":[{"c":1,"c":1}]}}`), "invalid_json", ""},
		{"duplicate after an object", schema(`{"a":{"b":1},"a":1}`), "invalid_json", ""},
		{"duplicate among many", schema(`{` + many + `,"k3":0}`), "invalid_json", ""},
		{"late duplicate among many", schema(`{` + many + `,"k39":0}`), "invalid_json", ""},

		{"no model", `{"messages":[{"role":"user"}]}`, "missing_required_parameter", "model"},
		{"null model", `{"model":null,"messages":[{"role":"user"}]}`, "missing_required_parameter", "model"},
		{"empty model", `{"model":"","messages":[{"role":"user"}]}`, "invalid_value", "model"},
		{"long model", `{"model":"` + strings.Repeat("m", 257) + `","messages":[{"role":"user"}]}`, "invalid_value", "model"},
		{"no messages", `{"model":"m"}`, "missing_required_parameter", "messages"},
		{"empty messages", `{"model":"m","messages":[ ]}`, "invalid_value", "messages"},
		{"another case", chat(`,"Max_Tokens":5`), "unsupported_parameter", "Max_Tokens"},
		{"unknown field", chat(`,"é\n":5`), "unsupported_parameter", "unknown"},
		{"named field", chat(`,"maxTokens":5`), "unsupported_parameter", "maxTokens"},
		{"long unknown field", chat(`,"` + strings.Repeat("x", 100) + `":5`), "unsupported_parameter", "unknown"},
		{"unknown null field", chat(`,"best_of":null`), "unsupported_parameter", "best_of"},

		{"cap 1e3", chat(`,"max_tokens":1e3`), "invalid_value", "max_tokens"},
		{"cap 16.0", chat(`,"max_tokens":16.0`), "invalid_value", "max_tokens"},
		{"cap string", chat(`,"max_tokens":"16"`), "invalid_value", "max_tokens"},
		{"cap zero", chat(`,"max_completion_tokens":0`), "invalid_value", "max_completion_tokens"},
		{"cap negative", chat(`,"max_tokens":-1`), "invalid_value", "max_tokens"},
		{"cap huge", chat(`,"max_tokens":18446744073709551617`), "invalid_value", "max_tokens"},
		{"cap above any model", chat(`,"max_tokens":2147483648`), "invalid_value", "max_tokens"},
		{"cap true", chat(`,"max_tokens":true`), "invalid_value", "max_tokens"},
		{"n 2", chat(`,"n":2`), "invalid_value", "n"},
		{"n 1.0", chat(`,"n":1.0`), "invalid_value", "n"},
		{"n string", chat(`,"n":"2"`), "invalid_value", "n"},
		{"stream string", chat(`,"stream":"true"`), "invalid_value", "stream"},
		{"stream 1", chat(`,"stream":1`), "invalid_value", "stream"},
		{"stream option", chat(`,"stream":true,"stream_options":{"continuous_usage_stats":true}`), "unsupported_parameter", "stream_options.continuous_usage_stats"},
		{"bias of a word", chat(`,"logit_bias":{"<":1}`), "invalid_value", "logit_bias"},
		{"stored", chat(`,"store":true`), "invalid_value", "store"},
		{"effort", chat(`,"reasoning_effort":3`), "invalid_value", "reasoning_effort"},
		{"structural tag", chat(`,"response_format":{"type":"structural_tag"}`), "invalid_value", "response_format.type"},
		{"allowed tools", chat(`,"tool_choice":{"type":"allowed_tools"}`), "invalid_value", "tool_choice.type"},
		{"custom tool", chat(`,"tools":[{"type":"web_search"}]`), "invalid_value", "tools[0].type"},
		{"tool without a type", chat(`,"tools":[{"function":{"name":"f"}}]`), "missing_required_parameter", "tools[0].type"},

		{"role", withMessage(`{"role":"function","content":"a"}`), "invalid_value", "messages[0].role"},
		{"no role", withMessage(`{"content":"a"}`), "invalid_value", "messages[0].role"},
		{"message field", withMessage(`{"role":"user","tools":[]}`), "unsupported_parameter", "messages[0].tools"},
		{"reasoning of a user", withMessage(`{"role":"user","reasoning_content":"a"}`), "unsupported_parameter", "messages[0].reasoning_content"},
		{"audio of an assistant", withMessage(`{"role":"assistant","audio":{"id":"a"}}`), "invalid_value", "messages[0].audio"},
		{"content object", withMessage(`{"role":"user","content":{}}`), "invalid_value", "messages[0].content"},
		{"part without a type", part(`{"video_url":{"url":"u"}}`), "invalid_value", "messages[0].content[0].type"},
		{"video part", part(`{"type":"text","text":"a"},{"type":"video_url","video_url":{"url":"u"}}`), "invalid_value", "messages[0].content[1].type"},
		{"audio part", part(`{"type":"input_audio","input_audio":{}}`), "invalid_value", "messages[0].content[0].type"},
		{"embeds part", part(`{"type":"image_embeds","image_embeds":""}`), "invalid_value", "messages[0].content[0].type"},
		{"text part with an image", part(`{"type":"text","text":"a","image_url":{"url":"u"}}`), "unsupported_parameter", "messages[0].content[0].image_url"},
		{"cache write", part(`{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}`), "unsupported_parameter", "messages[0].content[0].cache_control"},
		{"string part", part(`"a"`), "invalid_value", "messages[0].content[0]"},
		{"name of a message", withMessage(`{"role":"user","name":"<","content":"a"}`), "invalid_value", "messages[0].name"},
		{"name of a tool", chat(`,"tools":[{"type":"function","function":{"name":"\u00e9"}}]`), "invalid_value", "tools[0].function.name"},
		{"name of the chosen tool", chat(`,"tool_choice":{"type":"function","function":{"name":"a b"}}`), "invalid_value", "tool_choice.function.name"},
		{"name of a called tool", withMessage(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"&","arguments":"{}"}}]}`), "invalid_value", "messages[0].tool_calls[0].function.name"},
		{"name of an output schema", chat(`,"response_format":{"type":"json_schema","json_schema":{"name":"\\"}}`), "invalid_value", "response_format.json_schema.name"},
		{"a slash in a name", withMessage(`{"role":"user","name":"a/b","content":"a"}`), "invalid_value", "messages[0].name"},
		{"id of a call", withMessage(`{"role":"assistant","tool_calls":[{"id":"'","type":"function","function":{"name":"f","arguments":"{}"}}]}`), "invalid_value", "messages[0].tool_calls[0].id"},
		{"id of a result", withMessage(`{"role":"tool","tool_call_id":"\n","content":"a"}`), "invalid_value", "messages[0].tool_call_id"},
		{"arguments object", withMessage(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":{}}}]}`), "invalid_value", "messages[0].tool_calls[0].function.arguments"},
	} {
		_, p := ParseRequest([]byte(c.body))
		if p == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		if p.Status != 400 || p.Type != "invalid_request_error" || p.Code != c.code || p.Param != c.param {
			t.Errorf("%s: %d %s, code %q param %q (%s), want code %q param %q", c.name, p.Status, p.Type, p.Code, p.Param, p.Message, c.code, c.param)
		}
	}
	fields := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, `"%d":0,`, i)
		}
		return b.String() + `"x\u0031":0`
	}
	if _, p := ParseRequest([]byte(schema(`{` + fields(16_000) + `}`))); p != nil {
		t.Errorf("thousands of names: %v", p)
	}
	if _, p := ParseRequest([]byte(schema(`{` + fields(16_000) + `,"x1":0}`))); p == nil || !strings.Contains(p.Message, "twice") {
		t.Errorf("a name again after thousands: %v", p)
	}
	if _, p := ParseRequest([]byte(schema(`{` + fields(10_000) + `,"a":{` + fields(10_000) + `}}`))); p == nil || !strings.Contains(p.Message, "16384 names") {
		t.Errorf("more names than it takes: %v", p)
	}
	if _, p := ParseRequest([]byte(withMessage(`{"role":"user","name":"aZ09_.:-","content":"a"}`))); p != nil {
		t.Errorf("a name of every mark it takes: %v", p)
	}
	for name, why := range refusedFields {
		_, p := ParseRequest([]byte(chat(`,"` + name + `":1`)))
		if p == nil || p.Param != name || !strings.Contains(p.Message, why) {
			t.Errorf("%s: %v", name, p)
		}
	}
}

func TestProblemsNeverQuoteContent(t *testing.T) {
	const secret = "s3cr3t"
	for _, body := range []string{
		withMessage(`{"role":"` + secret + `"}`),
		withMessage(`{"role":"user","content":[{"type":"` + secret + `"}]}`),
		withMessage(`{"role":"user","content":"` + secret + `\q"}`),
		chat(`,"tools":[{"type":"function","function":{"name":"f","parameters":{"` + secret + `":1,"` + secret + `":1}}}]`),
		chat(`,"max_tokens":"` + secret + `"`),
		chat(`,"tool_choice":"` + secret + `"`),
	} {
		if _, p := ParseRequest([]byte(body)); p == nil || strings.Contains(p.Message+p.Param+p.Code, secret) {
			t.Errorf("%s: %v", body, p)
		}
	}
}

func TestTheSmallerCapHolds(t *testing.T) {
	for _, body := range []string{
		chat(`,"max_tokens":10,"max_completion_tokens":20`), chat(`,"max_tokens":20,"max_completion_tokens":10`),
		chat(`,"max_completion_tokens":20,"max_tokens":10`), chat(`,"max_completion_tokens":10,"max_tokens":20`),
	} {
		if r := parse(t, body); r.Output != 10 {
			t.Errorf("%s: cap %d", body, r.Output)
		}
	}
}

var target = catalog.Target{
	Efforts:  []string{"low", "medium", "high"},
	Upstream: "org/model<1>", Window: 100_000, MaxOutput: 8000, Output: catalog.MaxCompletionTokens,
	Allowance: catalog.Allowance{Base: 100, PerItem: 10},
}

func TestBound(t *testing.T) {
	b, p := parse(t, chat("")).Bound(target)
	if want := (Bound{Input: len(`[{"role":"user","content":"hi"}]`) + 110, Output: 8000, Window: 100_000}); p != nil || b != want {
		t.Fatalf("bound %+v (%v), want %+v", b, p, want)
	}
	// What no model reads would hide what a template adds.
	around := chat(`,"user":"someone","seed":1000000,"temperature":0.123456,"stop":["END"],"stream":true,"reasoning_effort":"high"`)
	if more, p := parse(t, strings.Replace(around, `"m"`, `"a-model-with-a-long-name"`, 1)).Bound(target); p != nil || more != b {
		t.Fatalf("bound %+v (%v) with more around the prompt, %+v without", more, p, b)
	}
	for _, c := range []struct{ name, value string }{{"tool_choice", `"none"`}, {"tools", `[ ]`}, {"response_format", `{"type":"text"}`}} {
		if more, _ := parse(t, chat(`,"`+c.name+`":`+c.value)).Bound(target); more.Input < b.Input+len(c.value) {
			t.Fatalf("bound %+v with %s, %+v without", more, c.name, b)
		}
	}
	if b, p = parse(t, chat(`,"max_tokens":8000`)).Bound(target); p != nil || b.Output != 8000 {
		t.Fatalf("a cap at the maximum: %+v, %v", b, p)
	}
	if _, p = parse(t, chat(`,"max_completion_tokens":9000,"max_tokens":8001`)).Bound(target); p == nil || p.Param != "max_tokens" ||
		!strings.Contains(p.Message, "8000") || p.Status != 400 {
		t.Fatalf("a cap above the maximum: %v", p)
	}

	long := parse(t, withMessage(`{"role":"user","content":"`+strings.Repeat("a", 100_000)+`"}`))
	if b, _ = long.Bound(target); b.Input != target.Window {
		t.Fatalf("input %d passes the window", b.Input)
	}
	efforts := target
	efforts.Efforts = []string{"low", "medium"}
	if _, p = parse(t, chat(`,"reasoning_effort":"high"`)).Bound(efforts); p == nil || p.Param != "reasoning_effort" || !strings.Contains(p.Message, "low, medium") {
		t.Fatalf("an effort outside the list: %v", p)
	}
	for _, more := range []string{"", `,"reasoning_effort":null`, `,"reasoning_effort":"low"`} {
		if _, p = parse(t, chat(more)).Bound(efforts); p != nil {
			t.Fatalf("%s: %v", more, p)
		}
	}
}

func TestBoundOfAnImage(t *testing.T) {
	r := parse(t, withMessage(`{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://e.org/a.png"}}]}`))
	_, p := r.Bound(target)
	if p == nil || p.Status != 400 || !strings.Contains(p.Message, "image_url is only supported by certain models") {
		t.Fatalf("a target without images: %v", p)
	}
	sees := target
	sees.Images = catalog.ImagesInWindow
	if b, p := r.Bound(sees); p != nil || b.Input != sees.Window {
		t.Fatalf("bound %+v, %v", b, p)
	}
}

// The prompt can be longer than what was received. Each case gives what a
// template or a tokenizer makes of a part of the request.
func TestBoundCoversWhatTheTemplateWritesAgain(t *testing.T) {
	numbers := strings.Repeat("1e15,", 200) + "1e15"
	rewritten := strings.Repeat("1000000000000000.0, ", 200) + "1000000000000000.0" // json.dumps of Python
	quoted := `{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":[` + numbers + `]}"}}]}`
	name := strings.Repeat("n", 300)
	call := `{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"` + name + `","arguments":"{}"}}]}`
	result := `,{"role":"tool","tool_call_id":"c","content":""}`
	marks := strings.Repeat("[1],", 200) + "[1]"

	for _, c := range []struct {
		what, body string
		prompt     int
	}{
		{"numbers of a schema", chat(`,"tools":[{"type":"function","function":{"name":"f","parameters":{"enum":[` + numbers + `]}}}]`), len(rewritten)},
		{"numbers of an output schema", chat(`,"response_format":{"type":"json_schema","json_schema":{"name":"f","schema":{"enum":[` + numbers + `]}}}`), len(rewritten)},
		{"numbers of arguments", withMessage(quoted), len(rewritten)},
		{"numbers of plain arguments", withMessage(strings.ReplaceAll(quoted, `\"`, "")), len(rewritten)},
		// indented: a bracket, a line break and a run of spaces, the number, the same again, a comma
		{"indentation", chat(`,"tools":[{"type":"function","function":{"name":"f","parameters":{"enum":[` + marks + `]}}}]`), 201 * (3 + 1 + 3 + 1)},
		{"normalization", withMessage(`{"role":"user","content":"` + strings.Repeat("\U0001D160", 500) + `"}`), 500 * 12},
		{"names in tool results", withMessage(call + strings.Repeat(result, 50)), 51 * len(name)},
	} {
		if r := parse(t, c.body); r.rendered < c.prompt {
			t.Errorf("%s: counted %d tokens for a prompt of %d", c.what, r.rendered, c.prompt)
		}
	}
}

func TestNamesOfTheSameHashAreCompared(t *testing.T) {
	s := scanner{b: []byte(`{"a":0,"b":0,"\u0061":0}`)}
	if at := s.repeated([]seenName{{1, 1}, {1, 7}}); at != -1 {
		t.Errorf("two names are one, at %d", at)
	}
	if at := s.repeated([]seenName{{1, 1}, {1, 7}, {1, 13}}); at != 13 {
		t.Errorf("a name again is found at %d, want 13", at)
	}
}

// No more requests are read at once than there are processors to read them.
func TestRequestsAreReadInTurn(t *testing.T) {
	r := newRig(t, nil)
	r.fake.Script(fakeprovider.Text("x"))
	for range cap(r.g.reading) {
		r.g.reading <- struct{}{}
	}
	done := make(chan int, 1)
	go func() { done <- r.post("").status }()
	select {
	case status := <-done:
		t.Fatalf("read out of turn: %d", status)
	case <-time.After(100 * time.Millisecond):
	}
	<-r.g.reading
	if status := <-done; status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	if n := len(r.g.reading); n != cap(r.g.reading)-1 {
		t.Fatalf("%d places taken after the call, want %d", n, cap(r.g.reading)-1)
	}
}

// What reading a request takes is a small part of its size, whatever it holds.
func TestReadingTakesLittleMemory(t *testing.T) {
	const size = 4 << 20
	for name, body := range map[string]string{
		"marks a tokenizer writes longer": withMessage(`{"role":"user","content":"` + strings.Repeat("\U0001D160", size/4) + `"}`),
		"plain arguments":                 withMessage(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"` + strings.Repeat("[1],", size/4) + `"}}]}`),
		"objects":                         chat(`,"tools":[{"type":"function","function":{"name":"f","parameters":{"a":[` + strings.Repeat(`{"a":1,"b":2},`, size/14) + `1]}}}]`),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, p := ParseRequest([]byte(body))
		runtime.ReadMemStats(&after)
		// The copy of the body made here is counted.
		if taken := after.TotalAlloc - before.TotalAlloc - uint64(len(body)); p != nil || taken > size/2 {
			t.Errorf("%s: %d bytes more for a body of %d (%v)", name, taken, len(body), p)
		}
	}
}

// A name that comes again and again is decoded once each time, not once for each
// comparison.
func TestALongNameRepeatedIsRefusedCheaply(t *testing.T) {
	name := `"` + strings.Repeat(`\u0061`, 300) + `":0`
	body := chat(`,"tools":[{"type":"function","function":{"name":"f","parameters":{` + strings.Repeat(name+",", 4000) + name + `}}}]`)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, p := ParseRequest([]byte(body))
	runtime.ReadMemStats(&after)
	if p == nil || !strings.Contains(p.Message, "twice") {
		t.Fatalf("problem %v", p)
	}
	if taken := after.TotalAlloc - before.TotalAlloc; taken > 4*uint64(len(body)) {
		t.Errorf("%d bytes taken for a body of %d", taken, len(body))
	}
}

// costOf is the cost of a usage by the rule of the catalog: exact, then rounded up.
func costOf(r catalog.Rates, in, cached, out int) ledger.Micros {
	total := int64(r.Input)*int64(in-cached) + int64(r.Cached)*int64(cached) + int64(r.Output)*int64(out)
	return ledger.Micros((total + 999_999) / 1_000_000)
}

func TestCostIsTheHighestInTheBound(t *testing.T) {
	prices := []ledger.Micros{0, 1, 400_000, 999_999, 1_000_001, 7_300_000}
	for _, in := range prices {
		for _, cached := range prices {
			for _, out := range prices {
				rates := catalog.Rates{Input: in, Cached: cached, Output: out}
				for _, b := range []Bound{{0, 1, 5}, {3, 2, 9}, {4, 4, 6}, {6, 2, 6}, {2, 6, 6}, {5, 9, 7}, {1, 6, 6}} {
					var highest ledger.Micros
					for i := 0; i <= b.Input; i++ {
						for o := 0; o <= b.Output && i+o <= b.Window; o++ {
							for c := 0; c <= i; c++ {
								highest = max(highest, costOf(rates, i, c, o))
							}
						}
					}
					if got := b.Cost(rates); got != highest {
						t.Fatalf("%+v at %+v: %d, the highest is %d", b, rates, got, highest)
					}
				}
			}
		}
	}
}

func TestNoUsageCostsMoreThanTheBound(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 196))
	price := func() ledger.Micros {
		if rnd.IntN(4) == 0 {
			return ledger.Micros(rnd.IntN(3))
		}
		return ledger.Micros(rnd.IntN(80_000_000))
	}
	for range 300_000 {
		window := 1 + rnd.IntN(1_000_000)
		b := Bound{Input: rnd.IntN(window + 1), Output: 1 + rnd.IntN(window), Window: window}
		rates := catalog.Rates{Input: price(), Cached: price(), Output: price()}
		in := rnd.IntN(b.Input + 1)
		out := rnd.IntN(min(b.Output, window-in) + 1)
		cached := rnd.IntN(in + 1)
		u := catalog.Usage{Input: in, Cached: cached, Output: out}
		if held := b.Cost(rates); rates.Cost(u) > held || costOf(rates, in, cached, out) > held {
			t.Fatalf("%+v at %+v holds %d, %+v costs %d", b, rates, held, u, rates.Cost(u))
		}
	}
}

func TestBodySendsWhatWasRead(t *testing.T) {
	r := parse(t, clawRequest)
	b, p := r.Bound(target)
	if p != nil {
		t.Fatal(p)
	}
	out, err := r.Body(target, b)
	if err != nil {
		t.Fatal(err)
	}
	var before, after map[string]json.RawMessage
	if err := json.Unmarshal([]byte(clawRequest), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &after); err != nil {
		t.Fatal(err)
	}
	var model string
	if json.Unmarshal(after["model"], &model); model != target.Upstream {
		t.Errorf("model %q", model)
	}
	if got := string(after["max_completion_tokens"]); got != "512" {
		t.Errorf("cap %q", got)
	}
	if _, ok := after["max_tokens"]; ok {
		t.Error("both caps are sent")
	}
	for _, k := range []string{"model", "max_tokens", "max_completion_tokens"} {
		delete(before, k)
		delete(after, k)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("sent\n%s\nreceived\n%s", out, clawRequest)
	}

	again, p := ParseRequest(out)
	if p != nil {
		t.Fatal(p)
	}
	if again.Model != target.Upstream || again.Output != 512 || again.Stream != r.Stream || again.WantsUsage != r.WantsUsage ||
		again.Items != r.Items || again.Images != r.Images || again.effort != r.effort {
		t.Errorf("read again as %+v, first as %+v", again, r)
	}
}

func TestBodyDecidesTheCapAndTheUsage(t *testing.T) {
	field := target
	field.Output = catalog.MaxTokens
	for _, c := range []struct{ more, want string }{
		{``, `,"max_tokens":8000}`},
		{`,"max_tokens":9,"max_completion_tokens":7`, `,"max_tokens":7}`},
		{`,"max_completion_tokens":null,"seed":null`, `,"max_tokens":8000}`},
		{`,"stop":"END"`, `,"stop":["END"],"max_tokens":8000}`},  // one form for what has two
		{`,"user":"someone@example.org"`, `,"max_tokens":8000}`}, // whose call it is stays here
		{`,"stream":false,"stream_options":{"include_usage":true}`, `,"stream":false,"max_tokens":8000}`},
		{`,"stream":true`, `,"stream":true,"max_tokens":8000,"stream_options":{"include_usage":true}}`},
		{`,"stream":true,"stream_options":{"include_usage":false}`, `,"stream":true,"max_tokens":8000,"stream_options":{"include_usage":true}}`},
	} {
		r := parse(t, chat(c.more))
		b, p := r.Bound(field)
		if p != nil {
			t.Fatal(p)
		}
		out, err := r.Body(field, b)
		if err != nil {
			t.Fatal(err)
		}
		if _, tail, _ := strings.Cut(string(out), `"hi"}]`); tail != c.want {
			t.Errorf("%s: sent %s, want %s", c.more, tail, c.want)
		}
	}
	r := parse(t, chat(""))
	if r.WantsUsage || parse(t, chat(`,"stream_options":{"include_usage":true}`)).WantsUsage {
		t.Error("usage is wanted without a stream that asks for it")
	}
	if _, err := r.Body(catalog.Target{Upstream: "u"}, Bound{Output: 1}); err == nil {
		t.Error("a body without a known cap field")
	}
	if _, err := r.Body(field, Bound{}); err == nil {
		t.Error("a body without a cap")
	}
}

// FuzzParseRequest compares each accepted request with what encoding/json
// reads, in the body received and in the one sent.
func FuzzParseRequest(f *testing.F) {
	for _, s := range []string{
		clawRequest, chat(`,"max_tokens":1,"max_completion_tokens":2,"n":1,"stream":false`), chat(`,"max\u005ftokens":3`),
		withMessage(`{"role":"user","content":[{"type":"image_url","image_url":{"url":"u","detail":"low"}}]}`),
		chat(`,"max_tokens":1e3`), chat(`,"stream":null,"n":null,"logit_bias":{"1":-0.5e-3}`), `{"a":[[[{}]]]}`, "{\"\xff\":1}", `{"\ud800":1}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		r, p := ParseRequest(body)
		if p != nil {
			if p.Status != 400 || p.Code == "" || p.Message == "" {
				t.Fatalf("problem %+v", p)
			}
			return
		}
		agree(t, body, r)
		sees := target
		sees.Images = catalog.ImagesInWindow
		b, p := r.Bound(sees)
		if p != nil {
			return
		}
		out, err := r.Body(sees, b)
		if err != nil {
			t.Fatal(err)
		}
		again, p := ParseRequest(out)
		if p != nil {
			t.Fatalf("the body sent is refused: %v\n%s", p, out)
		}
		agree(t, out, again)
		if again.Model != sees.Upstream || again.Output != b.Output || again.Stream != r.Stream || again.WantsUsage != r.Stream ||
			again.Items != r.Items || again.Images != r.Images || again.effort != r.effort {
			t.Fatalf("read again as %+v, first as %+v", again, r)
		}
	})
}

func agree(t *testing.T, body []byte, r *Request) {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var m map[string]any
	if err := d.Decode(&m); err != nil {
		t.Fatalf("accepted, but encoding/json says %v", err)
	}
	if d.More() {
		t.Fatal("accepted with something after the object")
	}
	if m["model"] != r.Model {
		t.Fatalf("model %q, encoding/json reads %q", r.Model, m["model"])
	}
	output := 0
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		if m[k] == nil {
			continue
		}
		n, err := m[k].(json.Number).Int64()
		if err != nil {
			t.Fatal(err)
		}
		if output == 0 || int(n) < output {
			output = int(n)
		}
	}
	if output != r.Output {
		t.Fatalf("cap %d, encoding/json reads %d", r.Output, output)
	}
	if n := m["n"]; n != nil && n != json.Number("1") {
		t.Fatalf("accepted n %v", n)
	}
	if s, _ := m["stream"].(bool); s != r.Stream {
		t.Fatalf("stream %v, encoding/json reads %v", r.Stream, m["stream"])
	}
	messages, _ := m["messages"].([]any)
	tools, _ := m["tools"].([]any)
	if len(messages)+len(tools) != r.Items {
		t.Fatalf("%d items, encoding/json reads %d and %d", r.Items, len(messages), len(tools))
	}
}

func BenchmarkParseRequest(b *testing.B) {
	prose := strings.Repeat(`Un café, \"please\".\n\tfunc main() { return }\n`, 200)
	turn := `{"role":"user","content":"` + prose + `"},`
	marks := strings.Repeat(`{"a":[1,2,{"b":null}]},`, 1<<20/23)
	// As many objects of as many names as a mebibyte holds.
	objects := func(name string) string {
		one := make([]string, maxNames-20)
		for i := range one {
			one[i] = fmt.Sprintf(`"%s%07d":0`, name, i)
		}
		object := `{` + strings.Join(one, ",") + `},`
		return `{"x":[` + strings.Repeat(object, max(1, 1<<20/len(object))) + `0]}`
	}
	schema := func(s string) string {
		return chat(`,"tools":[{"type":"function","function":{"name":"f","parameters":` + s + `}}]`)
	}
	for _, c := range []struct{ name, body string }{
		{"conversation", withMessage(strings.Repeat(turn, 1<<20/len(turn)) + `{"role":"user","content":"end"}`)},
		{"one message", withMessage(`{"role":"user","content":"` + strings.Repeat("a", 1<<20) + `"}`)},
		{"structure", schema(`{"x":[` + marks + `0]}`)},
		{"names", schema(objects("k"))},
		{"escaped names", schema(objects(`\u006b`))},
		{"open quotes", withMessage(`{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"` + strings.Repeat(`\"`, 1<<19) + `"}}]}`)},
	} {
		b.Run(c.name, func(b *testing.B) {
			body := []byte(c.body)
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				if _, p := ParseRequest(body); p != nil {
					b.Fatal(p)
				}
			}
		})
	}
}

// Some runtimes write a number without its exponent, whatever its size.
func TestTheBoundCoversANumberWrittenInFull(t *testing.T) {
	for _, n := range []string{"1e308", "-1.7976931348623157e+308", "5e-324", "2.2250738585072014E-308", "1e21", "12.5e3"} {
		v, err := strconv.ParseFloat(n, 64)
		if err != nil {
			t.Fatal(err)
		}
		full := len(strconv.FormatFloat(v, 'f', -1, 64)) + len(".0")
		if got := len(n) + rewriteGrowth([]byte(n)); got < full {
			t.Errorf("%s: %d bytes counted, written in full it takes %d", n, got, full)
		}
	}
}

// A runtime that keeps decimals writes every zero of a number a float64 rounds
// to nothing.
func TestTheBoundCoversANumberTooSmallForAFloat(t *testing.T) {
	const n = "1e-1000"
	if got, full := len(n)+rewriteGrowth([]byte(n)), 1000+len("0."); got < full {
		t.Errorf("%s: %d bytes counted, written in full it takes %d", n, got, full)
	}
	huge := strings.Repeat("0e99999999999999999999,", 1000)
	if got := rewriteGrowth([]byte(huge)); got < 0 {
		t.Errorf("the count of huge exponents overflows: %d", got)
	}
}
