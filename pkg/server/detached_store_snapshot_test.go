package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/pat"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// markUsedSignal is a PAT store that reports each MarkUsed it receives.
type markUsedSignal struct {
	pat.Store
	called chan string
}

func (m *markUsedSignal) MarkUsed(ctx context.Context, id string, at time.Time) error {
	m.called <- id
	return m.Store.MarkUsed(ctx, id, at)
}

// TestPATMarkUsedGoesToTheStoreThatAuthenticated (#3897): the detached
// last_used_at write goes to the store that authenticated the token, read
// once by the request. The server's field is swapped right after the
// response, without waiting for the detached write — what
// TestInvitations_TokensTurnedOffAfterTheMintEndWhatTheySent does. A write
// that read the field again from its goroutine races that swap (the race
// detector reports it), or reads the new value and never reaches the store.
func TestPATMarkUsedGoesToTheStoreThatAuthenticated(t *testing.T) {
	f, patToken := invitationMailFixture(t, &recordingMailer{})
	sig := &markUsedSignal{Store: f.s.pats, called: make(chan string, 4)}
	f.s.pats = sig
	code, _, body := f.call(t, http.MethodGet, "/api/teams/ta/invitations", patToken, "")
	if code != http.StatusOK {
		t.Fatalf("a PAT-authenticated read: %d %s", code, body)
	}
	f.s.pats = nil
	select {
	case <-sig.called:
	case <-time.After(10 * time.Second):
		t.Fatal("the detached last_used_at write never reached the store that authenticated the token")
	}
}

// Hold the write until the request has returned and the store has changed.
// This exercises the default ledger even when the worker runs immediately.
type pendingUse chan func(secrets.UseRecorder)

func (p pendingUse) RecordUse(ctx context.Context, use secrets.CredentialUse) {
	p <- func(r secrets.UseRecorder) { r.RecordUse(ctx, use) }
}

type webhookMarks struct {
	webhooks.ConfigStore
	id string
}

func (m *webhookMarks) MarkUsed(_ context.Context, id string, _ time.Time) error {
	m.id = id
	return nil
}

func TestWebhookMarkUsedGoesToTheRequestStore(t *testing.T) {
	s := &Server{}
	ledger := s.credentialUses()
	writes := make(pendingUse, 1)
	s.credUses = writes
	original := &webhookMarks{}
	s.webhookConfigs = original
	s.markWebhookUsed(webhooks.Config{ID: "hook", TenantID: "team"})
	s.webhookConfigs = nil
	select {
	case write := <-writes:
		write(ledger)
	case <-time.After(10 * time.Second):
		t.Fatal("the webhook use was never recorded")
	}
	if original.id != "hook" {
		t.Fatalf("the request store marked %q, want hook", original.id)
	}
}
