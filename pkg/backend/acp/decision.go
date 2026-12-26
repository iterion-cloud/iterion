package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type decisionBlock struct {
	name, id, data string
}

// Parse one complete decision, including every argument, before releasing
// the first block. The agent cannot mint a call identity or a usage event.
func turnBlocks(ctx context.Context, req api.CreateMessageRequest, answer string) ([]decisionBlock, error) {
	obj, ok, err := delegate.ExactValueContract().DecodeObject(ctx, []byte(answer))
	if err != nil || !ok || len(obj) != 1 {
		return nil, ErrProtocol
	}
	choice := api.ToolChoice{Type: "auto"}
	if req.ToolChoice != nil {
		choice = *req.ToolChoice
	}
	if text, ok := obj["text"].(string); ok {
		if strings.TrimSpace(text) == "" || (choice.Type != "auto" && choice.Type != "none") {
			return nil, ErrProtocol
		}
		return []decisionBlock{{data: text}}, nil
	}
	calls, ok := obj["calls"].([]any)
	if !ok || len(calls) == 0 || (choice.Type == "tool" && len(calls) != 1) || (choice.Type != "auto" && choice.Type != "any" && choice.Type != "tool") {
		return nil, ErrProtocol
	}
	tools := make(map[string]api.InputSchema, len(req.Tools))
	for _, tool := range req.Tools {
		if _, duplicate := tools[tool.Name]; duplicate {
			return nil, ErrProtocol
		}
		tools[tool.Name] = tool.InputSchema
	}
	used := map[string]bool{}
	for _, msg := range req.Messages {
		for _, block := range msg.Content {
			used[block.ID] = true
			used[block.ToolUseID] = true
		}
	}
	compiled := make(map[string]*jsonschema.Schema)
	blocks := make([]decisionBlock, 0, len(calls))
	n := 0
	for _, item := range calls {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		call, ok := item.(map[string]any)
		if !ok || len(call) != 2 {
			return nil, ErrProtocol
		}
		name, _ := call["name"].(string)
		args, hasArgs := call["arguments"].(map[string]any)
		schema, offered := tools[name]
		if name == "" || !offered || !hasArgs || (choice.Type == "tool" && name != choice.Name) {
			return nil, ErrProtocol
		}
		if compiled[name] == nil {
			compiled[name], err = compileToolSchema(schema)
			if err != nil {
				return nil, ErrProtocol
			}
		}
		if compiled[name].Validate(args) != nil {
			return nil, ErrProtocol
		}
		data, err := json.Marshal(args)
		if err != nil {
			return nil, ErrProtocol
		}
		var id string
		for {
			n++
			id = fmt.Sprintf("acp_%d", n)
			if !used[id] {
				break
			}
		}
		blocks = append(blocks, decisionBlock{name: name, id: id, data: string(data)})
	}
	return blocks, nil
}

func compileToolSchema(schema api.InputSchema) (*jsonschema.Schema, error) {
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	// A tool definition may reference its own $defs, never read the host.
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	const uri = "https://iterion.invalid/turn-tool"
	if err := compiler.AddResource(uri, doc); err != nil {
		return nil, err
	}
	return compiler.Compile(uri)
}

func (r Receipt) valid() bool {
	left := math.MaxInt
	for _, v := range []int{r.Input, r.Output, r.CacheRead, r.CacheWrite} {
		if v < 0 || v > left {
			return false
		}
		left -= v
	}
	return r.Thinking >= 0 && r.Thinking <= r.Output
}

// Even an all-reasoning or cache-only failure can be billed. An answer
// requires input and at least one output token outside reasoning.
func (r Receipt) supportsText() bool {
	return r.Output > r.Thinking && (r.Input > 0 || r.CacheRead > 0 || r.CacheWrite > 0)
}

func (r Receipt) matches(ctx context.Context, raw json.RawMessage, bundledThinking bool) bool {
	u, ok, err := delegate.ExactValueContract().DecodeObject(ctx, raw)
	if err != nil || !ok {
		return false
	}
	expected := map[string]int{
		"inputTokens": r.Input, "outputTokens": r.Output,
		"cachedReadTokens": r.CacheRead, "cachedWriteTokens": r.CacheWrite,
		"totalTokens": r.Input + r.Output + r.CacheRead + r.CacheWrite,
	}
	if _, present := u["thoughtTokens"]; present || r.Thinking != 0 && !bundledThinking {
		expected["thoughtTokens"] = r.Thinking
	}
	for name, tokens := range expected {
		if u[name] != json.Number(strconv.Itoa(tokens)) {
			return false
		}
	}
	return len(u) == len(expected)
}

func (r Receipt) start() api.StreamEvent {
	return api.StreamEvent{Type: api.EventMessageStart, Usage: r.usage(), InputTokens: r.Input, CacheReadInputTokens: r.CacheRead, CacheCreationInputTokens: r.CacheWrite}
}

func (r Receipt) usage() api.UsageDelta {
	u := api.UsageDelta{Reported: true, OutputTokens: r.Output}
	u.OutputTokensDetails.ThinkingTokens = r.Thinking
	return u
}

func (r Receipt) failure(message string) <-chan api.StreamEvent {
	ch := make(chan api.StreamEvent, 2)
	ch <- r.start()
	ch <- api.StreamEvent{Type: api.EventError, ErrorMessage: message, Usage: r.usage()}
	close(ch)
	return ch
}

func (r Receipt) events(blocks []decisionBlock) <-chan api.StreamEvent {
	ch := make(chan api.StreamEvent, 3+3*len(blocks))
	ch <- r.start()
	reason := "end_turn"
	for i, b := range blocks {
		kind := "text"
		delta := api.Delta{Type: "text_delta", Text: b.data}
		if b.name != "" {
			kind, reason = "tool_use", "tool_use"
			delta = api.Delta{Type: "input_json_delta", PartialJSON: b.data}
		}
		ch <- api.StreamEvent{Type: api.EventContentBlockStart, ContentBlock: api.ContentBlockInfo{Type: kind, Index: i, Name: b.name, ID: b.id}}
		ch <- api.StreamEvent{Type: api.EventContentBlockDelta, Index: i, Delta: delta}
		ch <- api.StreamEvent{Type: api.EventContentBlockStop, Index: i}
	}
	ch <- api.StreamEvent{Type: api.EventMessageDelta, StopReason: reason, Usage: r.usage()}
	ch <- api.StreamEvent{Type: api.EventMessageStop}
	close(ch)
	return ch
}
