package model

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// #4662 — the other side of the image policy. A route that REFUSES images
// is known when the tool returns (#3805). A route that TAKES them is bounded
// per request all the same — bytes, count, the many-image rule — and the
// bounds are a verdict on the WHOLE request, replayed over the history on
// every turn: no tool_called event can say whether the image will go out.
// The llm_request event can: it names the images the request replaced
// (images_omitted, beside images_refused).

// takingRoute is a Claude model on an Anthropic route: it takes images, and
// no catalog has to answer for it.
const takingRoute = "anthropic/claude-sonnet-4-6"

// takingRouteBounded configures takingRoute to carry one image per request,
// the bound an operator sets with ITERION_REQUEST_IMAGE_MAX_COUNT.
func takingRouteBounded(t *testing.T) {
	t.Helper()
	t.Setenv(envtrust.EnvPlantedNames, "")
	t.Setenv(tool.EnvRequestImageMaxCount, "1")
	envtrust.ResetForTest()
	t.Cleanup(envtrust.ResetForTest)
}

// promptImage is a prompt carrying one image beside its text.
var promptImage = []api.ContentBlock{
	{Type: "text", Text: "look at the diagram"},
	{Type: "image", Source: &api.ImageSource{Type: "base64", MediaType: "image/png", Data: smallImageData}},
}

// runBoundedReadImage drives the ticket's run: a prompt carrying one image,
// then a read_image call returning one, on takingRouteBounded. It returns the
// requests the provider received and the events the run wrote.
func runBoundedReadImage(t *testing.T) ([]api.CreateMessageRequest, []store.Event) {
	t.Helper()
	takingRouteBounded(t)
	em := &captureEmitter{}
	opts := GenerationOptions{
		Model:    takingRoute,
		Messages: []api.Message{{Role: "user", Content: promptImage}},
		Tools:    []GenerationTool{readImageTool()},
		MaxSteps: 3,
	}
	applyHooks("node", 0, NewStoreEventHooks(context.Background(), em, "run-omitted", iterlog.Nop(), nil, nil), &opts)
	client := newMockClient(toolUseEvents("img-1", "read_image", `{}`, 10, 5), textEvents("done", 10, 5))
	if _, err := GenerateTextDirect(context.Background(), client, opts); err != nil {
		t.Fatalf("generate: %v", err)
	}
	calls := client.getCalls()
	if len(calls) != 2 {
		t.Fatalf("%d requests, want 2", len(calls))
	}
	return calls, em.events
}

