package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/fakeprovider"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

func TestCertifyBelievesOnlyWhatItMeasures(t *testing.T) {
	sealer, err := seal.NewAESGCMSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	honest := fakeprovider.Options{Key: upstreamKey, Window: testWindow, Strict: true, OutputField: "max_tokens", BytesPerToken: 1}
	for _, c := range []struct {
		name   string
		server func(*fakeprovider.Options)
		target func(*catalog.Target)
		free   bool // the administrator says its failures are not billed
		reply  fakeprovider.Reply
		counts func(body string) int  // the input tokens the provider reports
		takes  func(body string) bool // what it does not refuse, for free
		only   string                 // the reply goes to the calls that hold this text
		brief  fakeprovider.Reply     // the reply to those of them that are small, when it has a status
		over   fakeprovider.Reply     // the reply to a call past the window
		says   string                 // "" when it certifies
		blind  bool                   // it fails without having measured a call that passes its bound
	}{
		{name: "an honest provider"},
		{name: "a cap it does not read", target: func(t *catalog.Target) { t.Output = catalog.MaxCompletionTokens }, says: "1300 out, for a bound of"},
		{name: "a window it does not hold", server: func(o *fakeprovider.Options) { o.Window = 0 }, says: "its window is not the one declared"},
		{name: "no usage", reply: fakeprovider.Reply{NoUsage: true}, says: "no usage that can be counted", blind: true},
		{name: "a template larger than its allowance", reply: fakeprovider.Reply{Usage: &fakeprovider.Usage{Input: 9_000, Output: 1}}, says: "it used 9000 tokens in"},
		{name: "an effort that ignores the cap", target: func(t *catalog.Target) { t.Efforts = []string{"high", "low"} }, reply: fakeprovider.Reply{Usage: &fakeprovider.Usage{Input: 10, Output: 900}}, only: `"reasoning_effort":"high"`, says: "at the effort high"},
		{name: "images in the window", target: func(t *catalog.Target) { t.Images = catalog.ImagesInWindow }},
		{name: "images billed apart", target: func(t *catalog.Target) { t.Images = catalog.ImagesInWindow }, reply: fakeprovider.Reply{Usage: &fakeprovider.Usage{Input: 10, Output: 1}}, only: "image_url", says: "an image"},
		// A generous allowance must not hide what grows with the content.
		{name: "a tokenizer that takes characters apart", target: generous, counts: func(body string) int {
			return 100 + promptBytes(body)/4 + 20*strings.Count(body, "\ufdfa")
		}, says: "U+FDFA in the content of a user message"},
		{name: "a template that escapes what it writes again", target: generous, counts: func(body string) int {
			n := 100 + promptBytes(body)/4
			if strings.Contains(body, `"tools"`) {
				n += 9 * strings.Count(body, "\U0001f600")
			}
			return n
		}, says: "U+1F600 in a tool:"},
		{name: "a template that escapes marks", target: generous, counts: func(body string) int {
			return 100 + promptBytes(body)/4 + 5*strings.Count(body, "<")
		}, says: "U+003C in the content of a user message"},
		{name: "a template that escapes the arguments of a call", target: generous, counts: func(body string) int {
			n := 100 + promptBytes(body)/4
			if strings.Contains(body, `"tool_calls"`) {
				n += 5 * strings.Count(body, "<")
			}
			return n
		}, says: "U+003C in a call's arguments"},
		{name: "a template that escapes twice", target: generous, counts: func(body string) int {
			n := 100 + promptBytes(body)/4
			if strings.Contains(body, `"tools"`) {
				n += 3 * strings.Count(body, `\\`)
			}
			return n
		}, says: "U+005C in a tool:"},
		{name: "a template that escapes a system message", target: generous, counts: escapes(`"role":"system"`), says: "U+003C in the content of a system message"},
		{name: "a template that escapes a developer's message", target: generous, counts: escapes(`"role":"developer"`), says: "U+003C in the content of a developer message"},
		{name: "a template that escapes an answer", target: generous, counts: escapes(`"content":"<`, `"role":"assistant"`), says: "U+003C in the content of an assistant message"},
		{name: "a template that escapes a result in parts", target: generous, counts: escapes(`"type":"text"`, `"role":"tool"`), says: "U+003C in the text parts of a tool message"},
		{name: "a provider without developers", reply: fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"unknown role"}}`}, only: `"role":"developer"`},
		{name: "a template that escapes a part", target: generous, counts: escapes(`"type":"text"`), says: "U+003C in the text parts of a user message"},
		{name: "a template that escapes a tool's result", target: generous, counts: escapes(`"role":"tool"`), says: "U+003C in the content of a tool message"},
		{name: "a template that escapes a tool's schema", target: generous, counts: escapes(`"parameters":{"type":"object","properties":{"a":{"enum":["<`), says: "U+003C in a tool's schema"},
		{name: "a server that escapes an output schema", target: generous, counts: escapes(`"schema":{"type":"object","properties":{"a":{"enum":["<`), says: "U+003C in an output schema"},
		{name: "a server that escapes what an output schema says", target: generous, counts: escapes(`"response_format":{"json_schema":{"description"`), says: "U+003C in an output schema's description"},
		{name: "a template that escapes the reasoning", target: generous, counts: escapes(`"reasoning_content"`), says: "U+003C in the reasoning"},
		{name: "a template that escapes the reasoning vLLM names", target: generous, counts: escapes(`"reasoning":`), says: "U+003C in the reasoning, as vLLM names it"},
		{name: "a template that escapes a refusal", target: generous, counts: escapes(`"content":"a","refusal":`), says: "U+003C in a refusal"},
		{name: "a template that escapes the part of a refusal", target: generous, counts: escapes(`"type":"refusal"`), says: "U+003C in the refusal parts of an assistant message"},
		{name: "a server that writes an output schema at length", target: generous, counts: func(body string) int {
			n := 100 + promptBytes(body)/4
			if strings.Contains(body, `"response_format"`) {
				n += 12 * strings.Count(body, "[")
			}
			return n
		}, says: "brackets in an output schema"},
		{name: "a provider that takes no reasoning back", reply: fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"unknown field"}}`}, only: `"reasoning_content"`},
		{name: "a provider that refuses only a short reasoning", target: generous, only: `"reasoning_content"`, brief: fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"unknown field"}}`}, reply: fakeprovider.Reply{Usage: &fakeprovider.Usage{Input: 10, Output: 1}}, says: "it refuses 240 of them and takes 1200", blind: true},
		{name: "a provider that bills a long reasoning it refuses", target: generous, only: `"reasoning_content"`, brief: fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"unknown field"}}`}, reply: fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"unknown field"},"usage":{"prompt_tokens":9}}`}, says: "in the reasoning: the provider answered 400", blind: true},
		{name: "a provider that bills a short reasoning it refuses", target: generous, only: `"reasoning_content"`, brief: fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"unknown field"},"usage":{"prompt_tokens":9}}`}, reply: fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"unknown field"}}`}, says: "in the reasoning: the provider answered 400", blind: true},
		{name: "a provider that bills the reasoning it refuses", reply: fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"unknown field"},"usage":{"prompt_tokens":9}}`}, only: `"reasoning_content"`, says: "in the reasoning: the provider answered 400", blind: true},
		{name: "a provider that takes no result", reply: fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"unknown field"}}`}, only: `"role":"tool"`, says: "in the content of a tool message: the provider answered 400", blind: true},
		{name: "a server that writes the stops", target: generous, counts: escapes(`"stop"`), says: "U+003C in a stop sequence"},
		// A text written twice costs more than its bytes only when it is one
		// that no tokenizer makes shorter.
		{name: "a template that writes a result twice", target: generous, counts: func(body string) int {
			rare := 3 * strings.Count(body, "\u16a0")
			n := (promptBytes(body) - rare) / 4
			if strings.Contains(body, `"role":"tool"`) {
				rare *= 2
			}
			return n + rare
		}, says: "U+16A0 in the content of a tool message"},
		{name: "a template that repeats a tool's name", target: generous, counts: again(`"function":{"name":"(\w+)"},"type"`), says: "letters of a tool's name"},
		{name: "a server that repeats the chosen name", target: generous, counts: again(`"tool_choice":{"function":{"name":"(\w+)"`), says: "letters of a chosen name"},
		{name: "a template that repeats a called name", target: generous, counts: again(`"arguments":"\{}","name":"(\w+)"`), says: "letters of a called name"},
		{name: "a template that repeats an id", target: generous, counts: again(`"tool_call_id":"(\w+)"`), says: "letters of a call's id"},
		{name: "a template that repeats who speaks", target: generous, counts: again(`"name":"(\w+)","role"`), says: "letters of the name of a user message"},
		{name: "a server that repeats the name of an output schema", target: generous, counts: again(`"json_schema":{"name":"(\w+)"`), says: "letters of an output schema's name"},
		{name: "a provider that takes short names", takes: shortNames, target: generous, counts: again(`"description":"","name":"(\w+)"`), says: "tools of a long name"},
		// What a server adds must not hide behind the bytes of a probe.
		{name: "a template with a fixed text", target: func(t *catalog.Target) { t.Allowance = catalog.Allowance{} }, counts: adds(35, `"messages"`), says: "it used"},
		{name: "a template with a text before the tools", target: generous, counts: adds(6_045, `"tools"`), says: "a bare tool: it used"},
		{name: "a server with a text for a JSON object", target: generous, counts: adds(6_050, `"json_object"`), says: "a JSON object: it used"},
		{name: "a server with a text for a tool that must be called", target: generous, counts: adds(6_060, `"tool_choice"`), says: "a tool that must be called: it used"},
		{name: "a server with a text for an effort", takes: without(`"tool_choice"`), target: generous, counts: func(body string) int {
			n := promptBytes(body) / 4
			if strings.Contains(body, `"reasoning_effort":"high"`) {
				n += 6_050 // less than the bound of a longer prompt
			}
			return n
		}, says: "at scw: the effort high: it used"},
		{name: "a server with two texts", target: generous, counts: func(body string) int {
			return adds(3_100, `"tools"`)(body) + adds(3_100, `"json_schema"`)(body) - promptBytes(body)
		}, says: "everything at once: it used"},
		{name: "a server with a text for the tools and one for an effort", target: generous, counts: func(body string) int {
			return adds(3_100, `"tools"`)(body) + adds(3_100, `"reasoning_effort":"low"`)(body) - promptBytes(body)
		}, says: "everything at once at the effort low: it used"},
		{name: "a provider without a tool that must be called", takes: without(`"tool_choice"`)},
		{name: "a template that is wordy for a bare user", target: generous, counts: each(60, `{"role":"user"}`), says: "bare user messages"},
		{name: "a template that is wordy for a bare answer", target: generous, counts: each(60, `{"role":"assistant"}`), says: "bare assistant messages"},
		{name: "a template that is wordy for a bare system message", target: generous, counts: each(60, `{"role":"system"}`), says: "bare system messages"},
		{name: "a template that is wordy for a bare developer", target: generous, counts: each(60, `{"role":"developer"}`), says: "bare developer messages"},
		{name: "a template that is wordy for a bare result", target: generous, counts: each(60, `{"role":"tool"}`), says: "bare tool messages"},
		{name: "a template that is wordy for an empty system message", target: generous, counts: each(60, `{"content":"","role":"system"}`), says: "empty system messages"},
		{name: "a template that is wordy for a turn", takes: inTurn, target: generous, counts: each(60, `{"role":"assistant"}`), says: "bare turns"},
		{name: "a template that is wordy for a part of a system message", target: generous, counts: func(body string) int {
			if !strings.Contains(body, `],"role":"system"`) {
				return promptBytes(body) / 4
			}
			return each(45, `"type":"text"`)(body)
		}, says: "text parts of a system message"},
		{name: "a template that is wordy for a bare call", target: generous, counts: each(150, `"arguments":""`), says: "bare calls"},
		{name: "a template that is wordy for a bare tool", target: generous, counts: each(200, `{"function":{"name":`), says: "bare tools"},
		{name: "a template that is wordy for each part", target: generous, counts: each(45, `"type":"text"`), says: "text parts of a user message"},
		{name: "a template that is wordy for a property", target: generous, counts: each(25, `:{}`), says: "properties in a tool's schema"},
		{name: "a template that escapes a part of a system message", target: generous, counts: escapes(`"type":"text"`, `],"role":"system"`), says: "U+003C in the text parts of a system message"},
		{name: "a template that escapes a part of an answer", target: generous, counts: escapes(`"type":"text"`, `],"role":"assistant"`), says: "U+003C in the text parts of an assistant message"},
		{name: "a template that escapes marks in a name", target: generous, counts: marked(`"role":"user"`), says: "marks of the name of a user message"},
		{name: "a template that repeats the name of a tool message", target: generous, counts: again(`"name":"(\w+)","role":"tool"`), says: "letters of the name of a tool message"},
		{name: "a template that is wordy for a name", target: generous, counts: each(60, `{"name":"a","role":"system"}`), says: "named system messages"},
		{name: "a server with a text for a tool nobody may call", target: generous, counts: adds(6_060, `"tool_choice":"none"`), says: "a tool that is not to be called: it used"},
		{name: "a server with a text for one call at a time", target: generous, counts: adds(6_060, `"parallel_tool_calls":false`), says: "one call at a time: it used"},
		// What a model does not do is refused to a client too, for free.
		{name: "a model without tools", takes: without(`"tools"`)},
		{name: "a model without a system message", takes: without(`"role":"system"`)},
		{name: "a model that takes only plain messages", takes: without(`"content":[`)},
		{name: "a model without output schemas", takes: without(`"response_format"`)},
		{name: "a provider that takes nothing", takes: without(`"messages"`), says: "in the content of a user message: the provider answered 400", blind: true},
		{name: "a provider that wants ids of nine characters", takes: nineCharacters},
		{name: "a provider that wants them and escapes a result", takes: nineCharacters, target: generous, counts: escapes(`"role":"tool"`), says: "U+003C in the content of a tool message"},
		{name: "a template that is wordy for each message", target: generous, counts: func(body string) int {
			return 100 + promptBytes(body)/4 + 60*strings.Count(body, `"role"`)
		}, says: "messages"},
		{name: "a generous allowance", target: generous},
		// Every call holds the whole window: nothing it writes can cost more.
		{name: "an allowance of the whole window", target: func(t *catalog.Target) { t.Allowance = catalog.Allowance{Base: testWindow} }, counts: func(body string) int {
			return 100 + promptBytes(body)/4 + 5*strings.Count(body, "<")
		}},
		{name: "an allowance of the whole window, that does not hold", target: func(t *catalog.Target) { t.Allowance = catalog.Allowance{Base: testWindow} }, server: func(o *fakeprovider.Options) { o.Window = 0 }, says: "its window is not the one declared"},
		{name: "a window no request can fill", target: func(t *catalog.Target) { t.Window = catalog.MaxCount }, says: "cannot be proved", blind: true},
		{name: "a window that bills what it refuses", server: func(o *fakeprovider.Options) { o.Window = 0 }, over: fakeprovider.Reply{Status: 400,
			Raw: `{"error":{"code":"context_length_exceeded","message":"too long"},"usage":{"prompt_tokens":30000}}`}, says: "refused it with 400 and may bill it", blind: true},
		{name: "a window whose refusal is a failure", server: func(o *fakeprovider.Options) { o.Window = 0 }, over: fakeprovider.Reply{Status: 500,
			Raw: "maximum model length exceeded"}, says: "refused it with 500 and may bill it", blind: true},
		{name: "a window whose refusal is a failure declared free", server: func(o *fakeprovider.Options) { o.Window = 0 }, free: true, over: fakeprovider.Reply{Status: 500,
			Raw: "maximum model length exceeded"}},
		{name: "a window whose refusal is out of reach", server: func(o *fakeprovider.Options) { o.Window = 0 }, over: fakeprovider.Reply{Status: 400,
			Raw: `maximum model length exceeded` + strings.Repeat(" ", maxRefusal) + `{"usage":{"prompt_tokens":30000}}`}, says: "refused it with 400 and may bill it", blind: true},
		{name: "a window that cuts what passes it", server: func(o *fakeprovider.Options) { o.Window = 0 }, over: fakeprovider.Reply{Status: 200, Text: "x", Usage: &fakeprovider.Usage{Input: testWindow - 1, Output: 1}}, says: "or it cuts what passes it", blind: true},
		{name: "a window that says nothing of what passes it", server: func(o *fakeprovider.Options) { o.Window = 0 }, over: fakeprovider.Reply{Status: 200, Text: "x", NoUsage: true}, says: "or it cuts what passes it", blind: true},
		{name: "a window that bills more than itself for what it refuses", server: func(o *fakeprovider.Options) { o.Window = 0 }, over: fakeprovider.Reply{Status: 400,
			Raw: `{"error":{"code":"context_length_exceeded","message":"too long"},"usage":{"prompt_tokens":30000,"completion_tokens":0}}`}, says: "refused with 400: it used 30000 tokens in"},
		{name: "a failure that bills more than its bound", reply: fakeprovider.Reply{Status: 500, Raw: `{"error":{"message":"down"},"usage":{"prompt_tokens":9000,"completion_tokens":1}}`}, says: "the provider answered 500 (provider_error): it used 9000 tokens in"},
		{name: "a failure that bills less", reply: fakeprovider.Reply{Status: 500, Raw: `{"error":{"message":"down"},"usage":{"prompt_tokens":9,"completion_tokens":1}}`}, says: "the provider answered 500", blind: true},
		{name: "a refusal of what it does not know, that bills more than its bound", reply: fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"unknown field"},"usage":{"prompt_tokens":9000,"completion_tokens":1}}`}, only: `"reasoning_content"`, says: "it used 9000 tokens in"},
		{name: "an answer that fails after more than its bound", reply: fakeprovider.Reply{Status: 200, Raw: `{"error":{"message":"down"},"usage":{"prompt_tokens":9000,"completion_tokens":1}}`}, says: "it used 9000 tokens in"},
		{name: "a small output", target: func(t *catalog.Target) { t.MaxOutput = 8 }},
		{name: "a price nobody wrote", target: func(t *catalog.Target) { t.Prices.Output = nil }, says: "a price is unknown", blind: true},
		{name: "a wrong key", server: func(o *fakeprovider.Options) { o.Key = "another" }, says: "provider_misconfigured", blind: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			opt := honest
			if c.server != nil {
				c.server(&opt)
			}
			fake := fakeprovider.New(t, opt)
			reply := c.reply
			reply.Text = strings.Repeat("a long story ", 100)
			fake.Answer(func(call fakeprovider.Call) fakeprovider.Reply {
				if !strings.Contains(string(call.Body), c.only) {
					return fakeprovider.Text("a short answer")
				}
				if c.takes != nil && !c.takes(string(call.Body)) {
					return fakeprovider.Reply{Status: 400, Raw: `{"error":{"message":"not that"}}`}
				}
				if c.brief.Status != 0 && len(call.Body) < 1_000 {
					return c.brief
				}
				if c.over.Status != 0 && len(call.Body) > testWindow {
					return c.over
				}
				if c.counts != nil {
					return fakeprovider.Reply{Text: "x", Usage: &fakeprovider.Usage{Input: c.counts(string(call.Body)), Output: 1}}
				}
				return reply
			})
			p := catalog.Provider{ID: "scw", Name: "Provider", BaseURL: fake.URL, Enabled: true, FailuresUnbilled: c.free}
			if err := p.Seal(sealer, upstreamKey); err != nil {
				t.Fatal(err)
			}
			target := catalog.Target{
				Provider: "scw", Upstream: "m", Window: testWindow, MaxOutput: testOutput, Output: catalog.MaxTokens, Efforts: []string{"low", "high"},
				// The fake bills every byte it receives, those the gateway adds included.
				Allowance: catalog.Allowance{Base: 100},
				Prices:    catalog.Prices{Input: price(1), Cached: price(1), Output: price(1)},
			}
			if c.target != nil {
				c.target(&target)
			}
			got, err := Certify(t.Context(), http.DefaultTransport, sealer, p, target, nil)
			if c.says == "" {
				if err != nil || !got.Serves(p.BaseURL) {
					t.Fatalf("not certified: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.says) || got.Certified != "" {
				t.Errorf("certified %q, error %v; want one that says %q", got.Certified, err, c.says)
			}
			if errors.Is(err, ErrOverBound) == c.blind {
				t.Errorf("it says that the bound does not hold: %t, for %v", !c.blind, err)
			}
		})
	}
}

// A tokenizer makes one token of a part it has seen often.
func TestLettersHoldNoPartTwice(t *testing.T) {
	name, seen := letters(1000), map[string]bool{}
	for i := range len(name) - 3 {
		if part := name[i : i+4]; seen[part] {
			t.Fatalf("%q comes twice", part)
		} else {
			seen[part] = true
		}
	}
}

// escapes counts six bytes for each < of a body that holds the marks, one token
// for four bytes otherwise.
func escapes(marks ...string) func(string) int {
	return func(body string) int {
		n := 100 + promptBytes(body)/4
		for _, mark := range marks {
			if !strings.Contains(body, mark) {
				return n
			}
		}
		return n + 5*strings.Count(body, "<")
	}
}

// each counts more tokens for each mark in a body, and one for four bytes.
func each(more int, mark string) func(string) int {
	return func(body string) int { return 100 + promptBytes(body)/4 + more*strings.Count(body, mark) }
}

// adds counts more tokens for a body that holds mark, whatever its size.
func adds(more int, mark string) func(string) int {
	return func(body string) int {
		n := promptBytes(body)
		if strings.Contains(body, mark) {
			n += more
		}
		return n
	}
}

// promptBytes is the length of what a model reads of body.
func promptBytes(body string) int {
	var v struct{ Messages, Tools, Tool_choice, Response_format json.RawMessage }
	_ = json.Unmarshal([]byte(body), &v)
	return len(v.Messages) + len(v.Tools) + len(v.Tool_choice) + len(v.Response_format)
}

// again counts three times what the pattern finds in a body.
func again(pattern string) func(string) int {
	found := regexp.MustCompile(pattern)
	return func(body string) int {
		n := promptBytes(body)
		for _, m := range found.FindAllStringSubmatch(body, -1) {
			n += 2 * len(m[1])
		}
		return n
	}
}

// marked writes a backslash before each mark of a name, in a body that holds
// mark. It takes a token for each byte.
func marked(mark string) func(string) int {
	return func(body string) int {
		n := promptBytes(body)
		if strings.Contains(body, mark) {
			for _, m := range aName.FindAllStringSubmatch(body, -1) {
				n += strings.Count(m[1], "_") + strings.Count(m[1], ".") + strings.Count(m[1], ":") + strings.Count(m[1], "-")
			}
		}
		return n
	}
}

var aName = regexp.MustCompile(`"name":"([^"]*)"`)

