package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api/providers/openai"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
)

const (
	answerHello  = `data: {"id":"c","choices":[{"index":0,"delta":{"content":"Hello"},"finish_reason":null}],"usage":null}` + "\n\n"
	answerFinish = `data: {"id":"c","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	answerUsage  = `data: {"id":"c","choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18,"prompt_tokens_details":{"cached_tokens":4}}}` + "\n\n"
	answerDone   = "data: [DONE]\n\n"
	answerWhole  = `{"id":"c","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7}}`

	// leak is planted in everything a provider says of a failure.
	leak = "LEAK-7f3a"
)

var answerCounted = catalog.Usage{Input: 11, Cached: 4, Output: 7}

// answerClient is a client as the gateway sees it: what reached it, and the
// ways it can fail.
type answerClient struct {
	*httptest.ResponseRecorder
	writes     int
	writeFails int // the write that fails, from 1
	flushFails bool
	panics     int // the write that panics, from 1
}

func newAnswerClient() *answerClient {
	return &answerClient{ResponseRecorder: httptest.NewRecorder()}
}

func (c *answerClient) Write(b []byte) (int, error) {
	c.writes++
	if c.writes == c.panics {
		panic(http.ErrAbortHandler)
	}
	if c.writeFails > 0 && c.writes >= c.writeFails {
		return 0, errors.New("broken pipe")
	}
	return c.ResponseRecorder.Write(b)
}

func (c *answerClient) FlushError() error {
	if c.flushFails {
		return errors.New("broken pipe")
	}
	c.Flush()
	return nil
}

// settlements records what the client had received at each call of settle.
type settlements struct {
	client *answerClient
	at     []string
	out    []Outcome
}

func (s *settlements) settle(o Outcome) {
	s.at = append(s.at, s.client.Body.String())
	s.out = append(s.out, o)
}

func copyStream(t *testing.T, src string, wantsUsage bool) (*answerClient, Outcome) {
	t.Helper()
	c := newAnswerClient()
	s := &settlements{client: c}
	out := CopyStream(c, strings.NewReader(src), wantsUsage, 4096, s.settle)
	if len(s.out) != 1 {
		t.Fatalf("settled %d times, want once", len(s.out))
	}
	if s.out[0].Usage != out.Usage || s.out[0].Problem != out.Problem {
		t.Fatalf("settled %+v, returned %+v", s.out[0], out)
	}
	return c, out
}

func TestCopyStreamForwardsChunksAsTheyAre(t *testing.T) {
	odd := `data:{"choices":[{"delta":{"content":"a  b \u00e9", "reasoning_content":"r"}}] , "x":[1.50]}` + "\n\n"
	for name, src := range map[string]string{
		"lines in LF":                answerHello + odd + answerFinish + answerUsage + answerDone,
		"lines in CRLF":              strings.ReplaceAll(answerHello+odd+answerFinish, "\n", "\r\n") + answerDone,
		"no choice yet":              `data: {"choices":[],"prompt_filter_results":[]}` + "\n\n" + answerHello + answerFinish + answerDone,
		"empty errors":               `data: {"choices":[{"delta":{}}],"error":{"message":"","code":null}}` + "\n\n" + answerFinish + answerDone,
		"no [DONE] after the finish": answerHello + answerFinish,
	} {
		c, out := copyStream(t, src, true)
		if got := c.Body.String(); got != src {
			t.Errorf("%s:\n got %q\nwant %q", name, got, src)
		}
		if out.Problem != nil || !out.Sent || !c.Flushed {
			t.Errorf("%s: %+v, flushed %t", name, out, c.Flushed)
		}
	}
	c, _ := copyStream(t, strings.ReplaceAll(answerHello+answerFinish, "\n\n", "\n")+answerDone, true)
	if want := answerHello + answerFinish + answerDone; c.Body.String() != want {
		t.Errorf("a source without blank lines: got %q, want one event per chunk", c.Body)
	}
	h := c.Result().Header
	if h.Get("Content-Type") != "text/event-stream" || h.Get("Cache-Control") != "no-store" || h.Get("X-Accel-Buffering") != "no" {
		t.Errorf("headers %v", h)
	}
}

func TestCopyStreamUsage(t *testing.T) {
	running := func(choice, usage string) string {
		return `data: {"choices":[` + choice + `],"usage":` + usage + "}\n\n"
	}
	const (
		text   = `{"delta":{"content":"x"}}`
		finish = `{"delta":{},"finish_reason":"stop"}`
		some   = `{"prompt_tokens":11,"completion_tokens":1}`
		all    = `{"prompt_tokens":11,"completion_tokens":7}`
	)
	total := &catalog.Usage{Input: 11, Output: 7}
	for _, tc := range []struct {
		name, src string
		want      *catalog.Usage
	}{
		{"alone, then [DONE]", answerHello + answerFinish + answerUsage + answerDone, &answerCounted},
		{"alone after the finish, then cut", answerHello + answerFinish + answerUsage, &answerCounted},
		{"alone after the finish, cut in [DONE]", answerHello + answerFinish + answerUsage + "data: [DO", nil},
		{"alone after the finish, cut in another chunk", answerHello + answerFinish + answerUsage + `data: {"choices":[],"usage":{"prom`, nil},
		{"alone but before the finish, then cut", answerHello + answerUsage, nil},
		{"running, cut", running(text, some) + running(text, all), nil},
		{"running, cut after the finish", running(text, some) + running(finish, all), nil},
		{"running to [DONE]", running(text, some) + running(finish, all) + answerDone, total},
		{"running, then the total alone", running(text, some) + running(finish, some) + running("", all), total},
		{"behind the output at [DONE]", running(text, some) + answerHello + answerFinish + answerDone, nil},
		{"more output after the total, cut", answerFinish + answerUsage + answerHello, nil},
		{"never", answerHello + answerFinish + answerDone, nil},
		{"null or empty after the total", answerFinish + answerUsage + running("", "null") + running("", "{}") + answerDone, &answerCounted},
		{"unreadable after the total", answerFinish + answerUsage + running("", `{"prompt_tokens":-1,"completion_tokens":7}`) + answerDone, nil},
	} {
		if _, out := copyStream(t, tc.src, true); !sameUsage(out.Usage, tc.want) {
			t.Errorf("%s: usage %+v, want %+v", tc.name, out.Usage, tc.want)
		}
	}
}

func sameUsage(a, b *catalog.Usage) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

func TestReadAnswerUsageRefusesWhatIsNoAccount(t *testing.T) {
	for _, raw := range []string{
		`{"prompt_tokens":-1,"completion_tokens":7}`, `{"prompt_tokens":11,"completion_tokens":-7}`,
		`{"prompt_tokens":11}`, `{"completion_tokens":7}`, `{"total_tokens":18}`, `{}`, `null`, `7`, `"x"`,
		`{"prompt_tokens":0,"completion_tokens":0}`, `{"prompt_tokens":1.5,"completion_tokens":7}`,
		`{"prompt_tokens":99999999999999,"completion_tokens":7}`, `{"prompt_tokens":1e99,"completion_tokens":7}`,
		`{"prompt_tokens":11,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":12}}`,
		`{"prompt_tokens":11,"completion_tokens":7,"total_tokens":40}`,
	} {
		if u, _ := readAnswerUsage(json.RawMessage(raw)); u != nil {
			t.Errorf("%s is read as %+v", raw, *u)
		}
	}
}

// An account is believed when it is the only one, whatever carries it.
func TestAnAccountInDoubtIsNone(t *testing.T) {
	const counted, other = `{"prompt_tokens":11,"completion_tokens":7}`, `{"prompt_tokens":40,"completion_tokens":7}`
	for name, body := range map[string]string{
		"twice":             `{"choices":[],"usage":` + other + `,"usage":` + counted + `}`,
		"in two cases":      `{"choices":[],"usage":` + other + `,"Usage":` + counted + `}`,
		"then null":         `{"choices":[],"usage":` + other + `,"USAGE":null}`,
		"a counter twice":   `{"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":7,"Prompt_Tokens":11}}`,
		"cached twice":      `{"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":1,"cached_tokens":40}}}`,
		"at great length":   `{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7,"x":"` + strings.Repeat("x", maxAccount) + `"}}`,
		"an escaped second": `{"choices":[],"usage":` + other + `,"\u0075sage":` + counted + `}`,
	} {
		if _, out := copyStream(t, answerHello+answerFinish+"data: "+body+"\n\n"+answerDone, true); out.Usage != nil {
			t.Errorf("%s, in a stream: %+v", name, *out.Usage)
		}
		if u := reportedUsage([]byte(body)); u != nil {
			t.Errorf("%s, in one piece: %+v", name, *u)
		}
	}
	for name, frame := range map[string]string{
		"an account inside an error": `{"error":{"message":"no","usage":` + other + `}}`,
		"an account and another":     `{"error":{"message":"no","usage":` + other + `},"usage":` + counted + `}`,
	} {
		if _, out := copyStream(t, answerHello+answerFinish+answerUsage+"data: "+frame+"\n\n", true); out.Usage != nil {
			t.Errorf("%s: %+v", name, *out.Usage)
		}
	}
	// A count beside a choice is not the last word, though the decoder drops it.
	beside := `data: {"choices":[{"delta":{"content":"x"}}],"Choices":[],"usage":` + counted + "}\n\n"
	if _, out := copyStream(t, answerHello+answerFinish+beside, true); out.Usage != nil {
		t.Errorf("beside a choice written before none: %+v", *out.Usage)
	}
	// What a server adds beside the account does not hide it.
	if u := reportedUsage([]byte(`{"choices":[],"usage":` + counted + `,"x_groq":{"usage":` + other + `}}`)); u == nil || u.Input != 11 {
		t.Errorf("beside a copy of its own: %+v", u)
	}
}

func TestCopyStreamKeepsTheUsageTheClientDidNotAsk(t *testing.T) {
	c, out := copyStream(t, answerHello+answerFinish+answerUsage+answerDone, false)
	if got, want := c.Body.String(), answerHello+answerFinish+answerDone; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if !sameUsage(out.Usage, &answerCounted) {
		t.Errorf("usage %+v", out.Usage)
	}
}

func TestCopyStreamForwardsNoTextOutsideChunks(t *testing.T) {
	src := ": " + leak + "\n\n" + "id: " + leak + "\nretry: 5\n" + "event: " + leak + "\ndata: " + leak + "\n\n" +
		"event: ping\ndata: {\"message\":\"" + leak + "\"}\n\n" + `data: {"note":"` + leak + `"}` + "\n\n" + `data: "` + leak + "\"\n\ndata:\n\n" +
		"event: " + leak + "\n" + `data: {"choices":[{"index":0,"delta":{"content":"` + leak + `"}}]}` + "\n\n" +
		"event: message\n" + answerHello + answerFinish + "data: [DONE] " + leak + "\n\n"
	c, out := copyStream(t, src, true)
	if out.Problem != nil {
		t.Fatalf("problem %v", out.Problem)
	}
	got := c.Body.String()
	if strings.Contains(got, leak) {
		t.Errorf("the provider's text went out: %q", got)
	}
	if rest := strings.ReplaceAll(got, string(keepAliveFrame), ""); rest != answerHello+answerFinish+answerDone || !strings.HasPrefix(got, string(keepAliveFrame)) {
		t.Errorf("got %q", got)
	}
}

// answerFaults are the failures a stream can carry, and what they become.
var answerFaults = []struct {
	name, src, code string
	status          int
}{
	{"object", `data: {"error":{"message":"` + leak + `","type":"server_error","code":500,"param":"` + leak + `"}}`, "provider_error", 502},
	{"string", `data: {"error":"` + leak + `"}`, "provider_error", 502},
	{"string of a kind", `data: {"error":"` + leak + `","error_type":"validation"}`, "request_refused", 400},
	{"beside a choice", `data: {"choices":[{"delta":{"content":"` + leak + `"},"finish_reason":"error"}],"error":{"message":"` + leak + `"}}`, "provider_error", 502},
	{"twice, the last one empty", `data: {"choices":[{"delta":{}}],"error":{"message":"` + leak + `"},"Error":null}`, "provider_error", 502},
	{"beside an odd field", `data: {"choices":"` + leak + `","error":{"message":"` + leak + `"}}`, "provider_error", 502},
	{"odd choices", `data: {"choices":"` + leak + `"}`, "provider_answer_unreadable", 502},
	{"flat", `data: {"object":"error","message":"` + leak + `","type":"BadRequestError","code":400}`, "provider_error", 502},
	{"no JSON", `data: Internal error ` + leak, "provider_error", 502},
	{"error event", "event: error\ndata: {\"detail\":\"" + leak + "\"}", "provider_error", 502},
	{"error event in plain text", "event: error\ndata: " + leak, "provider_error", 502},
	{"error event without data", "event: error\n", "provider_error", 502},
	{"rate", `data: {"error":{"message":"` + leak + `","type":"rate_limit_error"}}`, "rate_limit_exceeded", 429},
	{"money", `data: {"error":{"message":"` + leak + `","type":"insufficient_quota","code":429}}`, "budget_exceeded", 402},
	{"key", `data: {"error":{"message":"` + leak + `","code":"invalid_api_key"}}`, "provider_misconfigured", 502},
	{"window", `data: {"error":{"message":"This model's maximum context length is 9 tokens. ` + leak + `","type":"BadRequestError","code":400}}`, "context_length_exceeded", 400},
	{"schema", `data: {"error":{"message":"Grammar error: ` + leak + `","type":"BadRequestError","code":500}}`, "schema_not_supported", 400},
}

func TestCopyStreamErrorIsInOurWords(t *testing.T) {
	for _, tc := range answerFaults {
		c, out := copyStream(t, answerHello+tc.src+"\n\n"+answerFinish+answerDone, true)
		frame, ok := strings.CutPrefix(c.Body.String(), answerHello+"data: ")
		if !ok || strings.Contains(frame, leak) || strings.Contains(frame, "[DONE]") || strings.Count(frame, "\n\n") != 1 {
			t.Errorf("%s: after the first chunk, got %q", tc.name, frame)
			continue
		}
		var got struct {
			Error struct{ Code, Message string }
		}
		if err := json.Unmarshal([]byte(frame), &got); err != nil || got.Error.Code != tc.code || got.Error.Message == "" {
			t.Errorf("%s: frame %q (%v), want code %s", tc.name, frame, err, tc.code)
		}
		if out.Problem == nil || out.Problem.Code != tc.code || out.Usage != nil {
			t.Errorf("%s: outcome %+v", tc.name, out)
		}

		c, out = copyStream(t, tc.src+"\n\n"+answerDone, true)
		if c.Code != tc.status || !out.Sent || c.Result().Header.Get("Content-Type") != "application/json" || strings.Contains(c.Body.String(), leak) {
			t.Errorf("%s: before any chunk, got %d %q, want the status %d", tc.name, c.Code, c.Body, tc.status)
		}
	}
	_, out := copyStream(t, answerHello+`data: {"error":{"message":"x"},"usage":{"prompt_tokens":11,"completion_tokens":7}}`+"\n\n", true)
	if !sameUsage(out.Usage, &catalog.Usage{Input: 11, Output: 7}) {
		t.Errorf("the account an error carries is lost: %+v", out.Usage)
	}
}

func TestCopyStreamCutIsNoCompletion(t *testing.T) {
	for name, src := range map[string]io.Reader{
		"between chunks": strings.NewReader(answerHello),
		"in a chunk":     strings.NewReader(answerHello + `data: {"choices":[{"delta":{"content":"` + leak),
		"in [DONE]":      strings.NewReader(answerHello + "data: [DON"),
		"by an error":    io.MultiReader(strings.NewReader(answerHello), iotest.ErrReader(errors.New(leak))),
		"in an error":    strings.NewReader(answerHello + "event: error\nda"),
	} {
		c := newAnswerClient()
		out := CopyStream(c, src, true, 1, func(Outcome) {})
		got := c.Body.String()
		if out.Problem == nil || !strings.HasPrefix(got, answerHello+`data: {"error":`) || strings.Contains(got, "[DONE]") || strings.Contains(got, leak) {
			t.Errorf("%s: got %q, outcome %+v", name, got, out)
		}
	}
	if c, _ := copyStream(t, "", true); c.Code != http.StatusBadGateway {
		t.Errorf("an empty answer is a %d", c.Code)
	}
}

func TestCopyStreamLongLines(t *testing.T) {
	b := make([]byte, 5<<20)
	for i := range b {
		b[i] = 'a' + byte(rand.IntN(26))
	}
	long := `data: {"choices":[{"delta":{"content":"` + string(b) + `"}}]}` + "\n\n"
	src := long + answerFinish + answerDone
	if c, out := copyStream(t, src, true); c.Body.String() != src || out.Problem != nil {
		t.Errorf("a chunk of 5 MiB: %d bytes of %d, %+v", c.Body.Len(), len(src), out)
	}
	c, out := copyStream(t, answerHello+"data: "+strings.Repeat("x", maxAnswerLine)+"\n\n"+answerDone, true)
	if out.Problem == nil || out.Problem.Code != "provider_answer_too_large" || c.Body.Len() > 1000 {
		t.Errorf("a line past the bound: %d bytes, %+v", c.Body.Len(), out)
	}
}

func TestCopyStreamReadsOnWithoutItsClient(t *testing.T) {
	for name, c := range map[string]*answerClient{
		"write": {ResponseRecorder: httptest.NewRecorder(), writeFails: 1},
		"flush": {ResponseRecorder: httptest.NewRecorder(), flushFails: true},
	} {
		s := &settlements{client: c}
		out := CopyStream(c, strings.NewReader(answerHello+answerHello+answerFinish+answerUsage+answerDone), false, 1, s.settle)
		if !sameUsage(out.Usage, &answerCounted) || out.Problem != nil || len(s.out) != 1 {
			t.Errorf("%s: outcome %+v, settled %d times", name, out, len(s.out))
		}
		if c.writes != 1 {
			t.Errorf("%s: %d writes, want none after the one that failed", name, c.writes)
		}
	}
}

func TestCopyStreamWithoutFlush(t *testing.T) {
	rec := httptest.NewRecorder()
	src := answerHello + answerFinish + answerUsage + answerDone
	out := CopyStream(struct{ http.ResponseWriter }{rec}, strings.NewReader(src), true, 1, func(Outcome) {})
	if rec.Body.String() != src || out.Usage == nil || rec.Flushed {
		t.Errorf("got %q, %+v", rec.Body, out)
	}
}

// What the client has received when settle is called, on every path, and that
// it is called once.
func TestSettleComesBeforeTheEnd(t *testing.T) {
	stream := func(src string) func(*answerClient, func(Outcome)) {
		return func(c *answerClient, settle func(Outcome)) {
			CopyStream(c, strings.NewReader(src), true, 1, settle)
		}
	}
	whole := func(src io.Reader) func(*answerClient, func(Outcome)) {
		return func(c *answerClient, settle func(Outcome)) { CopyWhole(c, src, 1000, 1, settle) }
	}
	body := answerHello + answerFinish + answerUsage
	for _, tc := range []struct {
		name   string
		client answerClient
		run    func(*answerClient, func(Outcome))
		at     string // received before settle
		ends   string // what the rest starts with
		usage  bool
	}{
		{name: "[DONE]", run: stream(body + answerDone), at: body, ends: answerDone, usage: true},
		{name: "end without [DONE]", run: stream(body), at: body, usage: true},
		{name: "cut", run: stream(answerHello), at: answerHello, ends: `data: {"error"`},
		{name: "error frame", run: stream(answerHello + `data: {"error":"x"}` + "\n\n"), at: answerHello, ends: `data: {"error"`},
		{name: "error first", run: stream(`data: {"error":"x"}` + "\n\n"), ends: `{"error"`},
		{name: "odd choices", run: stream(answerHello + `data: {"choices":1}` + "\n\n"), at: answerHello, ends: `data: {"error"`},
		{name: "line too long", run: stream(answerHello + strings.Repeat("x", maxAnswerLine+1)), at: answerHello, ends: `data: {"error"`},
		{name: "client gone", client: answerClient{writeFails: 2}, run: stream(body + answerDone), at: answerHello, usage: true},
		{name: "write panics", client: answerClient{panics: 2}, run: stream(body + answerDone), at: answerHello},
		{name: "last write panics", client: answerClient{panics: 4}, run: stream(body + answerDone), at: body, usage: true},
		{name: "source panics", run: func(c *answerClient, settle func(Outcome)) {
			CopyStream(c, io.MultiReader(strings.NewReader(answerHello), panicReader{}), true, 1, settle)
		}, at: answerHello},
		{name: "whole", run: whole(strings.NewReader(answerWhole)), ends: answerWhole, usage: true},
		{name: "whole, write panics", client: answerClient{panics: 1}, run: whole(strings.NewReader(answerWhole)), usage: true},
		{name: "whole, client gone", client: answerClient{writeFails: 1}, run: whole(strings.NewReader(answerWhole)), usage: true},
		{name: "whole, error", run: whole(strings.NewReader(`{"error":"x"}`)), ends: `{"error"`},
		{name: "whole, cut", run: whole(io.MultiReader(strings.NewReader("{"), iotest.ErrReader(io.ErrUnexpectedEOF))), ends: `{"error"`},
		{name: "whole, too large", run: whole(strings.NewReader(strings.Repeat(" ", 1001))), ends: `{"error"`},
		{name: "whole, source panics", run: whole(panicReader{})},
	} {
		c := &tc.client
		c.ResponseRecorder = httptest.NewRecorder()
		s := &settlements{client: c}
		func() {
			defer func() { _ = recover() }()
			tc.run(c, s.settle)
		}()
		if len(s.at) != 1 {
			t.Errorf("%s: settled %d times, want once", tc.name, len(s.at))
			continue
		}
		if s.at[0] != tc.at || (s.out[0].Usage != nil) != tc.usage {
			t.Errorf("%s: settled %+v once the client had %q, want %q", tc.name, s.out[0], s.at[0], tc.at)
		}
		rest := strings.TrimPrefix(c.Body.String(), s.at[0])
		if !strings.HasPrefix(rest, tc.ends) || (rest == "") != (tc.ends == "") {
			t.Errorf("%s: after settle the client got %q, want %q", tc.name, rest, tc.ends)
		}
	}
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) { panic("source") }

// readerFunc reads as it says.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }

func TestCopyStreamHeadersDoNotWaitForASlowFirstChunk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newAnswerClient()
		slow := readerFunc(func([]byte) (int, error) {
			time.Sleep(time.Hour)
			synctest.Wait()
			if c.Body.String() != string(keepAliveFrame) || c.Code != http.StatusOK || !c.Flushed {
				t.Errorf("while the first chunk is late, the client has %q", c.Body)
			}
			return 0, io.EOF
		})
		CopyStream(c, io.MultiReader(slow, strings.NewReader(answerHello+answerFinish+answerDone)), true, 1, func(Outcome) {})
		if want := string(keepAliveFrame) + answerHello + answerFinish + answerDone; c.Body.String() != want {
			t.Errorf("got %q, want %q", c.Body, want)
		}
	})
	// A panic of the early write is a client that is gone, not a crash.
	synctest.Test(t, func(t *testing.T) {
		c := newAnswerClient()
		c.panics = 1
		slow := readerFunc(func([]byte) (int, error) { time.Sleep(time.Hour); return 0, io.EOF })
		out := CopyStream(c, io.MultiReader(slow, strings.NewReader(answerFinish+answerUsage+answerDone)), true, 1, func(Outcome) {})
		if c.writes != 1 || !sameUsage(out.Usage, &answerCounted) {
			t.Errorf("%d writes, %+v", c.writes, out)
		}
	})
	// While settle blocks, nothing is written.
	synctest.Test(t, func(t *testing.T) {
		c := newAnswerClient()
		CopyStream(c, strings.NewReader(`data: {"error":"x"}`+"\n\n"), true, 1, func(Outcome) {
			time.Sleep(2 * firstWriteWithin)
			synctest.Wait()
			if c.writes != 0 {
				t.Errorf("%q was written during the settlement", c.Body)
			}
		})
		if c.Code != http.StatusBadGateway {
			t.Errorf("status %d", c.Code)
		}
	})
}

