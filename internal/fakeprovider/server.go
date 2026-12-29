// Package fakeprovider is an OpenAI-compatible provider for tests: it answers
// chat completions as a script says, keeps what it received and bills what it
// generated. The LLM gateway's tests put it behind the gateway, and e2e runs
// real workflows against it. Only tests import it.
package fakeprovider

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Path is where the chat completions are served.
const Path = "/v1/chat/completions"

// Options are the rules a server holds whatever the script answers.
type Options struct {
	// Key is the bearer token it accepts; a call with another is refused with
	// a 401 and takes no answer from the script. Empty accepts every call.
	Key string
	// BytesPerToken is its tokenizer: one token per that many bytes of the
	// prompt and of what it generates, rounded up. Zero is 4. The prompt is the
	// messages, the tools, the tool choice and the output format, as received.
	BytesPerToken int
	// Window refuses a call whose input and output cap together pass it; zero
	// has no window.
	Window int
	// Strict stops every answer at the call's output cap, or at the end of the
	// window when it asked for none. Without it a script may pass the cap.
	Strict bool
	// OutputField is the only request field read as the output cap, as on a
	// provider that ignores the other. Empty reads max_completion_tokens, then
	// max_tokens.
	OutputField string
}

// Call is one request as received.
type Call struct {
	// N counts the calls from 0, in the order they took their answer.
	N      int
	Header http.Header
	// Body is the raw bytes; the fields below are read from it.
	Body   []byte
	Model  string
	Stream bool
	// StreamUsage is stream_options.include_usage.
	StreamUsage bool
	// Cap is the output cap in the field the server reads; 0 when absent.
	Cap      int
	Messages []json.RawMessage
	Tools    []string

	prompt int // the bytes its model reads
}

// Usage is in tokens. Input includes Cached.
type Usage struct{ Input, Cached, Output int }

// Bill is what one accepted call cost at the provider: its input, and the
// output it generated, whether or not somebody read it.
type Bill struct {
	N     int
	Model string
	Used  Usage
	// Reported is the last usage sent to the client, nil when none was.
	Reported *Usage
	// Completed says the whole answer was written: no cut, no error frame, no
	// client gone before the end.
	Completed bool
}

// Server is a running provider.
type Server struct {
	// URL is the base URL, without /v1.
	URL string

	t    testing.TB
	opt  Options
	http *httptest.Server

	mu     sync.Mutex
	script []Reply
	answer func(Call) Reply
	calls  []Call
	bills  []Bill
}

// New starts a server that stops with the test. The replies are given in
// order, one per call; a call past the last one fails the test, unless Answer
// gave a function.
func New(t testing.TB, opt Options, script ...Reply) *Server {
	t.Helper()
	if opt.BytesPerToken <= 0 {
		opt.BytesPerToken = 4
	}
	s := &Server{t: t, opt: opt, script: script}
	s.http = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.http.URL
	t.Cleanup(s.http.Close)
	return s
}

// Script adds replies after those left.
func (s *Server) Script(replies ...Reply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = append(s.script, replies...)
}

// Answer decides the reply of every call the script has none for. f is called
// by concurrent calls.
func (s *Server) Answer(f func(Call) Reply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = f
}

// Calls are the requests received so far, refused ones included.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// Bills are the accounts of the calls that generated something, in the order
// they ended.
func (s *Server) Bills() []Bill {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Bill(nil), s.bills...)
}

// WaitBills waits for n bills: a call whose client left ends on its own.
func (s *Server) WaitBills(n int) []Bill {
	s.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		bills := s.Bills()
		if len(bills) >= n {
			return bills
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("fakeprovider: %d bills after 10s, want %d", len(bills), n)
		}
	}
}

// Left is how many replies of the script nobody asked for yet.
func (s *Server) Left() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.script)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != Path || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil { // the client left before its request was whole
		return
	}
	call, parseErr := s.parse(body)
	call.Header = r.Header.Clone()

	authorized := s.opt.Key == "" || r.Header.Get("Authorization") == "Bearer "+s.opt.Key
	input := s.tokens(call.prompt)
	fits := s.opt.Window == 0 || input+max(call.Cap, 1) <= s.opt.Window

	s.mu.Lock()
	call.N = len(s.calls)
	s.calls = append(s.calls, call)
	var reply Reply
	var answer func(Call) Reply
	scripted := true
	switch {
	case !authorized:
		reply = Unauthorized()
	case parseErr != nil:
		reply = Refusal(http.StatusBadRequest, "invalid_request_error", "invalid_json", parseErr.Error())
	case !fits:
		reply = OverflowVLLM(s.opt.Window, input, call.Cap)
	case len(s.script) > 0:
		reply, s.script = s.script[0], s.script[1:]
	default:
		answer, scripted = s.answer, s.answer != nil
	}
	s.mu.Unlock()

	if answer != nil {
		reply = answer(call)
	}
	if !scripted {
		s.t.Errorf("fakeprovider: call %d has no scripted reply (model %q, %d messages)", call.N, call.Model, len(call.Messages))
		reply = Refusal(http.StatusBadRequest, "invalid_request_error", "no_scripted_reply", "the test scripted no reply for this call")
	}
	if reply.Status != 0 && reply.Status != http.StatusOK || reply.Raw != "" {
		reply.writeRaw(w)
		return
	}
	s.complete(w, r, call, input, reply)
}

// parse reads the fields a provider acts on.
func (s *Server) parse(body []byte) (Call, error) {
	var req struct {
		Model          string          `json:"model"`
		Messages       json.RawMessage `json:"messages"`
		Tools          json.RawMessage `json:"tools"`
		ToolChoice     json.RawMessage `json:"tool_choice"`
		ResponseFormat json.RawMessage `json:"response_format"`
		Stream         bool            `json:"stream"`
		StreamOptions  struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
		MaxTokens           int `json:"max_tokens"`
		MaxCompletionTokens int `json:"max_completion_tokens"`
	}
	call := Call{Body: body}
	if err := json.Unmarshal(body, &req); err != nil {
		return call, err
	}
	var tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if len(req.Messages) > 0 {
		if err := json.Unmarshal(req.Messages, &call.Messages); err != nil {
			return call, err
		}
	}
	if len(req.Tools) > 0 {
		if err := json.Unmarshal(req.Tools, &tools); err != nil {
			return call, err
		}
	}
	call.Model = req.Model
	call.Stream, call.StreamUsage = req.Stream, req.StreamOptions.IncludeUsage
	call.prompt = len(req.Messages) + len(req.Tools) + len(req.ToolChoice) + len(req.ResponseFormat)
	for _, tool := range tools {
		call.Tools = append(call.Tools, tool.Function.Name)
	}
	switch s.opt.OutputField {
	case "max_tokens":
		call.Cap = req.MaxTokens
	case "max_completion_tokens":
		call.Cap = req.MaxCompletionTokens
	default:
		if call.Cap = req.MaxCompletionTokens; call.Cap == 0 {
			call.Cap = req.MaxTokens
		}
	}
	return call, nil
}

// tokens is what n bytes count for.
func (s *Server) tokens(n int) int {
	return (n + s.opt.BytesPerToken - 1) / s.opt.BytesPerToken
}

// limit is how many tokens a strict answer to call may hold; -1 for any.
func (s *Server) limit(call Call, input int) int {
	switch {
	case !s.opt.Strict:
		return -1
	case call.Cap > 0:
		return call.Cap
	case s.opt.Window > 0:
		return s.opt.Window - input
	}
	return -1
}

func (s *Server) bill(b Bill) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bills = append(s.bills, b)
}
