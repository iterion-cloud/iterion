package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/runtime"
)

// TestASandboxedNodeReadsTheVendorsRefusal has a vendor refuse the inference of
// a node whose loop runs in a sandboxed runner, a process of its own. The
// launcher keeps the refusal and its cause, and the runner calls again when it
// may clear.
func TestASandboxedNodeReadsTheVendorsRefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		refusals int32 // before the vendor answers
		calls    int32
		want     runtime.ErrorCode
	}{
		{"clears", 429, 1, 2, ""},
		{"stays", 503, 9, 2, runtime.ErrCodeNetworkTransient},
		{"bad key", 401, 9, 1, runtime.ErrCodeAuthFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			host := acp.Host{Provision: acptest.RetryingProvision(t), RelayMaxCalls: 2, Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
				if calls.Add(1) <= tc.refusals {
					return acprunnertest.Response(tc.status, `{"error":{"type":"some_error","message":"vendor-words"}}`), nil
				}
				return acprunnertest.Response(200, acprunnertest.VendorResponse(acprunnertest.CodexModel, `{"text":"done"}`)), nil
			})}
			client, err := host.Bind(acprunnertest.CodexModel, func(context.Context) (string, error) { return "test", nil })
			if err != nil {
				t.Fatal(err)
			}
			reg := model.NewRegistry()
			reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
			b := model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 2, BackoffBase: time.Millisecond})
			box := &acpRunnerSandbox{workspace: t.TempDir(), home: t.TempDir(), mode: "complete"}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			res, err := b.Execute(ctx, delegate.Task{NodeID: "work", Model: "acp/" + acprunnertest.CodexModel, UserPrompt: "Work.", WorkDir: t.TempDir(), Sandbox: box})
			if calls.Load() != tc.calls || box.launches.Load() != 1 {
				t.Errorf("%d calls in %d runners, want %d in one", calls.Load(), box.launches.Load(), tc.calls)
			}
			if res.UnreportedCalls != 0 {
				t.Errorf("%d unreported calls", res.UnreportedCalls)
			}
			if tc.want == "" {
				if err != nil || res.Output["text"] != "done" {
					t.Errorf("once the refusal clears: %v, %v", res.Output, err)
				}
				return
			}
			var refusal *api.APIError
			if !errors.As(err, &refusal) || refusal.StatusCode != tc.status || errtrack.IsAmbiguousEffect(err) || runtime.ClassifyError(err) != tc.want {
				t.Errorf("the node ends with %v, read as %s", err, runtime.ClassifyError(err))
			}
		})
	}
}

// TestARefusedNodeEndsTheSameInASandbox runs one node against a vendor that
// refuses a call, in process and behind a sandboxed runner: the vendor receives
// the same calls, and the node ends the same way.
func TestARefusedNodeEndsTheSameInASandbox(t *testing.T) {
	const unavailable = `{"error":{"type":"server_error","message":"quoted-value"}}`
	const overloaded = `{"error":{"type":"overloaded_error","message":"Overloaded"}}`
	const tooLong = `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"Too long."}}`
	type step struct {
		status int
		body   string
	}
	read := step{200, `{"calls":[{"name":"read_file","arguments":{"path":"brief"}}]}`}
	prose, done := step{200, `{"text":"prose"}`}, step{200, `{"text":"done"}`}
	schema := func(task *delegate.Task) {
		task.ReasoningEffort = "high"
		task.OutputSchema = json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`)
	}
	brief := strings.Repeat("lorem ipsum dolor ", 6000)
	reader := func(task *delegate.Task) {
		task.HasTools, task.ToolMaxSteps = true, 12
		task.ToolDefs = []delegate.ToolDef{{Name: "read_file", Description: "Read a workspace file.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
			Execute:     func(context.Context, json.RawMessage) (string, error) { return brief, nil }}}
	}
	for _, tc := range []struct {
		name  string
		steps []step // the last one repeats
		shape func(*delegate.Task)
		calls int
		fails bool
	}{
		{"formatting pass", []step{prose, {503, unavailable}}, schema, 2, false},
		{"formatting pass after a tool", []step{read, prose, prose, {503, unavailable}}, func(task *delegate.Task) { reader(task); schema(task) }, 4, true},
		{"conversation too long", []step{read, read, read, read, read, read, {400, tooLong}, done}, reader, 8, false},
		{"unavailable after a tool", []step{read, {503, unavailable}}, reader, 3, true},
		{"overloaded", []step{{529, overloaded}}, nil, 4, true},
		{"refused for good", []step{{400, unavailable}}, nil, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var codes [2]runtime.ErrorCode
			for i, boxed := range []bool{false, true} {
				var calls atomic.Int32
				host := acp.Host{Provision: acptest.RetryingProvision(t), RelayMaxCalls: 20, Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
					s := tc.steps[min(int(calls.Add(1)), len(tc.steps))-1]
					if s.status == 200 {
						s.body = acprunnertest.VendorResponse(acprunnertest.CodexModel, s.body)
					}
					return acprunnertest.Response(s.status, s.body), nil
				})}
				client, err := host.Bind(acprunnertest.CodexModel, func(context.Context) (string, error) { return "test", nil })
				if err != nil {
					t.Fatal(err)
				}
				reg := model.NewRegistry()
				reg.Register("acp", func(string) (api.APIClient, error) { return client, nil })
				b := model.NewClawBackend(reg, model.EventHooks{}, model.RetryPolicy{MaxAttempts: 2, MaxAttemptsTransient: 4, BackoffBase: time.Millisecond})
				task := delegate.Task{NodeID: "work", Model: "acp/" + acprunnertest.CodexModel, UserPrompt: "Work.", WorkDir: t.TempDir(),
					RedactSecrets: func(s string) string { return strings.ReplaceAll(s, "quoted-value", "masked") }}
				if tc.shape != nil {
					tc.shape(&task)
				}
				if boxed {
					box := &acpRunnerSandbox{workspace: t.TempDir(), home: t.TempDir(), mode: "complete"}
					if err := os.WriteFile(filepath.Join(box.workspace, "brief"), []byte(brief), 0o600); err != nil {
						t.Fatal(err)
					}
					task.Sandbox = box
				}
				ctx, cancel := context.WithTimeout(model.WithNodeID(model.WithRunID(t.Context(), "run"), "work"), time.Minute)
				res, err := b.Execute(ctx, task)
				cancel()
				if int(calls.Load()) != tc.calls || (err != nil) != tc.fails || errtrack.IsAmbiguousEffect(err) || res.UnreportedCalls != 0 {
					t.Errorf("sandboxed=%t: %d calls and %d unreported, %v; want %d calls", boxed, calls.Load(), res.UnreportedCalls, err, tc.calls)
				}
				if boxed && err != nil && strings.Contains(err.Error(), "quoted-value") {
					t.Errorf("the node's error quotes a value the run masks: %v", err)
				}
				codes[i] = runtime.ClassifyError(err)
			}
			if codes[0] != codes[1] {
				t.Errorf("the run reads %s in process and %s in a sandbox", codes[0], codes[1])
			}
		})
	}
}