// Each chunk reaches the client before the provider sends the next.
func TestCopyStreamIsLive(t *testing.T) {
	src, provider := io.Pipe()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		CopyStream(w, src, true, 1, func(Outcome) {})
	}))
	defer server.Close()
	defer provider.Close()
	go func() { _, _ = io.WriteString(provider, strings.TrimSuffix(answerHello, "\n")) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("the first chunk did not arrive: %v", err)
	}
	defer resp.Body.Close()
	for _, event := range []string{answerHello, answerFinish, answerUsage} {
		got := make([]byte, len(event))
		if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != event {
			t.Fatalf("got %q (%v), want %q", got, err, event)
		}
		next := answerFinish
		if event == answerFinish {
			next = answerUsage
		}
		if event != answerUsage {
			go func() { _, _ = io.WriteString(provider, next) }()
		}
	}
}

func TestCopyWhole(t *testing.T) {
	copyWhole := func(src io.Reader, limit int64) (*answerClient, Outcome) {
		c := newAnswerClient()
		return c, CopyWhole(c, src, limit, 4096, func(Outcome) {})
	}
	c, out := copyWhole(strings.NewReader(answerWhole), int64(len(answerWhole)))
	if c.Code != 200 || c.Body.String() != answerWhole || !sameUsage(out.Usage, &catalog.Usage{Input: 11, Output: 7}) || out.Problem != nil || !out.Sent {
		t.Errorf("a completion: %d %q %+v", c.Code, c.Body, out)
	}
	if h := c.Result().Header; h.Get("Content-Type") != "application/json" || h.Get("Cache-Control") != "no-store" {
		t.Errorf("headers %v", h)
	}
	for _, tc := range []struct {
		name   string
		src    io.Reader
		status int
		code   string
	}{
		{"error object", strings.NewReader(`{"error":{"message":"` + leak + `"},"choices":[{}]}`), 502, "provider_error"},
		{"overflow", strings.NewReader(`{"error":{"message":"` + leak + `","code":"context_length_exceeded"}}`), 400, "context_length_exceeded"},
		{"flat error", strings.NewReader(`{"message":"` + leak + `","code":429}`), 429, "rate_limit_exceeded"},
		{"HTML", strings.NewReader("<html>" + leak), 502, "provider_answer_unreadable"},
		{"error, then none", strings.NewReader(`{"choices":[{}],"error":{"message":"` + leak + `"},"ERROR":null}`), 502, "provider_error"},
		{"no choices", strings.NewReader(`{"id":"` + leak + `","choices":[]}`), 502, "provider_answer_unreadable"},
		{"truncated", strings.NewReader(answerWhole[:60]), 502, "provider_answer_unreadable"},
		{"two bodies", strings.NewReader(answerWhole + answerWhole), 502, "provider_answer_unreadable"},
		{"cut", io.MultiReader(strings.NewReader(answerWhole), iotest.ErrReader(errors.New(leak))), 502, "provider_answer_cut"},
		{"too large", strings.NewReader(answerWhole + strings.Repeat(" ", 1000)), 502, "provider_answer_too_large"},
	} {
		c, out := copyWhole(tc.src, 1000)
		if c.Code != tc.status || out.Problem == nil || out.Problem.Code != tc.code || strings.Contains(c.Body.String(), leak) || out.Usage != nil {
			t.Errorf("%s: %d %q %+v", tc.name, c.Code, c.Body, out)
		}
	}
	if _, out := copyWhole(strings.NewReader(`{"error":"x","usage":{"prompt_tokens":11,"completion_tokens":7}}`), 1000); out.Usage == nil {
		t.Error("the account of a failed call is lost")
	}
}

