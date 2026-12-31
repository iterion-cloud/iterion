package errtrack

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sentry "github.com/getsentry/sentry-go"
	"github.com/iterion-cloud/iterion/pkg/log"
)

func TestHTTPFailureCorrelatesWithTheRequestTraceAndLog(t *testing.T) {
	enable(t, Config{TracesSampleRate: rate(1)})
	var logs bytes.Buffer
	logger := log.New(log.LevelError, &logs)
	var ids map[string]string
	wrapped := HTTPMiddleware(HTTPOptions{})(HTTPErrorMiddleware(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids = HTTPFailure(w, 503, "database private-host refused")
		span := sentry.SpanFromContext(r.Context())
		if span == nil || ids["trace_id"] != span.TraceID.String() {
			t.Fatalf("error is not tied to its request trace: %v", ids)
		}
	})))
	req := httptest.NewRequest("GET", "/api/resource?ticket=private-ticket", nil)
	req.Header.Set("X-Request-ID", "client-controlled")
	w := httptest.NewRecorder()
	wrapped.ServeHTTP(w, req)
	if ids["request_id"] == "" || ids["request_id"] == "client-controlled" || w.Header().Get("X-Request-ID") != ids["request_id"] {
		t.Fatalf("invalid correlation: %v", ids)
	}
	for _, want := range []string{ids["trace_id"], ids["request_id"], "private-host", "/api/resource"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log lost %q: %s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "private-ticket") {
		t.Fatal("request query leaked into the log")
	}
}

func TestHTTPErrorWriterKeepsStreamingAndUpgradeOperations(t *testing.T) {
	w := &hijackableRecorder{ResponseRecorder: httptest.NewRecorder()}
	bound := HTTPErrorWriter(w, httptest.NewRequest("GET", "/", nil), nil)
	bound.(http.Flusher).Flush()
	if !w.Flushed {
		t.Fatal("SSE flush lost")
	}
	if _, _, err := bound.(http.Hijacker).Hijack(); err != nil || !w.hijacked {
		t.Fatalf("WebSocket upgrade lost: %v", err)
	}
}

// A handler flushing under a past write deadline gets the failed flush's
// error from http.ResponseController through the server's chain: the error
// writer alone, and inside the tracing wrapper, whose Flush has no error to
// return.
func TestHTTPErrorWriterReturnsAFailedFlushsError(t *testing.T) {
	for _, traced := range []bool{false, true} {
		name := map[bool]string{false: "untraced", true: "traced"}[traced]
		t.Run(name, func(t *testing.T) {
			if traced {
				enable(t, Config{TracesSampleRate: rate(1)})
			}
			got := make(chan error, 1)
			handler := HTTPErrorMiddleware(nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rc := http.NewResponseController(w)
				if err := rc.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
					got <- err
					return
				}
				_, _ = w.Write([]byte("held in the response buffer"))
				got <- rc.Flush()
			}))
			if traced {
				handler = HTTPMiddleware(HTTPOptions{})(handler)
			}
			srv := httptest.NewServer(handler)
			defer srv.Close()
			if resp, err := http.Get(srv.URL); err == nil {
				_ = resp.Body.Close()
			}
			select {
			case err := <-got:
				var nerr net.Error
				if !errors.As(err, &nerr) || !nerr.Timeout() {
					t.Fatalf("rc.Flush() = %v, want the write deadline's timeout", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the handler never flushed")
			}
		})
	}
}
