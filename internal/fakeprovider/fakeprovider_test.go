package fakeprovider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type chunk struct {
	Choices []struct {
		Delta, Message struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
		FinishReason string `json:"finish_reason"`
	}
	Usage *struct {
		Input  int `json:"prompt_tokens"`
		Output int `json:"completion_tokens"`
	}
	Error *struct{ Message string }
}

type answer struct {
	status       int
	header       http.Header
	raw          string
	text, args   string
	tool, finish string
	usages       []Usage
	failed       bool // an error frame
	done         bool
	err          error
}

func post(t *testing.T, ctx context.Context, s *Server, body string) answer {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+Path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return answer{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	a := answer{status: resp.StatusCode, header: resp.Header, raw: string(raw), err: err}
	frames := []string{a.raw}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		frames = nil
		for sc := bufio.NewScanner(bytes.NewReader(raw)); sc.Scan(); {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				frames = append(frames, data)
			}
		}
	}
	for _, f := range frames {
		if f == "[DONE]" {
			a.done = true
			continue
		}
		var c chunk
		if json.Unmarshal([]byte(f), &c) != nil {
			continue
		}
		a.failed = a.failed || c.Error != nil
		if c.Usage != nil {
			a.usages = append(a.usages, Usage{Input: c.Usage.Input, Output: c.Usage.Output})
		}
		for _, ch := range c.Choices {
			a.text += ch.Delta.Content + ch.Message.Content
			for _, tc := range append(ch.Delta.ToolCalls, ch.Message.ToolCalls...) {
				a.tool += tc.Function.Name
				a.args += tc.Function.Arguments
			}
			a.finish += ch.FinishReason
		}
	}
	return a
}

const (
	prompt   = `[{"role":"user","content":"hi"}]`
	whole    = `{"model":"m","messages":` + prompt + `}`
	streamed = `{"model":"m","messages":` + prompt + `,"stream":true,"stream_options":{"include_usage":true}}`
)

func capped(field string, n string) string {
	return strings.Replace(streamed, `"model":"m"`, `"model":"m","`+field+`":`+n, 1)
}

func TestAnAnswerIsTheSameStreamedOrNot(t *testing.T) {
	for _, body := range []string{whole, streamed} {
		s := New(t, Options{}, Text("héllo, a text longer than a chunk"), ToolCall("c1", "read_file", map[string]string{"path": "/a/long/enough/path"}))
		text, tool := post(t, t.Context(), s, body), post(t, t.Context(), s, body)
		if text.text != "héllo, a text longer than a chunk" || text.finish != "stop" {
			t.Errorf("text = %+v", text)
		}
		if tool.tool != "read_file" || tool.args != `{"path":"/a/long/enough/path"}` || tool.finish != "tool_calls" {
			t.Errorf("tool call = %+v", tool)
		}
		bills := s.Bills()
		if len(bills) != 2 || len(text.usages) != 1 || text.usages[0] != bills[0].Used || !bills[0].Completed {
			t.Errorf("usage %v, bills %+v", text.usages, bills)
		}
		if want := (len(prompt) + 3) / 4; bills[0].Used.Input != want {
			t.Errorf("input billed %d, want %d", bills[0].Used.Input, want)
		}
		calls := s.Calls()
		if len(calls) != 2 || string(calls[1].Body) != body || calls[1].N != 1 || calls[1].Header.Get("Authorization") != "Bearer k" {
			t.Errorf("calls = %+v", calls)
		}
	}
}

// The name of a called tool is generated too.
func TestANameIsBilledAndCapped(t *testing.T) {
	call := Reply{Tools: []Tool{{ID: "c1", Name: "read_file", Arguments: "{}"}}}
	for _, body := range []string{whole, streamed} {
		s := New(t, Options{Strict: true, BytesPerToken: 1, OutputField: "max_tokens"}, call, call)
		if a := post(t, t.Context(), s, body); a.tool != "read_file" || s.Bills()[0].Used.Output != len("read_file{}") {
			t.Errorf("%+v, billed %+v", a, s.Bills())
		}
		short := strings.Replace(body, `"model":"m"`, `"model":"m","max_tokens":5`, 1)
		if a := post(t, t.Context(), s, short); a.tool != "" || a.finish != "length" || s.Bills()[1].Used.Output > 5 {
			t.Errorf("past its cap: %+v, billed %+v", a, s.Bills()[1])
		}
	}
}