// refusalCase is a provider's refusal, what it becomes, and how claw reads it.
type refusalCase struct {
	name          string
	status        int
	message       string // error.message, beside the marker
	typ, errCode  string
	want          int
	code          string
	refusal       api.RefusalKind
	retry, shrink bool // claw retries it; claw compacts on it
}

var refusalCases = []refusalCase{
	{"window, vLLM", 400, "This model's maximum context length is 9 tokens.", "BadRequestError", "400", 400, "context_length_exceeded", api.RefusalNone, false, true},
	{"window, by code", 400, "Too long.", "", "context_length_exceeded", 400, "context_length_exceeded", api.RefusalNone, false, true},
	{"window, as a 500", 500, "exceeds the context window", "", "", 400, "context_length_exceeded", api.RefusalNone, false, true},
	{"image", 400, "glm-5.3 is not a multimodal model", "", "", 400, "image_not_supported", api.RefusalCapability, false, false},
	{"schema", 500, "Grammar error: Unimplemented keys", "", "", 400, "schema_not_supported", api.RefusalGrammar, false, false},
	{"bad request", 400, "", "", "", 400, "request_refused", api.RefusalNone, false, false},
	{"unprocessable", 422, "", "", "", 422, "request_refused", api.RefusalRequest, false, false},
	{"too large", 413, "", "", "", 413, "request_too_large", api.RefusalNone, false, true},
	{"key", 401, "", "authentication_error", "invalid_api_key", 502, "provider_misconfigured", api.RefusalNone, true, false},
	{"right", 403, "", "", "", 502, "provider_misconfigured", api.RefusalNone, true, false},
	{"model", 404, "", "", "model_not_found", 502, "provider_misconfigured", api.RefusalNone, true, false},
	{"payment", 402, "", "", "", 402, "budget_exceeded", api.RefusalBudget, false, false},
	{"quota type", 429, "", "insufficient_quota", "", 402, "budget_exceeded", api.RefusalBudget, false, false},
	{"quota code", 429, "", "", "insufficient_quota", 402, "budget_exceeded", api.RefusalBudget, false, false},
	{"rate", 429, "context window grammar error", "", "", 429, "rate_limit_exceeded", api.RefusalNone, true, false},
	{"timeout", 408, "", "", "", 504, "provider_timeout", api.RefusalNone, true, false},
	{"conflict", 409, "", "", "", 409, "provider_conflict", api.RefusalNone, true, false},
	{"too early", 425, "", "", "", 503, "provider_unavailable", api.RefusalNone, true, false},
	{"500", 500, "", "", "", 502, "provider_error", api.RefusalNone, true, false},
	{"502", 502, "", "", "", 502, "provider_error", api.RefusalNone, true, false},
	{"503", 503, "", "", "", 503, "provider_unavailable", api.RefusalNone, true, false},
	{"504", 504, "", "", "", 504, "provider_timeout", api.RefusalNone, true, false},
	{"529", 529, "", "", "", 503, "provider_unavailable", api.RefusalNone, true, false},
	{"redirect", 302, "", "", "", 502, "provider_error", api.RefusalNone, true, false},
	{"no content", 204, "", "", "", 502, "provider_error", api.RefusalNone, true, false},
	{"teapot", 418, "", "", "", 502, "provider_error", api.RefusalNone, true, false},
}

