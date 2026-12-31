package acp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

func TestGroupedOptionsDoNotAdvertiseEmptyValue(t *testing.T) {
	var calls atomic.Int32
	c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
		if m != "session/set_config_option" {
			return baseHandler(ctx, m, p)
		}
		calls.Add(1)
		return map[string]any{"configOptions": []any{}}, nil
	})
	ready(t, c)
	c.mu.Lock()
	c.sessions["s"].ConfigOptions = json.RawMessage(`[{"configId":"model","name":"Model","type":"select","currentValue":"good","options":[{"groupId":"g","name":"Group","options":[{"value":"good","name":"Good"}]}]}]`)
	c.mu.Unlock()
	err := c.SetConfig(testContext(t), "s", "model", "")
	t.Logf("empty value err=%v wireCalls=%d", err, calls.Load())
	if err == nil || calls.Load() != 0 {
		t.Fatal("group's absent value admitted as empty string")
	}
}
func TestMalformedOptionalCapabilityIsNotSupport(t *testing.T) {
	for _, raw := range []string{`false`, `1`, `"yes"`, `[]`} {
		t.Run(raw, func(t *testing.T) {
			c := &Client{initialized: true, info: InitializeResponse{Capabilities: Entity{"session": json.RawMessage(`{"systemPrompt":` + raw + `}`)}}}
			err := c.validateSession(SessionRequest{Cwd: "/tmp", SystemPrompt: json.RawMessage(`{"mode":"append","content":[{"type":"text","text":"test"}]}`)})
			if err == nil {
				t.Fatalf("systemPrompt=%s treated as support", raw)
			}
		})
	}
}

type heldWrite struct {
	net.Conn
	release chan struct{}
}

func (h heldWrite) Write(b []byte) (int, error) {
	n, e := h.Conn.Write(b)
	if bytes.Contains(b, []byte(`session/set_config_option`)) {
		<-h.release
	}
	return n, e
}
func TestConfigResponseCannotOverwriteLaterUpdate(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	release, updated := make(chan struct{}), make(chan struct{})
	c := &Client{initialized: true, sessions: map[string]*sessionState{}, changed: make(chan struct{})}
	c.conn = NewConn(heldWrite{a, release}, ConnOptions{Notify: func(m string, p json.RawMessage) error { e := c.notification(m, p); close(updated); return e }})
	defer c.Close()
	s := c.session("s")
	s.ConfigOptions = json.RawMessage(`[{"configId":"model","type":"select","options":[{"value":"old"}]}]`)
	go func() {
		var req wireMessage
		_ = json.NewDecoder(b).Decode(&req)
		_, _ = fmt.Fprintf(b, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":{\"configOptions\":[{\"configId\":\"model\",\"type\":\"select\",\"options\":[{\"value\":\"old\"}]}]}}\n{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":\"s\",\"update\":{\"sessionUpdate\":\"config_option_update\",\"configOptions\":[{\"configId\":\"model\",\"type\":\"select\",\"options\":[{\"value\":\"new\"}]}]}}}\n", req.ID)
	}()
	result := make(chan error, 1)
	go func() { result <- c.SetConfig(testContext(t), "s", "model", "old") }()
	<-updated
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	snapshot, _ := c.Snapshot("s")
	t.Logf("config after response then newer update: %s", snapshot.ConfigOptions)
	if !bytes.Contains(snapshot.ConfigOptions, []byte(`"new"`)) {
		t.Fatal("old RPC result overwrote newer wire update")
	}
}
func TestR2ValidCapabilityAndExplicitEmptyConfigValueRemainServed(t *testing.T) {
	for _, raw := range []string{`{"mode":"append","content":[{"type":"text","text":""}]}`, `{"mode":"override","content":[{"type":"text","text":"test"}]}`} {
		c := &Client{initialized: true, info: InitializeResponse{Capabilities: Entity{"session": json.RawMessage(`{"systemPrompt":{"mode":{"override":{}}}}`)}}}
		if err := c.validateSession(SessionRequest{Cwd: "/tmp", SystemPrompt: json.RawMessage(raw)}); err != nil {
			t.Fatalf("valid system prompt refused: %v", err)
		}
	}
	for _, config := range []string{`[{"configId":"model","type":"select","options":[{"value":""}]}]`, `[{"configId":"model","type":"select","options":[{"groupId":"g","options":[{"value":""}]}]}]`} {
		c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
			if m != "session/set_config_option" {
				return baseHandler(ctx, m, p)
			}
			return map[string]any{"configOptions": []any{}}, nil
		})
		ready(t, c)
		c.mu.Lock()
		c.sessions["s"].ConfigOptions = json.RawMessage(config)
		c.mu.Unlock()
		if err := c.SetConfig(testContext(t), "s", "model", ""); err != nil {
			t.Fatalf("explicitly advertised empty string refused: %v", err)
		}
	}
}
func TestR3MalformedValueCannotAdvertiseEmptyString(t *testing.T) {
	for _, value := range []string{`0`, `false`, `{}`, `[]`} {
		t.Run(value, func(t *testing.T) {
			var calls atomic.Int32
			c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
				if m != "session/set_config_option" {
					return baseHandler(ctx, m, p)
				}
				calls.Add(1)
				return map[string]any{"configOptions": []any{}}, nil
			})
			ready(t, c)
			c.mu.Lock()
			c.sessions["s"].ConfigOptions = json.RawMessage(`[{"configId":"model","name":"Model","type":"select","currentValue":"good","options":[{"value":` + value + `,"name":"Bad"},{"value":"good","name":"Good"}]}]`)
			c.mu.Unlock()
			err := c.SetConfig(testContext(t), "s", "model", "")
			if err == nil || calls.Load() != 0 {
				t.Fatalf("malformed value=%s became advertised empty: err=%v calls=%d", value, err, calls.Load())
			}
		})
	}
}
func TestR3ValidSiblingOfMalformedOptionStillServed(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprint(grouped), func(t *testing.T) {
			c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
				if m != "session/set_config_option" {
					return baseHandler(ctx, m, p)
				}
				return map[string]any{"configOptions": []any{}}, nil
			})
			ready(t, c)
			opts := `[{"value":0,"name":"Bad"},{"value":"good","name":"Good"}]`
			if grouped {
				opts = `[{"groupId":"g","name":"G","options":` + opts + `}]`
			}
			c.mu.Lock()
			c.sessions["s"].ConfigOptions = json.RawMessage(`[{"configId":"model","name":"Model","type":"select","currentValue":"good","options":` + opts + `}]`)
			c.mu.Unlock()
			if err := c.SetConfig(testContext(t), "s", "model", "good"); err != nil {
				t.Fatalf("valid neighboring option refused: %v", err)
			}
		})
	}
}
func TestR3MissingConfigIDCannotAdvertiseEmptyIdentifier(t *testing.T) {
	var calls atomic.Int32
	c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
		if m != "session/set_config_option" {
			return baseHandler(ctx, m, p)
		}
		calls.Add(1)
		return map[string]any{"configOptions": []any{}}, nil
	})
	ready(t, c)
	c.mu.Lock()
	c.sessions["s"].ConfigOptions = json.RawMessage(`[{"name":"No ID","type":"select","currentValue":"good","options":[{"value":"good","name":"Good"}]}]`)
	c.mu.Unlock()
	err := c.SetConfig(testContext(t), "s", "", "good")
	if err == nil || calls.Load() != 0 {
		t.Fatalf("missing configId advertised empty: err=%v calls=%d", err, calls.Load())
	}
}

