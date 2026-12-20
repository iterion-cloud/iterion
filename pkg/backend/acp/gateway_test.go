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