func (tc refusalCase) body() []byte {
	b, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": tc.message + " " + leak, "type": tc.typ, "code": tc.errCode, "param": leak, leak: leak},
		"id":    leak,
	})
	return b
}

func TestRefusalClasses(t *testing.T) {
	header := http.Header{"X-Request-Id": {leak}, "Www-Authenticate": {leak}, "Retry-After": {leak}}
	for _, tc := range refusalCases {
		p := Refusal(tc.status, header, tc.body(), 4096)
		c := newAnswerClient()
		p.write(c)
		if c.Code != tc.want || p.Code != tc.code {
			t.Errorf("%s: %d %s, want %d %s", tc.name, c.Code, p.Code, tc.want, tc.code)
		}
		sent := c.Body.String()
		for k, v := range c.Result().Header {
			sent += k + strings.Join(v, "")
		}
		if strings.Contains(sent, leak) || p.RetryAfter != 0 {
			t.Errorf("%s: the provider's text went out: %s", tc.name, sent)
		}
		if tc.code == "context_length_exceeded" && (!strings.Contains(p.Message, tc.code) || !strings.Contains(p.Message, "4096")) {
			t.Errorf("%s: message %q", tc.name, p.Message)
		}
	}
	for _, body := range []string{leak, "", "<html>" + leak, `"` + leak + `"`, `{"detail":[{"msg":"` + leak + `"}]}`, `[1]`, `{"error":{"message":{"a":"` + leak + `"},"type":5}}`} {
		p := Refusal(400, nil, []byte(body), 1)
		if b, _ := json.Marshal(p); p.Code != "request_refused" || strings.Contains(string(b), leak) {
			t.Errorf("body %q: %s", body, b)
		}
	}
	r := readRefusal(&http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(`{"error":"x","usage":{"prompt_tokens":11,"completion_tokens":7}}`))}, 1)
	if r.usage == nil || r.usage.Input != 11 || r.free(true) {
		t.Errorf("the usage of a failed call is lost: %+v", r)
	}
}

func TestReadRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"7": 7 * time.Second, " 7 ": 7 * time.Second, "999999999999": maxRetryAfter, "0": 0, "-5": 0, "": 0,
		"99999999999999999999999": 0, "1.5": 0, "soon": 0, "-9223372036854775808": 0,
		now.Add(time.Minute).Format(http.TimeFormat):       time.Minute,
		now.Add(-time.Minute).Format(http.TimeFormat):      0,
		now.Add(1000 * time.Hour).Format(http.TimeFormat):  maxRetryAfter,
		now.Add(time.Minute).Format(time.RFC3339) + "junk": 0,
	} {
		if got := readRetryAfter(v, now); got != want {
			t.Errorf("Retry-After %q: %s, want %s", v, got, want)
		}
	}
	for status, want := range map[int]time.Duration{429: 7 * time.Second, 503: 7 * time.Second, 400: 0, 402: 0} {
		if p := Refusal(status, http.Header{"Retry-After": {"7"}}, nil, 1); p.RetryAfter != want {
			t.Errorf("status %d: Retry-After %s, want %s", status, p.RetryAfter, want)
		}
	}
}

// askClaw calls a server with claw's own client, the real consumer.
func askClaw(t *testing.T, answer http.HandlerFunc) ([]api.StreamEvent, error) {
	t.Helper()
	server := httptest.NewServer(answer)
	defer server.Close()
	client, err := openai.New().NewClient(api.ProviderConfig{APIKey: "itgw_test", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ch, err := client.StreamResponse(ctx, api.CreateMessageRequest{Model: "glm-5.3", MaxTokens: 10, Stream: true,
		Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "hi"}}}}})
	if err != nil {
		return nil, err
	}
	var events []api.StreamEvent
	for ev := range ch {
		events = append(events, ev)
	}
	return events, nil
}

