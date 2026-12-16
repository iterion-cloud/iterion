package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The Matrix (Tchap) transport of feed-watch's delivery nodes. Tchap has no
// incoming webhook and no service account: a bot account's access token
// PUTs m.room.message events into an unencrypted room. Every assertion here
// reads what a stand-in homeserver RECEIVED, never the node's own report.

const (
	mxToken = "syt_e2e_SECRET_token_do_not_print"
	mxRoom  = "!vigieRoom:hs.test"
	mxPath  = "/_matrix/client/v3/rooms/"
)

// mxReq is one request the stand-in homeserver received.
type mxReq struct {
	Method, EscapedPath, Room, Txn, Auth string
	Content                              map[string]any
	At                                   time.Time
}

// mxHomeserver records every send and answers each one through `answer`
// (n is the 1-based request index); nil answers 200 with an event id.
type mxHomeserver struct {
	mu     sync.Mutex
	reqs   []mxReq
	answer func(n int) (int, string)
}

func (h *mxHomeserver) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw := r.URL.EscapedPath()
		rest, ok := strings.CutPrefix(raw, mxPath)
		parts := strings.Split(rest, "/")
		if !ok || len(parts) != 4 || parts[1] != "send" || parts[2] != "m.room.message" {
			t.Errorf("unexpected homeserver path %q", raw)
			http.Error(w, `{"errcode":"M_UNRECOGNIZED"}`, http.StatusNotFound)
			return
		}
		room, _ := url.PathUnescape(parts[0])
		txn, _ := url.PathUnescape(parts[3])
		body, _ := io.ReadAll(r.Body)
		var content map[string]any
		if err := json.Unmarshal(body, &content); err != nil {
			t.Errorf("event body is not JSON: %v (%q)", err, body)
		}
		h.mu.Lock()
		h.reqs = append(h.reqs, mxReq{
			Method: r.Method, EscapedPath: raw, Room: room, Txn: txn,
			Auth: r.Header.Get("Authorization"), Content: content, At: time.Now(),
		})
		n := len(h.reqs)
		answer := h.answer
		h.mu.Unlock()
		code, payload := http.StatusOK, fmt.Sprintf(`{"event_id":"$ev%d"}`, n)
		if answer != nil {
			code, payload = answer(n)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		fmt.Fprint(w, payload)
	}
}

func (h *mxHomeserver) received() []mxReq {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]mxReq(nil), h.reqs...)
}

