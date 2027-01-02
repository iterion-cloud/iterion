package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/mail"
)

// captureMailer records sent messages for assertions.
type captureMailer struct {
	mu   sync.Mutex
	sent []mail.Message
}

func (c *captureMailer) Enabled() bool { return true }
func (c *captureMailer) Send(_ context.Context, m mail.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, m)
	return nil
}

func (c *captureMailer) last() (mail.Message, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.sent) == 0 {
		return mail.Message{}, false
	}
	return c.sent[len(c.sent)-1], true
}

func newResetTestService(t *testing.T) (*Service, *captureMailer, identity.Store) {
	t.Helper()
	signer, err := NewJWTSigner("dGVzdC1zZWNyZXQtdGVzdC1zZWNyZXQtdGVzdC1zZWNyZXQ", 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	store := identity.NewMemoryStore()
	mailer := &captureMailer{}
	svc, err := NewService(Config{
		Store:      store,
		Sessions:   NewMemorySessionStore(),
		Signer:     signer,
		SignupMode: SignupOpen,
		RefreshTTL: time.Hour,
		Resets:     NewMemoryPasswordResetStore(),
		Mailer:     mailer,
		PublicURL:  "https://iterion.example.org/",
	})
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := hashForTest("old-password-123")
	if _, err := store.CreateUser(context.Background(), identity.User{
		ID: "u1", Email: "user@example.org", PasswordHash: hash, Status: identity.UserStatusActive,
	}); err != nil {
		t.Fatal(err)
	}
	return svc, mailer, store
}

// extractResetToken pulls the iar_ token out of the captured email.
func extractResetToken(t *testing.T, m mail.Message) string {
	t.Helper()
	i := strings.Index(m.TextBody, ResetTokenPrefix)
	if i < 0 {
		t.Fatalf("no reset token in email body: %q", m.TextBody)
	}
	tok := m.TextBody[i:]
	if j := strings.IndexAny(tok, " \n\r"); j > 0 {
		tok = tok[:j]
	}
	return tok
}

func TestPasswordResetFlow(t *testing.T) {
	svc, mailer, _ := newResetTestService(t)
	ctx := context.Background()

	if err := svc.RequestPasswordReset(ctx, "USER@example.org"); err != nil {
		t.Fatalf("RequestPasswordReset: %v", err)
	}
	msg, ok := mailer.last()
	if !ok {
		t.Fatal("no email sent for a known account")
	}
	if !strings.Contains(msg.TextBody, "https://iterion.example.org/auth/reset?token=") {
		t.Fatalf("reset URL malformed: %q", msg.TextBody)
	}
	token := extractResetToken(t, msg)

	t.Run("weak password rejected", func(t *testing.T) {
		if _, err := svc.ConfirmPasswordReset(ctx, token, "short", "ua", "ip"); err != ErrPasswordWeak {
			t.Fatalf("err = %v, want ErrPasswordWeak", err)
		}
	})

	t.Run("confirm sets password + logs in", func(t *testing.T) {
		res, err := svc.ConfirmPasswordReset(ctx, token, "new-password-456", "ua", "ip")
		if err != nil {
			t.Fatalf("ConfirmPasswordReset: %v", err)
		}
		if res.User.ID != "u1" || res.AccessToken == "" {
			t.Fatalf("login result = %+v", res)
		}
		if _, err := svc.Login(ctx, "user@example.org", "new-password-456", "ua", "ip"); err != nil {
			t.Fatalf("login with new password: %v", err)
		}
		if _, err := svc.Login(ctx, "user@example.org", "old-password-123", "ua", "ip"); err == nil {
			t.Fatal("old password still works")
		}
	})

	t.Run("token is one-shot", func(t *testing.T) {
		if _, err := svc.ConfirmPasswordReset(ctx, token, "another-password-789", "ua", "ip"); err == nil {
			t.Fatal("consumed token redeemed twice")
		}
	})
}

func TestPasswordResetAntiEnumeration(t *testing.T) {
	svc, mailer, _ := newResetTestService(t)
	ctx := context.Background()
	if err := svc.RequestPasswordReset(ctx, "ghost@example.org"); err != nil {
		t.Fatalf("unknown account must return nil, got %v", err)
	}
	if _, ok := mailer.last(); ok {
		t.Fatal("email sent for unknown account")
	}
	// Disabled account: same silence.
	hash, _ := hashForTest("x-password-123")
	_, _ = svc.store.CreateUser(ctx, identity.User{ID: "u2", Email: "off@example.org", PasswordHash: hash, Status: identity.UserStatusDisabled})
	if err := svc.RequestPasswordReset(ctx, "off@example.org"); err != nil {
		t.Fatalf("disabled account must return nil, got %v", err)
	}
	if _, ok := mailer.last(); ok {
		t.Fatal("email sent for disabled account")
	}
	// Erased account: same silence — its marker resolves to the row, and
	// no reset may be minted on it.
	if _, err := svc.EraseUser(ctx, "u1", EraseOptions{}); err != nil {
		t.Fatalf("EraseUser: %v", err)
	}
	if err := svc.RequestPasswordReset(ctx, identity.ErasedEmail("u1")); err != nil {
		t.Fatalf("erased account must return nil, got %v", err)
	}
	if _, ok := mailer.last(); ok {
		t.Fatal("email sent for an erased account")
	}
}

func TestPasswordResetExpiry(t *testing.T) {
	svc, mailer, _ := newResetTestService(t)
	ctx := context.Background()
	base := time.Now()
	svc.now = func() time.Time { return base }
	if err := svc.RequestPasswordReset(ctx, "user@example.org"); err != nil {
		t.Fatal(err)
	}
	msg, _ := mailer.last()
	token := extractResetToken(t, msg)
	svc.now = func() time.Time { return base.Add(ResetTokenTTL + time.Minute) }
	if _, err := svc.ConfirmPasswordReset(ctx, token, "new-password-456", "ua", "ip"); err == nil {
		t.Fatal("expired token redeemed")
	}
}

func TestChangePassword(t *testing.T) {
	svc, _, _ := newResetTestService(t)
	ctx := context.Background()

	t.Run("wrong current rejected", func(t *testing.T) {
		if _, err := svc.ChangePassword(ctx, "u1", "wrong", "new-password-456", "ua", "ip"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("err = %v, want ErrInvalidCredentials", err)
		}
	})

	t.Run("rotation works + revokes sessions", func(t *testing.T) {
		// Open a session that must die on rotation.
		pre, err := svc.Login(ctx, "user@example.org", "old-password-123", "ua", "ip")
		if err != nil {
			t.Fatal(err)
		}
		res, err := svc.ChangePassword(ctx, "u1", "old-password-123", "new-password-456", "ua", "ip")
		if err != nil {
			t.Fatalf("ChangePassword: %v", err)
		}
		if res.AccessToken == "" {
			t.Fatal("no fresh login issued")
		}
		if _, err := svc.Refresh(ctx, pre.RefreshToken, "ua", "ip"); err == nil {
			t.Fatal("pre-rotation refresh token survived")
		}
		if _, err := svc.Login(ctx, "user@example.org", "new-password-456", "ua", "ip"); err != nil {
			t.Fatalf("login with rotated password: %v", err)
		}
	})
}

func TestDeploymentManagedPassword(t *testing.T) {
	ctx := t.Context()
	s, mailer, store := newResetTestService(t)
	u, err := store.GetUser(ctx, "u1")
	checkRecord(t, err)
	s.bootstrapAdminEmail = u.Email
	checkRecord(t, s.RequestPasswordReset(ctx, u.Email))
	msg, ok := mailer.last()
	if !ok {
		t.Fatal("email-only bootstrap lost password recovery")
	}
	link := extractResetToken(t, msg)
	s.bootstrapAdminPassword = initialPassword
	if s.PasswordManaged("other@example.org") {
		t.Fatal("unrelated account managed")
	}
	s.mailer = &captureMailer{}
	checkRecord(t, s.RequestPasswordReset(ctx, "USER@example.org"))
	if _, ok := s.mailer.(*captureMailer).last(); ok {
		t.Error("managed account received reset mail")
	}
	if _, err = s.ConfirmPasswordReset(ctx, link, replacementPassword, "", ""); !errors.Is(err, ErrPasswordManaged) {
		t.Errorf("outstanding link: %v", err)
	}
	if _, err = s.ChangePassword(ctx, u.ID, "old-password-123", replacementPassword, "", ""); !errors.Is(err, ErrPasswordManaged) {
		t.Errorf("self-service change: %v", err)
	}
	if _, err = s.ResetPasswordByAdmin(ctx, u.ID, "unused"); !errors.Is(err, ErrPasswordManaged) {
		t.Errorf("administrator reset: %v", err)
	}
	got, err := store.GetUser(ctx, u.ID)
	checkRecord(t, err)
	if got.PasswordHash != u.PasswordHash || got.Status != u.Status {
		t.Fatal("managed credential changed")
	}
}

func TestDeploymentManagedPasswordRecords(t *testing.T) {
	s, u := passwordFixture(t, false)
	s.bootstrapAdminPassword = initialPassword
	id := signInForAct(t, s, u, initialPassword)
	askReset(t, s, u)
	if _, err := s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "", ""); !errors.Is(err, ErrPasswordManaged) {
		t.Errorf("link: %v", err)
	}
	if _, err := s.ChangePassword(WithIdentity(t.Context(), id), u.ID, initialPassword, replacementPassword, "", ""); !errors.Is(err, ErrPasswordManaged) {
		t.Errorf("change: %v", err)
	}
	if _, err := s.ResetAccount(t.Context(), id, u); !errors.Is(err, ErrPasswordManaged) {
		t.Errorf("admin: %v", err)
	}
	if bootUser(t, s).PasswordHash != u.PasswordHash {
		t.Fatal("managed password changed")
	}
	_, err := s.standing(t.Context(), id)
	checkRecord(t, err)
}

func TestDeploymentManagedPasswordPending(t *testing.T) {
	for _, mode := range []string{"legacy", "records", "armed"} {
		t.Run(mode, func(t *testing.T) {
			var s *Service
			var u identity.User
			password := initialPassword
			if mode == "legacy" {
				service, _, store := newResetTestService(t)
				s = service
				var err error
				u, err = store.GetUser(t.Context(), "u1")
				checkRecord(t, err)
				password = "old-password-123"
				s.bootstrapAdminEmail, s.bootstrapAdminPassword = u.Email, password
			} else {
				s, u = passwordFixture(t, mode == "armed")
			}
			pendingBoot(t, s, u)
			_, err := s.ChangePasswordPending(t.Context(), u.Email, password, replacementPassword, "agent", "")
			if !errors.Is(err, ErrPasswordManaged) {
				t.Fatalf("pending rotation: %v", err)
			}
			got, err := s.store.GetUser(t.Context(), u.ID)
			checkRecord(t, err)
			if got.PasswordHash != u.PasswordHash || got.Status != identity.UserStatusPendingPasswordChange {
				t.Fatal("pending password changed")
			}
		})
	}
}
