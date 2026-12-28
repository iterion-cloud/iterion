package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	// At is the request's arrival, Done the moment its answer was sent.
	At, Done time.Time
}

// mxHomeserver records every send and answers each one through `answer`
// (n is the 1-based request index); nil answers 200 with an event id.
type mxHomeserver struct {
	mu     sync.Mutex
	reqs   []mxReq
	answer func(n int) (int, string)
	// retryAfter, when set, rides every 429 as the Retry-After header.
	retryAfter string
	// delay holds every answer back, as a busy homeserver does.
	delay time.Duration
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
		answer, delay := h.answer, h.delay
		h.mu.Unlock()
		time.Sleep(delay)
		code, payload := http.StatusOK, fmt.Sprintf(`{"event_id":"$ev%d"}`, n)
		if answer != nil {
			code, payload = answer(n)
		}
		if payload == "TRUNCATED" {
			// Accepted, then the answer is cut short mid-body.
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(code)
			fmt.Fprint(w, `{"event_id"`)
			h.mu.Lock()
			h.reqs[n-1].Done = time.Now()
			h.mu.Unlock()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if code == http.StatusTooManyRequests && h.retryAfter != "" {
			w.Header().Set("Retry-After", h.retryAfter)
		}
		w.WriteHeader(code)
		fmt.Fprint(w, payload)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		h.mu.Lock()
		h.reqs[n-1].Done = time.Now()
		h.mu.Unlock()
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
		"allowed_hosts": mxAllowed,
		"category":      "demo", "digest_title": "Demo Watch",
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

// mxAllowed stands for verify_message's allowed_hosts: the item hosts the
// digests below link (example.com, longDigest's) and a static reference.
var mxAllowed = []any{"example.com", "github.com"}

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
		if m, ok := r.Content["m.mentions"].(map[string]any); !ok || len(m) != 0 {
			t.Fatalf("an empty m.mentions must switch implicit mentions off, got %v", r.Content["m.mentions"])
		}
		// The body is the rendering's own text, each address between blanks.
		if body := plainBody(r); !strings.Contains(body, "Story A https://example.com/a?x=1&y=2 ") || strings.Contains(body, "**") {
			t.Fatalf("the plain body must be the rendered text with the address written out: %q", body)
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
			if !strings.Contains(plainBody(r), fmt.Sprintf("(%d/%d)", i+1, len(got))) {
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
		all := strings.Join(bodies, "\n")
		for n := 0; n < 20; n++ {
			story := fmt.Sprintf("Story %02d https://example.com/%02d ", n, n)
			if !strings.Contains(all, story) {
				t.Fatalf("content lost in the Matrix split: %q missing from the bodies", story)
			}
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

	t.Run("a link to a host outside verify_message's set refuses the digest before any post", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		mm := newNotifySink()
		mmSrv := httptest.NewServer(mm.handler())
		defer mmSrv.Close()
		sinks := []any{map[string]any{"webhook": "w1", "channel": "#ok"}, mxSink()}
		_, logs, err := notifyMatrix(t, "Headline\n\n[A](https://example.com/a) [B](https://evil.test/x)", sinks, 14000,
			mxSecret(t, srv.URL, map[string]string{"w1": mmSrv.URL}), nil)
		if err == nil || !strings.Contains(logs, "REFUSED") || !strings.Contains(logs, "'evil.test'") {
			t.Fatalf("want the digest refused naming its foreign host, got err=%v\n%s", err, logs)
		}
		if n := len(hs.received()) + len(mm.texts("#ok")); n != 0 {
			t.Fatalf("a refused digest reaches no sink, got %d posts", n)
		}
	})

	t.Run("a run without a public origin still links its signature", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		out, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000, mxSecret(t, srv.URL, nil),
			map[string]any{"run.url": ""})
		if err != nil || out["posted"] != true {
			t.Fatalf("the footer's own iterion link must be allowed without a run URL: err=%v out=%v\n%s", err, out, logs)
		}
		if got := hs.received(); len(got) != 1 || !strings.Contains(formatted(got[0]), `<a href="https://iterion.cloud">iterion</a>`) {
			t.Fatalf("the signature must link iterion: %v", got)
		}
	})

	t.Run("an accepted event whose answer is cut short is delivered", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{answer: func(int) (int, string) { return http.StatusOK, "TRUNCATED" }}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		out, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000, mxSecret(t, srv.URL, nil), nil)
		if err != nil || out["posted"] != true || len(hs.received()) != 1 {
			t.Fatalf("past the status line the event is delivered: err=%v out=%v sends=%d\n%s", err, out, len(hs.received()), logs)
		}
	})

	t.Run("an absurd retry_after_ms still retries", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{answer: func(n int) (int, string) {
			if n == 1 {
				return http.StatusTooManyRequests, `{"errcode":"M_LIMIT_EXCEEDED","retry_after_ms":` + strings.Repeat("9", 400) + `}`
			}
			return http.StatusOK, `{"event_id":"$ok"}`
		}}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		if _, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000, mxSecret(t, srv.URL, nil), nil); err != nil || len(hs.received()) != 2 {
			t.Fatalf("an overflowing delay must fall back to a retry: err=%v sends=%d\n%s", err, len(hs.received()), logs)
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

	t.Run("a 429 with only a Retry-After header waits what it says", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{retryAfter: "0", answer: func(n int) (int, string) {
			if n == 1 {
				return http.StatusTooManyRequests, `{"errcode":"M_LIMIT_EXCEEDED"}`
			}
			return http.StatusOK, `{"event_id":"$ok"}`
		}}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		if _, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000, mxSecret(t, srv.URL, nil), nil); err != nil {
			t.Fatalf("a rate-limited send must be retried: %v\n%s", err, logs)
		}
		got := hs.received()
		if len(got) != 2 {
			t.Fatalf("want one retry, got %d sends", len(got))
		}
		// Retry-After: 0 — the one-second fallback would show here.
		if gap := got[1].At.Sub(got[0].At); gap > 600*time.Millisecond {
			t.Fatalf("the retry waited %v: the Retry-After header was ignored", gap)
		}
	})

	t.Run("an expired bot account names the renewal", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{answer: func(int) (int, string) {
			return http.StatusForbidden, `{"errcode":"ORG_MATRIX_EXPIRED_ACCOUNT","error":"User account has expired"}`
		}}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		_, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000, mxSecret(t, srv.URL, nil), nil)
		if err == nil || !strings.Contains(logs, "renew it from the renewal email") {
			t.Fatalf("an expired account must fail naming the renewal: err=%v\n%s", err, logs)
		}
	})

	t.Run("a bad pace knob fails the Matrix sink, never a webhook-only category", func(t *testing.T) {
		t.Parallel()
		mm := newNotifySink()
		mmSrv := httptest.NewServer(mm.handler())
		defer mmSrv.Close()
		hs := &mxHomeserver{}
		srv := httptest.NewServer(hs.handler(t))
		defer srv.Close()
		secret := mxSecret(t, srv.URL, map[string]string{"w1": mmSrv.URL})
		out, logs, err := notifyMatrix(t, "Headline", []any{map[string]any{"webhook": "w1", "channel": "#ok"}}, 14000, secret, nil,
			"FEED_WATCH_MATRIX_PACE_SECS=1s")
		if err != nil || out["posted"] != true {
			t.Fatalf("a webhook-only category must not read the Matrix pace: err=%v out=%v\n%s", err, out, logs)
		}
		_, logs, err = notifyMatrix(t, "Headline", []any{mxSink()}, 14000, secret, nil, "FEED_WATCH_MATRIX_PACE_SECS=nan")
		if err == nil || !strings.Contains(logs, "FEED_WATCH_MATRIX_PACE_SECS") || len(hs.received()) != 0 {
			t.Fatalf("a bad pace must fail the Matrix sink naming the knob, sending nothing: err=%v sends=%d\n%s", err, len(hs.received()), logs)
		}
		// With a webhook sink beside the Matrix one, the bad knob is found
		// before the webhook is served: no digest goes out twice.
		before := len(mm.texts("#ok"))
		_, logs, err = notifyMatrix(t, "Headline", []any{map[string]any{"webhook": "w1", "channel": "#ok"}, mxSink()}, 14000, secret, nil,
			"FEED_WATCH_MATRIX_PACE_SECS=1s")
		if err == nil || len(mm.texts("#ok")) != before {
			t.Fatalf("a bad pace must fail before the first post: err=%v webhook posts=%d\n%s", err, len(mm.texts("#ok"))-before, logs)
		}
	})

	// The pace runs from the END of a call: with a homeserver that takes
	// 200 ms to answer, the next call still waits the whole pace after the
	// answer (a pace counted from the start would leave ~0.1 s).
	t.Run("calls are paced", func(t *testing.T) {
		t.Parallel()
		hs := &mxHomeserver{delay: 200 * time.Millisecond}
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
			if gap := got[i].At.Sub(got[i-1].Done); gap < 250*time.Millisecond {
				t.Fatalf("event %d came %v after event %d was answered, under the 0.3s pace", i+1, gap, i)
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

// A Matrix entry whose token could not travel as one header line, or whose
// homeserver would receive it in clear, fails before any request — and the
// token never reaches the output.
func TestFeedWatch_NotifyMatrixEntryChecks(t *testing.T) {
	t.Parallel()
	write := func(t *testing.T, entry map[string]any) string {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"mx": entry})
		p := filepath.Join(t.TempDir(), "webhooks.json")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	hs := &mxHomeserver{}
	srv := httptest.NewServer(hs.handler(t))
	defer srv.Close()

	t.Run("a token with a line break", func(t *testing.T) {
		tok := "syt_FIRSTHALF\nsyt_SECONDHALF"
		_, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000,
			write(t, map[string]any{"type": "matrix", "homeserver": srv.URL, "access_token": tok}), nil)
		if err == nil || !strings.Contains(logs, "bearer-token alphabet") {
			t.Fatalf("want a refusal naming the alphabet, got err=%v\n%s", err, logs)
		}
		if strings.Contains(logs, "FIRSTHALF") || strings.Contains(logs, "SECONDHALF") {
			t.Fatal("a malformed token was echoed")
		}
	})
	t.Run("a plain-http homeserver off loopback", func(t *testing.T) {
		_, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000,
			write(t, map[string]any{"type": "matrix", "homeserver": "http://matrix.example.org", "access_token": mxToken}), nil)
		if err == nil || !strings.Contains(logs, "plain http") {
			t.Fatalf("want a refusal of clear-text http, got err=%v\n%s", err, logs)
		}
	})
	if n := len(hs.received()); n != 0 {
		t.Fatalf("a refused entry must send nothing, got %d sends", n)
	}

	t.Run("plain http is the operator's to allow", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.2:0")
		if err != nil {
			t.Skipf("no 127.0.0.2 here: %v", err)
		}
		hs2 := &mxHomeserver{}
		srv2 := httptest.NewUnstartedServer(hs2.handler(t))
		srv2.Listener.Close()
		srv2.Listener = ln
		srv2.Start()
		defer srv2.Close()
		secret := write(t, map[string]any{"type": "matrix", "homeserver": srv2.URL, "access_token": mxToken})
		if _, _, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000, secret, nil); err == nil {
			t.Fatal("127.0.0.2 is not the loopback the default admits")
		}
		// NO_PROXY: an egress proxy in the environment would otherwise take
		// the call to 127.0.0.2 (urllib only bypasses it for 127.0.0.1).
		if _, logs, err := notifyMatrix(t, "Headline", []any{mxSink()}, 14000, secret, nil,
			"FEED_WATCH_MATRIX_ALLOW_HTTP=1", "NO_PROXY=127.0.0.2", "no_proxy=127.0.0.2"); err != nil || len(hs2.received()) != 1 {
			t.Fatalf("FEED_WATCH_MATRIX_ALLOW_HTTP=1 must admit plain http: err=%v sends=%d\n%s", err, len(hs2.received()), logs)
		}
	})
}

