//go:build clilive

package acp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
)

func TestCodexACPTurnImages(t *testing.T) {
	testTurnImages(t, Implementation{Name: "@agentclientprotocol/codex-acp", Version: "2.16.1"},
		Receipt{Model: codexFixtureModel, Input: 9, CacheRead: 2, Output: 5, Thinking: 1},
		func(url string) Command { return codexCommand(t, url) })
}

func TestClaudeACPTurnImages(t *testing.T) {
	node, adapter, cli := claudeBinaries(t)
	testTurnImages(t, Implementation{Name: "@agentclientprotocol/claude-agent-acp", Version: "0.115.0"},
		Receipt{Model: mainClaudeModel, Input: 10, Output: 3},
		func(url string) Command {
			return Command{Path: node, Args: []string{adapter}, Dir: t.TempDir(), Env: claudeEnv(t, url, cli)}
		})
}

// Inspect the actual Messages or Responses request, with no external model.
func testTurnImages(t *testing.T, agent Implementation, receipt Receipt, command func(string) Command) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	req, data := imageRequest(t, receipt.Model)
	claude := receipt.Model == mainClaudeModel
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if claude && r.URL.Path == "/v1/messages/count_tokens" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"input_tokens":10}`)
			return
		}
		if (claude && r.URL.Path != "/v1/messages") || (!claude && r.URL.Path != "/v1/responses") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		type message struct {
			Content []struct {
				Type, Text string
				ImageURL   string `json:"image_url"`
				Source     *api.ImageSource
			}
		}
		var payload struct {
			Model           string
			Tools           []json.RawMessage
			Input, Messages []message
		}
		if calls.Add(1) != 1 || json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Model != receipt.Model || len(payload.Tools) != 0 {
			t.Error("unexpected request, model, or native tools")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var images []string
		var text strings.Builder
		messages := payload.Input
		if claude {
			messages = payload.Messages
		}
		for _, m := range messages {
			for _, c := range m.Content {
				if claude && c.Type == "image" && c.Source != nil && c.Source.Type == "base64" && c.Source.MediaType == "image/png" {
					images = append(images, "data:image/png;base64,"+c.Source.Data)
				}
				if !claude && c.Type == "input_image" {
					images = append(images, c.ImageURL)
				}
				text.WriteString(c.Text)
			}
		}
		if len(images) != 2 || !strings.Contains(text.String(), "image_reference") || !strings.Contains(text.String(), "capture result") {
			t.Errorf("missing image or conversation content, got %d images", len(images))
		} else {
			for i, want := range data {
				if images[i] != "data:image/png;base64,"+want || strings.Contains(text.String(), want) {
					t.Errorf("attachment %d altered, swapped, or present in text", i+1)
				}
			}
		}
		if claude {
			acprunnertest.ScriptedDecision(w, `{"text":"done"}`)
		} else {
			acprunnertest.CodexReply(w, 1, `{"text":"done"}`)
		}
	}))
	defer server.Close()
	cmd := command(server.URL)
	p := TurnProvider{Agent: agent, Model: receipt.Model, Open: func(ctx context.Context, _ Limits) (TurnLaunch, error) {
		stream, err := StartStdio(ctx, cmd)
		if err != nil {
			return TurnLaunch{}, err
		}
		launch := TurnLaunch{Stream: stream, Cwd: cmd.Dir, Report: func() (Receipt, error) {
			server.Close()
			if calls.Load() != 1 {
				return Receipt{}, ErrIndeterminate
			}
			return receipt, nil
		}}
		if claude {
			launch.Meta = claudeTextSession(cmd.Dir, 1, 0.10).Meta
			launch.Configure = func(ctx context.Context, c *Client, id string) error { return c.SetConfig(ctx, id, "mode", "default") }
		}
		return launch, nil
	}}
	checkImageDecision(t, p, req, ctx)
}
