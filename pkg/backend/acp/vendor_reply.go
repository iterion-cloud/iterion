package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/textclip"
)

// A missing or malformed counter must never silently become zero.
func tokens(obj map[string]any, field string, optional bool) int {
	v, present := obj[field]
	if !present && optional {
		return 0
	}
	number, ok := v.(json.Number)
	n, err := strconv.Atoi(string(number))
	if !ok || err != nil || n < 0 {
		return -1
	}
	return n
}

// The agent cannot name its own bill. A valid bill with no usable answer
// returns an empty Text, distinct from a missing or inconsistent receipt.
func vendorReply(ctx context.Context, model string, data []byte) (ModelReply, bool) {
	raw, ok, err := delegate.ExactValueContract().DecodeObject(ctx, data)
	if err != nil || !ok {
		return ModelReply{}, false
	}
	usage, _ := raw["usage"].(map[string]any)
	r := Receipt{Model: model, Input: tokens(usage, "input_tokens", false), Output: tokens(usage, "output_tokens", false)}
	var text string
	switch model {
	case modelroute.ACPClaudeModel:
		if raw["model"] != model {
			return ModelReply{}, false
		}
		r.CacheRead = tokens(usage, "cache_read_input_tokens", true)
		r.CacheWrite = tokens(usage, "cache_creation_input_tokens", true)
		if details, present := usage["output_tokens_details"]; present {
			fields, valid := details.(map[string]any)
			if !valid {
				return ModelReply{}, false
			}
			r.Thinking = tokens(fields, "thinking_tokens", true)
		}
		if raw["type"] == "message" && raw["role"] == "assistant" && raw["stop_reason"] == "end_turn" {
			text = decisionText(raw["content"], "text")
		}
	case modelroute.ACPCodexModel:
		// The Responses API returns the snapshot behind the alias.
		if raw["model"] != model && raw["model"] != "gpt-5.4-2026-03-05" {
			return ModelReply{}, false
		}
		input, _ := usage["input_tokens_details"].(map[string]any)
		output, _ := usage["output_tokens_details"].(map[string]any)
		r.CacheRead = tokens(input, "cached_tokens", false)
		r.Thinking = tokens(output, "reasoning_tokens", false)
		if r.CacheRead < 0 || r.Input < r.CacheRead {
			return ModelReply{}, false
		}
		r.Input -= r.CacheRead
		if !r.valid() || tokens(usage, "total_tokens", false) != r.Input+r.CacheRead+r.Output {
			return ModelReply{}, false
		}
		if raw["status"] == "completed" && raw["error"] == nil && raw["incomplete_details"] == nil {
			text = responsesText(raw["output"])
		}
	default:
		return ModelReply{}, false
	}
	if !r.valid() || r.Input+r.CacheRead+r.CacheWrite == 0 {
		return ModelReply{}, false
	}
	if !r.supportsText() {
		text = ""
	}
	return ModelReply{Receipt: r, Text: text}, true
}

// refusalBodyWait bounds the reading of a refusal's body: its status is enough.
const refusalBodyWait = 5 * time.Second

// vendorRefusal is the error status a vendor answered an inference with, typed
// as a direct provider types it. The vendor generated nothing. Its words are the
// type, the code and the message of its error object, and only they are read: a
// body of another form may hold anything. No word is added to them, because the
// classifiers of a failure read them.
func vendorRefusal(model string, resp *http.Response) *api.APIError {
	vendor := "anthropic"
	if model == modelroute.ACPCodexModel {
		vendor = "openai"
	}
	var body struct {
		Error struct {
			Type, Code any
			Message    string
		}
	}
	stop := time.AfterFunc(refusalBodyWait, func() { _ = resp.Body.Close() })
	defer stop.Stop()
	var words []string
	if data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10)); err == nil && json.Unmarshal(data, &body) == nil {
		for _, word := range []any{body.Error.Type, body.Error.Code, body.Error.Message} {
			if s, _ := word.(string); s != "" {
				words = append(words, s)
			}
		}
	}
	if len(words) == 0 {
		words = []string{"no reason given"}
	}
	refusal := api.NewHTTPError(vendor, resp.StatusCode, textclip.Clip(strings.Join(words, ": "), 1<<10, "..."), "")
	refusal.RetryAfter = api.RetryAfterDelay(resp.Header)
	return refusal
}

func responsesText(value any) string {
	items, _ := value.([]any)
	var message map[string]any
	for _, item := range items {
		obj, _ := item.(map[string]any)
		if obj["type"] == "reasoning" && message == nil {
			if obj["status"] != nil && obj["status"] != "completed" {
				return ""
			}
			continue
		}
		if message != nil || obj["type"] != "message" || obj["status"] != "completed" || obj["role"] != "assistant" ||
			(obj["phase"] != nil && obj["phase"] != "final_answer") {
			return ""
		}
		message = obj
	}
	return decisionText(message["content"], "output_text")
}

func decisionText(value any, kind string) string {
	items, _ := value.([]any)
	var text string
	for _, item := range items {
		obj, _ := item.(map[string]any)
		if kind == "text" && (obj["type"] == "thinking" || obj["type"] == "redacted_thinking") && text == "" {
			continue
		}
		if obj["type"] != kind || text != "" {
			return ""
		}
		text, _ = obj["text"].(string)
		if text == "" {
			return ""
		}
	}
	return text
}

func writeDecisionStream(w http.ResponseWriter, reply ModelReply) {
	w.Header().Set("Content-Type", "text/event-stream")
	text, _ := json.Marshal(reply.Text)
	r := reply.Receipt
	if r.Model == modelroute.ACPClaudeModel {
		_, _ = fmt.Fprintf(w, `event: message_start
data: {"type":"message_start","message":{"id":"msg_iterion","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],"stop_reason":null,"usage":{"input_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%s}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":%d,"output_tokens_details":{"thinking_tokens":%d}}}

event: message_stop
data: {"type":"message_stop"}

`, r.Input, r.CacheRead, r.CacheWrite, text, r.Output, r.Thinking)
		return
	}
	_, _ = fmt.Fprintf(w, `data: {"type":"response.created","response":{"id":"resp_iterion","status":"in_progress"}}

data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_iterion","type":"message","role":"assistant","content":[],"phase":"final_answer"}}

data: {"type":"response.output_text.delta","item_id":"msg_iterion","output_index":0,"content_index":0,"delta":%s}

data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_iterion","type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":%s}]}}

data: {"type":"response.completed","response":{"id":"resp_iterion","status":"completed","usage":{"input_tokens":%d,"output_tokens":%d,"total_tokens":%d,"input_tokens_details":{"cached_tokens":%d},"output_tokens_details":{"reasoning_tokens":%d}}}}

`, text, text, r.Input+r.CacheRead, r.Output, r.Input+r.CacheRead+r.Output, r.CacheRead, r.Thinking)
}