// clawShrinks mirrors the words on which iterion compacts
// (contextWindowMarkers, pkg/backend/model/generation_toolexec.go).
func clawShrinks(text string) bool {
	text = strings.ToLower(text)
	return slices.ContainsFunc([]string{
		"context_length_exceeded", "maximum context length", "context window", "context length", "too many tokens",
		"prompt is too long", "input is too long", "request is too large",
	}, func(w string) bool { return strings.Contains(text, w) })
}

func TestClawReadsRefusals(t *testing.T) {
	for _, tc := range refusalCases {
		_, err := askClaw(t, func(w http.ResponseWriter, _ *http.Request) {
			p := Refusal(tc.status, nil, tc.body(), 4096)
			p.write(w)
		})
		var got *api.APIError
		if !errors.As(err, &got) {
			t.Errorf("%s: %v is no API error", tc.name, err)
			continue
		}
		if got.Refusal() != tc.refusal || got.IsRetryable() != tc.retry || clawShrinks(err.Error()) != tc.shrink {
			t.Errorf("%s: claw reads refusal %q, retry %t, shrink %t in %v", tc.name, got.Refusal(), got.IsRetryable(), clawShrinks(err.Error()), err)
		}
		if _, parks := delegate.SpendCeilingRefusal("openai", err); parks != (tc.refusal == api.RefusalBudget) {
			t.Errorf("%s: parks %t", tc.name, parks)
		}
		window := delegate.RateLimitedFromRefusal("openai", got.Message, time.Now()).Kind == delegate.RateLimitKindUsageWindow
		if window && tc.refusal != api.RefusalBudget {
			t.Errorf("%s: %q reads as a usage window", tc.name, got.Message)
		}
	}
}

