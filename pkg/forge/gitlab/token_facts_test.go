package gitlab

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

func gitlabSelf(t *testing.T, status int, body string) *AdminClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v4/personal_access_tokens/self" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New(srv.Client(), srv.URL, "glpat-x")
}

func TestInspectToken_ReadsTheIntrospection(t *testing.T) {
	facts, err := gitlabSelf(t, http.StatusOK, `{"scopes":["api","read_user"],"expires_at":"2027-01-15","active":true,"revoked":false}`).InspectToken(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !facts.ScopesReported || len(facts.Scopes) != 2 || facts.Inactive {
		t.Fatalf("facts = %+v", facts)
	}
	if want := time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC); facts.ExpiresAt == nil || !facts.ExpiresAt.Equal(want) {
		t.Fatalf("expiry = %v, want %v", facts.ExpiresAt, want)
	}
}

func TestInspectToken_NullExpiryAndRevoked(t *testing.T) {
	facts, err := gitlabSelf(t, http.StatusOK, `{"scopes":["api"],"expires_at":null,"active":false,"revoked":true}`).InspectToken(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if facts.ExpiresAt != nil || !facts.Inactive {
		t.Fatalf("facts = %+v, want no expiry and inactive", facts)
	}
}

func TestInspectToken_A404IsNotInspectable(t *testing.T) {
	_, err := gitlabSelf(t, http.StatusNotFound, `{"message":"404 Not Found"}`).InspectToken(t.Context())
	if !errors.Is(err, forge.ErrTokenNotInspectable) {
		t.Fatalf("err = %v, want ErrTokenNotInspectable", err)
	}
}