// mxSecret writes a webhooks secret holding one Matrix entry `mx` for the
// homeserver at hsURL, plus any webhook-URL entries given.
func mxSecret(t *testing.T, hsURL string, urls map[string]string) string {
	t.Helper()
	m := map[string]any{"mx": map[string]any{"type": "matrix", "homeserver": hsURL + "/", "access_token": mxToken}}
	for k, v := range urls {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	p := filepath.Join(t.TempDir(), "webhooks.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// notifyMatrix runs the REAL notify script with `msg` to `sinks`, the
// secret at `secret`, the default AI provenance, and Matrix pacing off
// unless `env` sets it.
func notifyMatrix(t *testing.T, msg string, sinks []any, maxChars int, secret string, runRefs map[string]any, env ...string) (map[string]any, string, error) {
	t.Helper()
	wf := compileFixture(t, "feed-watch/main.bot")
	script := feedWatchTool(t, wf, "notify").Script
	inputs := map[string]any{
		"message_markdown": msg, "sinks": sinks, "dry_run": false,
		"category": "demo", "digest_title": "Demo Watch",
		"max_message_chars": maxChars, "max_messages": 0,
		"ai_model": "deepseek-x", "ai_backend": "claw",
		"ai_tokens": 15340, "ai_fallback_used": false, "ai_served_by": "",
	}
	refs := []map[string]any{}
	if runRefs != nil {
		refs = append(refs, runRefs)
	}
	env = append([]string{"FEED_WATCH_MATRIX_PACE_SECS=0"}, env...)
	return runPyEnv(t, t.TempDir(), subScript(t, script, inputs, secret, refs...), env)
}

func mxSink() map[string]any { return map[string]any{"webhook": "mx", "room": mxRoom} }

func formatted(r mxReq) string { s, _ := r.Content["formatted_body"].(string); return s }
func plainBody(r mxReq) string { s, _ := r.Content["body"].(string); return s }

func TestFeedWatch_NotifyMatrixSink(t *testing.T) {
	t.Parallel()

	t.Run("one formatted event per message, authenticated, into the room", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		msg := "# 🤖 Veille Demo\n\n**[Story A](https://example.com/a?x=1&y=2)** — takeaway <script>alert(1)</script>"
		out, logs, err := notifyMatrix(t, msg, []any{mxSink()}, 14000, mxSecret(t, srv.URL, nil), nil)
		if err != nil {
			t.Fatalf("notify failed: %v\n%s", err, logs)
		}
		got := hs.received()
		if len(got) != 1 {
			t.Fatalf("want 1 event, got %d", len(got))
		}
		r := got[0]
		if r.Method != http.MethodPut {
			t.Fatalf("a Matrix send is a PUT, got %s", r.Method)
		}
		if !strings.HasPrefix(r.EscapedPath, mxPath+"%21vigieRoom%3Ahs.test/send/m.room.message/") {
			t.Fatalf("the room id must be path-escaped into the send URL: %q", r.EscapedPath)
		}
		if r.Room != mxRoom {
			t.Fatalf("event sent to room %q, want %q", r.Room, mxRoom)
		}
		if r.Auth != "Bearer "+mxToken {
			t.Fatalf("the access token must travel as a Bearer header, got %q", r.Auth)
		}
		if r.Content["msgtype"] != "m.text" || r.Content["format"] != "org.matrix.custom.html" {
			t.Fatalf("want an m.text with org.matrix.custom.html, got %v", r.Content)
		}
		if !strings.HasPrefix(plainBody(r), msg) {
			t.Fatalf("the plain body must carry the markdown as written: %q", tail(plainBody(r)))
		}
		html := formatted(r)
		for _, want := range []string{
			"<h1>🤖 Veille Demo</h1>",
			`<strong><a href="https://example.com/a?x=1&amp;y=2">Story A</a></strong>`,
			"&lt;script&gt;alert(1)&lt;/script&gt;",
			`<a href="https://iterion.cloud/studio/runs/run-e2e-1"><code>run-e2e-1</code></a>`,
		} {
			if !strings.Contains(html, want) {
				t.Fatalf("formatted_body misses %q:\n%s", want, html)
			}
		}
		if strings.Contains(html, "<script>") {
			t.Fatalf("raw HTML from the digest must never reach the room: %s", html)
		}
		if out["posted"] != true || out["delivered"].(float64) != 1 || out["posts"].(float64) != 1 {
			t.Fatalf("a delivered Matrix sink must count: %v", out)
		}
		if strings.Contains(logs, mxToken) || strings.Contains(fmt.Sprint(out), mxToken) {
			t.Fatal("the access token leaked into the node output")
		}
	})

	t.Run("a split digest arrives whole, in order, provenance on the last part only", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		msg := longDigest(20)
		out, logs, err := notifyMatrix(t, msg, []any{mxSink()}, 1200, mxSecret(t, srv.URL, nil), nil)
		if err != nil {
			t.Fatalf("notify failed: %v\n%s", err, logs)
		}
		got := hs.received()
		if len(got) < 3 || int(out["parts"].(float64)) != len(got) || out["posted"] != true {
			t.Fatalf("a %d-char digest at 1200 chars must arrive as several events, all counted: %d events, out=%v", len(msg), len(got), out)
		}
		txns := map[string]bool{}
		var bodies []string
		for i, r := range got {
			txns[r.Txn] = true
			bodies = append(bodies, plainBody(r))
			hasFold := strings.Contains(formatted(r), "<details><summary>Détails du run IA · Iterion</summary>")
			if hasFold != (i == len(got)-1) {
				t.Fatalf("event %d/%d: the provenance fold belongs on the last event only (has=%v)", i+1, len(got), hasFold)
			}
			if !strings.Contains(plainBody(r), fmt.Sprintf("_(%d/%d)_", i+1, len(got))) {
				t.Fatalf("event %d is out of order or unmarked: %q", i+1, tail(plainBody(r)))
			}
		}
		if len(txns) != len(got) {
			t.Fatalf("every event needs its own transaction id, got %d ids for %d events", len(txns), len(got))
		}
		last := formatted(got[len(got)-1])
		for _, want := range []string{"<td>deepseek-x</td>", "<td>claw</td>", "<td>15.3k</td>"} {
			if !strings.Contains(last, want) {
				t.Fatalf("the provenance table misses %q: %s", want, tail(last))
			}
		}
		var stripped []string
		for i, b := range bodies {
			if i == len(bodies)-1 {
				b = stripFooter(b)
			}
			stripped = append(stripped, partMarker.ReplaceAllString(b, ""))
		}
		if strings.Join(stripped, "\n\n") != msg {
			t.Fatal("content lost in the Matrix split")
		}
	})

	t.Run("transaction ids are stable across a replay of the same run, distinct across runs", func(t *testing.T) {
		t.Parallel()
		txnsOf := func(runID string) []string {
			hs := &mxHomeserver{}
			srv := httptest.NewServer(hs.handler(t))
			defer srv.Close()
			if _, logs, err := notifyMatrix(t, longDigest(8), []any{mxSink()}, 1200, mxSecret(t, srv.URL, nil),
				map[string]any{"run.id": runID}); err != nil {
				t.Fatalf("notify failed: %v\n%s", err, logs)
			}
			var ids []string
			for _, r := range hs.received() {
				ids = append(ids, r.Txn)
			}
			return ids
		}
		a, b, c := txnsOf("run-a"), txnsOf("run-a"), txnsOf("run-b")
		if strings.Join(a, ",") != strings.Join(b, ",") {
			t.Fatalf("a replayed run must reuse its transaction ids (homeserver dedup): %v vs %v", a, b)
		}
		if a[0] == c[0] {
			t.Fatalf("two runs must not share a transaction id: %v", a[0])
		}
	})

	t.Run("a 429 waits and retries under the same transaction id", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{answer: func(n int) (int, string) {
			if n == 1 {
				return http.StatusTooManyRequests, `{"errcode":"M_LIMIT_EXCEEDED","retry_after_ms":20}`
			}
			return http.StatusOK, `{"event_id":"$ok"}`
		}}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		out, logs, err := notifyMatrix(t, "Headline\n\nbody", []any{mxSink()}, 14000, mxSecret(t, srv.URL, nil), nil)
		if err != nil {
			t.Fatalf("a rate-limited send must be retried, not failed: %v\n%s", err, logs)
		}
		got := hs.received()
		if len(got) != 2 || got[0].Txn != got[1].Txn {
			t.Fatalf("want the same event re-sent once under one transaction id, got %d sends", len(got))
		}
		if out["posted"] != true {
			t.Fatalf("the retried event was delivered: %v", out)
		}
	})

	t.Run("a 5xx is retried once under the same transaction id", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{answer: func(n int) (int, string) {
			if n == 1 {
				return http.StatusBadGateway, `{}`
			}
			return http.StatusOK, `{"event_id":"$ok"}`
		}}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		if _, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000, mxSecret(t, srv.URL, nil), nil); err != nil {
			t.Fatalf("a transient 5xx must be retried: %v\n%s", err, logs)
		}
		if got := hs.received(); len(got) != 2 || got[0].Txn != got[1].Txn {
			t.Fatalf("want one retry under the same transaction id, got %d sends", len(got))
		}
	})

	t.Run("a refused token fails the run, keeps the queue, and never prints the token", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{answer: func(int) (int, string) {
			return http.StatusUnauthorized, `{"errcode":"M_UNKNOWN_TOKEN","error":"Unknown access token"}`
		}}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		out, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000, mxSecret(t, srv.URL, nil), nil)
		if err == nil || out["posted"] == true {
			t.Fatalf("a refused token must fail the run with the queue kept: err=%v out=%v", err, out)
		}
		if len(hs.received()) != 1 {
			t.Fatalf("a 401 is not retried, got %d sends", len(hs.received()))
		}
		if !strings.Contains(logs, "M_UNKNOWN_TOKEN") || !strings.Contains(logs, "log the bot account in again") {
			t.Fatalf("the failure must name the errcode and the remedy: %s", logs)
		}
		if strings.Contains(logs, mxToken) {
			t.Fatal("the access token leaked into the failure output")
		}
	})

	t.Run("an accepted event with an unreadable answer is delivered", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{answer: func(int) (int, string) { return http.StatusOK, "ok" }}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		out, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000, mxSecret(t, srv.URL, nil), nil)
		if err != nil || out["posted"] != true || len(hs.received()) != 1 {
			t.Fatalf("a 200 is a delivery whatever its body: err=%v out=%v sends=%d\n%s", err, out, len(hs.received()), logs)
		}
	})

	t.Run("a webhook sink and a Matrix sink both get the digest", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{}
		mx := httptest.NewServer(hs.handler(t))
		defer mx.Close()
		mm := newNotifySink()
		mmSrv := httptest.NewServer(mm.handler())
		defer mmSrv.Close()
		sinks := []any{map[string]any{"webhook": "w1", "channel": "#demo"}, mxSink()}
		out, logs, err := notifyMatrix(t, "Headline\n\nbody", sinks, 14000, mxSecret(t, mx.URL, map[string]string{"w1": mmSrv.URL}), nil)
		if err != nil {
			t.Fatalf("notify failed: %v\n%s", err, logs)
		}
		if len(mm.texts("#demo")) != 1 || len(hs.received()) != 1 || out["delivered"].(float64) != 2 {
			t.Fatalf("both sinks must receive the digest: mm=%d matrix=%d out=%v", len(mm.texts("#demo")), len(hs.received()), out)
		}
		if b := mm.lastBody("#demo"); b["props"] == nil {
			t.Fatal("the webhook sink keeps its Mattermost Blocks provenance")
		}
	})

	t.Run("calls are paced", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		if _, logs, err := notifyMatrix(t, longDigest(8), []any{mxSink()}, 1200, mxSecret(t, srv.URL, nil), nil,
			"FEED_WATCH_MATRIX_PACE_SECS=0.3"); err != nil {
			t.Fatalf("notify failed: %v\n%s", err, logs)
		}
		got := hs.received()
		if len(got) < 2 {
			t.Fatalf("want a split digest, got %d events", len(got))
		}
		for i := 1; i < len(got); i++ {
			if gap := got[i].At.Sub(got[i-1].At); gap < 250*time.Millisecond {
				t.Fatalf("events %d and %d came %v apart, under the 0.3s pace", i, i+1, gap)
			}
		}
	})
}