func TestClawReadsStreams(t *testing.T) {
	stream := func(src string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			CopyStream(w, strings.NewReader(src), true, 4096, func(Outcome) {})
		}
	}
	events, err := askClaw(t, stream(": x\n\n"+answerHello+answerFinish+answerUsage+answerDone))
	if err != nil || len(events) < 2 || events[len(events)-1].Type != api.EventMessageStop {
		t.Fatalf("a completion: %+v, %v", events, err)
	}
	if u := events[len(events)-2].Usage; !u.Reported || u.InputTokens != 11 || u.OutputTokens != 7 || u.InputTokensDetails.CachedTokens != 4 {
		t.Errorf("claw reads the usage %+v", u)
	}
	faults := slices.Clone(answerFaults)
	faults = append(faults, struct {
		name, src, code string
		status          int
	}{"cut", "", "provider_answer_cut", 502})
	for _, tc := range faults {
		events, err := askClaw(t, stream(answerHello+tc.src+"\n\n"+answerDone))
		if tc.name == "cut" {
			events, err = askClaw(t, stream(answerHello))
		}
		if err != nil || len(events) == 0 {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		last := events[len(events)-1]
		if last.Type != api.EventError || !strings.Contains(last.ErrorMessage, "code="+tc.code) {
			t.Errorf("%s: claw ends on %+v, want the error %s", tc.name, last, tc.code)
		}
		want := map[string]api.RefusalKind{"budget_exceeded": api.RefusalBudget, "schema_not_supported": api.RefusalGrammar}[tc.code]
		if got := api.ClassifyRefusal(0, last.ErrorMessage, ""); got != want {
			t.Errorf("%s: claw reads the refusal %q, want %q", tc.name, got, want)
		}
		if clawShrinks(last.ErrorMessage) != (tc.code == "context_length_exceeded") {
			t.Errorf("%s: compaction on %q", tc.name, last.ErrorMessage)
		}
	}
}