// The silence alert refuses a sink that contradicts its secret entry before
// anything is posted, as notify does.
func TestFeedWatch_SilenceAlertMatrixContract(t *testing.T) {
	t.Parallel()
	mm := newNotifySink()
	mmSrv := httptest.NewServer(mm.handler())
	defer mmSrv.Close()
	hs := &mxHomeserver{}
	srv := httptest.NewServer(hs.handler(t))
	defer srv.Close()
	wf := compileFixture(t, "feed-watch/main.bot")
	script := feedWatchTool(t, wf, "notify_silence").Script
	_, logs, err := runPyEnv(t, t.TempDir(), subScript(t, script, map[string]any{
		"category": "demo", "digest_title": "Demo Watch",
		"sinks":        []any{map[string]any{"webhook": "w1", "channel": "#ok"}, map[string]any{"webhook": "mx", "channel": "#x"}},
		"silence_days": 3, "silence_window": 3, "silence_message": "",
		"dry_run": false, "workspace": t.TempDir(), "state_dir": "state",
		"state_commit": false,
	}, mxSecret(t, srv.URL, map[string]string{"w1": mmSrv.URL})), []string{"FEED_WATCH_MATRIX_PACE_SECS=0"})
	if err == nil || !strings.Contains(logs, "names no room") {
		t.Fatalf("want the contradiction refused, got err=%v\n%s", err, logs)
	}
	if n := len(mm.texts("#ok")) + len(hs.received()); n != 0 {
		t.Fatalf("nothing may be posted when a sink is misconfigured, got %d", n)
	}
}

