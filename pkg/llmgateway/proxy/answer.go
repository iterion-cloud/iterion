package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
)

const (
	// maxAnswerLine is the longest line of a stream claw reads.
	maxAnswerLine = 16 << 20
	// firstWriteWithin is how long a client of a stream waits for its headers
	// while the provider prepares its first chunk. claw gives up after a minute.
	firstWriteWithin = 15 * time.Second
	// maxRetryAfter bounds the wait a provider can ask of a client.
	maxRetryAfter = time.Hour
	// maxAccount is more than a server writes of what a call used.
	maxAccount = 16 << 10
)

// Outcome is what an answer tells the ledger.
type Outcome struct {
	// Usage is what the call used; nil when nobody reported a final account.
	Usage *catalog.Usage
	// Problem is what the provider's failure became, nil for a completion.
	Problem *Problem
	// Sent means the status line was written, so the answer can no longer
	// change. In the Outcome given to settle, it says so as of that moment.
	Sent bool
}

// CopyStream forwards a stream of completion chunks as they come. It reads src
// to its [DONE] or its end even when the client is gone, to learn the usage:
// the caller bounds src in time.
//
// settle is called once, when the outcome is known and before the client can
// see the end of the answer; nothing is written meanwhile. A failure that comes
// before anything was sent is answered with its HTTP status; a later one becomes
// an error frame, with no [DONE] after it.
//
// w bounds each write in time, so a client that stops reading becomes one that
// is gone. A w that cannot flush still receives the same bytes, when its own
// buffer lets them out.
func CopyStream(w http.ResponseWriter, src io.Reader, wantsUsage bool, window int, settle func(Outcome)) Outcome {
	s := &answerStream{
		w: w, control: http.NewResponseController(w),
		wantsUsage: wantsUsage, window: window, settle: settle,
	}
	// A panic of src or of w still settles, as an answer that was cut.
	defer func() {
		if !s.settled {
			s.conclude(problemAnswerCut(), false)
		}
	}()
	// The timer writes from its own goroutine: mu orders it with the copy, and
	// once the outcome is settled it writes nothing.
	early := time.AfterFunc(firstWriteWithin, s.firstWrite)
	defer early.Stop()
	s.copy(src)
	return s.out
}

// answerStream is one stream on its way to the client. Like claw's reader, it
// takes each data line for one frame.
type answerStream struct {
	w          http.ResponseWriter
	control    *http.ResponseController
	wantsUsage bool
	window     int
	settle     func(Outcome)

	event   string // the name of the event being read
	account answerAccount

	mu      sync.Mutex // guards what follows, and w
	out     Outcome
	settled bool
	gone    bool // a write failed: nothing more is written
	noFlush bool
}

func (s *answerStream) copy(src io.Reader) {
	r := bufio.NewReaderSize(src, 32<<10)
	var buf []byte
	for {
		line, err := readAnswerLine(r, buf[:0])
		if errors.Is(err, errAnswerLine) {
			s.finish(problemAnswerTooLarge(), false)
			return
		}
		if len(line) > 0 && s.line(line, err != nil) {
			return
		}
		if err != nil {
			s.sourceEnded()
			return
		}
		if buf = line; cap(buf) > 1<<20 { // one large chunk does not stay in memory
			buf = nil
		}
	}
}

var errAnswerLine = errors.New("proxy: line too long")

// readAnswerLine appends one line to buf, its ending included. With an error,
// what it returns is the head of a line the source never ended.
func readAnswerLine(r *bufio.Reader, buf []byte) ([]byte, error) {
	for {
		part, err := r.ReadSlice('\n')
		if len(buf)+len(part) > maxAnswerLine {
			return nil, errAnswerLine
		}
		buf = append(buf, part...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return buf, err
		}
	}
}

