package store

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// Every IR content id a text names loses its nonce, wherever it sits — a
// bare logical id, an object key, an error that names two — and nothing else
// in the text changes: the run id and the digest stay, and a bundle
// snapshot's key, whose suffix is a bare digest, is not an IR content id.
// Red when a nonce survives, or when the redaction eats past the id.
func TestRedactIRContentNonces(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	id := func() string {
		t.Helper()
		got, err := IRContentLogicalID("run-1", digest, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	a, b := id(), id()
	nonceA, nonceB := a[len(a)-32:], b[len(b)-32:]
	snapshot := "ir/run-1" + IRBlobFamilyInfix + digest + ".json"
	text := fmt.Sprintf("fetch ir/%s.json, then %s; snapshot %s.", a, b, snapshot)
	got := RedactIRContentNonces(text)
	for _, nonce := range []string{nonceA, nonceB} {
		if strings.Contains(got, nonce) {
			t.Fatalf("nonce %s survives in %q", nonce, got)
		}
	}
	want := fmt.Sprintf("fetch ir/run-1-bundle-ir-%s-%s.json, then run-1-bundle-ir-%s-%s; snapshot %s.", digest, RedactedIRContentNonce, digest, RedactedIRContentNonce, snapshot)
	if got != want {
		t.Fatalf("RedactIRContentNonces =\n  %q\nwant\n  %q", got, want)
	}
}

// The redacted error keeps its chain: errors.Is reaches what it wraps, and
// a caller that wraps it again shows the redacted text. Nil stays nil. Red
// when the chain is cut or the wrapping re-exposes the nonce.
func TestRedactIRContentNonceErr(t *testing.T) {
	id, err := IRContentLogicalID("run-1", strings.Repeat("cd", 32), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nonce := id[len(id)-32:]
	redacted := RedactIRContentNonceErr(fmt.Errorf("store/mongo: IR blob %s not found: %w", id, os.ErrNotExist))
	wrapped := fmt.Errorf("runner: refuse before the engine: %w", redacted)
	if !errors.Is(wrapped, os.ErrNotExist) {
		t.Fatalf("errors.Is lost os.ErrNotExist through %v", wrapped)
	}
	if strings.Contains(wrapped.Error(), nonce) || !strings.Contains(wrapped.Error(), RedactedIRContentNonce) {
		t.Fatalf("wrapped error %q, want the id with its nonce redacted", wrapped)
	}
	if RedactIRContentNonceErr(nil) != nil {
		t.Fatal("RedactIRContentNonceErr(nil) is not nil")
	}
}