// verify_message is the pre-existing firewall plus two additive pieces: it
// refuses a control character (one can hide a URL from the scan and be
// mapped away downstream), and it hands its allowed host set to notify. The
// legitimate shapes it always passed — a URL nested in an archive URL, a
// scheme without slashes in prose — still pass.
func TestFeedWatch_VerifyMessageControlCharsAndAllowedHosts(t *testing.T) {
	t.Parallel()
	wf := compileFixture(t, "feed-watch/main.bot")
	script := feedWatchTool(t, wf, "verify_message").Script
	items := []any{
		map[string]any{"url": "https://www.example.org/a"},
		map[string]any{"url": "https://web.archive.org/web/2026/https://www.lemonde.fr/x", "orig_url": "https://news.google.com/r"},
	}
	verify := func(t *testing.T, msg string) (map[string]any, string, error) {
		t.Helper()
		return runPy(t, t.TempDir(), subScript(t, script, map[string]any{"message_markdown": msg, "items": items}, ""))
	}
	for _, msg := range []string{"[Avis](h\x00ttps://evil.test/phish)", "a\x1bb", "x\x7fy", "a\u0085b", "a\u009bb"} {
		if _, stderr, err := verify(t, msg); err == nil || !strings.Contains(stderr, "control character") {
			t.Fatalf("a control character must reject the digest: %q err=%v %s", msg, err, stderr)
		}
	}
	for _, msg := range []string{
		"**[A](https://example.org/a)**\tplain tab\r\nnew line",
		"[Archive](https://web.archive.org/web/2026/https://www.lemonde.fr/x)",
		"Le port http:80 reste ouvert.",
	} {
		if out, stderr, err := verify(t, msg); err != nil || out["message_markdown"] != msg {
			t.Fatalf("a legitimate digest was rejected or altered: %q err=%v %s", msg, err, stderr)
		}
	}
	out, _, err := verify(t, "x")
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(out["allowed_hosts"])
	for _, want := range []string{"example.org", "archive.org", "lemonde.fr", "google.com", "github.com"} {
		if !strings.Contains(got, want) {
			t.Fatalf("allowed_hosts must carry the item hosts and the static references, missing %q in %s", want, got)
		}
	}
}