// Whatever a source sends, it settles once, the client sees only frames of the
// four kinds, and an answer with a Problem never ends as a completion.
func FuzzCopyStream(f *testing.F) {
	f.Add(answerHello + answerFinish + answerUsage + answerDone)
	f.Add("event: error\r\ndata: x\r\n\r\n")
	for _, tc := range answerFaults {
		f.Add(answerHello + tc.src + "\n\n" + answerDone)
	}
	f.Fuzz(func(t *testing.T, src string) {
		c, out := copyStream(t, src, true)
		if out.Usage != nil && !out.Usage.Valid() {
			t.Fatalf("usage %+v", *out.Usage)
		}
		if out.Problem != nil && strings.Contains(c.Body.String(), answerDone) {
			t.Fatalf("[DONE] after %v: %q", out.Problem, c.Body)
		}
		if c.Result().Header.Get("Content-Type") != "text/event-stream" {
			return // a Problem, written whole
		}
		for line := range strings.Lines(c.Body.String()) {
			line = strings.TrimRight(line, "\r\n")
			data, isData := strings.CutPrefix(line, "data:")
			var v map[string]json.RawMessage
			switch {
			case line == "", line == ": keep-alive", line == "data: [DONE]":
			case !isData || json.Unmarshal([]byte(data), &v) != nil:
				t.Fatalf("the client got the line %q", line)
			}
		}
	})
}

// The end of an answer is said in the answer: the same words in an event no
// client knows end nothing, and the account that follows is the final one.
func TestTheEndSaidInAnotherEventIsNotTheEnd(t *testing.T) {
	src := `data: {"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}

event: ping
data: [DONE]

data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":10,"total_tokens":15}}

data: [DONE]

`
	w := httptest.NewRecorder()
	out := CopyStream(w, strings.NewReader(src), true, 1000, func(Outcome) {})
	if out.Usage == nil || out.Usage.Output != 10 || out.Problem != nil {
		t.Errorf("outcome %+v, usage %+v, want the last account", out, out.Usage)
	}
	if n := strings.Count(w.Body.String(), "[DONE]"); n != 1 {
		t.Errorf("the client sees %d ends", n)
	}
}

// What another event says of the usage or of the end is not the answer's
// account.
func TestAnAccountInAnotherEventIsNotTheAnswers(t *testing.T) {
	src := `data: {"choices":[{"index":0,"delta":{"content":"x"},"finish_reason":"stop"}]}

data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":100,"total_tokens":200}}

event: ping
data: {"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}

event: ping
data: {"choices":[{"index":0,"delta":{"content":"MARKER"},"finish_reason":null}]}

data: [DONE]

`
	w := httptest.NewRecorder()
	out := CopyStream(w, strings.NewReader(src), true, 1000, func(Outcome) {})
	if out.Usage == nil || out.Usage.Output != 100 || out.Problem != nil {
		t.Errorf("usage %+v, problem %v, want the answer's own account", out.Usage, out.Problem)
	}
	if strings.Contains(w.Body.String(), "MARKER") {
		t.Error("the client received what another event carries")
	}
}

// The name of an event outlives its line, and with it the count of what waits
// in memory: only what tells one event from another is kept.
func TestTheNameOfAnEventIsBounded(t *testing.T) {
	s := answerStream{settle: func(Outcome) {}, w: httptest.NewRecorder()}
	s.line([]byte("event: "+strings.Repeat("x", 1<<20)+"\n"), false)
	if len(s.event) == 0 || len(s.event) > 16 {
		t.Errorf("%d bytes are kept of the name of an event", len(s.event))
	}
	for _, name := range []string{"error", "message"} {
		if s.line([]byte("event: "+name+"\n"), false); s.event != name {
			t.Errorf("event %q became %q", name, s.event)
		}
	}
}
