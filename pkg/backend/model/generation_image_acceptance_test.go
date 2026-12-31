package model

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/pkg/backend/compatgw"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelspecs"
	"github.com/iterion-cloud/iterion/pkg/backend/tool"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/scripthost"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// smallImageOutput is read_image's output: one tiny PNG-declared image.
const smallImageOutput = `{"description":"diagram.png","blocks":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]}`

func readImageTool() GenerationTool {
	return GenerationTool{
		Name:        "read_image",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Execute:     func(context.Context, json.RawMessage) (string, error) { return smallImageOutput, nil },
		imageResult: true,
	}
}

// pliageGateway configures the process the way the PLIAGE deployment is: a
// gateway whose catalog provider is models.dev's scaleway, its ids named
// provider-first. hatch is ITERION_IMAGE_ACCEPTANCE ("" unset).
func pliageGateway(t *testing.T, hatch string) {
	t.Helper()
	t.Setenv(envtrust.EnvPlantedNames, "")
	t.Setenv(compatgw.CatalogProviderEnv, "scaleway")
	t.Setenv(compatgw.CatalogModelsEnv, "")
	t.Setenv(compatgw.ResolvedEnvName, "")
	t.Setenv(tool.EnvImageAcceptance, hatch)
	envtrust.ResetForTest()
	compatgw.ResetCatalogCaches()
	t.Cleanup(envtrust.ResetForTest)
	t.Cleanup(compatgw.ResetCatalogCaches)
}

// anyImage reports whether a request carries an image anywhere — a prompt
// image or a tool result's.
func anyImage(messages []api.Message) bool {
	for _, m := range messages {
		for _, b := range m.Content {
			if b.Type == "image" {
				return true
			}
			for _, c := range b.Content {
				if c.Type == "image" {
					return true
				}
			}
		}
	}
	return false
}

// runReadImage drives one generation whose model calls read_image once, and
// returns the requests the provider received.
func runReadImage(t *testing.T, spec string) []api.CreateMessageRequest {
	t.Helper()
	client := newMockClient(toolUseEvents("img-1", "read_image", `{}`, 10, 5), textEvents("done", 10, 5))
	_, err := GenerateTextDirect(context.Background(), client, GenerationOptions{
		Model:    spec,
		Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "look at the diagram"}}}},
		Tools:    []GenerationTool{readImageTool()},
		MaxSteps: 3,
	})
	if err != nil {
		t.Fatalf("%s: generate: %v", spec, err)
	}
	calls := client.getCalls()
	if len(calls) != 2 {
		t.Fatalf("%s: %d requests, want 2", spec, len(calls))
	}
	return calls
}

// The PLIAGE case: on openai_compatible/scaleway/glm-5.3, whose models.dev
// row is text-only, read_image's image becomes a recoverable tool error the
// model reads, and no request carries the image. The node continues: the
// second request goes out with the error as the tool result.
func TestReadImage_OnATextOnlyGatewayRoute_IsARecoverableRefusal(t *testing.T) {
	pliageGateway(t, "")
	calls := runReadImage(t, "openai_compatible/scaleway/glm-5.3")
	for i, c := range calls {
		if anyImage(c.Messages) {
			t.Fatalf("request %d carries an image to a route that refuses them", i)
		}
	}
	msgs := calls[1].Messages
	result := msgs[len(msgs)-1].Content[0]
	text := result.Content
	if !result.IsError || len(text) == 0 {
		t.Fatalf("tool result = %+v, want an is_error result", result)
	}
	for _, want := range []string{`"openai_compatible/scaleway/glm-5.3" does not accept images`, "again will not help", "another way", "The tool described the image: diagram.png"} {
		if !strings.Contains(text[0].Text, want) {
			t.Errorf("the refusal %q does not say %q", text[0].Text, want)
		}
	}
}

// A route whose row takes images, and a route no table carries, send the
// image as before.
func TestReadImage_OnAVisionOrUnknownGatewayRoute_SendsTheImage(t *testing.T) {
	pliageGateway(t, "")
	for _, spec := range []string{
		"openai_compatible/scaleway/mistral-small-3.2-24b-instruct-2506",
		"openai_compatible/scaleway/no-such-model",
	} {
		calls := runReadImage(t, spec)
		if !anyImage(calls[1].Messages) {
			t.Errorf("%s: the image did not reach the route", spec)
		}
	}
}