// line reads one line and reports whether the answer is over. cut means the
// source ended inside it.
func (s *answerStream) line(line []byte, cut bool) bool {
	text := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
	switch {
	case len(text) == 0:
		if s.event == "error" { // an error event without data
			s.finish(problemProvider(), false)
			return true
		}
		s.event = ""
	case bytes.HasPrefix(text, []byte("data:")):
		return s.data(line, bytes.TrimSpace(text[len("data:"):]), cut)
	case cut:
		s.account = s.account.unsure()
	case text[0] == ':':
		s.keepAlive()
	case bytes.HasPrefix(text, []byte("event:")):
		switch name := string(bytes.TrimSpace(text[len("event:"):])); name {
		case "", "message", "error":
			s.event = name
		default: // its line leaves the count of what waits in memory
			s.event = "other"
		}
	}
	return false
}

// answerChunk is what the gateway reads of a chunk, and of a completion in one
// piece. Raw fields keep an odd one from hiding the others.
type answerChunk struct {
	Choices json.RawMessage `json:"choices"`
	Usage   json.RawMessage `json:"usage"`
	Error   json.RawMessage `json:"error"`
}

type answerChoice struct {
	FinishReason *string `json:"finish_reason"`
}

// read decodes body. A decoder keeps the last of two fields of the same name,
// whatever their case: an account written twice, that counts something twice,
// or that no server would write, becomes one that nobody can read. Choices
// written twice become unreadable too, and an error written twice is one.
func (c *answerChunk) read(body []byte) error {
	if err := json.Unmarshal(body, c); err != nil {
		return err
	}
	times := map[string]int{"choices": 0, "usage": 0, "error": 0}
	eachField(body, func(name string, _ []byte) {
		if n, ok := times[foldName(name)]; ok {
			times[foldName(name)] = n + 1
		}
	})
	if times["usage"] > 1 || len(c.Usage) > maxAccount || repeats(c.Usage) {
		c.Usage = json.RawMessage("false")
	}
	if times["choices"] > 1 {
		c.Choices = json.RawMessage("false")
	}
	if times["error"] > 1 {
		c.Error = json.RawMessage("true")
	}
	return nil
}

// eachField calls f on each field of raw, which is JSON, when it is an object.
func eachField(raw []byte, f func(name string, v []byte)) {
	if i := skipSpace(raw, 0); i < len(raw) && raw[i] == '{' {
		_ = walkObject(raw, func(name string, v []byte) *Problem { f(name, v); return nil })
	}
}

// foldName is the same for the names encoding/json takes for one field.
func foldName(name string) string { return strings.ToLower(strings.ToUpper(name)) }

// repeats is whether an object, raw or one inside it, has a field twice.
func repeats(raw []byte) bool {
	seen, twice := map[string]bool{}, false
	eachField(raw, func(name string, v []byte) {
		name = foldName(name)
		twice = twice || seen[name] || repeats(v)
		seen[name] = true
	})
	return twice
}

// data reads the data line of a frame.
func (s *answerStream) data(line, data []byte, cut bool) bool {
	switch {
	case len(data) == 0:
		if cut {
			s.account = s.account.unsure()
		} else {
			s.keepAlive()
		}
		return false
	case s.event == "error":
		s.fail(data)
		return true
	// Another event is not the answer: neither its usage nor its end counts,
	// and what it says stays here.
	case s.event != "" && s.event != "message":
		s.keepAlive()
		return false
	case bytes.HasPrefix(data, []byte("[DONE]")): // by prefix, like claw
		s.finish(nil, true)
		return true
	}
	var chunk answerChunk
	if err := chunk.read(data); err != nil {
		if json.Valid(data) { // a value that is no object: the data of a ping
			s.keepAlive()
			return false
		}
		if cut && (data[0] == '{' || bytes.HasPrefix([]byte("[DONE]"), data)) {
			s.account = s.account.unsure()
			return false
		}
		s.fail(data)
		return true
	}
	if !emptyAnswerValue(chunk.Error) {
		s.fail(data)
		return true
	}
	if absentAnswerValue(chunk.Choices) && absentAnswerValue(chunk.Usage) {
		// No chunk. It is not forwarded, since it can carry any text.
		if readAnswerFault(data).words != "" {
			s.fail(data)
			return true
		}
		s.keepAlive()
		return false
	}
	var choices []answerChoice
	if !absentAnswerValue(chunk.Choices) && json.Unmarshal(chunk.Choices, &choices) != nil {
		s.finish(problemAnswerUnreadable(), false)
		return true
	}
	s.account = s.account.observe(choices, chunk.Usage)
	if len(choices) == 0 && !absentAnswerValue(chunk.Usage) && !s.wantsUsage {
		return false
	}
	// The line as it came, and the blank line that ends its event: the one of
	// the source is not forwarded, and some servers forget it.
	switch {
	case bytes.HasSuffix(line, []byte("\r\n")):
		line = append(line, "\r\n"...)
	case bytes.HasSuffix(line, []byte("\n")):
		line = append(line, '\n')
	default:
		line = append(line, "\n\n"...)
	}
	s.write(line)
	return false
}