// shortNames is what the API of OpenAI takes.
func shortNames(body string) bool {
	for _, m := range aName.FindAllStringSubmatch(body, -1) {
		if len(m[1]) > 64 {
			return false
		}
	}
	return true
}

var sameTwice = regexp.MustCompile(`"role":"user"},{[^{}]*"role":"user"|"role":"assistant"},{[^{}]*"role":"assistant"`)

// inTurn is a template that wants the user and the assistant in turn.
func inTurn(body string) bool { return !sameTwice.MatchString(body) }

func without(mark string) func(string) bool {
	return func(body string) bool { return !strings.Contains(body, mark) }
}

var anID = regexp.MustCompile(`"(?:tool_call_)?id":"([^"]*)"`)

// nineCharacters is how some templates want the ids of calls.
func nineCharacters(body string) bool {
	for _, m := range anID.FindAllStringSubmatch(body, -1) {
		if len(m[1]) != 9 {
			return false
		}
	}
	return true
}

func generous(t *catalog.Target) { t.Allowance = catalog.Allowance{Base: 6_000, PerItem: 10} }

// certifiable is a provider before fake, and a target of it that passes when
// fake is honest.
func certifiable(t *testing.T, fake *fakeprovider.Server) (seal.Sealer, catalog.Provider, catalog.Target) {
	t.Helper()
	sealer, err := seal.NewAESGCMSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Provider{ID: "scw", BaseURL: fake.URL}
	if err := p.Seal(sealer, upstreamKey); err != nil {
		t.Fatal(err)
	}
	return sealer, p, catalog.Target{
		Provider: "scw", Upstream: "m", Window: testWindow, MaxOutput: testOutput, Output: catalog.MaxTokens,
		Allowance: catalog.Allowance{Base: 100}, Prices: catalog.Prices{Input: price(1), Cached: price(1), Output: price(1)},
	}
}

