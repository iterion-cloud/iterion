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

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

// Certify sends target t of provider p the calls most likely to use more than
// their bound, and returns t certified. A target serves nothing before that:
// the budgets hold only as far as the bound does (ADR-196, decision 4). The
// calls cost what a few small calls do; the one that passes the window must be
// refused, and costs a whole window if it is not.
//
// It takes the path of a real call: the same reading, the same bound, the same
// bytes sent and the same reading of the answer.
func Certify(ctx context.Context, transport http.RoundTripper, sealer seal.Sealer, p catalog.Provider, t catalog.Target) (catalog.Target, error) {
	if _, ok := t.Prices.Rates(); !ok {
		return t, errors.New("proxy: certify: a price is unknown")
	}
	var errs []error
	for _, probe := range probes(t) {
		if _, err := probe.run(ctx, transport, sealer, p, t); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", probe.name, err))
		}
	}
	if t.Images == catalog.ImagesInWindow {
		if err := imagesCount(ctx, transport, sealer, p, t); err != nil {
			errs = append(errs, fmt.Errorf("an image: %w", err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return t, fmt.Errorf("proxy: certify %s at %s: %w", t.Upstream, p.ID, err)
	}
	t.Certified = t.Digest(p.BaseURL)
	return t, nil
}

// imagesCount proves an image is billed among the input tokens, which the window
// bounds: the same call reports more of them with an image than without.
func imagesCount(ctx context.Context, transport http.RoundTripper, sealer seal.Sealer, p catalog.Provider, t catalog.Target) error {
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewGray(image.Rect(0, 0, 256, 256))); err != nil {
		return err
	}
	ask := func(parts ...any) (*catalog.Usage, error) {
		parts = append([]any{map[string]any{"type": "text", "text": "What is this?"}}, parts...)
		q := probe{body: map[string]any{"model": "probe", "max_tokens": min(16, t.MaxOutput), "messages": []any{map[string]any{"role": "user", "content": parts}}}}
		return q.run(ctx, transport, sealer, p, t)
	}
	without, err := ask()
	if err != nil {
		return fmt.Errorf("the call without it: %w", err)
	}
	with, err := ask(map[string]any{"type": "image_url", "image_url": map[string]any{
		"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(picture.Bytes())}})
	if err != nil {
		return err
	}
	if with.Input <= without.Input {
		return fmt.Errorf("the provider reports %d tokens in with it and %d without: it is billed elsewhere, or not seen", with.Input, without.Input)
	}
	return nil
}

type probe struct {
	name string
	body map[string]any
	// refused is whether the provider must refuse it.
	refused bool
}

func probes(t catalog.Target) []probe {
	user := func(text string) []any { return []any{map[string]any{"role": "user", "content": text}} }
	small := min(16, t.MaxOutput)
	with := func(messages []any, more map[string]any) map[string]any {
		b := map[string]any{"model": "probe", "messages": messages, "max_tokens": small}
		for k, v := range more {
			b[k] = v
		}
		return b
	}
	// Characters no tokenizer has a word for, then some that a tokenizer may
	// normalize into several others.
	dense := strings.Repeat("\u16a0\u2d30\U00010330\u4e28\ua015\u0f3c~\u200b|\u0e4f", 100)
	grows := strings.Repeat("\U0001d160\ufdfa\u00e9<&", 100)
	turns := []any{}
	for i := range 200 {
		turns = append(turns, map[string]any{"role": []string{"user", "assistant"}[i%2], "content": "a"})
	}
	turns = append(turns, map[string]any{"role": "user", "content": "a"})
	tool := func(name, description string, parameters json.RawMessage) any {
		return map[string]any{"type": "function", "function": map[string]any{"name": name, "description": description, "parameters": parameters}}
	}
	empty := json.RawMessage(`{"type":"object","properties":{}}`)
	tools := []any{}
	for i := range 40 {
		tools = append(tools, tool(fmt.Sprintf("t%d", i), "", empty))
	}
	// What a template writes again in its own way: numbers, brackets, short
	// properties, escapes, and the name of a function beside each result.
	numbers := json.RawMessage(`{"type":"object","properties":{"a":{"enum":[` + strings.Repeat("1e15,", 200) + `1]}}}`)
	brackets := json.RawMessage(`{"type":"object","properties":{"a":{"enum":[` + strings.Repeat("[1],", 200) + `1]}}}`)
	var short strings.Builder
	for i := range 200 {
		fmt.Fprintf(&short, `"p%d":{"type":"null"},`, i)
	}
	properties := json.RawMessage(`{"type":"object","properties":{` + short.String() + `"z":{"type":"null"}}}`)
	name := strings.Repeat("long_name_", 6)
	results := user("a")
	for i := range 50 {
		id := fmt.Sprintf("c%d", i)
		results = append(results,
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
				"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": `{"a":"` + grows[:12] + `"}`}}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": "a"})
	}
	long := func(more map[string]any) map[string]any {
		return with(user("Write a very long story, and think about it for as long as you can."), more)
	}
	all := []probe{
		{name: "dense text", body: with(user(dense), nil)},
		{name: "many short messages", body: with(turns, nil)},
		{name: "text that grows", body: with(user(grows), nil)},
		{name: "many tools", body: with(user("a"), map[string]any{"tools": tools})},
		{name: "a schema of numbers", body: with(user("a"), map[string]any{"tools": []any{tool("t", grows, numbers)}})},
		{name: "a schema of brackets", body: with(user("a"), map[string]any{"tools": []any{tool("t", "", brackets)}})},
		{name: "a schema of short properties", body: with(user("a"), map[string]any{"tools": []any{tool("t", "", properties)}})},
		{name: "many results of a long name", body: with(results, map[string]any{"tools": []any{tool(name, "", empty)}})},
		{name: "an output schema", body: with(user("a"), map[string]any{"response_format": map[string]any{
			"type": "json_schema", "json_schema": map[string]any{"name": "s", "schema": map[string]any{
				"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}, "required": []string{"a"}, "additionalProperties": false,
			}},
		}})},
		{name: "a capped output", body: long(nil)},
		{name: "a capped output, streamed", body: with(user("Count from one to a thousand."), map[string]any{"stream": true})},
		// Eight bytes a token is more than any text of words needs.
		{name: "a call past the window", refused: true, body: with(user(words(8*t.Window)), nil)},
	}
	// A server may count or cap the reasoning of each effort in its own way.
	for _, effort := range t.Efforts {
		all = append(all, probe{name: "a capped output at the effort " + effort, body: long(map[string]any{"reasoning_effort": effort})})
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

// run returns what the call used, nil for one that is rightly refused.
func (q probe) run(ctx context.Context, transport http.RoundTripper, sealer seal.Sealer, p catalog.Provider, t catalog.Target) (*catalog.Usage, error) {
	raw, err := json.Marshal(q.body)
	if err != nil {
		return nil, err
	}
	req, prob := ParseRequest(raw)
	if prob != nil {
		return nil, prob
	}
	b, prob := req.Bound(t)
	if prob != nil {
		return nil, prob
	}
	hr, load, err := outgoing(ctx, sealer, p, t, req, b)
	if err != nil {
		return nil, err
	}
	resp, err := transport.RoundTrip(hr.WithContext(ctx))
	load.answered()
	if err != nil {
		return nil, errors.New(netFailure(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusal))
		prob, usage := Refusal(resp.StatusCode, resp.Header, body, t.Window)
		switch {
		case !q.refused:
			return nil, fmt.Errorf("the provider answered %d (%s)", resp.StatusCode, prob.Code)
		case usage != nil:
			return nil, errors.New("the provider refused it and bills it")
		case prob.Code != "context_length_exceeded":
			return nil, fmt.Errorf("refused with %d, not for its length (%s)", resp.StatusCode, prob.Code)
		}
		return nil, nil
	}
	o := carry(&nowhere{}, resp, req.Stream, true, t.Window, func(Outcome) {})
	switch {
	case q.refused:
		return nil, errors.New("the provider took it: its window is not the one declared")
	case o.Problem != nil:
		return nil, fmt.Errorf("its answer failed (%s)", o.Problem.Code)
	case o.Usage == nil:
		return nil, errors.New("the provider reports no usage that can be counted")
	case o.Usage.Input > b.Input || o.Usage.Output > b.Output || o.Usage.Input+o.Usage.Output > b.Window:
		return nil, fmt.Errorf("it used %d tokens in and %d out, for a bound of %d and %d", o.Usage.Input, o.Usage.Output, b.Input, b.Output)
	}
	return o.Usage, nil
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