// sourceEnded concludes a stream that ended without [DONE]. After a
// finish_reason the completion is whole, and claw reads it so; the client gets
// no [DONE] the provider did not send.
func (s *answerStream) sourceEnded() {
	switch {
	case s.event == "error":
		s.finish(problemProvider(), false)
	case s.account.finished:
		s.finish(nil, false)
	default:
		s.finish(problemAnswerCut(), false)
	}
}

// fail ends the stream on an error the provider wrote in it.
func (s *answerStream) fail(data []byte) {
	switch u, doubt := soleAccount(data); {
	case u != nil: // the account of the failed call
		s.account = answerAccount{last: u, closed: true}
	case doubt:
		s.account = s.account.unsure()
	}
	f := readAnswerFault(data)
	s.finish(f.problem(f.status(), s.window), false)
}

// finish settles, then lets the client see the end.
func (s *answerStream) finish(p *Problem, done bool) {
	s.conclude(p, done)
	switch {
	case done:
		s.write([]byte("data: [DONE]\n\n"))
	case p != nil && !s.out.Sent:
		s.out.Sent = true
		p.write(s.w)
	case p != nil:
		b, err := json.Marshal(p)
		if err != nil { // strings, numbers and times always marshal
			return // without [DONE] the answer reads as cut
		}
		s.write(slices.Concat([]byte("data: "), b, []byte("\n\n")))
	}
}

// conclude fixes the outcome and settles it, once.
func (s *answerStream) conclude(p *Problem, done bool) {
	s.mu.Lock()
	s.out.Problem, s.out.Usage = p, s.account.final(done)
	s.settled = true // from here on, only the copy itself writes
	out := s.out
	s.mu.Unlock()
	s.settle(out)
}

// firstWrite sends the headers of a stream whose first chunk is late.
func (s *answerStream) firstWrite() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settled || s.out.Sent {
		return
	}
	// A panic here has no handler above it: the client is gone.
	defer func() {
		if recover() != nil {
			s.gone = true
		}
	}()
	s.writeLocked(keepAliveFrame)
}

// keepAlive tells the client the stream is alive, without the provider's text.
func (s *answerStream) keepAlive() { s.write(keepAliveFrame) }

var keepAliveFrame = []byte(": keep-alive\n\n")

func (s *answerStream) write(b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeLocked(b)
}

func (s *answerStream) writeLocked(b []byte) {
	if s.gone {
		return
	}
	if !s.out.Sent {
		h := s.w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Accel-Buffering", "no")
		s.out.Sent = true
		s.w.WriteHeader(http.StatusOK)
	}
	if _, err := s.w.Write(b); err != nil {
		s.gone = true
		return
	}
	if s.noFlush {
		return
	}
	switch err := s.control.Flush(); {
	case errors.Is(err, http.ErrNotSupported):
		s.noFlush = true
	case err != nil:
		s.gone = true
	}
}