func TestConfigRequiresArrayReply(t *testing.T) {
	for _, raw := range []string{`null`, `{}`, `{"configOptions":null}`, `{"configOptions":true}`, `{"ConfigOptions":[]}`} {
		c, _ := pair(t, func(ctx context.Context, m string, p json.RawMessage) (any, *RPCError) {
			if m == "session/set_config_option" {
				return json.RawMessage(raw), nil
			}
			return baseHandler(ctx, m, p)
		})
		ready(t, c)
		c.mu.Lock()
		c.sessions["s"].ConfigOptions = json.RawMessage(`[{"configId":"mode","type":"select","options":[{"value":"default"}]}]`)
		c.mu.Unlock()
		if err := c.SetConfig(testContext(t), "s", "mode", "default"); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

// The session cwd and an MCP stdio command are the agent's paths, not the
// host's. A POSIX absolute path is one on any host (an isolated guest is
// Linux); a relative one never is. On Linux path and filepath agree, so
// only this package's Windows binary can tell the two semantics apart: no
// Windows CI lane runs it.
func TestSessionCwdIsAbsoluteOnTheAgentSide(t *testing.T) {
	c := &Client{initialized: true, info: InitializeResponse{Capabilities: Entity{"session": json.RawMessage(`{"mcp":{"stdio":{}}}`)}}}
	for _, cwd := range []string{"/", "/tmp/work"} {
		if err := c.validateSession(SessionRequest{Cwd: cwd}); err != nil {
			t.Fatalf("cwd %q refused: %v", cwd, err)
		}
	}
	for _, cwd := range []string{"", "tmp/work", "./work"} {
		if err := c.validateSession(SessionRequest{Cwd: cwd}); err == nil || err.Error() != "acp: session cwd must be absolute" {
			t.Fatalf("cwd %q: want the absolute-path refusal, got %v", cwd, err)
		}
	}
	server := func(command string) []json.RawMessage {
		q, _ := json.Marshal(command)
		return []json.RawMessage{json.RawMessage(`{"type":"stdio","command":` + string(q) + `}`)}
	}
	if err := c.validateSession(SessionRequest{Cwd: "/", MCPServers: server("/usr/bin/x")}); err != nil {
		t.Fatalf("MCP command /usr/bin/x refused: %v", err)
	}
	for _, command := range []string{"", "bin/x"} {
		if err := c.validateSession(SessionRequest{Cwd: "/", MCPServers: server(command)}); err == nil || err.Error() != "acp: MCP command must be absolute" {
			t.Fatalf("MCP command %q: want the absolute-path refusal, got %v", command, err)
		}
	}
}

// The Claude profile opens its sessions in override mode. An adapter that
// stops advertising it is refused, typed, before session/new and before any
// inference: the turn never falls back to append.
func TestClaudeOverrideRefusedUnlessAdvertised(t *testing.T) {
	claude := ClaudeProvider(nil)
	for _, tc := range []struct {
		name, systemPrompt string
		refused            bool
	}{
		{"advertised", `{"mode":{"override":{}}}`, false},
		{"append_only", `{}`, true},
		{"null_modes", `{"mode":null}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sessions, inferences atomic.Int32
			modes := make(chan string, 1)
			p := ClaudeProvider(func(context.Context, Pair, Limits) (Sandbox, error) {
				return Sandbox{Node: "/usr/bin/node", Adapter: "/opt/acp/adapter.js", CLI: "/usr/bin/claude", Home: "/home/guest", Work: "/work", Temp: "/tmp", Gateway: "http://127.0.0.1:9",
					Infer: func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
						inferences.Add(1)
						return ModelReply{}, ErrProtocol
					},
					Start: func(context.Context, Program) (io.ReadWriteCloser, error) {
						a, b := net.Pipe()
						peer := NewConn(b, ConnOptions{Request: func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
							switch method {
							case "initialize":
								return json.RawMessage(`{"protocolVersion":2,"info":{"name":"` + claude.Agent.Name + `","version":"` + claude.Agent.Version + `"},"capabilities":{"session":{"title":{},"systemPrompt":` + tc.systemPrompt + `}}}`), nil
							case "session/new":
								sessions.Add(1)
								var req struct {
									SystemPrompt struct{ Mode string } `json:"systemPrompt"`
								}
								_ = json.Unmarshal(params, &req)
								modes <- req.SystemPrompt.Mode
								return nil, &RPCError{Code: -32603, Message: "fixture stops after session/new"}
							}
							return baseHandler(ctx, method, params)
						}})
						t.Cleanup(func() { _ = peer.Close() })
						return a, nil
					},
					Release: func() {},
				}, nil
			})
			req := api.CreateMessageRequest{Model: p.Model, System: "node system prompt", Messages: []api.Message{{Role: "user", Content: []api.ContentBlock{{Type: "text", Text: "node user prompt"}}}}}
			_, err := p.StreamResponse(testContext(t), req)
			if inferences.Load() != 0 {
				t.Fatal("an inference ran during session setup")
			}
			var refusal *delegate.ErrCapabilityUnsupported
			if tc.refused {
				if !errors.As(err, &refusal) || refusal.Capability != "negotiated session capabilities" || sessions.Load() != 0 {
					t.Errorf("expected a typed refusal before session/new, got %v after %d sessions", err, sessions.Load())
				}
				return
			}
			if sessions.Load() != 1 || <-modes != "override" {
				t.Errorf("expected one override session, got %d sessions (%v)", sessions.Load(), err)
			}
		})
	}
}

// The launch check inspects the process cwd and Codex discovers its sources
// from the session cwd. A profile whose session cwd differs from its process
// cwd is refused, typed, before the sandbox starts anything.
func TestPinnedSessionCwdIsTheProcessCwd(t *testing.T) {
	errStarted := errors.New("started")
	pair := Pair{Adapter: Implementation{Name: "adapter", Version: "1"}, CLI: Implementation{Name: "codex", Version: "2"}}
	for _, moved := range []bool{false, true} {
		var started, released atomic.Int32
		p := pinnedProvider(pair, probeModel, "/v1/responses", nil, func(context.Context, Pair, Limits) (Sandbox, error) {
			return Sandbox{Node: "/usr/bin/node", Adapter: "/opt/acp/adapter.js", CLI: "/usr/bin/codex", Home: "/home/guest", Work: "/work", Temp: "/tmp", Gateway: "http://127.0.0.1:9",
				Infer: func(context.Context, http.ResponseWriter, ModelInput) (ModelReply, error) {
					return ModelReply{}, ErrProtocol
				},
				Start: func(context.Context, Program) (io.ReadWriteCloser, error) {
					started.Add(1)
					return nil, errStarted
				},
				Release: func() { released.Add(1) },
			}, nil
		}, func(_ Sandbox, _ string, _ *Program, launch *TurnLaunch) {
			if moved {
				launch.Cwd = "/elsewhere"
			}
		})
		_, err := p.Open(testContext(t), Limits{Model: probeModel})
		var refusal *delegate.ErrCapabilityUnsupported
		switch {
		case !moved && (!errors.Is(err, errStarted) || started.Load() != 1):
			t.Errorf("matching cwds: expected the sandbox to start, got %v after %d starts", err, started.Load())
		case moved && (!errors.As(err, &refusal) || refusal.Capability != "session cwd equal to the process cwd" || started.Load() != 0 || released.Load() != 1):
			t.Errorf("moved session cwd: expected a typed refusal before Start, got %v after %d starts and %d releases", err, started.Load(), released.Load())
		}
	}
}
