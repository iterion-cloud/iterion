package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The local secrets API refuses an allowed_hosts entry that is no host
// pattern as the caller's error (400), naming the entry — on a create and on
// a patch — and stores nothing; a valid wildcard entry is stored as written.
func TestLocalSecretsRefuseAnInvalidAllowedHostsEntry(t *testing.T) {
	l := newLocalSecretsE2E(t)
	const value = "sk-local-hosts-witness-0123456789"

	status, body := l.call(t, http.MethodPost, "/api/local/secrets",
		`{"name":"TLD_WIDE","secret":"`+value+`","allowed_hosts":["*.com"]}`)
	if status != http.StatusBadRequest || !strings.Contains(string(body), "*.com") {
		t.Fatalf("create with *.com = %d %s, want 400 naming the entry", status, body)
	}
	if got := l.list(t); len(got) != 0 {
		t.Fatalf("a refused create stored %d secrets", len(got))
	}

	status, body = l.call(t, http.MethodPost, "/api/local/secrets",
		`{"name":"SCOPED","secret":"`+value+`","allowed_hosts":["*.example.org"]}`)
	if status != http.StatusOK {
		t.Fatalf("create with *.example.org = %d %s", status, body)
	}
	var created localSecretView
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode: %v", err)
	}

	status, body = l.call(t, http.MethodPatch, "/api/local/secrets/"+created.ID,
		`{"allowed_hosts":["https://api.example.org"]}`)
	if status != http.StatusBadRequest || !strings.Contains(string(body), "https://api.example.org") {
		t.Fatalf("patch with a URL = %d %s, want 400 naming the entry", status, body)
	}
	got := l.list(t)
	if len(got) != 1 || len(got[0].AllowedHosts) != 1 || got[0].AllowedHosts[0] != "*.example.org" {
		t.Fatalf("a refused patch changed the stored hosts: %+v", got)
	}
}