// smallImageData is the base64 payload smallImageOutput carries.
const smallImageData = "QUJD"

// The event stream must say the image was refused (#3805): on a refusing
// route the model reads the refusal, not the image, so the read_image
// completion's persisted tool_called event records that text — never the
// raw image bytes — and carries the refused count. The generation runs
// through the store hooks, so the event asserted on is the one an operator
// reads (studio, remote run events).
func TestToolCalledEvent_OnARefusingRoute_RecordsTheRefusalNotTheImage(t *testing.T) {
	pliageGateway(t, "")
	client := newMockClient(toolUseEvents("img-1", "read_image", `{}`, 10, 5), textEvents("done", 10, 5))
	em := &captureEmitter{}
	opts := GenerationOptions{
		Model:    "openai_compatible/scaleway/glm-5.3",
		Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "look at the diagram"}}}},
		Tools:    []GenerationTool{readImageTool()},
		MaxSteps: 3,
	}
	applyHooks("node", 0, NewStoreEventHooks(context.Background(), em, "run-img", iterlog.Nop(), nil, nil), &opts)
	if _, err := GenerateTextDirect(context.Background(), client, opts); err != nil {
		t.Fatalf("generate: %v", err)
	}
	var called *store.Event
	for i := range em.events {
		if e := &em.events[i]; e.Type == store.EventToolCalled && e.Data["tool"] == "read_image" {
			called = e
		}
	}
	if called == nil {
		t.Fatalf("no read_image tool_called event among %d", len(em.events))
	}
	for _, banned := range []string{`"type":"image"`, smallImageData} {
		if out, _ := called.Data["output"].(string); strings.Contains(out, banned) {
			t.Errorf("the tool_called event's output carries the raw image (%s): %.120q", banned, out)
		}
	}
	out, _ := called.Data["output"].(string)
	for _, want := range []string{"does not accept images", "again will not help"} {
		if !strings.Contains(out, want) {
			t.Errorf("the tool_called event's output %.120q does not say %q", out, want)
		}
	}
	if n, _ := called.Data["images_refused"].(int); n != 1 {
		t.Errorf("images_refused = %#v, want 1", called.Data["images_refused"])
	}
}

// The persisted event says the same: the event's output is the refusal and
// an images_refused count names how many images it replaced, so an operator
// reading the run (studio, remote run events) sees a refusal where today
// they see an image that never reached the model (#3805). A call the policy
// did not touch carries no count.
func TestStoreToolCalledEvent_CarriesImagesRefused(t *testing.T) {
	em := &captureEmitter{}
	hooks := NewStoreEventHooks(context.Background(), em, "run-img", iterlog.Nop(), nil, nil)
	hooks.OnToolCall("node", LLMToolCallInfo{
		ToolName:      "read_image",
		ToolUseID:     "img-1",
		Output:        `tool error: read_image returned an image result the model cannot receive: read_image returned an image, and model route "openai_compatible/scaleway/glm-5.3" does not accept images: calling read_image again will not help`,
		ImagesRefused: 1,
	})
	var found *store.Event
	for i := range em.events {
		if em.events[i].Type == store.EventToolCalled {
			found = &em.events[i]
		}
	}
	if found == nil {
		t.Fatalf("no tool_called event among %d", len(em.events))
	}
	if n, ok := found.Data["images_refused"].(int); !ok || n != 1 {
		t.Errorf("images_refused = %#v, want 1", found.Data["images_refused"])
	}
	out, _ := found.Data["output"].(string)
	if !strings.Contains(out, "does not accept images") {
		t.Errorf("output %.160q does not name the refusal", out)
	}
	if strings.Contains(out, smallImageData) {
		t.Errorf("output carries the raw image bytes")
	}
	hooks.OnToolCall("node", LLMToolCallInfo{ToolName: "bash", Output: "ok"})
	for _, e := range em.events {
		if e.Type == store.EventToolCalled && e.Data["tool"] == "bash" {
			if _, carried := e.Data["images_refused"]; carried {
				t.Errorf("an untouched call carries images_refused: %v", e.Data["images_refused"])
			}
		}
	}
}