// A sink and its secret entry that disagree, or an event over the Matrix
// budget, fail the run before anything is sent.
func TestFeedWatch_NotifyMatrixContract(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		sinks    []any
		maxChars int
		msg      string
		want     string
	}{
		{"a Matrix entry with no room", []any{map[string]any{"webhook": "mx", "channel": "#x"}}, 14000, "Headline", "names no room"},
		{"a URL entry with a room", []any{map[string]any{"webhook": "w1", "room": mxRoom}}, 14000, "Headline", "its webhooks entry is a URL"},
		{"an event over the budget", []any{mxSink()}, 90000, strings.Repeat("é", 40000), "over the 60000-byte budget"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hs := &mxHomeserver{}
			srv := httptest.NewServer(hs.handler(t))
			defer srv.Close()
			mm := newNotifySink()
			mmSrv := httptest.NewServer(mm.handler())
			defer mmSrv.Close()
			// A healthy webhook sink FIRST: the contract is checked before
			// the first post, so not even it may have been served.
			sinks := append([]any{map[string]any{"webhook": "w1", "channel": "#ok"}}, tc.sinks...)
			_, logs, err := notifyMatrix(t, tc.msg, sinks, tc.maxChars, mxSecret(t, srv.URL, map[string]string{"w1": mmSrv.URL}), nil)
			if err == nil || !strings.Contains(logs, tc.want) {
				t.Fatalf("want a failure naming %q, got err=%v\n%s", tc.want, err, logs)
			}
			if n := len(hs.received()) + len(mm.texts("#ok")); n != 0 {
				t.Fatalf("nothing may be sent when a sink is misconfigured, got %d sends", n)
			}
		})
	}
}

