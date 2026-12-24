package acp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

const sampleRequest = `{"model":"pinned","stream":true,"max_tokens":9000,"system":"example","messages":[{"role":"user","content":"fixture"}]}`

func serveGate(g *turnGateway, body string) int {
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodPost, g.path, strings.NewReader(body)))
	return w.Code
}

func TestGatewayRejectsAuxiliaryAndNativeRequests(t *testing.T) {
	for name, body := range map[string]string{
		"inference before prompt": sampleRequest,
		"auxiliary model":         strings.Replace(sampleRequest, "pinned", "aux", 1),
		"native tool":             strings.Replace(sampleRequest, `"stream"`, `"tools":[{}],"stream"`, 1),
		"native MCP":              strings.Replace(sampleRequest, `"stream"`, `"mcp_servers":[{}],"stream"`, 1),
		"duplicate model":         strings.Replace(sampleRequest, `"model"`, `"model":"wrong","model"`, 1),
		"oversized":               strings.Repeat(" ", 1024) + sampleRequest,
	} {
		t.Run(name, func(t *testing.T) {
			g := &turnGateway{path: "/v1/messages", limits: Limits{Model: "pinned"}, maxBytes: 1024, infer: func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
				t.Fatal("unexpected inference")
				return ModelReply{}, nil
			}}
			if name != "inference before prompt" {
				g.arm()
			}
			if serveGate(g, body) < 400 || g.arm() || g.disarm() {
				t.Fatal("admitted or rearmed a rejected turn")
			}
			if _, err := g.report(); !errors.Is(err, ErrIndeterminate) {
				t.Fatal("missing receipt treated as settled")
			}
		})
	}
}

func TestGatewayConcurrentRequestCannotConsumeSecondCall(t *testing.T) {
	var calls atomic.Int32
	started, finish := make(chan struct{}), make(chan struct{})
	want := Receipt{Model: "pinned", Input: 7, Output: 5}
	g := &turnGateway{path: "/v1/messages", limits: Limits{Model: "pinned", MaxTokens: 128}, infer: func(_ context.Context, _ http.ResponseWriter, input ModelInput) (ModelReply, error) {
		if calls.Add(1) != 1 || input.MaxTokens != 128 || string(input.System) != `"example"` {
			t.Error("lost runner limits or admitted a second charge")
			return ModelReply{}, ErrProtocol
		}
		close(started)
		<-finish
		return ModelReply{Receipt: want, Text: "response"}, nil
	}}
	if !g.arm() {
		t.Fatal("turn not armed")
	}
	done := make(chan int, 1)
	go func() { done <- serveGate(g, sampleRequest) }()
	select {
	case <-started:
	case <-done:
		t.Fatal("did not admit primary request")
	}
	second := serveGate(g, sampleRequest)
	_, pending := g.report()
	close(finish)
	first := <-done
	if first != 200 || second != 403 || !errors.Is(pending, ErrIndeterminate) || !g.disarm() || calls.Load() != 1 {
		t.Fatal("unexpected gateway state")
	}
	if got, err := g.report(); !errors.Is(err, ErrProtocol) || got != want {
		t.Fatal("missing spend or duplicate invocation passed")
	}
}

func TestPinnedProgramsReleaseOnSetupFailure(t *testing.T) {
	for _, provider := range []func(Provision) TurnProvider{ClaudeProvider, CodexProvider} {
		for _, bad := range []bool{false, true} {
			var started, released int
			p := provider(func(_ context.Context, pair Pair, limits Limits) (Sandbox, error) {
				s := Sandbox{Work: "/work", Home: "/home", Temp: "/tmp", Adapter: "/agent", Node: "/node", CLI: "/cli", Gateway: "http://127.0.0.1:8123",
					Infer: func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
						t.Fatal("inference during setup")
						return ModelReply{}, nil
					},
					Release: func() { released++ },
					Start: func(_ context.Context, program Program) (io.ReadWriteCloser, error) {
						started++
						if program.Handler == nil || pair.CLI.Version == "" || limits.Model == "" || program.Env == nil || (pair.CLI.Name == "codex") != (program.Config != "") {
							t.Error("incomplete launcher")
						}
						return nil, ErrClosed
					},
				}
				if bad {
					s.Gateway = "http://example.invalid:8000"
				}
				return s, nil
			})
			_, err := p.StreamResponse(t.Context(), api.CreateMessageRequest{Model: p.Model})
			var unsupported *delegate.ErrCapabilityUnsupported
			if released != 1 || bad && (started != 0 || !errors.As(err, &unsupported)) || !bad && (started != 1 || !errors.Is(err, ErrClosed)) {
				t.Errorf("started=%d released=%d err=%v", started, released, err)
			}
		}
	}
}