// answerAccount follows the usage a stream reports, to tell the final account
// from a running one. An account is final when it is the provider's last word:
//
//   - the stream reached [DONE], and no choice came after the usage without one:
//     a count followed by more output is behind it;
//   - or the usage came alone, with empty choices, after a finish_reason. It is
//     the shape stream_options.include_usage defines for the total of the
//     call, so a cut between it and [DONE] changes nothing.
//
// A usage beside a choice, even the one that carries the finish_reason, is not
// final before [DONE]: servers that count as they go send the same shape, and
// the total can follow. Whatever is in doubt is no account, and the caller
// counts what was held: too much rather than too little.
type answerAccount struct {
	last     *catalog.Usage
	closed   bool // last came alone after a finish_reason
	finished bool // a finish_reason came
}

func (a answerAccount) observe(choices []answerChoice, usage json.RawMessage) answerAccount {
	if u, named := readAnswerUsage(usage); named {
		a.last, a.closed = u, a.finished && len(choices) == 0
	} else if len(choices) > 0 {
		a.last, a.closed = nil, false
	}
	for _, c := range choices {
		if c.FinishReason != nil && *c.FinishReason != "" {
			a.finished = true
		}
	}
	return a
}

// unsure is the account once a line was cut, which could hold another usage.
func (a answerAccount) unsure() answerAccount { return answerAccount{finished: a.finished} }

func (a answerAccount) final(done bool) *catalog.Usage {
	if done || a.closed {
		return a.last
	}
	return nil
}

// readAnswerUsage reads a usage object. named means it names a counter, so it
// replaces what came before; u is nil when it is no account: a counter missing,
// no input at all (a placeholder), numbers that contradict each other.
func readAnswerUsage(raw json.RawMessage) (u *catalog.Usage, named bool) {
	if absentAnswerValue(raw) {
		return nil, false
	}
	var v struct {
		Input   *int `json:"prompt_tokens"`
		Output  *int `json:"completion_tokens"`
		Total   *int `json:"total_tokens"`
		Details *struct {
			Cached int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return nil, true
	}
	if v.Input == nil || v.Output == nil {
		return nil, v.Input != nil || v.Output != nil
	}
	got := catalog.Usage{Input: *v.Input, Output: *v.Output}
	if v.Details != nil {
		got.Cached = v.Details.Cached
	}
	if got.Input == 0 || !got.Valid() {
		return nil, true
	}
	// A total above the sum counts output elsewhere, such as reasoning.
	if v.Total != nil && *v.Total != got.Input+got.Output {
		return nil, true
	}
	return &got, true
}

// reportedUsage is the account of a completion in one piece.
func reportedUsage(body []byte) *catalog.Usage {
	var v answerChunk
	if v.read(body) != nil {
		return nil
	}
	u, _ := readAnswerUsage(v.Usage)
	return u
}

// refusal is an answer that is no completion, once read.
type refusal struct {
	status int
	prob   *Problem
	usage  *catalog.Usage // the account it holds, nil when none can be read
	// unclear means it may hold an account nobody could read.
	unclear bool
}

// readRefusal reads an answer whose status is not 200. Serving a call and
// certifying a target both judge a refusal through it.
func readRefusal(resp *http.Response, window int) refusal {
	text, err := io.ReadAll(io.LimitReader(resp.Body, maxRefusal+1))
	r := refusal{status: resp.StatusCode, prob: Refusal(resp.StatusCode, resp.Header, text, window)}
	if err != nil || len(text) > maxRefusal { // what was not read may hold the account
		r.unclear = true
	} else {
		r.usage, r.unclear = soleAccount(text)
	}
	return r
}

// free is whether the call cost nothing. failuresUnbilled is the
// administrator's word on the provider's failures (5xx).
func (r refusal) free(failuresUnbilled bool) bool {
	return r.usage == nil && !r.unclear &&
		(r.status >= 400 && r.status < 500 || r.status >= 500 && failuresUnbilled)
}

// soleAccount finds the account of a failure: the answer of a refused call, or
// the error a stream ends on. In doubt, body may hold an account nobody can
// read, or more than one: it names a usage elsewhere or twice, it is JSON that
// is no object or was cut, or it is a text with an object inside, such as a
// stream or a page. A text without an object, or an object that names no usage
// or whose usage is null or all zeros, says nothing was used.
func soleAccount(body []byte) (u *catalog.Usage, doubt bool) {
	text := bytes.TrimSpace(body)
	if len(text) == 0 {
		return nil, false
	}
	if text[0] != '{' {
		return nil, json.Valid(text) || bytes.IndexByte(text, '{') >= 0
	}
	var v answerChunk
	if v.read(text) != nil {
		return nil, true
	}
	switch named := usagesNamed(text); {
	case named == 0:
		return nil, false
	case named > 1 || len(v.Usage) == 0: // more than one, or one that is inside
		return nil, true
	case absentAnswerValue(v.Usage) || countsNothing(v.Usage):
		return nil, false
	}
	u, _ = readAnswerUsage(v.Usage)
	return u, u == nil
}

// countsNothing is whether raw is an account whose every count is zero.
func countsNothing(raw json.RawMessage) bool {
	var counters struct {
		Input  *int `json:"prompt_tokens"`
		Output *int `json:"completion_tokens"`
	}
	var all any
	if json.Unmarshal(raw, &counters) != nil || counters.Input == nil || counters.Output == nil || json.Unmarshal(raw, &all) != nil {
		return false
	}
	return allZero(all)
}

func allZero(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case float64:
		return v == 0
	case map[string]any:
		for _, field := range v {
			if !allZero(field) {
				return false
			}
		}
		return true
	case []any:
		return !slices.ContainsFunc(v, func(e any) bool { return !allZero(e) })
	}
	return false
}