// mxRender runs the block's mx_html over each input with an allowed host set
// (nil = trusted text, no check) and returns, per input, the HTML or the
// refusal message.
func mxRender(t *testing.T, inputs []string, allowed []string) []map[string]any {
	t.Helper()
	wf := compileFixture(t, "feed-watch/main.bot")
	block := matrixBlock(t, feedWatchTool(t, wf, "notify").Script, "notify")
	driver := "import json, os, re, sys, urllib.request\n" + block + `
args = json.load(open(sys.argv[1], encoding='utf-8'))
allowed = None if args['allowed'] is None else set(args['allowed'])
res = []
for md in args['inputs']:
    try:
        if allowed is None:
            res.append({'html': mx_html(md), 'body': md})
        else:
            h, body = mx_render(md, allowed)
            res.append({'html': h, 'body': body})
    except SystemExit as e:
        res.append({'refused': str(e)})
print(json.dumps(res, ensure_ascii=False))
`
	dir := t.TempDir()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	argb, _ := json.Marshal(map[string]any{"inputs": inputs, "allowed": allowed})
	if err := os.WriteFile(filepath.Join(dir, "args.json"), argb, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mx.py"), []byte(driver), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := exec.Command("python3", "-I", filepath.Join(dir, "mx.py"), filepath.Join(dir, "args.json")).Output()
	if err != nil {
		t.Fatalf("mx_html driver failed: %v", err)
	}
	var res []map[string]any
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("driver output: %v", err)
	}
	return res
}

var (
	mxAnchor  = regexp.MustCompile(`<a href="([^"]*)">`)
	mxAnchorE = regexp.MustCompile(`(?s)<a href="[^"]*">.*?</a>`)
	mxTag     = regexp.MustCompile(`<[^>]*>`)
	mxPlain   = regexp.MustCompile(`(?i)^https?://([a-z0-9](?:[a-z0-9.-]*[a-z0-9])?)(:\d{1,5})?([/?#][^\\\s"<>]*)?$`)
	// Every place a client's linkifier may start a link: an http(s) scheme
	// with or without slashes, and the other schemes Element makes
	// clickable.
	mxLinkStart = regexp.MustCompile(`(?i)(https?|ftps?|file|sftp|rtsp|mailto|xmpp|matrix|tel|magnet|sips?|im|geo|smsto|sms|callto|skype|facetime|bitcoin):`)
	mxPortProse = regexp.MustCompile(`^[0-9]{1,5}([\s)\],;!?]|\.(\s|$)|$)`)
	mxNavigable = regexp.MustCompile(`^[\p{L}\p{N}._-]+$`)
	mxLetters   = regexp.MustCompile(`^\p{L}+$`)
	mxIPv4      = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,3}){3}$`)
)

// mxRegHost is verify_message's registrable form, restated as the oracle.
func mxRegHost(h string) string {
	h = strings.Trim(strings.ToLower(strings.TrimSpace(h)), ".")
	h = strings.TrimPrefix(h, "www.")
	parts := strings.Split(h, ".")
	if len(parts) >= 2 {
		return strings.Join(parts[len(parts)-2:], ".")
	}
	return h
}

// mxJSBlank is a blank for a JavaScript linkifier (U+0085 is NOT one).
func mxJSBlank(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', '\u00a0', '\u1680', '\u2028', '\u2029', '\u202f', '\u205f', '\u3000', '\ufeff':
		return true
	}
	return r >= '\u2000' && r <= '\u200a'
}

// mxLinkHost reads, the way a linkifier then a browser would, the host of
// the link that starts at s: the run up to a JavaScript blank, backslashes
// as slashes, the authority up to / ? #, the host after the LAST @,
// percent-decoded, ideographic and full-width dots as dots, a trailing
// closer dropped. ok=false when no navigable host comes out (a forbidden
// host character, nothing at all).
func mxLinkHost(s string) (host string, run int, ok bool) {
	run = strings.IndexFunc(s, mxJSBlank)
	if run < 0 {
		run = len(s)
	}
	t := strings.ReplaceAll(s[:run], `\`, "/")
	t = t[strings.Index(t, ":")+1:]
	t = strings.TrimLeft(t, "/")
	if j := strings.IndexAny(t, "/?#"); j >= 0 {
		t = t[:j]
	}
	if k := strings.LastIndex(t, "@"); k >= 0 {
		t = t[k+1:]
	}
	if dec, err := url.PathUnescape(t); err == nil {
		t = dec
	}
	t = strings.NewReplacer("\u3002", ".", "\uff0e", ".", "\uff61", ".", "\u00ad", "", "\u200b", "", "\u2060", "", "\ufe0f", "").Replace(t)
	if k := strings.LastIndex(t, ":"); k >= 0 && strings.Trim(t[k+1:], "0123456789") == "" {
		t = t[:k]
	}
	t = strings.TrimRight(t, ")]>*_~,.;:!?'\"`»”’›…")
	// Only a name DNS can resolve is somewhere to go: letters (any script),
	// digits, dots, hyphens. Anything else (a backtick, a parenthesis, a
	// percent left undecoded) makes the host unreachable, not foreign.
	if !mxNavigable.MatchString(t) {
		return "", run, false
	}
	// A single label is no internet domain (nothing a linkifier links, no
	// one's registrable name) — unless it is a number, which a browser
	// reads as an IPv4 address. Nor is a name whose last label is not a
	// plausible top-level domain: letters only, two or more, and not the
	// scheme words http/https (no such TLD exists; a glued scheme lands
	// there).
	if !strings.Contains(t, ".") && strings.Trim(t, "0123456789") != "" {
		return "", run, false
	}
	if mxIPv4.MatchString(t) {
		return t, run, true
	}
	if strings.Contains(t, ".") {
		labels := strings.Split(strings.Trim(strings.ToLower(t), "."), ".")
		tld := labels[len(labels)-1]
		if len([]rune(tld)) < 2 || !mxLetters.MatchString(tld) || tld == "http" || tld == "https" {
			return "", run, false
		}
	}
	return t, run, true
}