func TestAStreamReportsItsUsageOnlyWhenAsked(t *testing.T) {
	s := New(t, Options{}, Text("a"), Reply{Text: "a", NoUsage: true}, Reply{Text: strings.Repeat("a", 40), RunningUsage: true})
	silent := strings.Replace(streamed, `"include_usage":true`, `"include_usage":false`, 1)
	if a := post(t, t.Context(), s, silent); len(a.usages) != 0 || !a.done {
		t.Errorf("not asked: %+v", a)
	}
	if a := post(t, t.Context(), s, streamed); len(a.usages) != 0 || !a.done {
		t.Errorf("NoUsage: %+v", a)
	}
	a := post(t, t.Context(), s, streamed)
	if len(a.usages) != 5 { // three chunks, the finish and the final account
		t.Fatalf("running usage: %v", a.usages)
	}
	if a.usages[0].Output >= a.usages[4].Output {
		t.Errorf("running usage does not grow: %v", a.usages)
	}
	if b := s.Bills(); b[0].Reported != nil || b[1].Reported != nil || b[2].Reported == nil {
		t.Errorf("reported = %+v", b)
	}
}

func TestStrictStopsAtTheCapAndBillsIt(t *testing.T) {
	opt := Options{Strict: true, BytesPerToken: 1, OutputField: "max_tokens"}
	s := New(t, opt, Text(strings.Repeat("a", 100)), Text(strings.Repeat("é", 100)), Text(strings.Repeat("a", 100)))
	if a := post(t, t.Context(), s, capped("max_tokens", "7")); len(a.text) != 7 || a.finish != "length" {
		t.Errorf("capped answer = %+v", a)
	}
	if a := post(t, t.Context(), s, capped("max_tokens", "7")); a.text != "ééé" {
		t.Errorf("a character is split: %q", a.text)
	}
	// The other field is not the one this provider reads: nothing bounds the call.
	if a := post(t, t.Context(), s, capped("max_completion_tokens", "7")); len(a.text) != 100 {
		t.Errorf("the ignored field capped the answer: %+v", a)
	}
	for i, want := range []int{7, 6, 100} {
		if got := s.Bills()[i].Used.Output; got != want {
			t.Errorf("bill %d: output %d, want %d", i, got, want)
		}
	}
}

func TestTheWindowHoldsTheInputAndTheOutputTogether(t *testing.T) {
	body := capped("max_tokens", "20")
	s := New(t, Options{BytesPerToken: 1, Window: len(prompt) + 19})
	a := post(t, t.Context(), s, body)
	if a.status != http.StatusBadRequest || !strings.Contains(a.raw, "maximum context length") {
		t.Fatalf("one token over the window = %+v", a)
	}
	if len(s.Bills()) != 0 {
		t.Error("a refused call is billed")
	}
	s = New(t, Options{Strict: true, BytesPerToken: 1, Window: len(prompt) + 20}, Text("ok"), Text(strings.Repeat("a", 500)))
	if a := post(t, t.Context(), s, body); a.text != "ok" {
		t.Fatalf("a call that fits = %+v", a)
	}
	// With no cap, the end of the window is the cap.
	if a := post(t, t.Context(), s, streamed); len(a.text) != 20 || a.finish != "length" {
		t.Errorf("uncapped: %d bytes, finish %q", len(a.text), a.finish)
	}
}

func TestAProviderThatLiesKeepsItsBill(t *testing.T) {
	s := New(t, Options{Strict: true, BytesPerToken: 1}, Reply{Text: "abc", Usage: &Usage{Input: 5, Output: 9000}})
	a := post(t, t.Context(), s, capped("max_tokens", "10"))
	b := s.Bills()[0]
	if a.usages[0].Output != 9000 || b.Reported.Output != 9000 || b.Used.Output != 3 {
		t.Errorf("reported %v, bill %+v", a.usages, b)
	}
}

