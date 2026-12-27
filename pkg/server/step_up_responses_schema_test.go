package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func componentSchema(t *testing.T, doc map[string]any, name string) map[string]any {
	t.Helper()
	comps, ok := doc["components"].(map[string]any)
	if !ok {
		t.Fatalf("openapi has no components")
	}
	schemas, _ := comps["schemas"].(map[string]any)
	schema, ok := schemas[name].(map[string]any)
	if !ok {
		t.Fatalf("components.schemas has no %s", name)
	}
	return schema
}

func componentRequired(t *testing.T, schema map[string]any) []string {
	t.Helper()
	switch req := schema["required"].(type) {
	case []string:
		return req
	case []any:
		out := make([]string, 0, len(req))
		for _, v := range req {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	t.Fatalf("schema has no required list: %T", schema["required"])
	return nil
}

// A non-interactive refusal (here a personal access token refused for a
// platform change) issues no challenge and cannot name the resolved scope,
// minimum or proof kind. The declared stepUpResponse schema requires only
// what that refusal truly carries.
func TestStepUpFallbackMatchesDeclaredSchema(t *testing.T) {
	a, _, id := patPods(t, true)
	key, _ := fixtureMint(t, a, id, "", true)
	r := httptest.NewRequest(http.MethodPatch, "/api/admin/users/"+id.UserID, strings.NewReader(`{"is_super_admin":true}`))
	r.Header.Set("Authorization", "Bearer "+key)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.authMiddleware(a.mux).ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid reply: %v", err)
	}
	if body["error_code"] != "step_up_required" {
		t.Fatalf("error_code = %v, want step_up_required", body["error_code"])
	}
	doc := newCloudWalkServer(t).buildOpenAPI()
	for _, field := range componentRequired(t, componentSchema(t, doc, "stepUpResponse")) {
		if _, ok := body[field]; !ok {
			t.Errorf("403 step_up_required is missing schema-required field %q", field)
		}
	}
	for _, optional := range []string{"scope", "minimum", "proof_kind"} {
		if _, ok := body[optional]; ok {
			t.Errorf("a challenge-less fallback unexpectedly carries %q", optional)
		}
	}
}

// verifyFactorRequest is shared by both verify endpoints: ticket, method and
// factor_id identify the answer, code answers a non-link method only, and
// next is optional.
func TestVerifyFactorRequestSchemaMatchesLinkAnswer(t *testing.T) {
	doc := newCloudWalkServer(t).buildOpenAPI()
	required := componentRequired(t, componentSchema(t, doc, "verifyFactorRequest"))
	for _, want := range []string{"ticket", "factor_id", "method"} {
		if !slices.Contains(required, want) {
			t.Errorf("verifyFactorRequest does not require %q: %v", want, required)
		}
	}
	for _, optional := range []string{"code", "next"} {
		if slices.Contains(required, optional) {
			t.Errorf("verifyFactorRequest requires %q although the wire omits it: %v", optional, required)
		}
	}
}

// answersNoStepUp lists the non-public writes that belong to a step-up
// ceremony: the gate asks them no fresh proof (admission category empty)
// and their 403 is never step_up_required.
var answersNoStepUp = map[string]bool{
	"POST /api/me/mfa/step-up/email-otp": true,
}

// Every non-public write route that declares a 403 names the step-up refusal
// and points at the stepUpResponse shape: a gated write's 403 may be that
// refusal, not only an authentication or permission error.
func TestGatedWriteForbiddenNamesStepUpResponse(t *testing.T) {
	s := newCloudWalkServer(t)
	doc := s.buildOpenAPI()
	paths := doc["paths"].(map[string]any)
	checked := 0
	for _, rt := range s.mux.Routes() {
		if !strings.HasPrefix(rt.Pattern, "/api/") {
			continue
		}
		p := s.mux.policies[rt.Method+" "+rt.Pattern]
		// authMiddleware hands Agora's routes to requireAgoraDevice before
		// the gate: a device has no session, and is asked no proof.
		if !p.write || p.public || isAgoraPath(rt.Pattern) || answersNoStepUp[rt.Method+" "+rt.Pattern] {
			continue
		}
		item, _ := paths[toOpenAPIPath(rt.Pattern)].(map[string]any)
		op, _ := item[strings.ToLower(rt.Method)].(map[string]any)
		resp, _ := op["responses"].(map[string]any)
		forbidden, ok := resp["403"].(map[string]any)
		if !ok {
			continue
		}
		checked++
		description, _ := forbidden["description"].(string)
		if !strings.Contains(description, "step_up_required") || !strings.Contains(description, "stepUpResponse") {
			t.Errorf("%s %s: 403 description does not name step_up_required and the stepUpResponse shape: %q", rt.Method, rt.Pattern, description)
		}
	}
	if checked == 0 {
		t.Fatal("no non-public write 403 route was checked")
	}
	for key := range answersNoStepUp {
		if p, ok := s.mux.policies[key]; !ok || !p.write || p.public || p.category != "" {
			t.Errorf("%s is exempt as a step-up ceremony write, but its admission policy is %+v", key, p)
		}
	}
	stepUp := paths["/api/me/mfa/step-up/verify"].(map[string]any)["post"].(map[string]any)
	verify403 := stepUp["responses"].(map[string]any)["403"].(map[string]any)
	if text, _ := verify403["description"].(string); !strings.Contains(text, "step_up_required") {
		t.Errorf("step-up verify 403 description does not name step_up_required: %q", text)
	}
}