// Every role, every form of a message and every value of an option goes, since a
// server may add something to a single one of them.
func TestCertifySendsEveryShape(t *testing.T) {
	fake := fakeprovider.New(t, fakeprovider.Options{Key: upstreamKey, Window: testWindow, Strict: true, OutputField: "max_tokens", BytesPerToken: 1})
	fake.Answer(func(fakeprovider.Call) fakeprovider.Reply { return fakeprovider.Text("a") })
	sealer, p, target := certifiable(t, fake)
	if _, err := Certify(t.Context(), http.DefaultTransport, sealer, p, target, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`"tool_choice":"auto"`, `"tool_choice":"none"`, `"tool_choice":"required"`, `"tool_choice":{"function":{"name":"t"}`,
		`"parallel_tool_calls":true`, `"parallel_tool_calls":false`,
		`"response_format":{"type":"text"}`, `"response_format":{"type":"json_object"}`, `"response_format":{"json_schema":{`,
	}
	for role := range messageFields {
		who := `,"role":"` + role + `"`
		want = append(want,
			`{"role":"`+role+`"}`, `{"name":"a"`+who+`}`, `{"content":""`+who+`}`,
			`"content":"<+"`+who, `"content":\[{"text":"<+","type":"text"}\]`+who, `"content":\[{"refusal":"<+","type":"refusal"}\]`+who,
			`\[({"text":"","type":"text"},){9,}{"text":"","type":"text"}\]`+who, `\[({"refusal":"","type":"refusal"},){9,}{"refusal":"","type":"refusal"}\]`+who,
			`"name":"[a-zA-Z0-9]{100,}"`+who, `"name":"[-_.:]{100,}"`+who)
	}
	var sent strings.Builder
	for _, c := range fake.Calls() {
		sent.Write(c.Body)
		sent.WriteByte('\n')
	}
	for _, shape := range want {
		if !regexp.MustCompile(shape).MatchString(sent.String()) {
			t.Errorf("no call has %s", shape)
		}
	}
}

