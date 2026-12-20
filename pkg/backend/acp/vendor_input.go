package acp

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

// Only the launcher's limits choose generation options. The client sends
// an off marker on forced tool requests even on the OpenAI wire, where
// the vendor's reasoning effort is the control used by claw.
func generationFields(l Limits) (map[string]any, bool) {
	if l.MaxTokens <= 0 || l.Thinking != nil && *l.Thinking != (api.ThinkingConfig{Type: "off"}) {
		return nil, false
	}
	out := map[string]any{"model": l.Model, "stream": false}
	effort := l.ReasoningEffort
	route := modelroute.Route{Provider: modelroute.ACP, Wire: l.Model}
	if effort != "" && !slices.Contains(route.ACPEfforts(), effort) {
		return nil, false
	}
	switch l.Model {
	case modelroute.ACPClaudeModel:
		out["max_tokens"] = l.MaxTokens
		// Match claw's Messages marshaler. A forced tool suppresses
		// thinking by omitting the field on this route.
		if l.Thinking == nil {
			out["thinking"] = map[string]string{"type": "adaptive"}
		}
		if effort != "" {
			out["output_config"] = map[string]string{"effort": effort}
		}
	case modelroute.ACPCodexModel:
		out["max_output_tokens"] = l.MaxTokens
		out["store"] = false
		if effort != "" {
			out["reasoning"] = map[string]string{"effort": effort}
		}
	default:
		return nil, false
	}
	return out, true
}

// Rebuild every content block. An agent's message IDs, cache controls,
// file handles and other references must never acquire authority over the
// run's vendor account. All history is carried inside the user message.
func vendorPayload(in ModelInput) (map[string]any, bool) {
	out, ok := generationFields(in.Limits)
	if !ok {
		return nil, false
	}
	claude := in.Model == modelroute.ACPClaudeModel
	list := "input"
	if claude {
		list = "messages"
		var system []Entity
		if json.Unmarshal(in.System, &system) != nil || len(system) == 0 {
			return nil, false
		}
		var blocks []map[string]string
		for _, block := range system {
			if stringField(block, "type") != "text" {
				return nil, false
			}
			text := stringField(block, "text")
			if text == "" {
				return nil, false
			}
			blocks = append(blocks, map[string]string{"type": "text", "text": text})
		}
		out["system"] = blocks
	} else if len(in.System) != 0 && !isNull(in.System) {
		var instructions string
		if json.Unmarshal(in.System, &instructions) != nil {
			return nil, false
		}
		out["instructions"] = instructions
	}
	var raw []Entity
	if json.Unmarshal(in.Messages, &raw) != nil || len(raw) == 0 {
		return nil, false
	}
	var messages []map[string]any
	user := false
	for _, m := range raw {
		role := stringField(m, "role")
		if role == "user" {
			user = true
		} else if claude || role != "developer" {
			return nil, false
		}
		if !claude && stringField(m, "type") != "message" {
			return nil, false
		}
		var content []Entity
		if json.Unmarshal(m["content"], &content) != nil || len(content) == 0 {
			return nil, false
		}
		blocks := make([]map[string]any, 0, len(content))
		for _, block := range content {
			clean, ok := vendorBlock(block, claude, role == "user")
			if !ok {
				return nil, false
			}
			blocks = append(blocks, clean)
		}
		messages = append(messages, map[string]any{"role": role, "content": blocks})
	}
	out[list] = messages
	return out, user
}

func vendorBlock(block Entity, claude, user bool) (map[string]any, bool) {
	kind := stringField(block, "type")
	clean := map[string]any{"type": kind}
	switch {
	case claude && kind == "text", !claude && kind == "input_text":
		var text string
		if json.Unmarshal(block["text"], &text) != nil || isNull(block["text"]) {
			return nil, false
		}
		clean["text"] = text
	case user && claude && kind == "image":
		var src Entity
		if json.Unmarshal(block["source"], &src) != nil || stringField(src, "type") != "base64" {
			return nil, false
		}
		image := api.ImageSource{Type: "base64", MediaType: stringField(src, "media_type"), Data: stringField(src, "data")}
		if !validInlineImage(&image) {
			return nil, false
		}
		clean["source"] = image
	case user && !claude && kind == "input_image":
		uri := stringField(block, "image_url")
		prefix, data, ok := strings.Cut(uri, ";base64,")
		if !ok || !strings.HasPrefix(prefix, "data:image/") || !validInlineImage(&api.ImageSource{Type: "base64", MediaType: strings.TrimPrefix(prefix, "data:"), Data: data}) {
			return nil, false
		}
		clean["image_url"] = uri
		if detail, exists := block["detail"]; exists {
			switch stringField(block, "detail") {
			case "auto", "low", "high", "original":
				clean["detail"] = detail
			default:
				return nil, false
			}
		}
	default:
		return nil, false
	}
	return clean, true
}