// mxForeignLink reports the first link a linkifier would make in text to a
// host outside ok (or with a scheme other than http(s)), "" when none.
func mxForeignLink(text string, ok map[string]bool) string {
	for i := 0; i < len(text); {
		loc := mxLinkStart.FindStringIndex(text[i:])
		if loc == nil {
			return ""
		}
		at := i + loc[0]
		scheme := strings.ToLower(text[at : i+loc[1]-1])
		if at > 0 && strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+.-", rune(text[at-1])) {
			i = i + loc[1]
			continue
		}
		host, _, navigable := mxLinkHost(text[at:])
		rest := text[i+loc[1]:]
		switch {
		case scheme != "http" && scheme != "https":
			addr := strings.TrimPrefix(rest, "//")
			// `)` or `]` opens an address when an @ follows before a blank
			// (Android's linkifier takes parentheses into a userinfo).
			closerUserinfo := false
			if addr != "" && strings.ContainsRune(")]", []rune(addr)[0]) {
				word := addr
				if k := strings.IndexFunc(addr, mxJSBlank); k >= 0 {
					word = addr[:k]
				}
				closerUserinfo = strings.Contains(word, "@")
			}
			if addr != "" && !mxJSBlank([]rune(addr)[0]) && (closerUserinfo || !strings.ContainsRune(":)]", []rune(addr)[0])) {
				return text[at:min(at+60, len(text))]
			}
		case rest != "" && (mxPortProse.MatchString(rest) || rest[0] == ':'):
			// A slashless http(s) followed by digits (a port in prose) is
			// linked by no linkifier.
		case navigable && !ok[mxRegHost(host)]:
			return host
		}
		// Every occurrence is examined, nested ones too: a linkifier may
		// end one link early and start another inside it.
		i = at + loc[1] - loc[0]
	}
	return ""
}

