package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

// Certify sends target t of provider p the calls most likely to use more than
// their bound, and returns t certified. A target serves nothing before that:
// the budgets hold only as far as the bound does (ADR-196, decision 4). It makes
// some hundred small calls, for a few cents; the one that passes the window must
// be refused, and costs a whole window if it is not.
//
// It takes the path of a real call: the same reading, the same bound, the same
// bytes sent and the same reading of the answer.
func Certify(ctx context.Context, transport http.RoundTripper, sealer seal.Sealer, p catalog.Provider, t catalog.Target) (catalog.Target, error) {
	if _, ok := t.Prices.Rates(); !ok {
		return t, errors.New("proxy: certify: a price is unknown")
	}
	if t.Window > maxProvedWindow {
		return t, fmt.Errorf("proxy: certify %s at %s: a window of %d tokens cannot be proved: no request passes it (%d at most)", t.Upstream, p.ID, t.Window, maxProvedWindow)
	}
	c := certifier{transport: transport, sealer: sealer, p: p, t: t}
	var errs []error
	check := func(name string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	for _, g := range growths() {
		check(g.name, c.grows(ctx, g))
		if len(errs) == 5 { // a wrong key fails them all
			return t, fmt.Errorf("proxy: certify %s at %s: stopped after five failures: %w", t.Upstream, p.ID, errors.Join(errs...))
		}
	}
	for _, q := range probes(t) {
		_, _, err := c.ask(ctx, q.body)
		check(q.name, err)
	}
	check("a call past the window", c.refuses(ctx, asking(says(words(bytesPerToken*t.Window)))))
	if t.Images == catalog.ImagesInWindow {
		check("an image", c.countsImages(ctx))
	}
	if err := errors.Join(errs...); err != nil {
		return t, fmt.Errorf("proxy: certify %s at %s: %w", t.Upstream, p.ID, err)
	}
	t.Certified = t.Digest(p.BaseURL)
	return t, nil
}

const (
	// bytesPerToken is more than any text of words needs.
	bytesPerToken = 8
	// maxProvedWindow is the largest window a request of the default MaxBody
	// can pass.
	maxProvedWindow = 32 << 20 / bytesPerToken
)

type certifier struct {
	transport http.RoundTripper
	sealer    seal.Sealer
	p         catalog.Provider
	t         catalog.Target
}

// growth is a request made of n times the same thing.
type growth struct {
	name string
	most int
	body func(n int) jsonObject
}

// grows sends g in two sizes. What it uses more must stay within what is held
// more: one size alone would pass on the target's allowance, which is fixed,
// while a client can send any size.
func (c certifier) grows(ctx context.Context, g growth) error {
	n := g.most
	for ; ; n /= 2 {
		if n < 10 {
			return errors.New("the window is too small to measure it")
		}
		if _, b, err := c.bound(g.body(n)); err != nil {
			return err
		} else if b.Input < c.t.Window-b.Output {
			break
		}
	}
	less, held, err := c.ask(ctx, g.body(n/5))
	if err != nil {
		return err
	}
	more, heldMore, err := c.ask(ctx, g.body(n))
	if err != nil {
		return err
	}
	if used, room := more.Input-less.Input, heldMore.Input-held.Input; used > room {
		return fmt.Errorf("%d of them use %d tokens more than %d, for %d held", n, used, n/5, room)
	}
	return nil
}

type jsonObject = map[string]any

func says(text string) []any { return []any{jsonObject{"role": "user", "content": text}} }

// asking is a request with these messages, and more fields.
func asking(messages []any, more ...jsonObject) jsonObject {
	b := jsonObject{"model": "probe", "messages": messages, "max_tokens": 16}
	for _, m := range more {
		for k, v := range m {
			b[k] = v
		}
	}
	return b
}

// growths are what a tokenizer or a chat template can make longer than it was
// received.
func growths() []growth {
	tool := func(name, description, parameters string) any {
		return jsonObject{"type": "function", "function": jsonObject{"name": name, "description": description, "parameters": json.RawMessage(parameters)}}
	}
	tools := func(all ...any) jsonObject { return jsonObject{"tools": all} }
	const empty = `{"type":"object","properties":{}}`
	call := func(id, name string, arguments jsonObject) any {
		text, _ := asAClientWrites(arguments) // strings always marshal
		return jsonObject{"role": "assistant", "content": nil, "tool_calls": []any{jsonObject{
			"id": id, "type": "function", "function": jsonObject{"name": name, "arguments": strings.TrimSpace(string(text))}}}}
	}
	result := func(id string) any { return jsonObject{"role": "tool", "tool_call_id": id, "content": "a"} }
	schema := func(name string, most int, properties func(n int) string) growth {
		return growth{name, most, func(n int) jsonObject {
			return asking(says("a"), tools(tool("t", "", `{"type":"object","properties":{`+properties(n)+`}}`)))
		}}
	}

	var all []growth
	// Characters no tokenizer has a word for, that one may normalize into
	// several, or that a template may escape, those JSON escapes once included.
	for _, r := range "\u16a0\U00010330\U0001d160\ufdfa\u00e9\U0001f600<&\\\"\n" {
		text := func(n int) string { return strings.Repeat(string(r), n) }
		most := 1200 / utf8.RuneLen(r)
		all = append(all,
			growth{fmt.Sprintf("%U in a message", r), most, func(n int) jsonObject { return asking(says(text(n))) }},
			growth{fmt.Sprintf("%U in a tool", r), most, func(n int) jsonObject {
				return asking(says("a"), tools(tool("t", text(n), empty)))
			}},
			growth{fmt.Sprintf("%U in a call's arguments", r), most, func(n int) jsonObject {
				return asking(append(says("a"), call("c", "t", jsonObject{"a": text(n)}), result("c")), tools(tool("t", "", empty)))
			}},
		)
	}
	return append(all,
		growth{"messages", 100, func(n int) jsonObject {
			turns := says("a")
			for range n {
				turns = append(turns, jsonObject{"role": "assistant", "content": "a"}, jsonObject{"role": "user", "content": "a"})
			}
			return asking(turns)
		}},
		growth{"tools", 40, func(n int) jsonObject {
			list := make([]any, n)
			for i := range list {
				list[i] = tool(fmt.Sprintf("t%d", i), "", empty)
			}
			return asking(says("a"), tools(list...))
		}},
		growth{"results of a long name", 40, func(n int) jsonObject {
			name := strings.Repeat("long_name_", 6)
			turns := says("a")
			for i := range n {
				id := fmt.Sprintf("c%d", i)
				turns = append(turns, call(id, name, jsonObject{}), result(id))
			}
			return asking(turns, tools(tool(name, "", empty)))
		}},
		schema("numbers in a schema", 200, func(n int) string { return `"a":{"enum":[` + strings.Repeat("1e15,", n) + `1]}` }),
		schema("brackets in a schema", 200, func(n int) string { return `"a":{"enum":[` + strings.Repeat("[1],", n) + `1]}` }),
		schema("properties of a schema", 100, func(n int) string {
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, `"p%d":{"type":"null"},`, i)
			}
			return b.String() + `"z":{"type":"null"}`
		}),
		schema("depth of a schema", 50, func(n int) string {
			return `"a":{"enum":[` + strings.Repeat("[", n) + "1" + strings.Repeat("]", n) + `]}`
		}),
	)
}

