package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
)

type retryPoolStore struct {
	platformcfg.Store[platformcfg.RunnerPools]
	failure error
}

// Put holds a conflict until the act's deadline: the act's retries then end in
// this write, never in the receipt lookup of a further attempt, whose outcome
// is unknown rather than a conflict.
func (s retryPoolStore) Put(ctx context.Context, _ platformcfg.RunnerPools) error {
	if errors.Is(s.failure, auth.ErrCredentialConflict) {
		<-ctx.Done()
	}
	return s.failure
}

func TestRunnerPoolActResponses(t *testing.T) {
	s, _, admin, _ := platformReplicas(t)
	s.runnerPoolsStore = platformcfg.NewMemoryStore[platformcfg.RunnerPools]()
	ctx := auth.WithIdentity(t.Context(), admin)
	call := func(label, body, id string, status int, code string) string {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, http.MethodPut, "/api/admin/runner-pools", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if id != "" {
			r.Header.Set("Idempotency-Key", id)
		}
		w := httptest.NewRecorder()
		r, finish, ok := s.prepareRequest(w, r)
		if !ok {
			t.Fatal("request preparation failed")
		}
		defer finish()
		s.handleAdminPutRunnerPools(w, r)
		var got struct {
			ID    string `json:"act_id"`
			Done  bool   `json:"done"`
			Code  string `json:"error_code"`
			Pools []any  `json:"pools"`
		}
		if json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Fatal("missing response")
		}
		if got.Code != code || w.Code != status {
			t.Errorf("%s status=%d want %d code matches=%t", label, w.Code, status, got.Code == code)
		}
		if got.ID == "" || got.ID != w.Header().Get("Idempotency-Key") {
			t.Errorf("%s HTTP %d missing JSON act_id", label, w.Code)
		}
		if label == "first" && len(got.Pools) != 1 || label == "replay" && !got.Done {
			t.Errorf("%s unexpected success shape", label)
		}
		return w.Header().Get("Idempotency-Key")
	}
	const body = `{"pools":[{"name":"alpha"}]}`
	id := call("first", body, "", 200, "")
	call("replay", body, id, 200, "")
	call("different", `{"pools":[{"name":"beta"}]}`, id, 422, "idempotency_key_mismatch")
	s.runnerPoolsStore = retryPoolStore{failure: auth.ErrCredentialConflict}
	call("conflict", body, "", 409, "credential_change_busy")
	s.runnerPoolsStore = retryPoolStore{failure: auth.ErrCredentialNotDurable}
	call("unknown", body, "", 503, "credential_not_durable")
}
