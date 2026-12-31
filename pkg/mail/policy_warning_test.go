package mail

import (
	"strings"
	"testing"
	"time"
)

func TestPolicyWarningMIME(t *testing.T) {
	due := time.UnixMilli(1800000000000)
	const owner, setter = "private-owner", "team:private-setter"
	m := RenderPolicyWarning("owner@example.test", PolicyWarningData{User: owner, Scope: setter, Due: due, Tokens: true})
	if m.MessageID == "" || m.MessageID != RenderPolicyWarning(m.To, PolicyWarningData{User: owner, Scope: setter, Due: due.UTC(), Tokens: true}).MessageID {
		t.Fatal("delivery retries require a stable id")
	}
	for _, different := range []Message{
		RenderPolicyWarning(m.To, PolicyWarningData{User: owner, Scope: setter, Due: due.Add(-time.Millisecond), Tokens: true}),
		RenderPolicyWarning(m.To, PolicyWarningData{User: "another-owner", Scope: setter, Due: due, Tokens: true}),
		RenderPolicyWarning(m.To, PolicyWarningData{User: owner, Scope: "team:another-setter", Due: due, Tokens: true}),
	} {
		if m.MessageID == different.MessageID {
			t.Fatal("delivery id shared by distinct notices")
		}
	}
	raw := string(buildMIME("no-reply@example.test", m))
	if strings.Count(raw, "\r\nMessage-ID: <"+m.MessageID+">\r\n") != 1 || strings.Contains(raw, owner) || strings.Contains(raw, setter) {
		t.Fatal("wire message missed the delivery id or disclosed private data")
	}
	m.MessageID += "\r\nBcc: other@example.test"
	if strings.Contains(string(buildMIME("no-reply@example.test", m)), "\r\nBcc:") {
		t.Fatal("delivery id escaped into a header")
	}
	if strings.Contains(string(buildMIME("no-reply@example.test", Message{To: m.To})), "\r\nMessage-ID:") {
		t.Fatal("unrelated message acquired an empty delivery id")
	}
}