// The silence alert reaches a Matrix room through the same transport.
func TestFeedWatch_SilenceAlertMatrix(t *testing.T) {
	t.Parallel()
	hs := &mxHomeserver{}
	srv := httptest.NewServer(hs.handler(t))
	defer srv.Close()
	wf := compileFixture(t, "feed-watch/main.bot")
	script := feedWatchTool(t, wf, "notify_silence").Script
	out, logs, err := runPyEnv(t, t.TempDir(), subScript(t, script, map[string]any{
		"category": "demo", "digest_title": "Demo Watch",
		"sinks":        []any{mxSink()},
		"silence_days": 3, "silence_window": 3, "silence_message": "",
		"dry_run": false, "workspace": t.TempDir(), "state_dir": "state",
		"state_commit": false,
	}, mxSecret(t, srv.URL, nil)), []string{"FEED_WATCH_MATRIX_PACE_SECS=0"})
	if err != nil {
		t.Fatalf("notify_silence failed: %v\n%s", err, logs)
	}
	got := hs.received()
	if len(got) != 1 || out["posted"] != true {
		t.Fatalf("want one delivered silence event, got %d (out=%v)", len(got), out)
	}
	if got[0].Room != mxRoom || got[0].Auth != "Bearer "+mxToken {
		t.Fatalf("the silence event must reach the sink room with the bot token: room=%q", got[0].Room)
	}
	if !strings.Contains(formatted(got[0]), `<a href="https://iterion.cloud/studio/runs/run-e2e-1"><code>run-e2e-1</code></a>`) {
		t.Fatalf("the silence alert must link its run: %s", formatted(got[0]))
	}
	if strings.Contains(formatted(got[0]), "<details>") {
		t.Fatal("no AI step serves a silence alert: no provenance fold")
	}
}