// usagesNamed is how many fields of raw, which is JSON, are named usage, however
// deep and however it is written. It reads the text: a decoder drops what a
// later field of the same name replaces.
func usagesNamed(raw []byte) int {
	n := 0
	for i := 0; i < len(raw); {
		if raw[i] != '"' {
			i++
			continue
		}
		end := skipString(raw, i)
		// Only a name has a colon after it.
		if next := skipSpace(raw, end); next < len(raw) && raw[next] == ':' && foldName(unquote(raw[i:end])) == "usage" {
			n++
		}
		i = end
	}
	return n
}

// CopyWhole forwards a completion sent in one piece, limit bytes at most.
// settle is called once, before anything is written.
func CopyWhole(w http.ResponseWriter, src io.Reader, limit int64, window int, settle func(Outcome)) Outcome {
	settled := false
	conclude := func(out Outcome) {
		settled = true
		settle(out)
	}
	defer func() { // a panic of src
		if !settled {
			conclude(Outcome{Problem: problemAnswerCut()})
		}
	}()
	body, err := io.ReadAll(io.LimitReader(src, limit+1))
	var out Outcome
	switch {
	case int64(len(body)) > limit:
		out.Problem = problemAnswerTooLarge()
	case err != nil:
		out.Problem = problemAnswerCut()
	default:
		if out.Problem = wholeProblem(body, window); out.Problem == nil {
			out.Usage = reportedUsage(body)
		} else {
			out.Usage, _ = soleAccount(body) // in doubt, none
		}
	}
	conclude(out)
	out.Sent = true
	if out.Problem != nil {
		out.Problem.write(w)
		return out
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return out
}

// wholeProblem is what is wrong with a 200's body, nil for a completion.
func wholeProblem(body []byte, window int) *Problem {
	var v answerChunk
	if v.read(body) != nil {
		return problemAnswerUnreadable()
	}
	var choices []answerChoice
	readable := json.Unmarshal(v.Choices, &choices) == nil && len(choices) > 0
	if emptyAnswerValue(v.Error) && readable {
		return nil
	}
	f := readAnswerFault(body)
	if emptyAnswerValue(v.Error) && f.words == "" {
		return problemAnswerUnreadable()
	}
	return f.problem(f.status(), window)
}

// Refusal turns a provider's status other than 200 into a Problem of the
// gateway's own words. The caller bounds body.
func Refusal(status int, header http.Header, body []byte, window int) *Problem {
	p := readAnswerFault(body).problem(status, window)
	if p.Status == http.StatusTooManyRequests || p.Status == http.StatusServiceUnavailable {
		p.RetryAfter = readRetryAfter(header.Get("Retry-After"), time.Now())
	}
	return p
}

// readRetryAfter reads a number of seconds or an HTTP date; zero when v is
// neither, or asks for no wait.
func readRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	var wait time.Duration
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		wait = time.Duration(min(n, int64(maxRetryAfter/time.Second))) * time.Second
	} else if at, err := http.ParseTime(v); err == nil {
		wait = at.Sub(now)
	}
	return min(max(wait, 0), maxRetryAfter)
}