// Native image blocks as each CLI writes them, and the notes each puts in
// place of an image it could not process.
const (
	claudeImageBlock = `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}`
	claudeImageNote  = `{"type":"text","text":"[Image could not be processed: Unable to resize image]"}`
	codexImageBlock  = `{"type":"input_image","image_url":"data:image/png;base64,AAAA","detail":"high"}`
	codexImageNote   = `{"type":"input_text","text":"image content omitted because it could not be processed"}`
)

func claudeTurn(blocks ...string) string {
	return `{"model":"pinned","stream":true,"system":"example","messages":[{"role":"user","content":[{"type":"text","text":"turn"}` + prefixed(blocks) + `]}]}`
}

func codexTurn(blocks ...string) string {
	return `{"model":"pinned","stream":true,"instructions":"example","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"turn"}` + prefixed(blocks) + `]}]}`
}

func prefixed(blocks []string) string {
	if len(blocks) == 0 {
		return ""
	}
	return "," + strings.Join(blocks, ",")
}

// The gateway admits a request only when it carries one image block per
// attachment and no processing note, and refuses it, recorded for a typed
// refusal, before any vendor call.
func TestGatewayRefusesUnprocessedImages(t *testing.T) {
	quoted := `{"type":"text","text":"{\"messages\":\"[Image could not be processed: quoted]\"}"}`
	nested := `{"type":"tool_result","tool_use_id":"shot","content":[` + claudeImageBlock + `]}`
	for _, tc := range []struct {
		name, path, body string
		images           int
		admitted         bool
	}{
		{"claude/forwarded", "/v1/messages", claudeTurn(claudeImageBlock, claudeImageBlock), 2, true},
		{"claude/note_quoted_in_text", "/v1/messages", claudeTurn(quoted, claudeImageBlock), 1, true},
		{"claude/nested", "/v1/messages", claudeTurn(nested), 1, true},
		{"claude/text_only", "/v1/messages", claudeTurn(), 0, true},
		{"claude/note_in_place", "/v1/messages", claudeTurn(claudeImageBlock, claudeImageNote), 2, false},
		{"claude/count_lower", "/v1/messages", claudeTurn(claudeImageBlock), 2, false},
		{"claude/count_higher", "/v1/messages", claudeTurn(claudeImageBlock, claudeImageBlock), 1, false},
		{"claude/note_with_count", "/v1/messages", claudeTurn(claudeImageBlock, claudeImageBlock, claudeImageNote), 2, false},
		{"codex/forwarded", "/v1/responses", codexTurn(codexImageBlock), 1, true},
		{"codex/note_in_place", "/v1/responses", codexTurn(codexImageNote), 1, false},
		{"codex/count_lower", "/v1/responses", codexTurn(), 1, false},
		{"codex/note_with_count", "/v1/responses", codexTurn(codexImageBlock, codexImageNote), 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			g := &turnGateway{path: tc.path, limits: Limits{Model: "pinned", Images: tc.images}, infer: func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
				calls.Add(1)
				return ModelReply{Receipt: Receipt{Model: "pinned", Input: 1, Output: 1}, Text: "response"}, nil
			}}
			g.arm()
			code := serveGate(g, tc.body)
			g.disarm()
			if tc.admitted {
				if code != http.StatusOK || calls.Load() != 1 || g.unprocessedImage() {
					t.Errorf("status=%d calls=%d unprocessed=%v, want the request admitted", code, calls.Load(), g.unprocessedImage())
				}
				return
			}
			if code != http.StatusBadRequest || calls.Load() != 0 || !g.unprocessedImage() || !g.notDispatched() {
				t.Errorf("status=%d calls=%d unprocessed=%v, want a recorded refusal before any vendor call", code, calls.Load(), g.unprocessedImage())
			}
		})
	}
}