// runEvents is the run's events of one type, in order.
func runEvents(events []store.Event, typ store.EventType) []store.Event {
	var out []store.Event
	for _, e := range events {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

// The ticket's run, read as an operator reads it. The model reads the
// marker in place of the tool's image — the request carries the prompt's
// image alone — and the llm_request event of THAT request says so. Before:
// the stream showed the image on tool_called, and nothing anywhere said it
// had been replaced. tool_called keeps the tool's own answer: when the call
// returns, nothing can say whether the next request will carry its image.
func TestLLMRequestEvent_OnATakingRoute_CountsTheImagesTheBoundsOmitted(t *testing.T) {
	calls, events := runBoundedReadImage(t)

	result := calls[1].Messages[len(calls[1].Messages)-1].Content[0]
	if len(result.Content) != 2 || result.Content[0].Type != "text" || result.Content[1].Type != "text" {
		t.Fatalf("the tool result the model reads = %+v, want the description and a marker, never the image", result.Content)
	}
	if marker := result.Content[1].Text; !strings.Contains(marker, "[image omitted from this request") || !strings.Contains(marker, tool.EnvRequestImageMaxCount) {
		t.Errorf("the marker the model reads = %q, want it to name %s", marker, tool.EnvRequestImageMaxCount)
	}

	requests := runEvents(events, store.EventLLMRequest)
	if len(requests) != 2 {
		t.Fatalf("%d llm_request events, want 2", len(requests))
	}
	if _, carried := requests[0].Data["images_omitted"]; carried {
		t.Errorf("the first request, within its bounds, carries images_omitted: %v", requests[0].Data["images_omitted"])
	}
	if n, ok := requests[1].Data["images_omitted"].(int); !ok || n != 1 {
		t.Errorf("the second request's llm_request carries images_omitted = %#v, want 1", requests[1].Data["images_omitted"])
	}
	for i, e := range requests {
		if _, carried := e.Data["images_refused"]; carried {
			t.Errorf("llm_request %d carries images_refused = %v on a route that takes images", i, e.Data["images_refused"])
		}
	}

	called := runEvents(events, store.EventToolCalled)
	if len(called) != 1 {
		t.Fatalf("%d tool_called events, want 1", len(called))
	}
	if out, _ := called[0].Data["output"].(string); out != smallImageOutput {
		t.Errorf("the tool_called event's output = %.120q, want the tool's own answer on a route that takes images", out)
	}
}

// A sandboxed call's llm_request is relayed by the container and re-fired by
// the launcher: the omission count crosses with it. Mutants — the relay
// dropping the field: the first assertion; a zero count crossing as a key:
// the second.
func TestARelayedImageOmissionCrossesToTheHost(t *testing.T) {
	var sent []delegate.Envelope
	container := SandboxRelayHooks(func(env delegate.Envelope) error { sent = append(sent, env); return nil }, nil)
	container.OnLLMRequest("container-node", LLMRequestInfo{MessageCount: 6, ImagesOmitted: 1})
	container.OnLLMRequest("container-node", LLMRequestInfo{MessageCount: 6})

	host := &lockedEmitter{}
	b := NewClawBackend(NewRegistry(), NewStoreEventHooks(context.Background(), host, "run-relay", iterlog.Nop(), nil, nil), RetryPolicy{})
	handler, _ := b.multiplexerHandler(context.Background(), delegate.Task{NodeID: "impl", Iteration: 1}, sessionSeed{}, newCrossingApprovalState())
	for _, env := range sent {
		var wire delegate.EventData
		if err := json.Unmarshal(env.Data, &wire); err != nil {
			t.Fatalf("decode EventData: %v", err)
		}
		handler.OnEvent(wire.Type, wire.Payload)
	}
	requests := runEvents(host.snapshot(), store.EventLLMRequest)
	if len(requests) != 2 {
		t.Fatalf("%d llm_request events re-fired, want 2", len(requests))
	}
	if n, ok := requests[0].Data["images_omitted"].(int); !ok || n != 1 {
		t.Errorf("the relayed request carries images_omitted = %#v, want 1", requests[0].Data["images_omitted"])
	}
	if _, carried := requests[1].Data["images_omitted"]; carried {
		t.Errorf("a relayed request that omitted nothing carries images_omitted: %v", requests[1].Data["images_omitted"])
	}
}

// oversizeScreenshotOutput is screenshot's answer: one PNG 9000 pixels wide,
// over the 8000-pixel side an Anthropic route holds an image to.
func oversizeScreenshotOutput(t *testing.T) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"description": "screen",
		"blocks":      []api.ContentBlock{{Type: "image", Source: &api.ImageSource{Type: "base64", MediaType: "image/png", Data: encodedGrayPNG(t, 9000, 600)}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The tool loop reduces a screenshot over the route's per-image bound, and
// the model reads the reduced one with its note: the original never reaches
// anyone. The tool_called event carries the answer the conversation keeps —
// the reduced image, the note — never the original. Before: it carried the
// tool's output as it returned it, the original bytes (#4662).
func TestToolCalledEvent_AReducedScreenshot_ShowsTheAnswerTheConversationKeeps(t *testing.T) {
	raw := oversizeScreenshotOutput(t)
	em := &captureEmitter{}
	opts := GenerationOptions{
		Model:    takingRoute,
		Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "look at the screen"}}}},
		Tools: []GenerationTool{{
			Name:        "screenshot",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute:     func(context.Context, json.RawMessage) (string, error) { return raw, nil },
			imageResult: true,
		}},
		MaxSteps: 3,
	}
	applyHooks("node", 0, NewStoreEventHooks(context.Background(), em, "run-reduced", iterlog.Nop(), nil, nil), &opts)
	client := newMockClient(toolUseEvents("shot-1", "screenshot", `{}`, 10, 5), textEvents("done", 10, 5))
	if _, err := GenerateTextDirect(context.Background(), client, opts); err != nil {
		t.Fatalf("generate: %v", err)
	}
	calls := client.getCalls()
	if len(calls) != 2 {
		t.Fatalf("%d requests, want 2", len(calls))
	}
	// What the model reads: the reduced image (a JPEG now), then its note.
	result := calls[1].Messages[len(calls[1].Messages)-1].Content[0]
	if len(result.Content) != 3 || result.Content[1].Type != "image" || !tool.IsReductionNote(result.Content[2].Text) {
		t.Fatalf("the tool result the model reads = %+v, want the description, the reduced image, its note", result.Content)
	}

	called := runEvents(em.events, store.EventToolCalled)
	if len(called) != 1 {
		t.Fatalf("%d tool_called events, want 1", len(called))
	}
	out, _ := called[0].Data["output"].(string)
	if out == raw {
		t.Errorf("the tool_called event carries the tool's output as it returned it, the original %d-byte image the model never read", len(raw))
	}
	res, err := tool.DecodeImageResult(out)
	if err != nil {
		t.Fatalf("the event's output does not decode as the tool's own answer: %v", err)
	}
	read, err := tool.ImageResultContentOf("screenshot", res, anthropicPolicy(t))
	if err != nil {
		t.Fatalf("the event's output, read back through the door: %v", err)
	}
	if !slices.EqualFunc(read, result.Content, func(a, b api.ContentBlock) bool {
		sameSource := a.Source == nil && b.Source == nil || a.Source != nil && b.Source != nil && *a.Source == *b.Source
		return a.Type == b.Type && a.Text == b.Text && sameSource
	}) {
		t.Errorf("the event's output read back through the door is not what the model reads:\n got %+v\nwant %+v", read, result.Content)
	}
	if strings.Contains(out, encodedGrayPNG(t, 9000, 600)) {
		t.Errorf("the tool_called event carries the original image")
	}
}