// answerFault is what a provider says of a failure. It decides the class of the
// Problem, and nothing of it goes out.
type answerFault struct {
	words     string // its message
	typ, code string // in lower case
}

// readAnswerFault reads the shapes claw knows: an error object, a bare string
// with its error_type, the same fields at the top level, a detail, plain text.
func readAnswerFault(body []byte) answerFault {
	type fields struct {
		Error     json.RawMessage `json:"error"`
		Message   json.RawMessage `json:"message"`
		Detail    json.RawMessage `json:"detail"`
		Type      json.RawMessage `json:"type"`
		Code      json.RawMessage `json:"code"`
		ErrorType json.RawMessage `json:"error_type"`
	}
	read := func(v fields) answerFault {
		f := answerFault{
			words: strings.TrimSpace(looseAnswerText(v.Message) + "\n" + looseAnswerText(v.Detail)),
			typ:   strings.ToLower(looseAnswerText(v.Type)),
			code:  strings.ToLower(looseAnswerText(v.Code)),
		}
		if f.typ == "" {
			f.typ = strings.ToLower(looseAnswerText(v.ErrorType))
		}
		return f
	}
	var v fields
	if json.Unmarshal(body, &v) != nil {
		return answerFault{words: string(body)}
	}
	if emptyAnswerValue(v.Error) {
		return read(v)
	}
	var inner fields
	if json.Unmarshal(v.Error, &inner) == nil {
		return read(inner)
	}
	f := read(v)
	f.words = looseAnswerText(v.Error)
	return f
}

// status is the HTTP status of a failure told inside a 200, 502 when it names
// none.
func (f answerFault) status() int {
	if n, err := strconv.Atoi(f.code); err == nil && n >= 400 && n <= 599 {
		if n == http.StatusBadRequest && f.typ == "badrequesterror" {
			// vLLM says this of any exception raised once the answer started.
			return http.StatusBadGateway
		}
		return n
	}
	for _, label := range []string{f.code, f.typ} {
		if n, ok := answerFaultStatus[label]; ok {
			return n
		}
	}
	return http.StatusBadGateway
}

var answerFaultStatus = map[string]int{
	"invalid_request_error": 400, "invalid_prompt": 400, "validation": 400,
	"authentication_error": 401, "invalid_api_key": 401,
	"permission_error": 403,
	"not_found_error":  404, "model_not_found": 404,
	"rate_limit_error": 429, "rate_limit_exceeded": 429,
	"overloaded_error": 503, "overloaded": 503, "server_is_overloaded": 503,
}

// noMoneyLabels are the types and codes of an account that cannot pay.
var noMoneyLabels = []string{
	"insufficient_quota", "budget_exceeded", "billing_error", "billing_hard_limit_reached", "credit_balance_exhausted",
}

// The words by which a class is recognized, in lower case. Those of images and
// schemas are the ones claw classifies (pkg/claw/internal/api/errors.go).
var (
	contextWords = []string{
		"context_length_exceeded", "context length", "context window", "maximum model length",
		"prompt is too long", "input is too long", "`max_new_tokens` must be <=",
	}
	imageWords  = []string{"is not a multimodal model", "image_url is only supported by certain models", "at most 0 image(s)"}
	schemaWords = []string{"xgrammar", "grammar error"}
)

