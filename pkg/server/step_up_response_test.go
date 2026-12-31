package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPlatformStepUpExplainsRequiredProof(t *testing.T) {
	a, _, id := patPods(t, true)
	key, _ := fixtureMint(t, a, id, "", true)
	r := httptest.NewRequest(http.MethodPatch, "/api/admin/users/"+id.UserID, strings.NewReader(`{"is_super_admin":true}`))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.authMiddleware(a.mux).ServeHTTP(w, r)
	var reply struct {
		Code     string `json:"error_code"`
		Category string `json:"category"`
		Need     string `json:"required_proof"`
	}
	if json.Unmarshal(w.Body.Bytes(), &reply) != nil {
		t.Fatal("invalid reply")
	}
	if w.Code != 403 || reply.Code != "step_up_required" {
		t.Fatalf("wrong route response=%d expected code present=%v", w.Code, reply.Code == "step_up_required")
	}
	if reply.Category != "platform" || reply.Need == "" {
		t.Fatalf("response=%d expected code present=%v platform category present=%v proof guidance present=%v", w.Code, reply.Code == "step_up_required", reply.Category == "platform", reply.Need != "")
	}
}