// The plan node refuses a malformed Matrix sink before any network or LLM
// work, and passes a well-formed room through to the delivery nodes.
func TestFeedWatch_PlanValidatesMatrixRoom(t *testing.T) {
	t.Parallel()
	wf := compileFixture(t, "feed-watch/main.bot")
	planWith := func(t *testing.T, sinks []any) (string, error) {
		t.Helper()
		ws := t.TempDir()
		cfg := map[string]any{"categories": map[string]any{"demo": map[string]any{
			"digest_title": "Demo", "feeds": []string{}, "sinks": sinks,
		}}}
		b, _ := json.Marshal(cfg)
		if err := os.WriteFile(filepath.Join(ws, "feed-watch.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := feedWatchTool(t, wf, "plan").Command
		for k, v := range map[string]string{"mode": "digest", "category": "demo", "config_path": "feed-watch.json", "workspace_dir": ws} {
			cmd = strings.ReplaceAll(cmd, "{{vars."+k+"}}", v)
		}
		c := exec.Command("sh", "-c", cmd)
		var outb strings.Builder
		c.Stdout, c.Stderr = &outb, &outb
		err := c.Run()
		return outb.String(), err
	}
	for _, tc := range []struct {
		name string
		sink map[string]any
		want string
	}{
		{"an alias is not a room id", map[string]any{"webhook": "mx", "room": "#veille:hs.test"}, "is not a Matrix room id"},
		{"a room id without a server", map[string]any{"webhook": "mx", "room": "!opaque"}, "is not a Matrix room id"},
		{"a room and a channel", map[string]any{"webhook": "mx", "room": mxRoom, "channel": "#x"}, "names both a Matrix room and a channel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := planWith(t, []any{tc.sink})
			if err == nil || !strings.Contains(out, tc.want) {
				t.Fatalf("want plan to refuse with %q, got err=%v: %s", tc.want, err, out)
			}
		})
	}
	t.Run("a room id passes through", func(t *testing.T) {
		out, err := planWith(t, []any{mxSink()})
		if err != nil {
			t.Fatalf("a well-formed Matrix sink must plan: %v %s", err, out)
		}
		var plan map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &plan); err != nil {
			t.Fatalf("plan output: %v (%q)", err, out)
		}
		sinks, _ := plan["sinks"].([]any)
		if len(sinks) != 1 || sinks[0].(map[string]any)["room"] != mxRoom {
			t.Fatalf("the room must reach the delivery nodes: %v", plan["sinks"])
		}
	})
}

