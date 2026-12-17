package tool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
)

// The claw built-ins under an Exact run's value contract (ADR-181 P9b). A
// built-in that forwards its arguments reads them under the contract; one
// that consumes them reads them as a legacy run always has.

func exactToolContext() context.Context {
	return delegate.WithValueContract(context.Background(), delegate.ExactValueContract())
}

// A forwarding built-in's arguments that the exact reading cannot hold (a
// repeated key) are refused in an Exact run, typed; a legacy run keeps the
// last value, as it always has.
func TestAForwardingBuiltinRefusesArgumentsTheExactReadingCannotHold(t *testing.T) {
	t.Parallel()
	r := NewRegistry()
	if err := RegisterClawSimple(r); err != nil {
		t.Fatal(err)
	}
	td, err := r.Resolve("structured_output")
	if err != nil {
		t.Fatal(err)
	}
	input := json.RawMessage(`{"payload":{"n":1,"n":2}}`)
	if _, err := td.Execute(exactToolContext(), input); !errors.Is(err, delegate.ErrExactValueRefused) {
		t.Fatalf("an Exact run's repeated key answered %v, want delegate.ErrExactValueRefused", err)
	}
	out, err := td.Execute(context.Background(), input)
	if err != nil || !strings.Contains(out, `"n": 2`) {
		t.Fatalf("a legacy run's repeated key answered %q (%v), want the last value", out, err)
	}
}

// remote_trigger's timeout_seconds is consumed: an Exact run's json.Number
// there is accepted, and one binary64 cannot hold is refused before any
// request, as a legacy decode refuses it.
func TestRemoteTriggerReadsAnExactRunsTimeoutAsALegacyRunDoes(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	r := NewRegistry()
	if err := RegisterClawSimple(r); err != nil {
		t.Fatal(err)
	}
	td, err := r.Resolve("remote_trigger")
	if err != nil {
		t.Fatal(err)
	}

	out, err := td.Execute(exactToolContext(), json.RawMessage(`{"url":"`+srv.URL+`","timeout_seconds":5}`))
	if err != nil || !strings.Contains(out, `"success": true`) {
		t.Fatalf("an Exact run's timeout_seconds 5 answered %q (%v), want the call made", out, err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("the remote received %d requests, want 1", got)
	}

	overflow := json.RawMessage(`{"url":"` + srv.URL + `","timeout_seconds":1e400}`)
	if _, err := td.Execute(exactToolContext(), overflow); err == nil || !strings.Contains(err.Error(), "remote_trigger: timeout_seconds") {
		t.Fatalf("an Exact run's timeout_seconds 1e400 answered %v, want the timeout refused", err)
	}
	if _, err := td.Execute(context.Background(), overflow); err == nil || !strings.Contains(err.Error(), "decode tool input") {
		t.Fatalf("a legacy run's timeout_seconds 1e400 answered %v, want the decode refused", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("the remote received %d requests, want no request for a refused timeout", got)
	}
}

// A built-in that consumes its numeric arguments reads them as a legacy run
// always has, whatever the run's contract: read_file's start_line and
// line_count take a float64, and an Exact run's call keeps working.
func TestAConsumingBuiltinReadsAnExactRunsNumbersAsALegacyRunDoes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lines.txt"), []byte("one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewRegistry()
	if err := RegisterClawBuiltins(r, dir); err != nil {
		t.Fatal(err)
	}
	td, err := r.Resolve("read_file")
	if err != nil {
		t.Fatal(err)
	}
	input := json.RawMessage(`{"path":"lines.txt","start_line":2,"line_count":1}`)
	for _, ctx := range []context.Context{exactToolContext(), context.Background()} {
		out, err := td.Execute(ctx, input)
		if err != nil || !strings.Contains(out, "two") || strings.Contains(out, "three") {
			t.Fatalf("read_file under the %s contract answered %q (%v), want line 2 alone", delegate.ValueContractFrom(ctx), out, err)
		}
	}
}