// The operator's override: send ignores the catalog's refusal.
func TestImageAcceptanceSend_OverridesAStatedRefusal(t *testing.T) {
	pliageGateway(t, "send")
	calls := runReadImage(t, "openai_compatible/scaleway/glm-5.3")
	if !anyImage(calls[1].Messages) {
		t.Fatal("ITERION_IMAGE_ACCEPTANCE=send did not send the image")
	}
}

// An invalid override fails the generation, naming the knob, before any
// request goes out.
func TestImageAcceptance_AnInvalidValueIsAnError(t *testing.T) {
	pliageGateway(t, "sometimes")
	opts := GenerationOptions{Model: "openai_compatible/scaleway/glm-5.3"}
	if _, err := withRouteImagePolicy(context.Background(), &opts); err == nil || !strings.Contains(err.Error(), tool.EnvImageAcceptance) {
		t.Fatalf("err = %v, want an error naming %s", err, tool.EnvImageAcceptance)
	}
}

// Images produced under a vision route and replayed onto a text-only one (a
// fallback) go out as markers, the reduction note with them; the history
// keeps them.
func TestBuildRequest_HistoryImagesOnARefusingRouteBecomeMarkers(t *testing.T) {
	pliageGateway(t, "")
	opts := GenerationOptions{Model: "openai_compatible/scaleway/glm-5.3"}
	if _, err := withRouteImagePolicy(context.Background(), &opts); err != nil {
		t.Fatal(err)
	}
	if opts.images.Acceptance != tool.ImagesRefused {
		t.Fatalf("acceptance %v, want ImagesRefused", opts.images.Acceptance)
	}
	shot := toolImageResult("shot", 40)
	shot.Content = append(shot.Content, api.ContentBlock{Type: "text", Text: "[image 1 was reduced to fit this model route's per-image limits: 4000x3000 → 2000x1500]"})
	messages := []api.Message{
		{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "look"}}},
		{Role: "assistant", Content: []api.ContentBlock{{Type: "tool_use", ID: "shot", Name: "screenshot"}}},
		{Role: "user", Content: []api.ContentBlock{shot}},
	}
	req, err := buildRequest(opts, messages, nil, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if anyImage(req.Messages) {
		t.Fatal("the replayed image reached a route that refuses images")
	}
	got := req.Messages[2].Content[0].Content
	if len(got) != 2 || !strings.Contains(got[1].Text, "does not accept images") {
		t.Fatalf("tool result = %+v, want its text then the route marker, the reduction note gone", got)
	}
	if messages[2].Content[0].Content[1].Type != "image" {
		t.Error("the conversation lost its image: the refusal must shape the request only")
	}
}

// A prompt image on a route that refuses images is the operator's
// attachment, which no tool can replace: the generation fails with a typed
// error before any request goes out.
func TestPromptImage_OnARefusingRoute_IsRefusedBeforeAnyRequest(t *testing.T) {
	pliageGateway(t, "")
	client := newMockClient(textEvents("never", 10, 5))
	_, err := GenerateTextDirect(context.Background(), client, GenerationOptions{
		Model: "openai_compatible/scaleway/glm-5.3",
		Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{
			{Type: "text", Text: "what is this"},
			{Type: "image", Source: &api.ImageSource{Type: "base64", MediaType: "image/png", Data: "QUJD"}},
		}}},
	})
	var refused *RequestImagesRefusedError
	if !errors.As(err, &refused) || refused.Count != 1 || !strings.Contains(err.Error(), tool.EnvImageAcceptance) {
		t.Fatalf("err = %v, want *RequestImagesRefusedError naming %s", err, tool.EnvImageAcceptance)
	}
	if n := len(client.getCalls()); n != 0 {
		t.Fatalf("%d requests went out, want none", n)
	}
}

