package mail

import (
	"strings"
	"testing"
	"time"
)

func TestPolicyWarningMIME(t *testing.T) {
	due := time.UnixMilli(1800000000000)
	const owner, setter = "private-owner", "team:private-setter"
	m := RenderPolicyWarning("owner@example.test", owner, setter, due)
	if m.MessageID == "" || m.MessageID != RenderPolicyWarning(m.To, owner, setter, due.UTC()).MessageID {
		t.Fatal("delivery retries require a stable id")
	}
	for _, different := range []Message{
		RenderPolicyWarning(m.To, owner, setter, due.Add(-time.Millisecond)),
		RenderPolicyWarning(m.To, "another-owner", setter, due),
		RenderPolicyWarning(m.To, owner, "team:another-setter", due),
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
