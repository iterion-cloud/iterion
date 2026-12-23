package mail

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// A mailed one-time code is confidential: the log fallback writes who and
// what, never the body, so no digit of the code reaches a log. Other
// messages keep the fallback's body for local development.
func TestLogMailerWithholdsAConfidentialBody(t *testing.T) {
	var buf bytes.Buffer
	l := &LogMailer{Logger: iterlog.New(iterlog.LevelDebug, &buf)}
	msg := RenderEmailOTP("user@example.org", EmailOTPData{Code: "48151623", ExpiresAt: time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC), Key: "flow/1"})
	if !msg.Confidential || !strings.Contains(msg.TextBody, "48151623") || !strings.Contains(msg.HTMLBody, "48151623") {
		t.Fatal("fixture: the code mail is not confidential or carries no code")
	}
	if err := l.Send(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	logged := buf.String()
	if !strings.Contains(logged, "user@example.org") || !strings.Contains(logged, "body withheld") {
		t.Fatalf("the fallback did not log the withheld send: %q", logged)
	}
	if regexp.MustCompile(`[0-9]{4,}`).MatchString(strings.ReplaceAll(logged, "2026", "")) || strings.Contains(logged, "4815") {
		t.Fatalf("the log carries code digits: %q", logged)
	}

	buf.Reset()
	if err := l.Send(t.Context(), RenderFactorChanged("user@example.org")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "two-factor sign-in settings") {
		t.Fatalf("a non-confidential body was withheld: %q", buf.String())
	}
}

// The code mail's id is derived from its send key, so a retry of the same
// send carries the same id; it never carries the code.
func TestRenderEmailOTPMessageID(t *testing.T) {
	a := RenderEmailOTP("u@example.org", EmailOTPData{Code: "12345678", Key: "flow/1"})
	b := RenderEmailOTP("u@example.org", EmailOTPData{Code: "87654321", Key: "flow/1"})
	c := RenderEmailOTP("u@example.org", EmailOTPData{Code: "12345678", Key: "flow/2"})
	if a.MessageID == "" || a.MessageID != b.MessageID || a.MessageID == c.MessageID || strings.Contains(a.MessageID, "12345678") {
		t.Fatalf("message ids: %q %q %q", a.MessageID, b.MessageID, c.MessageID)
	}
	if !strings.HasSuffix(a.MessageID, "@iterion.invalid") || len(a.MessageID) != len("email-otp-")+96+len("@iterion.invalid") {
		t.Fatalf("unexpected message id shape: %q", a.MessageID)
	}
}