// matrixBlock extracts the shared Matrix transport from a delivery node's
// compiled script, markers included.
func matrixBlock(t *testing.T, script, node string) string {
	t.Helper()
	const open, close = "## >>> matrix transport", "## <<< matrix transport"
	i, j := strings.Index(script, open), strings.Index(script, close)
	if i < 0 || j < i {
		t.Fatalf("%s carries no matrix transport block", node)
	}
	return script[i : j+len(close)]
}

// The two delivery nodes cannot share python, so they carry one block
// verbatim; a fix applied to one copy alone is the drift this refuses.
func TestFeedWatch_MatrixTransportParity(t *testing.T) {
	t.Parallel()
	wf := compileFixture(t, "feed-watch/main.bot")
	a := matrixBlock(t, feedWatchTool(t, wf, "notify").Script, "notify")
	b := matrixBlock(t, feedWatchTool(t, wf, "notify_silence").Script, "notify_silence")
	if a != b {
		t.Fatal("the matrix transport block differs between notify and notify_silence: copy the fixed one over the other")
	}
}

// The markdown → org.matrix.custom.html conversion, case by case, through
// the block's own mx_html.
func TestFeedWatch_MatrixMarkdownToHTML(t *testing.T) {
	t.Parallel()
	wf := compileFixture(t, "feed-watch/main.bot")
	block := matrixBlock(t, feedWatchTool(t, wf, "notify").Script, "notify")
	cases := []struct{ md, want string }{
		{"# Title", "<h1>Title</h1>"},
		{"## 🧠 Modèles", "<h2>🧠 Modèles</h2>"},
		{"**[A](https://e.x/a)** — so what", `<p><strong><a href="https://e.x/a">A</a></strong> — so what</p>`},
		{"*it* and _it_", "<p><em>it</em> and <em>it</em></p>"},
		{"- a\n- b", "<ul><li>a</li><li>b</li></ul>"},
		{"1. a\n2. b", "<ol><li>a</li><li>b</li></ol>"},
		{"`x<y`", "<p><code>x&lt;y</code></p>"},
		{"<script>alert(1)</script>", "<p>&lt;script&gt;alert(1)&lt;/script&gt;</p>"},
		{`[t](https://e.x/a"b)`, `<p><a href="https://e.x/a&quot;b">t</a></p>`},
		{"[t](javascript:alert(1))", "<p>[t](javascript:alert(1))</p>"},
		{"see https://e.x/a_b_c.", `<p>see <a href="https://e.x/a_b_c">https://e.x/a_b_c</a>.</p>`},
		{"[W](https://e.x/A_(b))", `<p><a href="https://e.x/A_(b)">W</a></p>`},
		{"[`run-1`](https://e.x/r)", `<p><a href="https://e.x/r"><code>run-1</code></a></p>`},
		{"line1\nline2", "<p>line1<br>line2</p>"},
		{"a\n\nb", "<p>a</p>\n<p>b</p>"},
		{"---", "<hr>"},
		{"> quoted", "<blockquote><p>quoted</p></blockquote>"},
		{"_(1/3)_", "<p><em>(1/3)</em></p>"},
		{"```\n<b>raw</b>\n```", "<pre><code>&lt;b&gt;raw&lt;/b&gt;</code></pre>"},
		// NUL delimits the converter's own placeholders: a digest carrying
		// one must neither crash it nor reach a stashed fragment.
		{"a\x000\x00b", "<p>a0b</p>"},
	}
	var mds []string
	for _, c := range cases {
		mds = append(mds, c.md)
	}
	in, _ := json.Marshal(mds)
	script := "import json, os, re, sys, urllib.request\n" + block +
		"\nprint(json.dumps([mx_html(m) for m in json.loads(sys.argv[1])], ensure_ascii=False))\n"
	path := filepath.Join(t.TempDir(), "mx.py")
	if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	raw, err := exec.Command("python3", "-I", path, string(in)).CombinedOutput()
	if err != nil {
		t.Fatalf("mx_html driver failed: %v\n%s", err, raw)
	}
	var got []string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("driver output: %v (%s)", err, raw)
	}
	for i, c := range cases {
		if got[i] != c.want {
			t.Errorf("mx_html(%q)\n got  %s\n want %s", c.md, got[i], c.want)
		}
	}
}