// The persisted event: a request that omitted images carries their count, a
// request that refused them carries that count and never the other, and a
// request that carried every image carries neither key. Mutants — the hook
// dropping the write: the first assertion; a zero count written as a key:
// the third.
func TestStoreLLMRequestEvent_CarriesImagesOmitted(t *testing.T) {
	em := &captureEmitter{}
	hooks := NewStoreEventHooks(context.Background(), em, "run-omitted", iterlog.Nop(), nil, nil)
	hooks.OnLLMRequest("node", LLMRequestInfo{MessageCount: 6, ImagesOmitted: 2})
	hooks.OnLLMRequest("node", LLMRequestInfo{MessageCount: 6, ImagesRefused: 1})
	hooks.OnLLMRequest("node", LLMRequestInfo{MessageCount: 6})
	requests := runEvents(em.events, store.EventLLMRequest)
	if len(requests) != 3 {
		t.Fatalf("%d llm_request events, want 3", len(requests))
	}
	if n, ok := requests[0].Data["images_omitted"].(int); !ok || n != 2 {
		t.Errorf("images_omitted = %#v, want 2 on the request that omitted images", requests[0].Data["images_omitted"])
	}
	if _, carried := requests[0].Data["images_refused"]; carried {
		t.Errorf("a request on a route that takes images carries images_refused: %v", requests[0].Data["images_refused"])
	}
	if n, ok := requests[1].Data["images_refused"].(int); !ok || n != 1 {
		t.Errorf("images_refused = %#v, want 1 on the request that refused images", requests[1].Data["images_refused"])
	}
	if _, carried := requests[1].Data["images_omitted"]; carried {
		t.Errorf("a request on a route that refuses images carries images_omitted: %v", requests[1].Data["images_omitted"])
	}
	for _, key := range []string{"images_omitted", "images_refused"} {
		if _, carried := requests[2].Data[key]; carried {
			t.Errorf("a request that carried every image carries %s: %v", key, requests[2].Data[key])
		}
	}
}