// The refusal's twin, on the same route: an image tool whose output does
// not decode. The model does not read that output either — it reads the tool
// error naming why — so the event records exactly that text and no count: no
// image was refused, because none was ever an image (#3805).
func TestToolCalledEvent_OnARefusingRoute_RecordsTheErrorTheModelReadForAnUndecodableOutput(t *testing.T) {
	pliageGateway(t, "")
	client := newMockClient(toolUseEvents("img-1", "read_image", `{}`, 10, 5), textEvents("done", 10, 5))
	em := &captureEmitter{}
	opts := GenerationOptions{
		Model:    "openai_compatible/scaleway/glm-5.3",
		Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "look"}}}},
		Tools: []GenerationTool{{Name: "read_image", InputSchema: json.RawMessage(`{"type":"object"}`),
			Execute:     func(context.Context, json.RawMessage) (string, error) { return `{oops`, nil },
			imageResult: true}},
		MaxSteps: 3,
	}
	applyHooks("node", 0, NewStoreEventHooks(context.Background(), em, "run-img", iterlog.Nop(), nil, nil), &opts)
	if _, err := GenerateTextDirect(context.Background(), client, opts); err != nil {
		t.Fatalf("generate: %v", err)
	}
	var called *store.Event
	for i := range em.events {
		if e := &em.events[i]; e.Type == store.EventToolCalled && e.Data["tool"] == "read_image" {
			called = e
		}
	}
	if called == nil {
		t.Fatalf("no read_image tool_called event among %d", len(em.events))
	}
	var read string
	calls := client.getCalls()
	for _, m := range calls[len(calls)-1].Messages {
		for _, b := range m.Content {
			if b.Type == "tool_result" && b.ToolUseID == "img-1" && len(b.Content) > 0 {
				read = b.Content[0].Text
			}
		}
	}
	if read == "" {
		t.Fatal("the model read no tool result for the call")
	}
	if out, _ := called.Data["output"].(string); out != read {
		t.Errorf("the event's output %.160q is not what the model read: %.160q", out, read)
	}
	if _, carried := called.Data["images_refused"]; carried {
		t.Errorf("an undecodable output carries images_refused: %v", called.Data["images_refused"])
	}
}

// A history image a fallback replays onto a refusing route stops reaching
// the model: the request replaces it with the refusal marker, and the
// llm_request event carries the count, so the stream says the image was
// refused even though its own tool_called event predates the route (#3805).
func TestLLMRequestEvent_OnARefusingRoute_CountsTheHistoryImagesItReplaced(t *testing.T) {
	pliageGateway(t, "")
	client := newMockClient(textEvents("done", 10, 5))
	var requests []RequestInfo
	_, err := GenerateTextDirect(context.Background(), client, GenerationOptions{
		Model: "openai_compatible/scaleway/glm-5.3",
		Messages: []api.Message{
			{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "look"}}},
			{Role: "assistant", Content: []api.ContentBlock{{Type: "tool_use", ID: "shot", Name: "screenshot"}}},
			{Role: "user", Content: []api.ContentBlock{toolImageResult("shot", 40)}},
		},
		OnRequest: func(info RequestInfo) { requests = append(requests, info) },
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(requests) == 0 {
		t.Fatal("no llm_request fired")
	}
	if requests[0].ImagesRefused != 1 || requests[0].ImagesOmitted != 0 {
		t.Errorf("ImagesRefused = %d ImagesOmitted = %d, want the one history image refused and none omitted", requests[0].ImagesRefused, requests[0].ImagesOmitted)
	}
}

