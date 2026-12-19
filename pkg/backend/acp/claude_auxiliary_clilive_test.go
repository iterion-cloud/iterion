//go:build clilive

package acp

import (
	"context"
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// The pinned Claude CLI computes synthetic costs of 75 microdollars for
// Sonnet (10 input, 3 output) and 45 for Haiku (20 input, 5 output). The
// loopback server observes model attempts independently of the ACP reports.
// No real provider, credentials, or model spend.
func TestClaudeACPAuxiliary(t *testing.T) {
	node, adapter, cli := claudeBinaries(t)
	for _, tc := range []struct {
		name                     string
		turns                    int
		budget                   float64
		explicitTitle, holdTitle bool
		stop                     string
	}{
		{name: "auto_title", turns: 3, budget: 0.10, stop: "end_turn"},
		{name: "one_turn_still_calls_twice", turns: 1, budget: 0.10, stop: "end_turn"},
		{name: "budget_counts_title_after_both_calls", turns: 1, budget: 0.000090, stop: "error"},
		{name: "explicit_title_fits_same_budget", turns: 1, budget: 0.000090, explicitTitle: true, stop: "end_turn"},
		{name: "budget_below_main_call", turns: 1, budget: 0.000050, explicitTitle: true, stop: "error"},
		{name: "idle_before_title_finishes", turns: 1, budget: 0.000090, holdTitle: true, stop: "end_turn"},
		{name: "cancel_both", turns: 1, budget: 0.10, holdTitle: true, stop: "cancelled"},
		{name: "cancel_main", turns: 1, budget: 0.10, explicitTitle: true, stop: "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			wantTitle := int32(1)
			if tc.explicitTitle {
				wantTitle = 0
			}
			var mainCalls, titleCalls atomic.Int32
			mainStarted, titleStarted := make(chan struct{}), make(chan struct{})
			releaseMain := make(chan struct{})
			aborted := make(chan struct{}, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				req, ok := readClaudeMessage(t, w, r)
				if !ok {
					return
				}
				if len(req.Tools) != 0 {
					t.Error("no-tools session offered model tools")
				}
				switch {
				case req.Model == mainClaudeModel && mainCalls.Add(1) == 1:
					close(mainStarted)
					select {
					case <-releaseMain:
						scriptedText(w, req)
						return
					case <-r.Context().Done():
					case <-ctx.Done():
						return
					}
				case req.Model == titleClaudeModel && titleCalls.Add(1) == wantTitle:
					close(titleStarted)
					if !tc.holdTitle {
						scriptedText(w, req)
						return
					}
					select {
					case <-r.Context().Done():
					case <-ctx.Done():
						return
					}
				default:
					t.Error("model call outside the qualified inventory")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				aborted <- struct{}{}
			}))
			defer server.Close()
			work := t.TempDir()
			c := startClaude(t, ctx, node, adapter, work, claudeEnv(t, server.URL, cli))
			defer c.Close()
			session, err := c.NewSession(ctx, claudeTextSession(work, tc.turns, tc.budget))
			if err != nil {
				t.Fatal(err)
			}
			id := session.SessionID
			if err := c.SetConfig(ctx, id, "mode", "default"); err != nil {
				t.Fatal(err)
			}
			if tc.explicitTitle {
				if err := c.SetTitle(ctx, id, "Iterion session"); err != nil {
					t.Fatal(err)
				}
				awaitClaudeTitle(t, ctx, c, id, "Iterion session")
			}
			if mainCalls.Load() != 0 || titleCalls.Load() != 0 {
				t.Fatal("model work before prompt")
			}
			sub, err := c.Prompt(ctx, id, "Reply with acp-fixture-ok.", "title-control-1")
			if err != nil {
				t.Fatal(err)
			}
			await := func(done <-chan struct{}) {
				t.Helper()
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			await(mainStarted)
			if !tc.explicitTitle {
				await(titleStarted)
				if !tc.holdTitle {
					// HTTP completion alone cannot prove the harness consumed the
					// title or assigned its cost before the main result.
					awaitClaudeTitle(t, ctx, c, id, "Claude fixture title")
				}
			}
			if tc.stop == "cancelled" {
				if err := sub.Cancel(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				close(releaseMain)
			}
			candidate, err := sub.Wait(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if candidate.StopReason != tc.stop {
				t.Fatalf("stop=%q, want %q", candidate.StopReason, tc.stop)
			}
			snap, _ := c.Snapshot(id)
			if tc.stop == "cancelled" {
				// Observe both HTTP disconnects before detaching or killing
				// the process. A cancelled idle alone would not prove cleanup.
				for range 1 + wantTitle {
					await(aborted)
				}
			} else if len(aborted) != 0 {
				t.Fatal("request aborted before session close")
			}
			checkClaudeAccounting(t, snap, candidate, !tc.explicitTitle && !tc.holdTitle)
			if err := c.CloseSession(ctx, id); err != nil {
				t.Fatal(err)
			}
			_ = c.Close()
			server.Close()
			if tc.holdTitle && tc.stop != "cancelled" {
				// The ACP foreground barrier returned with an outstanding
				// request. Only teardown releases this scripted slow title.
				await(aborted)
			}
			if mainCalls.Load() != 1 || titleCalls.Load() != wantTitle || len(aborted) != 0 {
				t.Fatal("wrong model inventory or cleanup after teardown")
			}
			t.Logf("stop=%s sonnet=%d haiku=%d actual_model_spend_usd=0", tc.stop, mainCalls.Load(), titleCalls.Load())
		})
	}
}

func awaitClaudeTitle(t *testing.T, ctx context.Context, c *Client, id, title string) {
	t.Helper()
	for {
		c.mu.Lock()
		got := stringField(c.sessions[id].SessionInfo, "title")
		changed := c.changed
		c.mu.Unlock()
		if got == title {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("missing session title update")
		case <-c.conn.Done():
			t.Fatal("connection closed before session title")
		case <-changed:
		}
	}
}

// A successful idle has the main turn's usage, plus separate provider rows.
// An interrupted request lacks a provider receipt. Zero client counters do
// not establish that the provider charged nothing.
func checkClaudeAccounting(t *testing.T, snap Snapshot, candidate Candidate, titleBilled bool) {
	t.Helper()
	if candidate.StopReason == "cancelled" {
		if _, ok := candidate.Usage["cost"]; ok {
			t.Fatal("unexpected cost before any model response")
		}
	} else {
		var cost struct {
			Amount   float64
			Currency string
		}
		want := 0.000075
		if titleBilled {
			want += 0.000045
		}
		if json.Unmarshal(candidate.Usage["cost"], &cost) != nil || cost.Currency != "USD" || math.Abs(cost.Amount-want) > 1e-12 {
			t.Fatalf("wrong cumulative cost, want %.6f USD", want)
		}
		t.Logf("reported_session_usd=%.6f (synthetic)", cost.Amount)
	}
	if candidate.StopReason == "error" {
		if _, ok := snap.StateReport["usage"]; ok {
			t.Fatal("budget failure unexpectedly reported idle usage")
		}
		return
	}
	var usage map[string]int
	var meta struct {
		Quota struct {
			Rows []struct {
				Model  string
				Tokens map[string]int `json:"token_count"`
			} `json:"model_usage"`
		} `json:"quota"`
	}
	if json.Unmarshal(snap.StateReport["usage"], &usage) != nil || json.Unmarshal(snap.StateReport["_meta"], &meta) != nil {
		t.Fatal("missing idle usage or Claude quota")
	}
	input, output := 10, 3
	wantRows := map[string][2]int{}
	if candidate.StopReason == "cancelled" {
		input, output = 0, 0
	} else {
		wantRows[mainClaudeModel] = [2]int{10, 3}
		if titleBilled {
			wantRows[titleClaudeModel] = [2]int{20, 5}
		}
	}
	if !maps.Equal(usage, map[string]int{"inputTokens": input, "outputTokens": output, "totalTokens": input + output, "cachedReadTokens": 0, "cachedWriteTokens": 0}) {
		t.Fatal("idle usage does not match the main turn")
	}
	for _, row := range meta.Quota.Rows {
		counts, ok := wantRows[row.Model]
		if !ok || row.Tokens["inputTokens"] != counts[0] || row.Tokens["outputTokens"] != counts[1] || row.Tokens["totalTokens"] != counts[0]+counts[1] {
			t.Fatal("unattributed, repeated or miscounted model row")
		}
		delete(wantRows, row.Model)
	}
	if len(wantRows) != 0 {
		t.Fatal("model row missing from Claude quota")
	}
}