// The RequestInfo the hook receives, on the ticket's run: the second
// request omits one image and refuses none. The route's own answer, not a
// count the hook re-derives: the first request carried its image.
func TestRequestInfo_OnATakingRoute_CountsTheOmittedImagesAlone(t *testing.T) {
	takingRouteBounded(t)
	var requests []RequestInfo
	client := newMockClient(toolUseEvents("img-1", "read_image", `{}`, 10, 5), textEvents("done", 10, 5))
	_, err := GenerateTextDirect(context.Background(), client, GenerationOptions{
		Model:    takingRoute,
		Messages: []api.Message{{Role: "user", Content: promptImage}},
		Tools:    []GenerationTool{readImageTool()},
		MaxSteps: 3,
		OnRequest: func(info RequestInfo) {
			requests = append(requests, info)
		},
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(requests) != 2 {
		t.Fatalf("%d requests, want 2", len(requests))
	}
	if requests[0].ImagesOmitted != 0 || requests[0].ImagesRefused != 0 {
		t.Errorf("the first request, within its bounds: omitted %d refused %d, want 0 0", requests[0].ImagesOmitted, requests[0].ImagesRefused)
	}
	if requests[1].ImagesOmitted != 1 || requests[1].ImagesRefused != 0 {
		t.Errorf("the second request: omitted %d refused %d, want 1 0 on a route that takes images", requests[1].ImagesOmitted, requests[1].ImagesRefused)
	}
}

// omittedWeather is GenerateObjectDirect's answer.
type omittedWeather struct {
	City string `json:"city"`
}

// A structured request (GenerateObjectDirect) is bounded like the text
// loop's and says it the same way: the oldest of two history images goes,
// and its llm_request event counts it.
func TestLLMRequestEvent_OnAStructuredRequest_CountsTheImagesTheBoundsOmitted(t *testing.T) {
	takingRouteBounded(t)
	var requests []RequestInfo
	client := newMockClient(structuredAnswerEvents)
	_, err := GenerateObjectDirect[omittedWeather](context.Background(), client, GenerationOptions{
		Model:          takingRoute,
		ExplicitSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
		Messages:       toolRounds(0, 2, 10),
		OnRequest: func(info RequestInfo) {
			requests = append(requests, info)
		},
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(requests) != 1 {
		t.Fatalf("%d requests, want 1", len(requests))
	}
	if requests[0].ImagesOmitted != 1 || requests[0].ImagesRefused != 0 {
		t.Errorf("the structured request: omitted %d refused %d, want 1 0", requests[0].ImagesOmitted, requests[0].ImagesRefused)
	}
}

// omissionMarkers is how many tool results of a built request carry an
// omission marker where the conversation held an image — counted off the
// request alone, the way a reader of the wire would.
func omissionMarkers(messages []api.Message) int {
	n := 0
	for _, m := range messages {
		for _, b := range m.Content {
			if b.Type != "tool_result" {
				continue
			}
			for _, c := range b.Content {
				if c.Type == "text" && strings.HasPrefix(c.Text, "[image omitted from this request") {
					n++
				}
			}
		}
	}
	return n
}

// replacedRequestImages, bound by bound. Each row builds a request under a
// policy and holds the count to the omission markers the request carries —
// counted off the wire, never to a second reading of the bounds. On a route
// that takes images the count is omitted whatever bound replaced the image;
// on one that takes none it is refused; a prompt the bounds cannot carry
// refuses the request whole, and nothing fires for it. Mutants — the count
// reading the conversation alone (every row where an image stays), the split
// dropped (the refusing rows), a prompt image counted (every row with one).
func TestReplacedRequestImages_IsWhatTheRequestDidToTheHistoryImages(t *testing.T) {
	wide := encodedGrayPNG(t, 9000, 600)
	overSide := toolRounds(0, 2, 10)
	overSide[2].Content[0].Content[1].Source.Data = wide
	qhd := encodedGrayPNG(t, 2560, 1440)
	many := toolRounds(0, 25, 10)
	for i := 2; i < len(many); i += 2 {
		many[i].Content[0].Content[1].Source.Data = qhd
	}
	under := anthropicPolicy(t)
	over := anthropicPolicy(t)
	over.MaxRequestImages = 4
	byBytes := anthropicPolicy(t)
	byBytes.MaxRequestImageBytes = 25
	neverFits := anthropicPolicy(t)
	neverFits.MaxRequestImages = 1
	perImage := anthropicPolicy(t)
	perImage.MaxImageBase64Bytes = 5
	refusing := tool.ImagePolicy{Route: "openai_compatible/scaleway/glm-5.3", Acceptance: tool.ImagesRefused}
	for _, tc := range []struct {
		name   string
		policy tool.ImagePolicy
		msgs   []api.Message
		// refusedWhole is the error a prompt the route cannot carry
		// refuses the request with: no request is built, no event fires.
		refusedWhole any
	}{
		{"within every bound", under, toolRounds(0, 2, 10), nil},
		{"over the count", over, toolRounds(0, 6, 10), nil},
		{"over the bytes", byBytes, toolRounds(0, 6, 10), nil},
		{"the last run's image, which cannot fit beside the prompt's", neverFits, toolRounds(10, 1, 10), nil},
		{"over the per-image bound, produced under another route", perImage, toolRounds(0, 3, 10), nil},
		{"over the per-image side, produced under another route", under, overSide, nil},
		{"over the many-image rule", under, many, nil},
		{"a route that takes none: every history image", refusing, toolRounds(0, 3, 10), nil},
		{"a route that takes none, a prompt image", refusing, toolRounds(10, 2, 10), &RequestImagesRefusedError{}},
		{"the prompt alone over the bytes", byBytes, toolRounds(30, 2, 10), &RequestImagesTooLargeError{}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			opts := GenerationOptions{Model: takingRoute, images: tc.policy}
			req, err := buildRequest(opts, tc.msgs, nil, nil)
			if tc.refusedWhole != nil {
				if !errors.As(err, &tc.refusedWhole) {
					t.Fatalf("err = %v, want the request refused whole as %T", err, tc.refusedWhole)
				}
				return
			}
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			got := replacedRequestImages(tc.msgs, req.Messages, tc.policy)
			if want := omissionMarkers(req.Messages); got.refused+got.omitted != want {
				t.Errorf("replaced %d images (refused %d, omitted %d), want the request's %d omission markers", got.refused+got.omitted, got.refused, got.omitted, want)
			}
			if tc.policy.Acceptance == tool.ImagesRefused {
				if got.omitted != 0 || got.refused != toolImages(tc.msgs) {
					t.Errorf("a route that takes none: refused %d omitted %d, want every history image refused (%d) and none omitted", got.refused, got.omitted, toolImages(tc.msgs))
				}
			} else if got.refused != 0 {
				t.Errorf("a route that takes images: refused %d, want 0", got.refused)
			}
		})
	}
}

// imageOutcome.eventOutput on a reduced image: the outcome's asRead is the
// answer the conversation keeps, and the event records it in place of the
// tool's output; a producer the door does not reduce (read_image) is refused
// as before and the event says so. The end-to-end witness is the generation
// above; this pins the outcome on its own.
func TestImageOutcome_AReducedImageIsRecordedAsTheConversationKeepsIt(t *testing.T) {
	raw := `{"description":"screen","blocks":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + encodedGrayPNG(t, 9000, 600) + `"}}]}`
	policy := anthropicPolicy(t)
	out := shapeImageOutcome("screenshot", raw, policy)
	if out.err != nil || len(out.content) != 3 || out.content[1].Source == nil {
		t.Fatalf("a screenshot over the side: err=%v content=%d blocks", out.err, len(out.content))
	}
	got, n := out.eventOutput(raw)
	if n != 0 {
		t.Errorf("images refused = %d on a route that takes images, want 0", n)
	}
	res, err := tool.DecodeImageResult(got)
	if err != nil {
		t.Fatalf("the event's output does not decode as the tool's own answer: %v", err)
	}
	switch {
	case got == raw:
		t.Errorf("the event's output is the tool's output as it returned it: the original image the model never read")
	case res.Description != "screen" || len(res.Blocks) != 2:
		t.Errorf("the event's output decodes to description %q and %d blocks, want the description, the reduced image, its note", res.Description, len(res.Blocks))
	default:
		if image, read := res.Blocks[0].Source, out.content[1].Source; image == nil || *image != *read {
			t.Errorf("the event's image is not the reduced one the model reads: %+v, want %+v", image, read)
		}
		if res.Blocks[0].Type != "image" || !tool.IsReductionNote(res.Blocks[1].Text) {
			t.Errorf("the event's output carries %s then %q after the image, want the reduction note", res.Blocks[0].Type, res.Blocks[1].Text)
		}
	}

	// A producer the door does not reduce: the image is refused, and the
	// event says what the model read, as before.
	refused := shapeImageOutcome("read_image", raw, policy)
	if refused.err == nil {
		t.Fatal("read_image's over-side image was not refused")
	}
	if got, _ := refused.eventOutput(raw); got == raw || !strings.Contains(got, "tool error: read_image") {
		t.Errorf("the event's output for a refused read_image = %.120q, want the tool error the model read", got)
	}
}

// structuredAnswerEvents is a structured request's successful answer.
var structuredAnswerEvents = []api.StreamEvent{
	{Type: api.EventMessageStart, InputTokens: 80},
	{Type: api.EventContentBlockStart, Index: 0, ContentBlock: api.ContentBlockInfo{Type: "tool_use", Index: 0, ID: "tu_1", Name: "structured_output"}},
	{Type: api.EventContentBlockDelta, Index: 0, Delta: api.Delta{Type: "input_json_delta", PartialJSON: `{"city":"Paris"}`}},
	{Type: api.EventContentBlockStop, Index: 0},
	{Type: api.EventMessageDelta, StopReason: "tool_use", Usage: api.UsageDelta{Reported: true, OutputTokens: 15}},
	{Type: api.EventMessageStop},
}

// The structured request's retry, after a context-window rejection, is a
// request of its own — built from the compacted history — and is counted
// like the first: each request's count is the markers it carried. Mutant —
// the retry counting the history against itself: the second request.
func TestLLMRequestEvent_OnAStructuredRetry_CountsTheImagesTheCompactedRequestOmitted(t *testing.T) {
	takingRouteBounded(t)
	client := newMockClient([]api.StreamEvent{
		{Type: api.EventError, ErrorMessage: "openai: API error 400: litellm.ContextWindowExceededError: This model's maximum context length is 262144 tokens. However, you requested 8192 output tokens and your prompt contains at least 253953 input tokens"},
	}, structuredAnswerEvents)
	// ~100k estimated tokens: over the 64k rung, which is what makes the
	// retry's history a compacted one.
	body := strings.Repeat("x ", 8_000)
	msgs := toolRounds(0, 3, 10)
	for i := 0; i < 25; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append([]api.Message{{Role: role, Content: []api.ContentBlock{{Type: "text", Text: body}}}}, msgs...)
	}
	var requests []RequestInfo
	_, err := GenerateObjectDirect[omittedWeather](context.Background(), client, GenerationOptions{
		Model:          takingRoute,
		ExplicitSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
		Messages:       msgs,
		OnRequest: func(info RequestInfo) {
			requests = append(requests, info)
		},
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	calls := client.getCalls()
	if len(calls) != 2 || len(requests) != 2 {
		t.Fatalf("%d requests for %d calls, want the rejected one and its retry", len(requests), len(calls))
	}
	for i := range calls {
		if want := omissionMarkers(calls[i].Messages); requests[i].ImagesOmitted != want || requests[i].ImagesRefused != 0 {
			t.Errorf("request %d: omitted %d refused %d, want the %d markers it carried and no refusal", i, requests[i].ImagesOmitted, requests[i].ImagesRefused, want)
		}
	}
	if requests[1].ImagesOmitted == 0 {
		t.Errorf("the retry carried no omission marker: its count proves nothing")
	}
}
