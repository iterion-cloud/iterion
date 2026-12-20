package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// A refused creation mints a per-call administration:write installation
// token before the recheck. The cancellation must not leave that token
// live: the refusal revokes it and still answers its own cause.
func TestCreateRepoRefusalRevokesTheMintedToken(t *testing.T) {
	refusal := errors.New("authority ended")
	var mu sync.Mutex
	var calls []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v3/app/installations/99/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls = append(calls, "mint")
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_inst", "expires_at": "2099-01-01T00:00:00Z"})
	})
	mux.HandleFunc("/api/v3/installation/token", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls = append(calls, "revoke")
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/v3/orgs/octo/repos", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls = append(calls, "create")
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"full_name": "octo/one"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	pemStr, _ := testKeyPEM(t)
	creator := &AppClient{
		HTTP: srv.Client(), WebBaseURL: srv.URL,
		Cfg: AppConfig{AppID: 42, PrivateKeyPEM: pemStr, AppSlug: "iterion"}, InstallationID: 99,
	}
	spec := forge.RepoCreateSpec{Owner: "octo", Name: "one", BeforeCreate: func(context.Context) error { return refusal }}
	summary, err := creator.CreateRepo(context.Background(), spec)
	mu.Lock()
	got := append([]string(nil), calls...)
	mu.Unlock()
	if !errors.Is(err, forge.ErrRepoCreateRefused) || !errors.Is(err, refusal) || summary.FullName != "" {
		t.Fatalf("refused creation returned %+v, %v", summary, err)
	}
	revoked := false
	for _, c := range got {
		if c == "revoke" {
			revoked = true
		}
	}
	if !revoked {
		t.Fatalf("the refusal minted a per-call administration:write token and never revoked it: calls=%v", got)
	}
}
