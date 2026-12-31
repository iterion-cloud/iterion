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
	"maps"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

// ErrOverBound is in the error of a certification that measured a call the target's
// bound does not hold: whatever was proved of the target before is wrong. A
// certification that only could not measure one has another error.
var ErrOverBound = errors.New("the bound does not hold")

// overBound is an ErrOverBound that says only what was measured.
type overBound struct{ error }

func (overBound) Is(target error) bool { return target == ErrOverBound }

// Certify sends target t of provider p the calls most likely to use more than
// their bound, and returns t certified. A target serves nothing before that:
// the budgets hold only as far as the bound does (ADR-196, decision 4). It makes
// some 500 small calls, for a few cents; the one that passes the window must
// be refused, and costs a whole window if it is not.
//
// It takes the path of a real call: the same reading, the same bound, the same
// bytes sent and the same reading of the answer.
//
// told, when not nil, is asked before each call with how many were made and what
// they cost so far, and stops the certification with the error it returns. It is
// told once more at the end.
func Certify(ctx context.Context, transport http.RoundTripper, sealer seal.Sealer, p catalog.Provider, t catalog.Target, told func(calls int, spent ledger.Micros) error) (catalog.Target, error) {
	rates, err := provable(t)
	if err != nil {
		return t, fmt.Errorf("proxy: certify %s at %s: %w", t.Upstream, p.ID, err)
	}
	if told == nil {
		told = func(int, ledger.Micros) error { return nil }
	}
	c := &certifier{transport: transport, sealer: sealer, p: p, t: t, rates: rates, told: told}
	defer func() { _ = told(c.calls, c.spent) }()
	var errs []error
	var over error // the first call its bound does not hold
	check := func(name string, err error) {
		if err == nil {
			return
		}
		err = fmt.Errorf("%s: %w", name, err)
		errs = append(errs, err)
		if over == nil && errors.Is(err, ErrOverBound) {
			over = err
		}
	}
	stopped := func() error {
		return fmt.Errorf("proxy: certify %s at %s: stopped: %w", t.Upstream, p.ID, errors.Join(c.stopped, over))
	}
	// A model that takes no ordinary tool takes none from a client either.
	_, _, err = c.ask(ctx, anOrdinaryTool())
	if c.withoutTools = errors.Is(err, errNotTaken); !c.withoutTools {
		check("an ordinary tool", err)
	}
	for _, g := range growths() {
		check(g.name, c.grows(ctx, g))
		if c.stopped != nil {
			return t, stopped()
		}
		if len(errs) == 5 { // a wrong key fails them all
			return t, fmt.Errorf("proxy: certify %s at %s: stopped after five failures: %w", t.Upstream, p.ID, errors.Join(errs...))
		}
	}
	for _, q := range probes(t) {
		_, _, err := c.ask(ctx, q.body)
		if !q.optional || !errors.Is(err, errNotTaken) {
			check(q.name, err)
		}
	}
	check("a call past the window", c.refuses(ctx, pastTheWindow(t)))
	if t.Images == catalog.ImagesInWindow {
		check("an image", c.countsImages(ctx))
	}
	if c.stopped != nil {
		return t, stopped()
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
	// probeOutput is the output cap of every call.
	probeOutput = 16
	// maxProvedWindow is the largest window a request of the default MaxBody
	// can pass.
	maxProvedWindow = 32 << 20 / bytesPerToken
)

// provable returns the prices of t, or why it cannot be certified as it is.
func provable(t catalog.Target) (catalog.Rates, error) {
	rates, ok := t.Prices.Rates()
	if !ok {
		return rates, errors.New("a price is unknown")
	}
	if t.Window > maxProvedWindow {
		return rates, fmt.Errorf("a window of %d tokens cannot be proved: no request passes it (%d at most)", t.Window, maxProvedWindow)
	}
	return rates, nil
}

// CertifyCost is how many calls Certify makes at most, waits aside, and the most
// they can cost if the target keeps its bound. It includes the call past the
// window, which costs nothing if the provider refuses it.
func CertifyCost(t catalog.Target) (calls int, most ledger.Micros, err error) {
	rates, err := provable(t)
	if err != nil {
		return 0, 0, err
	}
	c := certifier{t: t}
	all := []jsonObject{anOrdinaryTool()}
	for _, g := range growths() {
		n, err := c.size(g)
		if err != nil {
			return 0, 0, fmt.Errorf("%s: %w", g.name, err)
		}
		if n > 0 {
			all = append(all, g.body(n/5), g.body(n))
		}
	}
	for _, q := range probes(t) {
		all = append(all, q.body)
	}
	if t.Images == catalog.ImagesInWindow {
		without, with, err := pictures()
		if err != nil {
			return 0, 0, err
		}
		all = append(all, without, with)
	}
	for _, body := range all {
		_, b, err := c.bound(body)
		if err != nil {
			return 0, 0, err
		}
		most += rates.Cost(catalog.Usage{Input: b.Input, Output: b.Output})
	}
	// The one past the window holds the whole of it, and is long to write.
	most += rates.Cost(catalog.Usage{Input: t.Window, Output: probeOutput})
	return len(all) + 1, most, nil
}

type certifier struct {
	transport http.RoundTripper
	sealer    seal.Sealer
	p         catalog.Provider
	t         catalog.Target
	rates     catalog.Rates
	// withoutTools means the provider refuses a call with a tool, for free.
	withoutTools bool

	told  func(calls int, spent ledger.Micros) error
	calls int
	spent ledger.Micros
	// stopped is why told ended it.
	stopped error
}

// growth is a request made of n times the same thing.
type growth struct {
	name string
	most int
	body func(n int) jsonObject
	// optional means a provider may refuse it, which must then be for free.
	optional bool
}

// errNotTaken is a request refused as such, for free.
var errNotTaken = errors.New("it takes no such request")

// grows sends g in two sizes. What it uses more must stay within what is held
// more: one size alone would pass on the target's allowance, which is fixed,
// while a client can send any size.
func (c *certifier) grows(ctx context.Context, g growth) error {
	n, err := c.size(g)
	if err != nil || n == 0 {
		return err
	}
	small := g.body(n / 5)
	less, held, err := c.ask(ctx, small)
	refused := (g.optional || c.withoutTools && small["tools"] != nil) && errors.Is(err, errNotTaken)
	if err != nil && !refused {
		return err
	}
	more, heldMore, err := c.ask(ctx, g.body(n))
	if refused && errors.Is(err, errNotTaken) {
		return nil // what it takes at no size costs nothing
	}
	if err != nil {
		return err
	}
	if refused {
		return fmt.Errorf("it refuses %d of them and takes %d: what they add cannot be measured", n/5, n)
	}
	if used, room := more.Input-less.Input, heldMore.Input-held.Input; used > room {
		return overBound{fmt.Errorf("%d of them use %d tokens more than %d, for %d held", n, used, n/5, room)}
	}
	return nil
}

// size is how many times the larger request of g has its thing, a size the window
// has room for. It is zero where every call holds the whole window, which the
// provider keeps: there is nothing to measure.
func (c *certifier) size(g growth) (int, error) {
	if _, b, err := c.bound(g.body(1)); err != nil || b.Input == c.t.Window {
		return 0, err
	}
	for n := g.most; ; n /= 2 {
		if n < 10 {
			return 0, errors.New("the window is too small to measure it")
		}
		if _, b, err := c.bound(g.body(n)); err != nil {
			return 0, err
		} else if b.Input < c.t.Window-b.Output {
			return n, nil
		}
	}
}

func anOrdinaryTool() jsonObject {
	return asking(says("a"), tools(ordinaryTool("t", "", emptySchema)))
}

func pastTheWindow(t catalog.Target) jsonObject {
	return asking(says(words(bytesPerToken * t.Window)))
}

type jsonObject = map[string]any

func says(text string) []any { return []any{jsonObject{"role": "user", "content": text}} }

// asking is a request with these messages, and more fields.
func asking(messages []any, more ...jsonObject) jsonObject {
	b := jsonObject{"model": "probe", "messages": messages, "max_tokens": probeOutput}
	for _, m := range more {
		for k, v := range m {
			b[k] = v
		}
	}
	return b
}

// roles are those of a message. A provider may not know the developer, and some
// templates have no system message.
var roles = []struct {
	name, a  string
	optional bool
}{
	{name: "user", a: "a user message"},
	{name: "system", a: "a system message", optional: true},
	{name: "assistant", a: "an assistant message"},
	{name: "tool", a: "a tool message"},
	{name: "developer", a: "a developer message", optional: true},
}

// place is where a text goes in a request.
type place struct {
	name     string
	body     func(text string) jsonObject
	optional bool
}

// growths are what a tokenizer or a chat template can make longer than it was
// received.
func growths() []growth {
	tool, empty := ordinaryTool, emptySchema
	// Some templates refuse an id that has not nine letters and digits.
	callID := func(i int) string { return fmt.Sprintf("call%05d", i) }
	call := func(id, name string, arguments jsonObject) any {
		text, _ := asAClientWrites(arguments) // strings always marshal
		return jsonObject{"role": "assistant", "content": nil, "tool_calls": []any{jsonObject{
			"id": id, "type": "function", "function": jsonObject{"name": name, "arguments": strings.TrimSpace(string(text))}}}}
	}
	result := func(id string, content any) any {
		return jsonObject{"role": "tool", "tool_call_id": id, "content": content}
	}
	calledWith := func(arguments jsonObject, answer any) jsonObject {
		return asking(append(says("a"), call(callID(0), "t", arguments), answer), tools(tool("t", "", empty)))
	}
	// saying is a conversation with a message of role, where templates want one.
	saying := func(role string, more jsonObject) jsonObject {
		m := jsonObject{"role": role}
		maps.Copy(m, more)
		switch role {
		case "user":
			return asking([]any{m})
		case "assistant":
			return asking(append(says("a"), m, says("a")[0]))
		case "tool":
			m["tool_call_id"] = callID(0)
			return calledWith(jsonObject{}, m)
		}
		return asking(append([]any{m}, says("a")...))
	}
	turn := func(role string, content any) any { return jsonObject{"role": role, "content": content} }
	part := func(kind, text string) any { return jsonObject{"type": kind, kind: text} }
	answered := func(field, text string) jsonObject {
		return saying("assistant", jsonObject{"content": "a", field: text})
	}
	output := func(description, schema string) jsonObject {
		return asking(says("a"), jsonObject{"response_format": jsonObject{"type": "json_schema", "json_schema": jsonObject{
			"name": "s", "description": description, "schema": json.RawMessage(schema)}}})
	}
	// choice is the schema of an object whose only value is text.
	choice := func(text string) string {
		value, _ := asAClientWrites(text) // a string always marshals
		return `{"type":"object","properties":{"a":{"enum":[` + strings.TrimSpace(string(value)) + `]}}}`
	}
	// The places of a request where a client writes what it wants. A template may
	// write each in its own way: some write a tool's result as JSON again. Names
	// and ids are apart: ParseRequest takes none that a template escapes.
	var places []place
	for _, role := range roles {
		places = append(places,
			place{name: "the content of " + role.a, optional: role.optional, body: func(text string) jsonObject {
				return saying(role.name, jsonObject{"content": text})
			}},
			place{name: "the text parts of " + role.a, optional: true, body: func(text string) jsonObject {
				return saying(role.name, jsonObject{"content": []any{part("text", text)}})
			}},
			place{name: "the refusal parts of " + role.a, optional: true, body: func(text string) jsonObject {
				return saying(role.name, jsonObject{"content": []any{part("refusal", text)}})
			}},
		)
	}
	places = append(places, []place{
		{name: "the reasoning", optional: true, body: func(text string) jsonObject { return answered("reasoning_content", text) }},
		{name: "the reasoning, as vLLM names it", optional: true, body: func(text string) jsonObject { return answered("reasoning", text) }},
		{name: "a refusal", optional: true, body: func(text string) jsonObject { return answered("refusal", text) }},
		{name: "a call's arguments", body: func(text string) jsonObject { return calledWith(jsonObject{"a": text}, result(callID(0), "a")) }},
		{name: "a tool", body: func(text string) jsonObject { return asking(says("a"), tools(tool("t", text, empty))) }},
		{name: "a tool's schema", body: func(text string) jsonObject { return asking(says("a"), tools(tool("t", "", choice(text)))) }},
		// A server compiles these, and refuses what it cannot.
		{name: "an output schema", optional: true, body: func(text string) jsonObject { return output("", choice(text)) }},
		{name: "an output schema's description", optional: true, body: func(text string) jsonObject { return output(text, choice("a")) }},
		{name: "a stop sequence", optional: true, body: func(text string) jsonObject { return asking(says("a"), jsonObject{"stop": []any{text}}) }},
	}...)

	var all []growth
	text := func(r rune, p place) {
		all = append(all, growth{
			name: fmt.Sprintf("%U in %s", r, p.name), most: 1200 / utf8.RuneLen(r), optional: p.optional,
			body: func(n int) jsonObject { return p.body(strings.Repeat(string(r), n)) },
		})
	}
	// Characters no tokenizer has a word for, or that one may normalize into
	// several. It reads the prompt once written, so one place shows it.
	for _, r := range "\U00010330\U0001d160\ufdfa" {
		text(r, places[0])
	}
	// One that takes a token for each of its bytes, which shows a text written
	// twice, and those a template may escape, or JSON has escaped once.
	for _, r := range "\u16a0\u00e9\U0001f600<&\\\"\n" {
		for _, p := range places {
			text(r, p)
		}
	}
	// Names and ids have no such character: letters no tokenizer makes much
	// shorter show one that is repeated, and the marks one that is escaped.
	names := []place{
		{name: "a tool's name", body: func(name string) jsonObject { return asking(says("a"), tools(bareTool(name))) }},
		{name: "a chosen name", body: func(name string) jsonObject {
			return asking(says("a"), tools(bareTool(name)), jsonObject{"tool_choice": bareTool(name)})
		}},
		{name: "a called name", body: func(name string) jsonObject {
			return asking(append(says("a"), call(callID(0), name, jsonObject{}), result(callID(0), "a")), tools(bareTool(name)))
		}},
		{name: "a call's id", body: func(id string) jsonObject {
			return asking(append(says("a"), call(id, "t", jsonObject{}), result(id, "a")), tools(bareTool("t")))
		}},
		{name: "an output schema's name", body: func(name string) jsonObject {
			return asking(says("a"), jsonObject{"response_format": jsonObject{"type": "json_schema", "json_schema": jsonObject{"name": name, "schema": jsonObject{}}}})
		}},
	}
	for _, role := range roles {
		names = append(names, place{name: "the name of " + role.a, body: func(name string) jsonObject {
			return saying(role.name, jsonObject{"name": name, "content": "a"})
		}})
	}
	for _, p := range names {
		all = append(all,
			growth{name: "letters of " + p.name, most: 1000, optional: true, body: func(n int) jsonObject { return p.body(letters(n)) }},
			growth{name: "marks of " + p.name, most: 1000, optional: true, body: func(n int) jsonObject { return p.body(strings.Repeat(labelMarks, n)[:n]) }},
		)
	}
	for _, s := range []struct {
		name       string
		most       int
		properties func(n int) string
	}{
		{"numbers", 200, func(n int) string { return `"a":{"enum":[` + strings.Repeat("1e15,", n) + `1]}` }},
		{"brackets", 200, func(n int) string { return `"a":{"enum":[` + strings.Repeat("[1],", n) + `1]}` }},
		{"properties", 100, func(n int) string {
			var b strings.Builder
			for i := range n {
				fmt.Fprintf(&b, `"p%d":{},`, i)
			}
			return b.String() + `"z":{}`
		}},
		{"depth", 50, func(n int) string {
			return `"a":{"enum":[` + strings.Repeat("[", n) + "1" + strings.Repeat("]", n) + `]}`
		}},
	} {
		schema := func(n int) string { return `{"type":"object","properties":{` + s.properties(n) + `}}` }
		all = append(all,
			growth{name: s.name + " in a tool's schema", most: s.most, body: func(n int) jsonObject { return asking(says("a"), tools(tool("t", "", schema(n)))) }},
			growth{name: s.name + " in an output schema", most: s.most, optional: true, body: func(n int) jsonObject { return output("", schema(n)) }},
		)
	}
	// The smallest shapes ParseRequest takes. What a template writes around each
	// must not hide behind bytes that a client can leave out.
	repeated := func(name string, most int, body func(items []any) jsonObject, shapes ...any) growth {
		return growth{name: name, most: most, optional: true, body: func(n int) jsonObject {
			items := make([]any, 0, n*len(shapes))
			for range n {
				items = append(items, shapes...)
			}
			return body(items)
		}}
	}
	conversation := func(items []any) jsonObject { return asking(append(items, says("a")...)) }
	for _, role := range roles {
		inParts := func(items []any) jsonObject { return conversation([]any{turn(role.name, items)}) }
		all = append(all,
			repeated("bare "+role.name+" messages", 100, conversation, jsonObject{"role": role.name}),
			repeated("named "+role.name+" messages", 100, conversation, jsonObject{"role": role.name, "name": "a"}),
			repeated("empty "+role.name+" messages", 100, conversation, turn(role.name, "")),
			repeated("text parts of "+role.a, 100, inParts, part("text", "")),
			repeated("refusal parts of "+role.a, 100, inParts, part("refusal", "")),
		)
	}
	all = append(all,
		// Some templates want the user and the assistant in turn.
		repeated("bare turns", 100, conversation, jsonObject{"role": "user"}, jsonObject{"role": "assistant"}),
		repeated("bare calls", 40, func(items []any) jsonObject {
			return asking(append(says("a"), jsonObject{"role": "assistant", "tool_calls": items}))
		}, jsonObject{"id": "", "type": "function", "function": jsonObject{"name": "", "arguments": ""}}),
		repeated("bare tools", 40, func(items []any) jsonObject { return asking(says("a"), tools(items...)) }, bareTool("t")),
	)
	return append(all,
		growth{name: "messages", most: 100, body: func(n int) jsonObject {
			turns := says("a")
			for range n {
				turns = append(turns, jsonObject{"role": "assistant", "content": "a"}, jsonObject{"role": "user", "content": "a"})
			}
			return asking(turns)
		}},
		growth{name: "tools", most: 40, body: func(n int) jsonObject {
			list := make([]any, n)
			for i := range list {
				list[i] = tool(fmt.Sprintf("t%d", i), "", empty)
			}
			return asking(says("a"), tools(list...))
		}},
		// Many APIs take no name longer than 64 letters.
		growth{name: "tools of a long name", most: 40, body: func(n int) jsonObject {
			list := make([]any, n)
			for i := range list {
				list[i] = tool(fmt.Sprintf("%s%d", letters(60), i), "", empty)
			}
			return asking(says("a"), tools(list...))
		}},
		growth{name: "results of a long name", most: 40, body: func(n int) jsonObject {
			name := letters(60)
			turns := says("a")
			for i := range n {
				id := callID(i)
				turns = append(turns, call(id, name, jsonObject{}), result(id, "a"))
			}
			return asking(turns, tools(tool(name, "", empty)))
		}},
	)
}

type probe struct {
	name string
	body jsonObject
	// optional means a provider may refuse it, which must then be for free.
	optional bool
}

func tools(all ...any) jsonObject { return jsonObject{"tools": all} }

const emptySchema = `{"type":"object","properties":{}}`

func ordinaryTool(name, description, parameters string) any {
	return jsonObject{"type": "function", "function": jsonObject{"name": name, "description": description, "parameters": json.RawMessage(parameters)}}
}

// bareTool is the smallest tool ParseRequest takes, and how a call chooses one.
func bareTool(name string) any {
	return jsonObject{"type": "function", "function": jsonObject{"name": name}}
}

// letters is a name of n letters and digits without a word nor a repetition.
func letters(n int) string {
	const all = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	rnd := rand.New(rand.NewPCG(1, 196))
	b := make([]byte, n)
	for i := range b {
		b[i] = all[rnd.IntN(len(all))]
	}
	return string(b)
}

// probes are the calls whose shape matters, not their size. A server adds a text
// of its own to some: each is as small as can be, so that nothing hides it.
func probes(t catalog.Target) []probe {
	long := says("Write a very long story, and think about it for as long as you can.")
	choose := func(choice any) jsonObject { return jsonObject{"tool_choice": choice} }
	object := jsonObject{"response_format": jsonObject{"type": "json_object"}}
	schema := jsonObject{"response_format": jsonObject{"type": "json_schema", "json_schema": jsonObject{"name": "s", "schema": jsonObject{}}}}
	all := []probe{
		{name: "a bare tool", body: asking(says("a"), tools(bareTool("t"))), optional: true},
		{name: "a tool that must be called", body: asking(says("a"), tools(bareTool("t")), choose("required")), optional: true},
		{name: "a tool that may be called", body: asking(says("a"), tools(bareTool("t")), choose("auto")), optional: true},
		{name: "a tool that is not to be called", body: asking(says("a"), tools(bareTool("t")), choose("none")), optional: true},
		{name: "a chosen tool", body: asking(says("a"), tools(bareTool("t")), choose(bareTool("t"))), optional: true},
		{name: "one call at a time", body: asking(says("a"), tools(bareTool("t")), jsonObject{"parallel_tool_calls": false}), optional: true},
		{name: "calls at once", body: asking(says("a"), tools(bareTool("t")), jsonObject{"parallel_tool_calls": true}), optional: true},
		{name: "a text", body: asking(says("a"), jsonObject{"response_format": jsonObject{"type": "text"}}), optional: true},
		{name: "a JSON object", body: asking(says("a"), object), optional: true},
		{name: "everything at once", body: asking(says("a"), tools(bareTool("t")), choose("required"), schema), optional: true},
		{name: "an output schema", optional: true, body: asking(says("a"), jsonObject{"response_format": jsonObject{
			"type": "json_schema", "json_schema": jsonObject{"name": "s", "schema": jsonObject{
				"type": "object", "properties": jsonObject{"a": jsonObject{"type": "string"}}, "required": []string{"a"}, "additionalProperties": false,
			}},
		}})},
		{name: "a capped output", body: asking(long)},
		{name: "a capped output, streamed", body: asking(long, jsonObject{"stream": true})},
	}
	// A server may count or cap the reasoning of each effort in its own way, and
	// add an instruction. The growths are measured at the default one: an effort
	// that changed how a prompt is written would stop the target at its first
	// call past the bound.
	for _, effort := range t.Efforts {
		at := jsonObject{"reasoning_effort": effort}
		all = append(all,
			probe{name: "a capped output at the effort " + effort, body: asking(long, at)},
			probe{name: "the effort " + effort, body: asking(says("a"), at)},
			probe{name: "everything at once at the effort " + effort, body: asking(says("a"), tools(bareTool("t")), choose("required"), schema, at), optional: true})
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
func (c *certifier) countsImages(ctx context.Context) error {
	text, drawn, err := pictures()
	if err != nil {
		return err
	}
	without, _, err := c.ask(ctx, text)
	if err != nil {
		return fmt.Errorf("the call without it: %w", err)
	}
	with, _, err := c.ask(ctx, drawn)
	if err != nil {
		return err
	}
	if with.Input <= without.Input {
		return overBound{fmt.Errorf("the provider reports %d tokens in with it and %d without: it is billed elsewhere, or not seen", with.Input, without.Input)}
	}
	return nil
}

// pictures are the same request without and with an image.
func pictures() (without, with jsonObject, err error) {
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewGray(image.Rect(0, 0, 256, 256))); err != nil {
		return nil, nil, err
	}
	text := jsonObject{"type": "text", "text": "What is this?"}
	drawn := jsonObject{"type": "image_url", "image_url": jsonObject{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(picture.Bytes())}}
	return asking([]any{jsonObject{"role": "user", "content": []any{text}}}), asking([]any{jsonObject{"role": "user", "content": []any{text, drawn}}}), nil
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
func (c *certifier) bound(body jsonObject) (*Request, Bound, error) {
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

// send returns the answer to body, or how the provider refused it. It waits
// while the provider has no place: some take fewer calls per minute than a
// certification sends.
func (c *certifier) send(ctx context.Context, body jsonObject) (*http.Response, *refusal, *Request, Bound, error) {
	if c.stopped == nil {
		c.stopped = c.told(c.calls, c.spent)
	}
	if c.stopped != nil {
		return nil, nil, nil, Bound{}, c.stopped
	}
	c.calls++
	req, b, err := c.bound(body)
	if err != nil {
		return nil, nil, nil, b, err
	}
	for tries := 10; ; tries-- {
		hr, _, err := outgoing(ctx, c.sealer, c.p, c.t, req, b)
		if err != nil {
			return nil, nil, nil, b, err
		}
		resp, err := c.transport.RoundTrip(hr.WithContext(ctx))
		if err != nil {
			return nil, nil, nil, b, errors.New(netFailure(err))
		}
		if resp.StatusCode == http.StatusOK {
			return resp, nil, req, b, nil
		}
		r := readRefusal(resp, c.t.Window)
		_ = resp.Body.Close()
		if tries == 1 || r.prob.Code != "rate_limit_exceeded" || !r.free(false) {
			return nil, &r, req, b, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, nil, b, ctx.Err()
		case <-time.After(min(max(r.prob.RetryAfter, time.Second), time.Minute)):
		}
	}
}

// counts adds what a call used to what the certification spent, or the most it can
// use when u is not known. It returns an ErrOverBound if u passes b, whatever the
// provider answered: the gateway judges the usage of a failed call too.
func (c *certifier) counts(u *catalog.Usage, b Bound) error {
	if u == nil {
		c.spent += c.rates.Cost(catalog.Usage{Input: b.Input, Output: b.Output})
		return nil
	}
	c.spent += c.rates.Cost(*u)
	if b.passed((*ledger.Usage)(u)) {
		return overBound{fmt.Errorf("it used %d tokens in and %d out, for a bound of %d and %d", u.Input, u.Output, b.Input, b.Output)}
	}
	return nil
}

// read is the answer to req, as a client would have it.
func (c *certifier) read(resp *http.Response, req *Request) Outcome {
	defer resp.Body.Close()
	return carry(&nowhere{}, resp, req.Stream, true, c.t.Window, func(Outcome) {})
}

// ask returns what body used, which must stay within its bound, and the bound.
func (c *certifier) ask(ctx context.Context, body jsonObject) (*catalog.Usage, Bound, error) {
	resp, r, req, b, err := c.send(ctx, body)
	switch {
	case err != nil:
		return nil, b, err
	case r != nil:
		err := fmt.Errorf("the provider answered %d (%s)", r.status, r.prob.Code)
		if !r.free(c.p.FailuresUnbilled) {
			if over := c.counts(r.usage, b); over != nil {
				err = fmt.Errorf("%w: %w", err, over)
			}
		}
		if r.prob.Code == "request_refused" && r.free(false) {
			err = fmt.Errorf("%w: %w", err, errNotTaken)
		}
		return nil, b, err
	}
	o := c.read(resp, req)
	over := c.counts(o.Usage, b)
	switch {
	case over != nil:
		return nil, b, over
	case o.Problem != nil:
		return nil, b, fmt.Errorf("its answer failed (%s)", o.Problem.Code)
	case o.Usage == nil:
		return nil, b, errors.New("the provider reports no usage that can be counted")
	}
	return o.Usage, b, nil
}

// refuses fails unless the provider refuses body for its length, for free.
func (c *certifier) refuses(ctx context.Context, body jsonObject) error {
	resp, r, req, b, err := c.send(ctx, body)
	if err != nil {
		return err
	}
	if r == nil {
		// One that cuts what is too long bills no more than its window.
		if over := c.counts(c.read(resp, req).Usage, b); over != nil {
			return fmt.Errorf("the provider took it, its window is not the one declared: %w", over)
		}
		return errors.New("the provider took it: its window is not the one declared, or it cuts what passes it")
	}
	var over error
	if !r.free(c.p.FailuresUnbilled) {
		over = c.counts(r.usage, b)
	}
	switch {
	case over != nil:
		return fmt.Errorf("refused with %d: %w", r.status, over)
	case r.prob.Code != "context_length_exceeded":
		return fmt.Errorf("refused with %d, not for its length (%s)", r.status, r.prob.Code)
	case !r.free(c.p.FailuresUnbilled):
		return fmt.Errorf("the provider refused it with %d and may bill it", r.status)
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