// Native routes: a Claude model on an Anthropic route takes images; another
// provider's route answers from the registry's exact key, a text-only row
// refusing; a bare spec states nothing.
func TestRouteImageInput_NativeRoutes(t *testing.T) {
	pliageGateway(t, "")
	text, vision := false, true
	t.Cleanup(modelspecs.SetDefault(modelspecs.NewSeeded(map[string]modelspecs.Spec{
		"openai/text-only-model":   {ImageInput: &text},
		"openai/vision-model":      {ImageInput: &vision},
		"other/text-only-model":    {ImageInput: &vision},
		"zai-coding-plan/glm-5.3":  {ImageInput: &text},
		"zai-coding-plan/glm-5.4":  {ImageInput: &vision},
		"zai/glm-test-zai-only":    {ImageInput: &text},
		"anthropic/glm-5.3":        {ImageInput: &vision},
		"moonshotai/kimi-test":     {ImageInput: &text},
		"google-vertex/gem-test":   {ImageInput: &text},
		"amazon-bedrock/nova-test": {ImageInput: &text},
	})))
	for spec, want := range map[string]tool.ImageAcceptance{
		"anthropic/claude-sonnet-4-6": tool.ImagesAccepted,
		"openai/text-only-model":      tool.ImagesRefused,
		"openai/vision-model":         tool.ImagesAccepted,
		"openai/unlisted":             tool.ImagesUnknown,
		"text-only-model":             tool.ImagesUnknown,
		// z.ai GLM on the anthropic wire (bare or anthropic/) reads z.ai's
		// rows, zai-coding-plan first, never a foreign anthropic/ row.
		"anthropic/glm-5.3":           tool.ImagesRefused,
		"glm-5.3":                     tool.ImagesRefused,
		"anthropic/glm-5.4":           tool.ImagesAccepted,
		"anthropic/glm-test-zai-only": tool.ImagesRefused,
		"anthropic/claude-opus-4-8":   tool.ImagesAccepted,
		"moonshot/kimi-test":          tool.ImagesRefused,
		"vertex/gem-test":             tool.ImagesRefused,
		"bedrock/nova-test":           tool.ImagesRefused,
		"foundry/text-only-model":     tool.ImagesUnknown,
	} {
		opts := GenerationOptions{Model: spec}
		if _, err := withRouteImagePolicy(context.Background(), &opts); err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		if opts.images.Acceptance != want {
			t.Errorf("%s: acceptance %v, want %v", spec, opts.images.Acceptance, want)
		}
	}
}

// The capability views show the image flag the policy decides: the
// gateway's catalog row, z.ai's row for a GLM on the anthropic wire, and a
// Claude model as accepted.
func TestResolveCapabilities_ShowsThePolicysImageInput(t *testing.T) {
	pliageGateway(t, "")
	text := false
	t.Cleanup(modelspecs.SetDefault(modelspecs.NewSeeded(map[string]modelspecs.Spec{
		"zai-coding-plan/glm-5.3": {ImageInput: &text},
	})))
	for _, tc := range []struct {
		provider, model, want string
	}{
		{"openai_compatible", "scaleway/glm-5.3", "false"},
		{"openai_compatible", "scaleway/mistral-small-3.2-24b-instruct-2506", "true"},
		{"anthropic", "glm-5.3", "false"},
		{"anthropic", "claude-sonnet-4-6", "true"},
		{"openai", "unlisted", "unstated"},
	} {
		got := "unstated"
		if b := ResolveCapabilities(tc.provider, tc.model).ImageInput; b != nil {
			got = map[bool]string{true: "true", false: "false"}[*b]
		}
		if got != tc.want {
			t.Errorf("%s/%s: image_input %s, want %s", tc.provider, tc.model, got, tc.want)
		}
	}
}

// A native route whose live registry has not loaded (an empty table) reads
// the embedded snapshot: z.ai's glm-5.3 row there is text-only, its glm-5.4
// row takes images.
func TestRouteImageInput_NativeFallsBackToTheSnapshot(t *testing.T) {
	pliageGateway(t, "")
	t.Cleanup(modelspecs.SetDefault(modelspecs.NewSeeded(nil)))
	for spec, want := range map[string]tool.ImageAcceptance{
		"anthropic/glm-5.3": tool.ImagesRefused,
		"anthropic/glm-5.4": tool.ImagesAccepted,
	} {
		opts := GenerationOptions{Model: spec}
		if _, err := withRouteImagePolicy(context.Background(), &opts); err != nil {
			t.Fatalf("%s: %v", spec, err)
		}
		if opts.images.Acceptance != want {
			t.Errorf("%s: acceptance %v, want %v", spec, opts.images.Acceptance, want)
		}
	}
}

