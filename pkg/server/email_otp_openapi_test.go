package server

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The published spec documents what the email OTP routes answer: the 202
// body, every refusal status the route tests observe with the error code
// it carries, and the last recovery code's 409 on both verify routes.
func TestEmailOTPRoutesPublished(t *testing.T) {
	doc := newCloudWalkServer(t).buildOpenAPI()
	paths := doc["paths"].(map[string]any)
	op := func(path string) map[string]any {
		t.Helper()
		item, _ := paths[path].(map[string]any)
		post, ok := item["post"].(map[string]any)
		if !ok {
			t.Fatalf("the spec does not publish POST %s", path)
		}
		return post
	}
	described := func(path string, status int, codes ...string) {
		t.Helper()
		resp, _ := op(path)["responses"].(map[string]any)
		entry, ok := resp[strconv.Itoa(status)].(map[string]any)
		if !ok {
			t.Errorf("POST %s does not document %d", path, status)
			return
		}
		text, _ := entry["description"].(string)
		for _, code := range codes {
			if !strings.Contains(text, code) {
				t.Errorf("POST %s %d does not name %s: %q", path, status, code, text)
			}
		}
	}
	ref := func(schema any) string {
		m, _ := schema.(map[string]any)
		s, _ := m["$ref"].(string)
		return s
	}
	for _, path := range []string{emailOTPSend, emailOTPStepSend} {
		post := op(path)
		body := post["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"]
		if got := ref(body); got != "#/components/schemas/emailOTPRequest" {
			t.Errorf("POST %s request schema %q", path, got)
		}
		accepted, ok := post["responses"].(map[string]any)["202"].(map[string]any)
		if !ok {
			t.Fatalf("POST %s does not document 202", path)
		}
		if got := ref(accepted["content"].(map[string]any)["application/json"].(map[string]any)["schema"]); got != "#/components/schemas/EmailOTPSent" {
			t.Errorf("POST %s 202 schema %q", path, got)
		}
		described(path, 400)
		described(path, 403, "email_otp_not_offered")
		described(path, 410, "mfa_challenge_gone")
		described(path, 429, "email_otp_throttled", "Retry-After", "email_otp_sends_exhausted")
		described(path, 503, "email_otp_unavailable")
	}
	described(emailOTPStepSend, 401)
	sent := componentSchema(t, doc, "EmailOTPSent")
	if required := componentRequired(t, sent); !slices.Equal(required, []string{"expires_at"}) {
		t.Errorf("EmailOTPSent requires %v, want only expires_at (resend_after is absent after the last code)", required)
	}
	for _, path := range []string{"/api/auth/mfa/verify", "/api/me/mfa/step-up/verify"} {
		described(path, 409, "mfa_last_code_cannot_continue", "mfa_ambiguous_code")
	}
}
