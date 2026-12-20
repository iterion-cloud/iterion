package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// Creation consults its caller right before the creation request: after
// the per-call token mint on an App. A refusal sends nothing and unwraps
// to its cause.
func TestCreateRepoRechecksAfterTheTokenMint(t *testing.T) {
	refusal := errors.New("authority ended")
	for _, client := range []string{"token", "app"} {
		for _, test := range []struct {
			name   string
			refuse bool
			want   []string
		}{
			{"refused", true, []string{"mint", "recheck"}},
			{"admitted", false, []string{"mint", "recheck", "create"}},
		} {
			want := test.want
			if client == "token" {
				want = append([]string(nil), want[1:]...)
			}
			t.Run(client+" "+test.name, func(t *testing.T) {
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
				create := func(w http.ResponseWriter, _ *http.Request) {
					mu.Lock()
					calls = append(calls, "create")
					mu.Unlock()
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{"full_name": "octo/one"})
				}
				mux.HandleFunc("/api/v3/orgs/octo/repos", create)
				mux.HandleFunc("/orgs/octo/repos", create)
				srv := httptest.NewServer(mux)
				defer srv.Close()
				spec := forge.RepoCreateSpec{Owner: "octo", Name: "one", BeforeCreate: func(context.Context) error {
					mu.Lock()
					calls = append(calls, "recheck")
					mu.Unlock()
					if test.refuse {
						return refusal
					}
					return nil
				}}
				var creator forge.RepoCreator
				if client == "token" {
					creator = &AdminClient{HTTP: srv.Client(), APIBase: srv.URL, Token: "t"}
				} else {
					pemStr, _ := testKeyPEM(t)
					creator = &AppClient{
						HTTP: srv.Client(), WebBaseURL: srv.URL,
						Cfg: AppConfig{AppID: 42, PrivateKeyPEM: pemStr, AppSlug: "iterion"}, InstallationID: 99,
					}
				}
				summary, err := creator.CreateRepo(context.Background(), spec)
				mu.Lock()
				got := append([]string(nil), calls...)
				mu.Unlock()
				if test.refuse {
					if !errors.Is(err, forge.ErrRepoCreateRefused) || !errors.Is(err, refusal) || summary.FullName != "" {
						t.Fatalf("a refused creation returned %+v, %v", summary, err)
					}
				} else if err != nil || summary.FullName != "octo/one" {
					t.Fatalf("an admitted creation returned %+v, %v", summary, err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("provider calls %v, want %v", got, want)
				}
			})
		}
	}
}