// A native route's verdict read from the embedded snapshot says so through
// the snapshot's staleness warning; a verdict the live table answers does
// not.
func TestRouteImageInput_ASnapshotAnswerWarns(t *testing.T) {
	pliageGateway(t, "")
	calls := 0
	prev := warnSnapshotAnswered
	warnSnapshotAnswered = func() { calls++ }
	t.Cleanup(func() { warnSnapshotAnswered = prev })
	text := false

	restore := modelspecs.SetDefault(modelspecs.NewSeeded(map[string]modelspecs.Spec{"zai-coding-plan/glm-5.3": {ImageInput: &text}}))
	if got := nativeImageInput("anthropic/glm-5.3"); got == nil || *got || calls != 0 {
		t.Fatalf("live answer: image_input %v, %d warning(s), want false and none", got, calls)
	}
	restore()

	t.Cleanup(modelspecs.SetDefault(modelspecs.NewSeeded(nil)))
	if got := nativeImageInput("anthropic/glm-5.3"); got == nil || *got || calls != 1 {
		t.Fatalf("snapshot answer: image_input %v, %d warning(s), want false and one", got, calls)
	}
}

// The llm_request event an operator reads carries the count too: the hook
// writes images_refused when the request replaced history images, and
// writes no key when it replaced none — the absence is the reader's cue.
// Mutants — the hook dropping the write: the first assertion; the hook
// writing a zero count: the second.
func TestStoreLLMRequestEvent_CarriesImagesRefused(t *testing.T) {
	pliageGateway(t, "")
	em := &captureEmitter{}
	hooks := NewStoreEventHooks(context.Background(), em, "run-img", iterlog.Nop(), nil, nil)
	hooks.OnLLMRequest("node", LLMRequestInfo{MessageCount: 4, ImagesRefused: 2})
	hooks.OnLLMRequest("node", LLMRequestInfo{MessageCount: 6})
	var requests []store.Event
	for _, e := range em.events {
		if e.Type == store.EventLLMRequest {
			requests = append(requests, e)
		}
	}
	if len(requests) != 2 {
		t.Fatalf("%d llm_request events, want 2", len(requests))
	}
	if n, ok := requests[0].Data["images_refused"].(int); !ok || n != 2 {
		t.Errorf("images_refused = %#v, want 2 on the request that replaced images", requests[0].Data["images_refused"])
	}
	if _, carried := requests[1].Data["images_refused"]; carried {
		t.Errorf("a request that replaced no image carries images_refused: %v", requests[1].Data["images_refused"])
	}
}

// A sandboxed call's events are relayed by the container and re-fired by
// the launcher: a refusal crosses whole — the call's count beside the
// refusal text the container's model read, and the request's own — and a
// call that refused nothing writes no key. Mutants — the relay dropping
// either field: the first and third assertions; a zero count crossing as a
// key: the second.
func TestARelayedImageRefusalCrossesToTheHost(t *testing.T) {
	refusal := "tool error: read_image returned an image result the model cannot receive: read_image returned an image, and model route \"r\" does not accept images: calling read_image again will not help"
	var sent []delegate.Envelope
	container := SandboxRelayHooks(func(env delegate.Envelope) error { sent = append(sent, env); return nil }, nil)
	container.OnToolCall("container-node", LLMToolCallInfo{ToolName: "read_image", ToolUseID: "img-1", Output: refusal, ImagesRefused: 2})
	container.OnToolCall("container-node", LLMToolCallInfo{ToolName: "bash", ToolUseID: "b-1", Output: "ok"})
	container.OnLLMRequest("container-node", LLMRequestInfo{MessageCount: 4, ImagesRefused: 1})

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
	var read, bash, request *store.Event
	for i, e := range host.snapshot() {
		e := e
		switch {
		case e.Type == store.EventToolCalled && e.Data["tool"] == "read_image":
			read = &host.snapshot()[i]
		case e.Type == store.EventToolCalled && e.Data["tool"] == "bash":
			bash = &host.snapshot()[i]
		case e.Type == store.EventLLMRequest:
			request = &e
		}
	}
	if read == nil || bash == nil || request == nil {
		t.Fatalf("events re-fired: read_image=%v bash=%v llm_request=%v", read != nil, bash != nil, request != nil)
	}
	if out, _ := read.Data["output"].(string); out != refusal {
		t.Errorf("the relayed call's output = %.120q, want the refusal the container's model read", out)
	}
	if n, ok := read.Data["images_refused"].(int); !ok || n != 2 {
		t.Errorf("the relayed call carries images_refused = %#v, want 2", read.Data["images_refused"])
	}
	if _, carried := bash.Data["images_refused"]; carried {
		t.Errorf("a relayed call that refused nothing carries images_refused: %v", bash.Data["images_refused"])
	}
	if n, ok := request.Data["images_refused"].(int); !ok || n != 1 {
		t.Errorf("the relayed request carries images_refused = %#v, want 1", request.Data["images_refused"])
	}
}