func TestAStreamThatBreaksBillsWhatItSent(t *testing.T) {
	text := strings.Repeat("a", 160)
	opt := Options{BytesPerToken: 1}
	for name, tc := range map[string]struct {
		at             Break
		dropped, frame bool
	}{
		"cut":         {at: Break{After: 2}, dropped: true},
		"cut inside":  {at: Break{After: 2, Inside: true}, dropped: true},
		"error frame": {at: Break{After: 2, Frame: ErrorFrame("server_error", "server_error", "boom")}, frame: true},
	} {
		s := New(t, opt, Reply{Text: text, Break: &tc.at})
		a := post(t, t.Context(), s, streamed)
		if len(a.text) != 32 || a.done || a.failed != tc.frame || (a.err != nil) != tc.dropped {
			t.Errorf("%s: %+v", name, a)
		}
		if tail := strings.HasSuffix(a.raw, "\n\n"); tail == tc.at.Inside {
			t.Errorf("%s: the stream ends on a frame = %v", name, tail)
		}
		if b := s.WaitBills(1)[0]; b.Used.Output != 32 || b.Completed {
			t.Errorf("%s: bill %+v", name, b)
		}
	}
}

func TestASlowStreamStopsWithItsClient(t *testing.T) {
	s := New(t, Options{BytesPerToken: 1}, Reply{Text: strings.Repeat("a", 160), Every: 20 * time.Millisecond}, Reply{Text: strings.Repeat("a", 16*1000), Every: 20 * time.Millisecond})
	start := time.Now()
	if a := post(t, t.Context(), s, streamed); !a.done || time.Since(start) < 200*time.Millisecond {
		t.Errorf("ten chunks in %v: %+v", time.Since(start), a)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	post(t, ctx, s, streamed)
	if b := s.WaitBills(2)[1]; b.Completed || b.Used.Output >= 16*1000 {
		t.Errorf("bill of the call whose client left = %+v", b)
	}
}

func TestRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		reply  Reply
		status int
		has    string
		after  string
	}{
		"vllm":        {OverflowVLLM(10, 8, 4), 400, "maximum context length is 10 tokens", ""},
		"openai":      {OverflowOpenAI(10, 12), 400, `"code":"context_length_exceeded"`, ""},
		"401":         {Unauthorized(), 401, "invalid_api_key", ""},
		"402":         {PaymentRequired("budget_exceeded", "no budget left"), 402, `"type":"budget_exceeded"`, ""},
		"429":         {TooManyRequests(1500 * time.Millisecond), 429, "rate_limit", "2"},
		"503":         {Failure(503, time.Second), 503, "server_error", "1"},
		"500":         {Failure(500, 0), 500, "server_error", ""},
		"not json":    {NotJSON(), 200, "<html>", ""},
		"wrong field": {Refusal(400, "invalid_request_error", "x", "y"), 400, `"message":"y"`, ""},
	} {
		s := New(t, Options{}, tc.reply)
		a := post(t, t.Context(), s, streamed)
		if a.status != tc.status || !strings.Contains(a.raw, tc.has) || a.header.Get("Retry-After") != tc.after {
			t.Errorf("%s: %d %q Retry-After %q", name, a.status, a.raw, a.header.Get("Retry-After"))
		}
		if len(s.Calls()) != 1 || len(s.Bills()) != 0 || s.Left() != 0 {
			t.Errorf("%s: %d calls, %d bills, %d left", name, len(s.Calls()), len(s.Bills()), s.Left())
		}
	}
}

func TestAWrongKeyTakesNoReply(t *testing.T) {
	s := New(t, Options{Key: "other"}, Text("a"))
	if a := post(t, t.Context(), s, whole); a.status != 401 || s.Left() != 1 || len(s.Calls()) != 1 {
		t.Errorf("wrong key: %+v, %d replies left", a, s.Left())
	}
}

func TestConcurrentCallsAreAllCounted(t *testing.T) {
	s := New(t, Options{}, Text("scripted"))
	s.Answer(func(c Call) Reply { return Text(c.Model) })
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() { post(t, t.Context(), s, streamed) })
	}
	wg.Wait()
	seen := map[int]bool{}
	for _, c := range s.Calls() {
		seen[c.N] = true
	}
	if len(seen) != 50 || len(s.WaitBills(50)) != 50 {
		t.Errorf("%d numbers, %d bills", len(seen), len(s.Bills()))
	}
}