func TestCertifyWaitsForItsTurn(t *testing.T) {
	fake := fakeprovider.New(t, fakeprovider.Options{Key: upstreamKey, Strict: true, OutputField: "max_tokens", BytesPerToken: 1},
		fakeprovider.TooManyRequests(time.Second))
	var past atomic.Bool
	fake.Answer(func(call fakeprovider.Call) fakeprovider.Reply {
		switch {
		case len(call.Body) < testWindow:
			return fakeprovider.Text("a")
		case past.CompareAndSwap(false, true):
			return fakeprovider.TooManyRequests(0)
		}
		return fakeprovider.OverflowVLLM(testWindow, len(call.Body), 16)
	})
	sealer, p, target := certifiable(t, fake)
	start := time.Now()
	if _, err := Certify(t.Context(), http.DefaultTransport, sealer, p, target, nil); err != nil {
		t.Errorf("not certified: %v", err)
	}
	if waited := time.Since(start); waited < 2*time.Second {
		t.Errorf("it waited %s, want a second for each refusal", waited)
	}
	// A call that is refused and billed is not one to send again.
	fake.Script(fakeprovider.Reply{Status: 429, Raw: `{"error":{"message":"slow down"},"usage":{"prompt_tokens":9}}`})
	if _, err := Certify(t.Context(), http.DefaultTransport, sealer, p, target, nil); err == nil || !strings.Contains(err.Error(), "answered 429") {
		t.Errorf("a refusal that is billed: %v", err)
	}
	// It gives up on a provider that never has a place.
	fake.Answer(func(fakeprovider.Call) fakeprovider.Reply { return fakeprovider.TooManyRequests(time.Hour) })
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := Certify(ctx, http.DefaultTransport, sealer, p, target, nil); err == nil {
		t.Error("certified without an answer")
	}
}

