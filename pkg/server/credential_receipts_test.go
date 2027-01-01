package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
)

func TestPATAndAccountActReceipts(t *testing.T) {
	s, _, identity := patPods(t, true)
	s.registerPATRoutes()
	ctx := t.Context()
	login, err := s.authSvc.Login(ctx, fixtureEmail, fixturePassword, "ua", "ip")
	if err != nil {
		t.Fatal("fixture login failed")
	}
	type response struct {
		Act string `json:"act_id"`
		ID  string `json:"id"`
		PAT struct {
			ID string `json:"id"`
		} `json:"pat"`
		Done bool   `json:"done"`
		Code string `json:"error_code"`
	}
	call := func(label, method, path, body, id string, status int) (response, string) {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if id != "" {
			r.Header.Set("Idempotency-Key", id)
		}
		r.Header.Set("Authorization", "Bearer "+login.AccessToken)
		w := httptest.NewRecorder()
		s.authMiddleware(s.mux).ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s HTTP %d want %d", label, w.Code, status)
		}
		var out response
		if json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatal("missing JSON")
		}
		header := w.Header().Get("Idempotency-Key")
		if len(header) != 32 || (id != "" && header != id) {
			t.Fatalf("%s missing or changed header", label)
		}
		if header != out.Act {
			t.Errorf("%s HTTP %d, act_id missing=%t, header length %d", label, w.Code, out.Act == "", len(header))
		}
		return out, header
	}
	create, first := call("mint", "POST", "/api/me/tokens", `{"name":"agent"}`, "", http.StatusCreated)
	if create.PAT.ID == "" {
		t.Fatal("missing PAT id")
	}
	replay, _ := call("replay", "POST", "/api/me/tokens", `{"name":"agent"}`, first, http.StatusOK)
	if !replay.Done || replay.PAT.ID != "" {
		t.Error("wrong replay")
	}
	base := "/api/me/tokens/" + create.PAT.ID
	disable, did := call("disable", "POST", base+"/disable", "", "", http.StatusOK)
	again, _ := call("repeat disable", "POST", base+"/disable", "", did, http.StatusOK)
	if again.ID != create.PAT.ID {
		t.Error("wrong repeated disable")
	}
	enable, eid := call("enable", "POST", base+"/enable", "", "", http.StatusOK)
	if disable.ID != create.PAT.ID || enable.ID != create.PAT.ID {
		t.Error("mismatched PAT id")
	}
	enabled, _ := call("repeat enable", "POST", base+"/enable", "", eid, http.StatusOK)
	if !enabled.Done || enabled.ID != "" {
		t.Error("wrong enable receipt")
	}
	regen, second := call("regenerate", "POST", base+"/regenerate", "", "", http.StatusCreated)
	if regen.PAT.ID == "" || regen.PAT.ID == create.PAT.ID {
		t.Error("wrong regenerated id")
	}
	repeat, _ := call("repeat regeneration", "POST", base+"/regenerate", "", second, http.StatusOK)
	if !repeat.Done || repeat.PAT.ID != "" {
		t.Error("wrong replay")
	}
	refused, _ := call("revoked", "POST", base+"/regenerate", "", "", http.StatusConflict)
	if refused.Code != "pat_revoked" {
		t.Error("wrong refusal")
	}
	update, adminID := call("admin-patch", "PATCH", "/api/admin/users/"+identity.UserID, `{"name":"Renamed"}`, "", http.StatusOK)
	if update.ID != identity.UserID {
		t.Error("wrong account")
	}
	updated, _ := call("repeat admin patch", "PATCH", "/api/admin/users/"+identity.UserID, `{"name":"Renamed"}`, adminID, http.StatusOK)
	if !updated.Done || updated.ID != "" {
		t.Error("wrong account receipt")
	}
}

func TestCredentialRetryAndProofMetadata(t *testing.T) {
	a, _, _ := patPods(t, true)
	for _, tc := range []struct {
		path     string
		cause    error
		status   int
		expected string
		age      int
	}{
		{"/api/me/password", auth.ErrPasswordHashingBusy, 503, "password_hashing_busy", 0},
		{"/api/me/password", auth.ErrCredentialConflict, 409, "credential_change_busy", 0},
		{"/api/me/password", auth.ErrCredentialNotDurable, 503, "credential_not_durable", 0},
		{"/api/me/mfa/totp/begin", auth.ErrStepUp, 403, "step_up_required", 900},
		{"/api/admin/users/user-id/sessions/revoke-all", auth.ErrStepUp, 403, "step_up_required", 600},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(t.Context(), "POST", tc.path, nil)
		r, done, ok := a.prepareRequest(w, r)
		if !ok {
			t.Fatal("preparation failed")
		}
		defer done()
		a.authError(w, r, tc.cause)
		var out struct {
			Act   string `json:"act_id"`
			Code  string `json:"error_code"`
			Age   int    `json:"maximum_age_seconds"`
			Proof string `json:"required_proof"`
		}
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || w.Code != tc.status || out.Code != tc.expected {
			t.Errorf("%s wrong status or code", tc.expected)
			continue
		}
		if out.Act == "" || out.Act != w.Header().Get("Idempotency-Key") {
			t.Errorf("%s has no JSON act reference matching the header", tc.expected)
		}
		if tc.age != out.Age || tc.age > 0 && out.Proof == "" {
			t.Errorf("%s wrong proof metadata", tc.path)
		}
		if tc.expected == "password_hashing_busy" && w.Header().Get("Retry-After") == "" {
			t.Error("missing retry after")
		}
	}
}