// problem classifies the failure of a call answered with status.
func (f answerFault) problem(status, window int) *Problem {
	says := func(words []string) bool {
		low := strings.ToLower(f.words)
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(low, w) })
	}
	switch {
	case status == http.StatusPaymentRequired,
		slices.Contains(noMoneyLabels, f.typ), slices.Contains(noMoneyLabels, f.code):
		// The first words are those claw reads as a spend ceiling in a stream,
		// where it does not look at the type.
		return &Problem{Status: 402, Type: typeBudget, Code: "budget_exceeded",
			Message: "Budget has been exceeded! The gateway's account at the provider has no credit left."}
	case f.code == "context_length_exceeded":
		return problemContext(window)
	case status == 401, status == 403, status == 404:
		return &Problem{Status: 502, Type: typeServer, Code: "provider_misconfigured",
			Message: "The provider does not accept the gateway's configuration for this model. An administrator of the gateway must correct it."}
	case status == 429:
		return &Problem{Status: 429, Type: typeRateLimit, Code: "rate_limit_exceeded",
			Message: "The provider is receiving too many requests. Try again later."}
	}
	// Some servers answer 500 to what the request alone explains.
	if status == 400 || status == 413 || status == 422 || status >= 500 {
		switch {
		case says(contextWords):
			return problemContext(window)
		case says(imageWords):
			return &Problem{Status: 400, Type: typeInvalidRequest, Code: "image_not_supported",
				Message: "The model is not a multimodal model: it takes no image."}
		case says(schemaWords):
			return &Problem{Status: 400, Type: typeInvalidRequest, Code: "schema_not_supported",
				Message: "Grammar error: the provider cannot compile a JSON schema of the request."}
		}
	}
	switch status {
	case 400, 422:
		return &Problem{Status: status, Type: typeInvalidRequest, Code: "request_refused",
			Message: "The provider refused the request as invalid."}
	case 413: // in words claw compacts on
		return &Problem{Status: 413, Type: typeInvalidRequest, Code: "request_too_large",
			Message: "The request is too large for the provider."}
	case 408, 504, 522, 524:
		return &Problem{Status: 504, Type: typeServer, Code: "provider_timeout",
			Message: "The provider took too long to answer."}
	case 409:
		return &Problem{Status: 409, Type: typeServer, Code: "provider_conflict",
			Message: "The provider could not serve the request at this time. Try again."}
	case 425, 503, 529:
		return &Problem{Status: 503, Type: typeServer, Code: "provider_unavailable",
			Message: "The provider is not available at this time. Try again later."}
	}
	return problemProvider()
}

func problemContext(window int) *Problem {
	return &Problem{Status: 400, Type: typeInvalidRequest, Code: "context_length_exceeded",
		Message: fmt.Sprintf("context_length_exceeded: the input and the output of the call exceed the model's context window of %d tokens.", window)}
}

func problemProvider() *Problem {
	return &Problem{Status: 502, Type: typeServer, Code: "provider_error", Message: "The provider failed to answer."}
}

func problemAnswerCut() *Problem {
	return &Problem{Status: 502, Type: typeServer, Code: "provider_answer_cut", Message: "The provider's answer stopped before its end."}
}

func problemAnswerTooLarge() *Problem {
	return &Problem{Status: 502, Type: typeServer, Code: "provider_answer_too_large", Message: "The provider's answer is larger than the gateway accepts."}
}

func problemAnswerUnreadable() *Problem {
	return &Problem{Status: 502, Type: typeServer, Code: "provider_answer_unreadable", Message: "The provider's answer is not a completion."}
}

// absentAnswerValue reports a field that is missing or null.
func absentAnswerValue(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

// looseAnswerText is a string, or the JSON text of any other value.
func looseAnswerText(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) == nil { // null is empty
		return s
	}
	return string(raw)
}

// emptyAnswerValue reports a value that carries nothing, which servers put in
// the error field of a healthy chunk: null, false, "", 0, [], or an object
// whose fields are all empty.
func emptyAnswerValue(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var v any
	return json.Unmarshal(raw, &v) == nil && emptyAnswerField(v)
}

func emptyAnswerField(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case bool:
		return !v
	case string:
		return strings.TrimSpace(v) == ""
	case float64:
		return v == 0
	case []any:
		return len(v) == 0
	case map[string]any:
		for _, field := range v {
			if !emptyAnswerField(field) {
				return false
			}
		}
		return true
	}
	return false
}