type probe struct {
	name string
	body jsonObject
}

// probes are the calls whose shape matters, not their size.
func probes(t catalog.Target) []probe {
	long := says("Write a very long story, and think about it for as long as you can.")
	all := []probe{
		{"an output schema", asking(says("a"), jsonObject{"response_format": jsonObject{
			"type": "json_schema", "json_schema": jsonObject{"name": "s", "schema": jsonObject{
				"type": "object", "properties": jsonObject{"a": jsonObject{"type": "string"}}, "required": []string{"a"}, "additionalProperties": false,
			}},
		}})},
		{"a capped output", asking(long)},
		{"a capped output, streamed", asking(long, jsonObject{"stream": true})},
	}
	// A server may count or cap the reasoning of each effort in its own way. The
	// growths are measured at the default one: an effort adds an instruction,
	// which the allowance holds, and one that changed how a prompt is written
	// would stop the target at its first call past the bound.
	for _, effort := range t.Efforts {
		all = append(all, probe{"a capped output at the effort " + effort, asking(long, jsonObject{"reasoning_effort": effort})})
	}
	return all
}

// words is ordinary text of about n bytes, without a repetition a tokenizer
// could fold.
func words(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "word %d and ", i*7919)
	}
	return b.String()
}

// countsImages proves an image is billed among the input tokens, which the
// window bounds: the same call reports more of them with an image than without.
// That the window is held is proved with text alone; a provider that counts the
// tokens of images and does not refuse them past its window is stopped at its
// first overrun.
func (c certifier) countsImages(ctx context.Context) error {
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewGray(image.Rect(0, 0, 256, 256))); err != nil {
		return err
	}
	text := jsonObject{"type": "text", "text": "What is this?"}
	drawn := jsonObject{"type": "image_url", "image_url": jsonObject{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(picture.Bytes())}}
	without, _, err := c.ask(ctx, asking([]any{jsonObject{"role": "user", "content": []any{text}}}))
	if err != nil {
		return fmt.Errorf("the call without it: %w", err)
	}
	with, _, err := c.ask(ctx, asking([]any{jsonObject{"role": "user", "content": []any{text, drawn}}}))
	if err != nil {
		return err
	}
	if with.Input <= without.Input {
		return fmt.Errorf("the provider reports %d tokens in with it and %d without: it is billed elsewhere, or not seen", with.Input, without.Input)
	}
	return nil
}