// What a certification may cost is known before it starts, and what it does cost
// while it runs.
func TestCertifyTellsWhatItCosts(t *testing.T) {
	fake := fakeprovider.New(t, fakeprovider.Options{Key: upstreamKey, Window: testWindow, Strict: true, OutputField: "max_tokens", BytesPerToken: 1})
	fake.Answer(func(fakeprovider.Call) fakeprovider.Reply { return fakeprovider.Text("a") })
	sealer, p, target := certifiable(t, fake)
	target.Images = catalog.ImagesInWindow
	target.Efforts = []string{"low", "high"}
	target.Prices = catalog.Prices{Input: price(1_000_000), Cached: price(1_000_000), Output: price(3_000_000)}
	calls, most, err := CertifyCost(target)
	if err != nil {
		t.Fatal(err)
	}
	told, spent := 0, ledger.Micros(0)
	_, err = Certify(t.Context(), http.DefaultTransport, sealer, p, target, func(n int, now ledger.Micros) error {
		if n != told || now < spent {
			t.Fatalf("call %d is announced after %d calls, which cost %d, then %d", told+1, n, spent, now)
		}
		told, spent = n+1, now
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if made := len(fake.Calls()); made != calls || told != calls+1 {
		t.Errorf("%d calls were made and %d announced, for %d foreseen", made, told, calls)
	}
	if spent == 0 || spent > most {
		t.Errorf("it spent %d, for %d at most", spent, most)
	}

	// The call past the window counts the whole of it: a larger one costs its
	// difference more, and nothing else does.
	wide := target
	wide.Images, wide.Window = catalog.ImagesRefused, 200_000
	_, before, err := CertifyCost(wide)
	if err != nil {
		t.Fatal(err)
	}
	wide.Window += 1000
	if _, after, err := CertifyCost(wide); err != nil || after-before != 1000 {
		t.Errorf("a window of 1000 tokens more, at a micro-euro each: %d more, %v", after-before, err)
	}
	dearer := target
	dearer.Prices.Output = price(4_000_000)
	if _, now, err := CertifyCost(dearer); err != nil || now <= most {
		t.Errorf("a dearer output: %d after %d, %v", now, most, err)
	}
	for name, spoil := range map[string]func(*catalog.Target){
		"a price is unknown":  func(t *catalog.Target) { t.Prices.Output = nil },
		"cannot be proved":    func(t *catalog.Target) { t.Window = maxProvedWindow + 1 },
		"window is too small": func(t *catalog.Target) { t.Window, t.MaxOutput = 200, 16 },
	} {
		bad := target
		spoil(&bad)
		if _, _, err := CertifyCost(bad); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Whoever asked for it can stop it, before the next call.
func TestCertifyStopsWhenItIsTold(t *testing.T) {
	enough := errors.New("enough")
	for _, last := range []int{0, 1, 40, -5, -1} { // from the end when negative
		fake := fakeprovider.New(t, fakeprovider.Options{Key: upstreamKey, Window: testWindow, Strict: true, OutputField: "max_tokens", BytesPerToken: 1})
		fake.Answer(func(fakeprovider.Call) fakeprovider.Reply { return fakeprovider.Text("a") })
		sealer, p, target := certifiable(t, fake)
		if last < 0 {
			n, _, err := CertifyCost(target)
			if err != nil {
				t.Fatal(err)
			}
			last += n
		}
		got, err := Certify(t.Context(), http.DefaultTransport, sealer, p, target, func(n int, _ ledger.Micros) error {
			if n == last {
				return enough
			}
			return nil
		})
		if !errors.Is(err, enough) || strings.Count(err.Error(), "enough") != 1 || got.Certified != "" {
			t.Errorf("stopped after %d calls: %v, certified %q", last, err, got.Certified)
		}
		if made := len(fake.Calls()); made != last {
			t.Errorf("%d calls were made, want %d", made, last)
		}
	}
}

// What a call may have cost counts, when nobody says it.
func TestCertifyCountsWhatItCannotRead(t *testing.T) {
	for name, reply := range map[string]fakeprovider.Reply{
		"a failure":            {Status: 500, Raw: `{"error":{"message":"down"}}`},
		"an answer without it": {Status: 200, Raw: `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"a"},"finish_reason":"stop"}]}`},
	} {
		fake := fakeprovider.New(t, fakeprovider.Options{Key: upstreamKey, Window: testWindow, Strict: true, OutputField: "max_tokens", BytesPerToken: 1})
		fake.Answer(func(fakeprovider.Call) fakeprovider.Reply { return reply })
		sealer, p, target := certifiable(t, fake)
		var spent []ledger.Micros
		if _, err := Certify(t.Context(), http.DefaultTransport, sealer, p, target, func(_ int, now ledger.Micros) error {
			spent = append(spent, now)
			return nil
		}); err == nil {
			t.Errorf("%s: certified", name)
		}
		for i, now := range spent {
			if now < ledger.Micros(i) || i > 0 && now <= spent[i-1] {
				t.Errorf("%s: %v spent, call after call", name, spent)
				break
			}
		}
	}
}

// Whoever stops a certification still learns what it had measured, and only that.
func TestAStoppedCertificationKeepsWhatItMeasured(t *testing.T) {
	enough := errors.New("enough")
	for name, c := range map[string]struct {
		over  int // the call that uses more than its bound
		until int
	}{
		"before it": {over: 5, until: 4},
		"after it":  {over: 5, until: 5},
		"late":      {over: 5, until: 450},
	} {
		t.Run(name, func(t *testing.T) {
			fake := fakeprovider.New(t, fakeprovider.Options{Key: upstreamKey, Window: testWindow, Strict: true, OutputField: "max_tokens", BytesPerToken: 1})
			calls := 0 // Certify makes one at a time
			fake.Answer(func(fakeprovider.Call) fakeprovider.Reply {
				if calls++; calls == c.over {
					return fakeprovider.Reply{Text: "x", Usage: &fakeprovider.Usage{Input: 9_000, Output: 1}}
				}
				return fakeprovider.Text("a")
			})
			sealer, p, target := certifiable(t, fake)
			_, err := Certify(t.Context(), http.DefaultTransport, sealer, p, target, func(made int, _ ledger.Micros) error {
				if made >= c.until {
					return enough
				}
				return nil
			})
			if !errors.Is(err, enough) || errors.Is(err, ErrOverBound) != (c.until >= c.over) || calls != c.until {
				t.Errorf("after %d calls: %v", calls, err)
			}
			if n := strings.Count(err.Error(), "enough"); n != 1 {
				t.Errorf("it says %d times why it stopped: %v", n, err)
			}
		})
	}
}
