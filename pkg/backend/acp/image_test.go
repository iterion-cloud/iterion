package acp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Synthetic, distinct pixels make omissions and attachment swaps observable.
func imageRequest(t *testing.T, model string) (api.CreateMessageRequest, [2]string) {
	t.Helper()
	var data [2]string
	var blocks [2]api.ContentBlock
	for i := range data {
		pixel := image.NewGray(image.Rect(0, 0, 1, 1))
		pixel.SetGray(0, 0, color.Gray{Y: uint8(i * 255)})
		var buf bytes.Buffer
		if err := png.Encode(&buf, pixel); err != nil {
			t.Fatal(err)
		}
		data[i] = base64.StdEncoding.EncodeToString(buf.Bytes())
		blocks[i] = api.ContentBlock{Type: "image", Source: &api.ImageSource{Type: "base64", MediaType: "image/png", Data: data[i]}}
	}
	return api.CreateMessageRequest{Model: model, Messages: []api.Message{
		{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "compare"}, blocks[0]}},
		{Role: "assistant", Content: []api.ContentBlock{{Type: "tool_use", Name: "capture", ID: "shot"}}},
		{Role: "user", Content: []api.ContentBlock{{Type: "tool_result", ToolUseID: "shot", Content: []api.ContentBlock{
			{Type: "text", Text: "capture result"}, blocks[1],
		}}}},
	}}, data
}

func checkImageDecision(t *testing.T, p TurnProvider, req api.CreateMessageRequest, ctx context.Context) {
	t.Helper()
	before, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := p.StreamResponse(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for event := range ch {
		text += event.Delta.Text
	}
	if text != "done" {
		t.Error("missing final text")
	}
	if after, err := json.Marshal(req); err != nil || !bytes.Equal(before, after) {
		t.Error("image submission changed the original history")
	}
}

func TestTurnImageNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
	}{
		{"advertised", `{"image":{}}`},
		{"missing", `{}`},
		{"null", `{"image":null}`},
		{"wrong_shape", `{"image":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testContext(t)
			req, data := imageRequest(t, probeModel)
			client, peer := net.Pipe()
			var sessions, prompts atomic.Int32
			submitted := make(chan json.RawMessage, 1)
			ready := make(chan *Conn, 1)
			s := NewConn(peer, ConnOptions{Request: func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
				switch method {
				case "initialize":
					return json.RawMessage(`{"protocolVersion":2,"info":{"name":"fixture","version":"1"},"capabilities":{"session":{"title":{},"systemPrompt":{},"prompt":` + tc.prompt + `}}}`), nil
				case "session/new":
					sessions.Add(1)
				case "session/set_title":
					return map[string]string{"title": "Iterion"}, nil
				case "session/prompt":
					prompts.Add(1)
					submitted <- params
					server := <-ready
					_ = update(ctx, server, `{"sessionUpdate":"state_update","state":"running","background":[]}`)
					_ = update(ctx, server, `{"sessionUpdate":"user_message","messageId":"u","content":[]}`)
					_ = update(ctx, server, `{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"{\"text\":\"done\"}"}}`)
					_ = update(ctx, server, probeIdle("end_turn"))
					return map[string]string{"messageId": "u"}, nil
				case "session/close":
					return struct{}{}, nil
				}
				return baseHandler(ctx, method, params)
			}})
			ready <- s
			defer s.Close()
			p := TurnProvider{Agent: Implementation{Name: "fixture", Version: "1"}, Model: probeModel, Open: func(context.Context, Limits) (TurnLaunch, error) {
				return TurnLaunch{Stream: client, Cwd: t.TempDir(), Report: func() (Receipt, error) {
					return Receipt{Model: probeModel, Input: 10, Output: 3}, nil
				}}, nil
			}}
			if tc.name != "advertised" {
				_, err := p.StreamResponse(ctx, req)
				var refusal *delegate.ErrCapabilityUnsupported
				if !errors.As(err, &refusal) || refusal.Capability != "session.prompt.image" || sessions.Load() != 0 || prompts.Load() != 0 {
					t.Errorf("expected pre-session image refusal, got %v sessions=%d prompts=%d", err, sessions.Load(), prompts.Load())
				}
				return
			}
			checkImageDecision(t, p, req, ctx)
			if sessions.Load() != 1 || prompts.Load() != 1 {
				t.Fatal("expected a single session and prompt")
			}
			raw := <-submitted
			checkImagePromptSchema(t, raw)
			var params struct {
				Prompt []struct{ Type, Text, MIMEType, Data string }
			}
			if err := json.Unmarshal(raw, &params); err != nil || len(params.Prompt) != 3 || params.Prompt[0].Type != "text" {
				t.Fatal("expected one text block followed by two native images")
			}
			text := params.Prompt[0].Text
			for i, want := range data {
				b := params.Prompt[i+1]
				if b.Type != "image" || b.MIMEType != "image/png" || b.Data != want || strings.Contains(text, want) {
					t.Errorf("attachment %d missing, swapped, or present in text", i+1)
				}
			}
			var input struct{ Messages []api.Message }
			if err := json.Unmarshal([]byte(text), &input); err != nil || len(input.Messages) != 3 || len(input.Messages[0].Content) != 2 || len(input.Messages[2].Content) != 1 {
				t.Fatal("malformed history")
			}
			user, result := input.Messages[0].Content[1], input.Messages[2].Content[0]
			if user.Type != "image_reference" || user.ID != "1" || result.ToolUseID != "shot" || len(result.Content) != 2 || result.Content[0].Text != "capture result" || result.Content[1].Type != "image_reference" || result.Content[1].ID != "2" {
				t.Error("lost image reference or tool-result linkage")
			}
		})
	}
}

func checkImagePromptSchema(t *testing.T, raw []byte) {
	t.Helper()
	f, err := os.Open("testdata/schema-v2.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	doc, err := jsonschema.UnmarshalJSON(f)
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	const uri = "https://fixture.invalid/acp-v2"
	if err := compiler.AddResource(uri, doc); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(uri + "#/$defs/PromptRequest")
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(value); err != nil {
		t.Fatal(err)
	}
}

func TestTurnImageRefusedBeforeOpen(t *testing.T) {
	p := TurnProvider{Agent: Implementation{Name: "fixture", Version: "1"}, Model: probeModel, Open: func(context.Context, Limits) (TurnLaunch, error) {
		t.Fatal("launched for unsupported media")
		return TurnLaunch{}, nil
	}}
	req, data := imageRequest(t, probeModel)
	for name, src := range map[string]*api.ImageSource{
		"missing":     nil,
		"url":         {Type: "url", URL: "https://fixture.invalid/image"},
		"mixed":       {Type: "base64", MediaType: "image/png", Data: data[1], URL: "https://fixture.invalid/image"},
		"unsupported": {Type: "base64", MediaType: "image/svg+xml", Data: data[1]},
		"mismatch":    {Type: "base64", MediaType: "image/jpeg", Data: data[1]},
		"bad_tail":    {Type: "base64", MediaType: "image/png", Data: data[1] + "!"},
		"bad_header":  {Type: "base64", MediaType: "image/png", Data: "YWJj"},
	} {
		t.Run(name, func(t *testing.T) {
			req.Messages[2].Content[0].Content[1].Source = src
			_, err := p.StreamResponse(t.Context(), req)
			var refusal *delegate.ErrCapabilityUnsupported
			if !errors.As(err, &refusal) || refusal.Backend != "acp" || strings.Contains(err.Error(), "fixture.invalid") || strings.Contains(err.Error(), data[1]) {
				t.Errorf("expected redacted typed refusal, got %T", err)
			}
		})
	}
}