// The guarantee a Matrix sink rests on, checked on the OUTPUT — the HTML a
// client renders AND the raw body a client without HTML (or an older one)
// linkifies: for every input — the bypass vectors of three review rounds
// and a seeded fuzz over the characters that make parsers disagree —
// mx_html either refuses the digest, or every link it emits is a plain
// ASCII URL to an allowed host and no link a linkifier would make, in the
// HTML text or in the body, reaches a host outside the set. Refusal is the
// safe outcome; a single clickable foreign host is the failure.
func TestFeedWatch_MatrixLinksReachOnlyAllowedHosts(t *testing.T) {
	t.Parallel()
	allowed := []string{"example.org", "github.com"}
	inputs := []string{
		"[Advisory](https://git\u00adhub.com.evil.test/x) https://github\u200b.com.evil.test/x",
		"[Advisory](https://evil.test\\@github.com/advisories)",
		"[Advisory](https://github.com\\@evil.test/phish)",
		"[Advisory](https://github.com>@evil.test/phish)",
		"[Advisory](https://github.com<@evil.test/phish)",
		"[Advisory](https://github.com:(x)@evil.test/phish)",
		"[Story](https://example.org]@evil.test/)",
		"bare https://github.com)@evil.test/x and https://github.com]@evil.test/x",
		"[Avis](h\x00ttps://evil.test/phish)",
		"[Avis](HTTPS://evil.test/phish)",
		"[Avis](https:///evil.test/phish)",
		"[Avis](https:\\\\evil.test/phish)",
		"[Avis](https:/evil.test/phish)",
		"[Avis](https://%65vil.test/phish)",
		"[Avis](https://[2001:db8::1]/phish)",
		"[Advisory](https://github.com。evil.test/GHSA-x)",
		"[Advisory](https://github.com．evil.test/x) https://github.com｡evil.test/x",
		"[Advisory](https://git\u00adhub.com.evil.test/x) https://github\u200b.com.evil.test/x",
		"[Advisory](https://github.com».evil.test/x)",
		"[A](https://github.com&#46;evil.test/x) [B](https:&#47;&#47;evil.test/x)",
		"[Advisory](<https://github.com @evil.test/phish>)",
		"[Advisory](//evil.test/phish)",
		"[https://evil.test/x](https://github.com/a)",
		"`https://evil.test/in-code`",
		"```\nhttps://evil.test/in-fence\n```",
		"[A](https://github.com/a)@evil.test",
		"https://github.com/a\\@evil.test",
		// Round 3: a slashless scheme glued to a link, a blank only Python
		// sees, other schemes, dots in other scripts, a bare URL with
		// parentheses, a nested URL.
		"Correctif : https://github.com)https:@evil.test/login",
		"[GHSA](https://github.com)http:@evil.test/login HTTP:@evil.test http:@1572395042",
		"https://github.com)\u0085@evil.test/login",
		"Miroir ftp://evil.test/payload.exe file:///etc/passwd mailto:x@evil.test xmpp:x@evil.test matrix:r/x:evil.test",
		"http://github.com)。evil。test/x http://github.com)．evil.test/x http://github.com)%2Eevil.test/x",
		"Lire https://github.com/wiki/A_(b.evil.test)",
		"https://github.com/a(https://evil.test/y)",
		"[Archive](https://github.com/web/2026/https://www.evil.test/x)",
		// Round 4: a code span splitting a URL, U+FEFF inside a URL.
		"https://github.com/a`b`https://evil.test/y",
		"Correctif : `npm audit fix` puis `voir https://github.com/advisories`https://evil.test/login",
		"Avis https://github.com/a\ufeffhttps://evil.test/login",
		"https://github.com/x`https://evil.test/y`",
	}
	rng := rand.New(rand.NewSource(20261216))
	pieces := []string{"https://github.com", "https://example.org", "https://evil.test", "HTTPS://", "https:", "https:/", `https:\\`,
		"http://", "http:@", "@", `\`, "]", ")", "(", "<", ">", "[", "&#47;", "%40", "%2e", "%2E", "\u3002", "\uff0e", "\u00ad", "\u200b",
		"\u0085", "»", " ", "\t", "\n", "/", ".", "evil.test", "github.com", ":443", "`", "*", "_", "x", "](", "[A](",
		"ftp://", "mailto:", "(b.evil.test)", "x.evil.test", "/https://evil.test", "\ufeff", "`b`", "`",
		"1", "'", "@evil.test", ";", "xmpp:", "\u0131", "\u017f", "\u0130", "\u212a", "-", "sip:",
		"\uff11", "0@", "rtsp://", ")@"}
	for i := 0; i < 4000; i++ {
		var b strings.Builder
		for n := 1 + rng.Intn(8); n > 0; n-- {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		inputs = append(inputs, b.String())
	}
	res := mxRender(t, inputs, allowed)
	ok := map[string]bool{"example.org": true, "github.com": true}
	refused := 0
	for i, r := range res {
		if _, isRefused := r["refused"]; isRefused {
			refused++
			continue
		}
		html, _ := r["html"].(string)
		for _, m := range mxAnchor.FindAllStringSubmatch(html, -1) {
			href := strings.ReplaceAll(m[1], "&amp;", "&")
			pm := mxPlain.FindStringSubmatch(href)
			if pm == nil || !ok[mxRegHost(pm[1])] {
				t.Fatalf("input %q emitted a link to a foreign or ambiguous URL %q\nhtml: %s", inputs[i], href, html)
			}
		}
		text := mxTag.ReplaceAllString(mxAnchorE.ReplaceAllString(html, " "), " ")
		text = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&", "&quot;", `"`).Replace(text)
		if f := mxForeignLink(text, ok); f != "" {
			t.Fatalf("input %q left a link in the HTML text that reaches %q\nhtml: %s", inputs[i], f, html)
		}
		body, _ := r["body"].(string)
		if f := mxForeignLink(body, ok); f != "" {
			t.Fatalf("input %q was delivered with a body a linkifier links to %q\nbody: %s", inputs[i], f, body)
		}
	}
	if refused == 0 || refused == len(res) {
		t.Fatalf("the corpus must exercise both outcomes, got %d refusals of %d", refused, len(res))
	}
}

// What the room receives is what is vetted: a foreign link, a link start
// left in the text (code included), a URL as a link's label, a control
// character refuse the digest; punctuation, prose and adjacent links do not.
func TestFeedWatch_MatrixVetsWhatItEmits(t *testing.T) {
	t.Parallel()
	cases := []struct {
		md      string
		refused bool
	}{
		{"[A](https://evil.test/x)", true},
		{"https://github.com/a`b`https://evil.test/y", true},
		{"Correctif : `npm audit fix` puis `voir https://github.com/advisories`https://evil.test/login", true},
		{"`curl https://evil.test/api`", true},
		{"[https://evil.test/x](https://github.com/a)", true},
		{"Correctif : https://github.com)https:@evil.test/login", true},
		{"Voir https:evil.test/x", true},
		{"Miroir ftp://evil.test/payload.exe", true},
		{"Écrire à mailto:x@evil.test", true},
		{"texte\u009b suite", true},
		{"[A](https://github.com/a). Suite", false},
		{"[A](https://github.com/a).Ensuite", false},
		{"(voir https://github.com/a), puis", false},
		{"«https://github.com/a».", false},
		{"[A](https://a.org/x)[B](https://b.org/y)", false},
		{"**[A](https://a.org/x)** · **[B](https://b.org/y)**", false},
		{"Le port http:80 reste ouvert", false},
		{"La matrice (confusion matrix: précision et rappel)", false},
		// Round 4: schemes after . - + _ are still link starts; a nested
		// scheme must reach an allowed host too; a scheme word in prose is
		// no link.
		{"Miroir .ftp://evil.test/payload.exe", true},
		{"Écrire à -mailto:x@evil.test", true},
		{"Flux mms://evil.test/live", true},
		{"_https://github.com/x/https://evil.test/y", true},
		{"https://github.com/x{https://evil.test/y", true},
		{"Chrome bloque les URL file:// ouvertes", false},
		// Round 5: userinfo openers after ://, the digit exemption is
		// http(s)'s alone, a non-http start nested in an href; and prose
		// that is no link.
		{"Agenda : webcal://`x@evil.test/agenda.ics", true},
		{"Miroir : ftp://'a@evil.test/payload.exe", true},
		{"signalez à mailto:0day@evil.test", true},
		{"ou xmpp:1@evil.test", true},
		{"Voir https://github.com/x';mailto:a@evil.test", true},
		{"Voir https://github.com/x';ftp://evil.test/y", true},
		{"https://github.com/https://github.com@evil.test/x", true},
		{"Intel:Arc et `kubectl -n vim:prod`", false},
		// Round 6: a letter whose case variant is ASCII (dotless i, long s,
		// dotted I, Kelvin sign) glued before a scheme does not hide it;
		// nor does an ASCII hyphen.
		{"Écrire à \u0131mailto:x@evil.test", true},
		{"Salon \u017fmatrix:r/x:evil.test", true},
		{"voir \u0130xmpp:x@evil.test", true},
		{"\u212amailto:x@evil.test", true},
		{"\u0131https:evil.test/x", true},
		{"Écrire à -mailto:x@evil.test", true},
		{"Paiement bitcoin:1abc?r=https%3A%2F%2Fpay.evil.test", true},
		// Round 7: a closer after :// that opens a userinfo, Unicode digits
		// and digits running into an address after a slashless http(s),
		// smsto; and no refusal for urn:/news: (no host, links nobody).
		{"Flux vidéo : rtsp://)@evil.test/stream", true},
		{"Miroir : ftp://):pw@evil.test/payload.exe", true},
		{"Voir https:\uff11evil.test/x", true},
		{"https:0@evil.test/x", true},
		{"Envoyez smsto:+33612345678", true},
		{"[Post](https://github.com/feed/update/urn:li:activity:123/)", false},
		{"`urn:ietf:params:oauth:grant-type:device_code` et (news:comp.lang.python)", false},
		// A slashless http(s) followed by anything but a blank, : or a digit
		// is read as an address by a browser: refused, prose included.
		{"Les schémas (http:, https:) sont gérés.", true},
		{"Source : [https://github.com/Société](https://github.com/Société)", false},
		{"[HTTPS://GITHUB.COM/A](https://github.com/a)", false},
		// Two text nodes that make a link start only once joined in the body.
		{"Voir ftp://`evil.test`/x", true},
		{"Les WebSockets (wss://) passent", false},
		{"[Avis](https://www.github.com)—voir aussi", false},
		{"Avis https://github.com/a\ufeffhttps://evil.test/login", true},
	}
	var inputs []string
	for _, c := range cases {
		inputs = append(inputs, c.md)
	}
	res := mxRender(t, inputs, []string{"github.com", "a.org", "b.org"})
	for i, c := range cases {
		_, got := res[i]["refused"]
		if got != c.refused {
			t.Errorf("mx_render(%q): refused=%v, want %v (%v)", c.md, got, c.refused, res[i])
		}
	}
	// U+FEFF is percent-encoded inside the href (a client never splits on
	// it), and the nested scheme it hid is vetted like any other.
	if r := mxRender(t, []string{"Avis https://github.com/a\ufeffhttps://github.com/b"}, []string{"github.com"})[0]; !strings.Contains(fmt.Sprint(r["html"]), `href="https://github.com/a%EF%BB%BFhttps://github.com/b"`) {
		t.Fatalf("U+FEFF must be percent-encoded inside the one href: %v", r)
	}
}

// A URL nested in an allowed one (an archive link) is part of its href,
// not a link of its own: it renders whole instead of refusing the digest.
func TestFeedWatch_MatrixRendersANestedURLWhole(t *testing.T) {
	t.Parallel()
	md := "[Archive](https://web.archive.org/web/2026/https://www.lemonde.fr/x)"
	res := mxRender(t, []string{md}, []string{"archive.org", "lemonde.fr"})
	html, _ := res[0]["html"].(string)
	want := `<a href="https://web.archive.org/web/2026/https://www.lemonde.fr/x">Archive</a>`
	if !strings.Contains(html, want) {
		t.Fatalf("want the archive link whole, got %v", res[0])
	}
}

// The guarantee costs no false positive on a real digest: an excerpt of the
// 30/11 IA digest, its item hosts allowed, renders whole.
func TestFeedWatch_MatrixRendersARealDigest(t *testing.T) {
	t.Parallel()
	digest := "# 🤖 Veille IA / LLM — 30 novembre 2026\n\n" +
		"*Édition couvrant la période depuis le 14 novembre 2026 (16 jours de file accumulée).*\n\n" +
		"## 🧠 Modèles & recherche\n\n" +
		"🔴 **[GLM‑5.4 : le premier transformeur « à boucle »](https://simonwillison.net/2026/Nov/23/glm-54/)** — un billet détaille le [réglage de l'inférence](https://huggingface.co/blog/inkling-2-mini-inference-hillclimb).\n\n" +
		"**[Essaims, bandes, gangs](https://huggingface.co/blog/training-swarms)** · **[Deux astronomes amateurs](https://openai.com/index/searching-for-distant-planets-with-astra/)**\n\n" +
		"**[sqlite3_rsync](https://simonwillison.net/2026/Nov/26/sqlite3-rsync/)** — l'outil (SQLite 3.47, puis 3.50) ; voir aussi `llm-glm`."
	res := mxRender(t, []string{digest}, []string{"simonwillison.net", "huggingface.co", "openai.com", "github.com"})
	html, _ := res[0]["html"].(string)
	if html == "" {
		t.Fatalf("a real digest was refused: %v", res[0])
	}
	if n := len(mxAnchor.FindAllString(html, -1)); n != 5 {
		t.Fatalf("want the digest's 5 links, got %d:\n%s", n, html)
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
		{"a bare sigil", map[string]any{"webhook": "mx", "room": "!"}, "is not a Matrix room id"},
		{"a room id with an empty opaque part", map[string]any{"webhook": "mx", "room": "!:hs.test"}, "is not a Matrix room id"},
		{"a room id with a space", map[string]any{"webhook": "mx", "room": "!a b:hs.test"}, "is not a Matrix room id"},
		{"a room and a channel", map[string]any{"webhook": "mx", "room": mxRoom, "channel": "#x"}, "names both a Matrix room and a channel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := planWith(t, []any{tc.sink})
			if err == nil || !strings.Contains(out, tc.want) {
				t.Fatalf("want plan to refuse with %q, got err=%v: %s", tc.want, err, out)
			}
		})
	}
	// Room version 12 ids carry no server part; ports and IPv6 servers are
	// ordinary room ids too.
	for _, id := range []string{"!31hneApxJ_1o-63DmFrpeqnkFfWppnzWso1JvH3ogLM", "!abc:example.org:8448", "!abc:[2001:db8::1]:8448"} {
		t.Run("accepts "+id, func(t *testing.T) {
			if out, err := planWith(t, []any{map[string]any{"webhook": "mx", "room": id}}); err != nil {
				t.Fatalf("a valid room id was refused: %v %s", err, out)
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
		// A quote never enters an href: the link stops before it.
		{`[t](https://e.x/a"b)`, `<p>[t](<a href="https://e.x/a">https://e.x/a</a>"b)</p>`},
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
		// one must neither crash it, nor reach a stashed fragment, nor —
		// dropped — splice a scheme back together.
		{"a\x000\x00b", "<p>a\ufffd0\ufffdb</p>"},
		{"[x](h\x00ttps://evil.test/p)", "<p>[x](h\ufffdttps://evil.test/p)</p>"},
		{"```\na\x00b\n```", "<pre><code>a\ufffdb</code></pre>"},
		// A URL another parser reads differently is never a link target:
		// the link stops where the firewall's host stops.
		{"[A](https://github.com]@evil.test/x)", `<p>[A](<a href="https://github.com">https://github.com</a>]@evil.test/x)</p>`},
		{"https://github.com)@evil.test/x", `<p><a href="https://github.com">https://github.com</a>)@evil.test/x</p>`},
		{"[A](https://a.org/x\\y)", `<p>[A](<a href="https://a.org/x">https://a.org/x</a>\y)</p>`},
		{"[A](https://%65vil.test/x)", "<p>[A](https://%65vil.test/x)</p>"},
		{"[A](https://a.org:8443/p?q=1&r=2#f)", `<p><a href="https://a.org:8443/p?q=1&amp;r=2#f">A</a></p>`},
		// A numbered list continued from an earlier part keeps its numbers.
		{"6. a\n7. b", `<ol start="6"><li>a</li><li>b</li></ol>`},
		// A bare URL keeps its balanced parentheses, as a destination does.
		{"Lire https://e.x/wiki/A_(b)", `<p>Lire <a href="https://e.x/wiki/A_(b)">https://e.x/wiki/A_(b)</a></p>`},
		// Nested quotes fold into one level instead of one recursion each.
		{"> > deep", "<blockquote><p>deep</p></blockquote>"},
		// A list number beyond CommonMark's 9 digits is text, not a crash.
		{strings.Repeat("9", 4400) + ". x", "<p>" + strings.Repeat("9", 4400) + ". x</p>"},
		{strings.Repeat(">", 1200) + " x", "<blockquote><p>x</p></blockquote>"},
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