// runProgramCallingReadImage drives a codemode program that calls
// read_image the way a node does — through the text-only door
// (dispatchTextOnly) — under images, and returns what the program read
// with the tool_called events the call wrote.
func runProgramCallingReadImage(t *testing.T, images tool.ImagePolicy, output string) (string, []store.Event) {
	t.Helper()
	em := &captureEmitter{}
	hooks := NewStoreEventHooks(context.Background(), em, "run-img", iterlog.Nop(), nil, nil)
	tools := map[string]*GenerationTool{"read_image": {
		Name:        "read_image",
		InputSchema: json.RawMessage(`{"type":"object"}`),
		Execute:     func(context.Context, json.RawMessage) (string, error) { return output, nil },
		imageResult: true,
	}}
	ctx := context.WithValue(context.Background(), imagePolicyKey{}, images)
	_, ctx = newToolDispatcher(ctx, tools, nil, func(info ToolCallInfo) { hooks.OnToolCall("node", toLLMToolCallInfo(info)) }, nil, nil, nil)
	in, err := json.Marshal(map[string]string{"source": `call("read_image", {}).text`})
	if err != nil {
		t.Fatal(err)
	}
	got, err := codemodeTool(childHost(), scripthost.Limits{Memory: 1 << 30}, codemodeDescription).Execute(ctx, in)
	if err != nil {
		t.Fatalf("the program: %v", err)
	}
	return got, em.events
}

// A program reads text only: read_image's image reaches it as the
// description and the image-omitted marker, never as image bytes — on a
// route that takes images as on one that refuses them (the text-only door
// comes first). The call's tool_called event records THAT text, what the
// program read, and no refusal: the marker tells the program to call the
// tool itself. Before #3805 the event carried the raw output — image bytes
// no receiver ever saw — on a route that takes images. Mutants — the event
// keeping the raw output under the text-only door: the first assertion;
// a text-only omission counted as a refusal: the second.
func TestToolCalledEvent_AProgramCallingAnImageTool_RecordsWhatTheProgramRead(t *testing.T) {
	for name, policy := range map[string]tool.ImagePolicy{
		"a route that takes images": {Route: "openai_compatible/scaleway/mistral-small-3.2-24b-instruct-2506"},
		"a route that refuses them": {Route: "openai_compatible/scaleway/glm-5.3", Acceptance: tool.ImagesRefused},
	} {
		got, events := runProgramCallingReadImage(t, policy, smallImageOutput)
		var read string
		for _, e := range events {
			if e.Type == store.EventToolCalled && e.Data["tool"] == "read_image" {
				read, _ = e.Data["output"].(string)
			}
		}
		var text string
		if err := json.Unmarshal([]byte(got), &text); err != nil {
			t.Fatalf("%s: the program returned %q: %v", name, got, err)
		}
		for _, want := range []string{"diagram.png", tool.TextOnlyImageMarker} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: the program read %q, want it to carry %q", name, text, want)
			}
		}
		if read != text {
			t.Errorf("%s: the tool_called event's output %.160q is not what the program read: %.160q", name, read, text)
		}
		for _, banned := range []string{smallImageData, `"type":"image"`} {
			if strings.Contains(read, banned) {
				t.Errorf("%s: the tool_called event's output carries the raw image (%s): %.120q", name, banned, read)
			}
		}
		for _, e := range events {
			if e.Type == store.EventToolCalled && e.Data["tool"] == "read_image" {
				if n, carried := e.Data["images_refused"]; carried {
					t.Errorf("%s: a text-only omission is reported as a refusal: %v", name, n)
				}
			}
		}
	}
}
