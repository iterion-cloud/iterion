package acp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
)

type cancelAtEOF struct {
	io.Reader
	cancel context.CancelFunc
}

func (r cancelAtEOF) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.cancel()
	}
	return n, err
}

func TestACPHostRetainsLateReceipt(t *testing.T) {
	for _, want := range []Receipt{
		{Model: acprunnertest.ClaudeModel, Input: 10, Output: 3, CacheRead: 2, CacheWrite: 1},
		{Model: acprunnertest.CodexModel, Input: 9, Output: 5, CacheRead: 2, Thinking: 1},
	} {
		t.Run(want.Model, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			body := acprunnertest.VendorResponse(want.Model, `{"text":"ok"}`)
			h := Host{Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(cancelAtEOF{strings.NewReader(body), cancel})}, nil
			})}
			w := httptest.NewRecorder()
			got, err := h.infer(ctx, w, "test", vendorFixture(want.Model))
			if err != nil || got.Receipt != want || got.Text != "" || w.Body.Len() != 0 {
				t.Fatal("complete bill lost or cancelled decision released")
			}
		})
	}
}

func TestACPHostClaudeThinkingBreakdown(t *testing.T) {
	body := acprunnertest.VendorResponse(acprunnertest.ClaudeModel, `{"text":"ok"}`)
	for _, tc := range []struct {
		detail string
		valid  bool
	}{
		{`{"thinking_tokens":2}`, true},
		{`{"thinking_tokens":4}`, false},
		{`{"thinking_tokens":-1}`, false},
		{`null`, false},
	} {
		raw := strings.Replace(body, `"output_tokens":3`, `"output_tokens":3,"output_tokens_details":`+tc.detail, 1)
		got, ok := vendorReply(t.Context(), acprunnertest.ClaudeModel, []byte(raw))
		if ok != tc.valid || ok && got.Thinking != 2 {
			t.Fatal("wrong thinking charge")
		}
		if !ok {
			continue
		}
		usage := []byte(`{"inputTokens":10,"outputTokens":3,"cachedReadTokens":2,"cachedWriteTokens":1,"totalTokens":16}`)
		wrong := []byte(`{"inputTokens":10,"outputTokens":3,"cachedReadTokens":2,"cachedWriteTokens":1,"totalTokens":16,"thoughtTokens":1}`)
		if !got.matches(t.Context(), usage, true) || got.matches(t.Context(), usage, false) || got.matches(t.Context(), wrong, true) {
			t.Fatal("incorrect optional breakdown policy")
		}
	}
}

type settlementWriter struct {
	*httptest.ResponseRecorder
	beforeWrite func()
}

func (w settlementWriter) Write(p []byte) (int, error) {
	w.beforeWrite()
	return w.ResponseRecorder.Write(p)
}

func TestACPHostSettlesBeforeGuestWrite(t *testing.T) {
	turn := delegate.WithModelReceipt(t.Context())
	call, cancel := context.WithCancel(delegate.ShareModelReceipt(t.Context(), turn))
	defer cancel()
	got := false
	w := settlementWriter{httptest.NewRecorder(), func() {
		cancel()
		bill, ok := delegate.ModelReceipt(turn)
		if !ok || bill.Input != 9 || bill.Output != 5 || bill.CacheRead != 2 || bill.Thinking != 1 {
			t.Error("write preceded settlement")
		}
		got = true
	}}
	h := Host{Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
		return acprunnertest.Response(200, acprunnertest.VendorResponse(acprunnertest.CodexModel, `{"text":"ok"}`)), nil
	})}
	if _, err := h.infer(call, w, "test", vendorFixture(acprunnertest.CodexModel)); err != nil || !got {
		t.Fatal("delivery did not start")
	}
}