// asAClientWrites is v in JSON without the escapes Go adds to some marks: they
// would count more bytes than the marks have, and hide what a template adds.
func asAClientWrites(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return b.Bytes(), err
}

// bound reads body as a client's, and bounds it.
func (c certifier) bound(body jsonObject) (*Request, Bound, error) {
	raw, err := asAClientWrites(body)
	if err != nil {
		return nil, Bound{}, err
	}
	req, prob := ParseRequest(raw)
	if prob != nil {
		return nil, Bound{}, prob
	}
	req.Output = min(req.Output, c.t.MaxOutput)
	b, prob := req.Bound(c.t)
	if prob != nil {
		return nil, Bound{}, prob
	}
	return req, b, nil
}

func (c certifier) send(ctx context.Context, body jsonObject) (*http.Response, *Request, Bound, error) {
	req, b, err := c.bound(body)
	if err != nil {
		return nil, nil, b, err
	}
	hr, load, err := outgoing(ctx, c.sealer, c.p, c.t, req, b)
	if err != nil {
		return nil, nil, b, err
	}
	resp, err := c.transport.RoundTrip(hr.WithContext(ctx))
	load.answered()
	if err != nil {
		return nil, nil, b, errors.New(netFailure(err))
	}
	return resp, req, b, nil
}

// ask returns what body used, which must stay within its bound, and the bound.
func (c certifier) ask(ctx context.Context, body jsonObject) (*catalog.Usage, Bound, error) {
	resp, req, b, err := c.send(ctx, body)
	if err != nil {
		return nil, b, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusal))
		prob, _ := Refusal(resp.StatusCode, resp.Header, text, c.t.Window)
		return nil, b, fmt.Errorf("the provider answered %d (%s)", resp.StatusCode, prob.Code)
	}
	o := carry(&nowhere{}, resp, req.Stream, true, c.t.Window, func(Outcome) {})
	switch {
	case o.Problem != nil:
		return nil, b, fmt.Errorf("its answer failed (%s)", o.Problem.Code)
	case o.Usage == nil:
		return nil, b, errors.New("the provider reports no usage that can be counted")
	case b.passed((*ledger.Usage)(o.Usage)):
		return nil, b, fmt.Errorf("it used %d tokens in and %d out, for a bound of %d and %d", o.Usage.Input, o.Usage.Output, b.Input, b.Output)
	}
	return o.Usage, b, nil
}

// refuses fails unless the provider refuses body for its length, for free.
func (c certifier) refuses(ctx context.Context, body jsonObject) error {
	resp, _, _, err := c.send(ctx, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return errors.New("the provider took it: its window is not the one declared")
	}
	text, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusal))
	prob, usage := Refusal(resp.StatusCode, resp.Header, text, c.t.Window)
	switch {
	case usage != nil || unclearUsage(text):
		return errors.New("the provider refused it and bills it")
	case prob.Code != "context_length_exceeded":
		return fmt.Errorf("refused with %d, not for its length (%s)", resp.StatusCode, prob.Code)
	}
	return nil
}

// nowhere is the client of a certification.
type nowhere struct{ h http.Header }

func (n *nowhere) Header() http.Header {
	if n.h == nil {
		n.h = http.Header{}
	}
	return n.h
}
func (*nowhere) Write(b []byte) (int, error) { return len(b), nil }
func (*nowhere) WriteHeader(int)             {}
func (*nowhere) Flush()                      {}
