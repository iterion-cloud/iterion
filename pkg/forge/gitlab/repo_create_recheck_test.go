package gitlab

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

// Creation consults its caller after the namespace lookup and before the
// creation request. A refusal sends nothing and unwraps to its cause.
func TestCreateRepoRechecksAfterTheNamespaceLookup(t *testing.T) {
	refusal := errors.New("authority ended")
	for _, test := range []struct {
		name   string
		refuse bool
		want   []string
	}{
		{"refused", true, []string{"lookup", "recheck"}},
		{"admitted", false, []string{"lookup", "recheck", "create"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v4/groups/team", func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				calls = append(calls, "lookup")
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 123})
			})
			mux.HandleFunc("/api/v4/projects", func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				calls = append(calls, "create")
				mu.Unlock()
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"path_with_namespace": "team/one"})
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			c := &AdminClient{HTTP: srv.Client(), BaseURL: srv.URL, Token: "t"}
			spec := forge.RepoCreateSpec{Owner: "team", Name: "one", BeforeCreate: func(context.Context) error {
				mu.Lock()
				calls = append(calls, "recheck")
				mu.Unlock()
				if test.refuse {
					return refusal
				}
				return nil
			}}
			summary, err := c.CreateRepo(context.Background(), spec)
			mu.Lock()
			got := append([]string(nil), calls...)
			mu.Unlock()
			if test.refuse {
				if !errors.Is(err, forge.ErrRepoCreateRefused) || !errors.Is(err, refusal) || summary.FullName != "" {
					t.Fatalf("a refused creation returned %+v, %v", summary, err)
				}
			} else if err != nil || summary.FullName != "team/one" {
				t.Fatalf("an admitted creation returned %+v, %v", summary, err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("provider calls %v, want %v", got, test.want)
			}
		})
	}
}
