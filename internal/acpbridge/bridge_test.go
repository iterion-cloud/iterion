package acpbridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
)

func testLaunch() Launch {
	return Launch{CLI: "codex", CLIVersion: "1", Adapter: "adapter", AdapterVersion: "2", Env: []string{"LANG=C"}, Config: "config", MaxRequestBytes: 16}
}

func connected(t *testing.T, handler http.HandlerFunc) (io.ReadWriteCloser, *guest) {
	t.Helper()
	local, remote := net.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	g := &guest{sender: sender{w: remote}, ctx: ctx, cancel: cancel, limit: testLaunch().MaxRequestBytes, answer: make(chan []byte)}
	go func() {
		defer cancel()
		_, raw, err := receive(remote, setup, metadata)
		var l Launch
		if err != nil || json.Unmarshal(raw, &l) != nil || !l.valid() || l.Config != "config" {
			t.Error("missing setup")
			return
		}
		g.read(remote, io.Discard)
	}()
	c, err := Attach(ctx, local, testLaunch(), handler)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = c.Close(); _ = remote.Close() })
	return c, g
}

func TestGuestMultiplex(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		c, g := connected(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			b, err := io.ReadAll(r.Body)
			if err != nil || r.Host != "" || r.URL.Host != "" || len(r.Header) != 0 || r.URL.RequestURI() != "/v1/responses?test=1" || r.Method != http.MethodPost {
				t.Error("wrong HTTP envelope")
			}
			if string(b) != "query" {
				t.Error("wrong request")
			}
			w.Header().Set("X-Private", "local")
			_, _ = w.Write([]byte("event"))
		})
		// ACP bytes larger than a frame must survive a short read at the host.
		want := bytes.Repeat([]byte("a"), chunk+9)
		read := make(chan error, 1)
		go func() {
			got := make([]byte, len(want))
			_, err := io.ReadFull(c, got)
			if err == nil && !bytes.Equal(got, want) {
				t.Error("ACP stream changed")
			}
			read <- err
		}()
		exchange := func(method, path, data string) *httptest.ResponseRecorder {
			r := httptest.NewRequestWithContext(t.Context(), method, "http://guest"+path, strings.NewReader(data))
			r.Header.Set("X-Private", "guest")
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			return w
		}
		if exchange("GET", "/v1/messages", "query").Code != 404 || exchange("POST", "/other", "query").Code != 404 {
			t.Fatal("unexpected route")
		}
		if w := exchange("POST", "/v1/responses?test=1", "query"); w.Code != 200 || w.Header().Get("Content-Type") != "text/event-stream" || w.Header().Get("X-Private") != "" || w.Body.String() != "event" {
			t.Fatal("wrong response")
		}
		if n, err := g.Write(want); err != nil || n != len(want) {
			t.Fatal("wrong ACP write")
		}
		if err := <-read; err != nil || calls != 1 {
			t.Fatal("wrong ACP read or gate count")
		}
	})
}

func TestGuestReservesBeforeBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		c, g := connected(t, func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			body, err := io.ReadAll(r.Body)
			if err != nil || len(body) != 0 {
				t.Error("oversized body reached the handler")
			}
			w.WriteHeader(http.StatusBadRequest)
		})
		go func() { _, _ = c.Read(make([]byte, 1)) }()
		body, send := io.Pipe()
		defer body.Close()
		defer send.Close()
		response := make(chan int, 1)
		go func() {
			w := httptest.NewRecorder()
			g.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/v1/responses", body))
			response <- w.Code
		}()
		<-entered
		if _, err := io.WriteString(send, strings.Repeat("x", 17)); err != nil {
			t.Fatal(err)
		}
		if <-response != 400 {
			t.Fatal("failed attempt not visible at the gate")
		}
		// The second body is never read, even when it would block forever.
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/v1/responses", body))
		if w.Code != 403 || g.ctx.Err() == nil {
			t.Fatal("duplicate did not stop the guest")
		}
		if n, err := g.Write([]byte("late")); n != 0 || err == nil {
			t.Fatal("guest still forwarded decisions")
		}
	})
}

func TestCloseWaitsForFinalReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, finish, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		recorded := false
		cancelled := make(chan struct{})
		c, g := connected(t, func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			close(cancelled)
			<-finish
			recorded = true
			w.WriteHeader(422)
		})
		go func() { _, _ = c.Read(make([]byte, 1)) }()
		go g.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), "POST", "/v1/messages", nil))
		<-started
		go func() { _ = c.Close(); close(closed) }()
		<-cancelled
		select {
		case <-closed:
			t.Fatal("Close returned before receipt")
		default:
		}
		close(finish)
		<-closed
		if !recorded {
			t.Error("missed receipt")
		}
	})
}

func TestBadSetupAndFrames(t *testing.T) {
	for _, mutate := range []func(*Launch){
		func(l *Launch) { l.CLI = "../cli" },
		func(l *Launch) { l.Config = "" },
		func(l *Launch) { l.MaxRequestBytes = math.MaxInt64 },
		func(l *Launch) { l.Env = []string{strings.Repeat("x", metadata)} },
	} {
		l := testLaunch()
		mutate(&l)
		local, remote := net.Pipe()
		if _, err := Attach(t.Context(), local, l, http.NotFoundHandler()); !errors.Is(err, errProtocol) {
			t.Fatal("unexpected setup")
		}
		if _, err := remote.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatal("stream still open")
		}
		_ = remote.Close()
	}
	for _, tc := range []struct {
		kind byte
		size uint64
	}{
		{agent, 0}, {agent, chunk + 1}, {reply, 1}, {setup, 1}, {request, math.MaxUint64}, {request, 2},
	} {
		var raw [10]byte
		raw[0] = tc.kind
		binary.BigEndian.PutUint64(raw[1:9], tc.size)
		if _, _, err := receive(bytes.NewReader(raw[:]), request, 16); !errors.Is(err, errProtocol) {
			t.Fatal("bad frame admitted")
		}
	}
}
