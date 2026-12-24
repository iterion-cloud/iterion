package mail

import (
	"context"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// LogMailer is the no-SMTP fallback: the email is written to the
// logger (token links included) so local-dev flows stay testable.
// Enabled() is false — the SPA hides email-dependent entry points. A
// confidential message's body is withheld: a one-time code never reaches
// a log.
type LogMailer struct{ Logger *iterlog.Logger }

func (l *LogMailer) Enabled() bool { return false }

func (l *LogMailer) Send(_ context.Context, m Message) error {
	if l.Logger == nil {
		return nil
	}
	if m.Confidential {
		l.Logger.Info("mail (log fallback): to=%s subject=%q\n[body withheld: confidential]", m.To, m.Subject)
		return nil
	}
	l.Logger.Info("mail (log fallback): to=%s subject=%q\n%s", m.To, m.Subject, m.TextBody)
	return nil
}