func TestCredentialFailureUsesPublishedActID(t *testing.T) {
	for _, tc := range []struct {
		label, code, id string
		status          int
		keep            bool
	}{
		{"durability", "credential_not_durable", strings.Repeat("a", 32), 503, true},
		{"busy", "password_hashing_busy", strings.Repeat("b", 32), 503, true},
		{"unknown", "other", strings.Repeat("a", 32), 503, false},
		{"other-error", "credential_not_durable", strings.Repeat("a", 32), 500, false},
		{"absent", "credential_not_durable", "", 503, false},
		{"invalid", "credential_not_durable", strings.Repeat("z", 32), 503, false},
		{"short", "credential_not_durable", "aaaa", 503, false},
	} {
		w := httptest.NewRecorder()
		if tc.id != "" {
			w.Header().Set("Idempotency-Key", tc.id)
		}
		writeJSONStatus(w, tc.status, map[string]any{"error": "fixture", "error_code": tc.code, "act_id": strings.Repeat("c", 32), "nested": true})
		var out map[string]any
		if json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatal("missing JSON")
		}
		if out["error"] != identityUnavailable || out["error_code"] != tc.code || out["nested"] != nil || w.Header().Get("X-Request-ID") == "" || out["request_id"] != w.Header().Get("X-Request-ID") {
			t.Fatal("unexpected public error")
		}
		if tc.keep && out["act_id"] != tc.id || !tc.keep && out["act_id"] != nil {
			t.Errorf("%s unexpected public act id", tc.label)
		}
	}
}

func TestPATAndAccountActSchema(t *testing.T) {
	spec, err := BuildOpenAPISpec()
	if err != nil {
		t.Fatal("no schema")
	}
	paths := spec["paths"].(map[string]any)
	for _, tc := range []struct {
		path, method, status, name string
		receipt                    bool
	}{
		{"/api/me/tokens", "post", "201", "patCreatedView", true},
		{"/api/me/gateway-provision-tokens", "post", "201", "patCreatedView", true},
		{"/api/me/tokens/{token_id}/enable", "post", "200", "patStateView", true},
		{"/api/me/tokens/{token_id}/disable", "post", "200", "patStateView", false},
		{"/api/me/tokens/{token_id}/regenerate", "post", "201", "patRegeneratedView", true},
		{"/api/admin/users/{id}", "patch", "200", "adminUpdatedUserView", true},
	} {
		op := paths[tc.path].(map[string]any)[tc.method].(map[string]any)
		m := op["responses"].(map[string]any)
		if m[tc.status] == nil {
			t.Errorf("%s missing success %s", tc.path, tc.status)
		}
		if m["200"] == nil || m["422"] == nil || m["503"] == nil {
			t.Errorf("%s missing retry statuses", tc.path)
		}
		params, _ := json.Marshal(op["parameters"])
		if !strings.Contains(string(params), "Idempotency-Key") {
			t.Errorf("%s missing idempotency header", tc.path)
		}
		if strings.HasSuffix(tc.path, "/regenerate") {
			msg, _ := json.Marshal(m["409"])
			if !strings.Contains(string(msg), "pat_disabled") {
				t.Error("missing pat_disabled guidance")
			}
		}
		receipt, _ := json.Marshal(m["200"])
		if strings.Contains(string(receipt), "ActReceipt") != tc.receipt {
			t.Errorf("%s wrong replay schema", tc.path)
		}
		success, _ := json.Marshal(m[tc.status])
		if !strings.Contains(string(success), tc.name) {
			t.Errorf("%s wrong result schema", tc.path)
		}
		if tc.status == "201" && (strings.Contains(string(receipt), tc.name) || strings.Contains(string(success), "ActReceipt")) {
			t.Errorf("%s mixed delivery and receipt", tc.path)
		}
		schemas := spec["components"].(map[string]any)["schemas"].(map[string]any)
		view, ok := schemas[tc.name].(map[string]any)
		if !ok {
			t.Errorf("%s missing response type", tc.path)
			continue
		}
		fields := view["properties"].(map[string]any)
		if fields["act_id"] == nil {
			t.Errorf("%s missing act_id field", tc.path)
		}
		if tc.status == "200" && fields["id"] == nil {
			t.Errorf("%s missing original id field", tc.path)
		}
	}
}
