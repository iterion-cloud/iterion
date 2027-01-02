package auth

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

const initialPassword = "synthetic-start-123"
const replacementPassword = "synthetic-next-456"

func passwordFixture(t *testing.T, armed bool) (*Service, identity.User) {
	t.Helper()
	s := bootService(t, initialPassword, armed)
	boot(t, s)
	u := bootUser(t, s)
	s.resets = NewMemoryPasswordResetStore()
	s.emailChanges = NewMemoryEmailChangeStore()
	return s, u
}

// unmanagedPasswordFixture provisions the credential, then withdraws the
// declaration so online changes are legitimate until the next declaration.
func unmanagedPasswordFixture(t *testing.T, armed bool) (*Service, identity.User) {
	t.Helper()
	s, u := passwordFixture(t, armed)
	s.bootstrapAdminPassword = ""
	return s, u
}

func signInForAct(t *testing.T, s *Service, u identity.User, pw string) Identity {
	t.Helper()
	res, err := s.Login(t.Context(), u.Email, pw, "agent", "")
	checkRecord(t, err)
	id, err := s.signer.Verify(res.AccessToken)
	checkRecord(t, err)
	return id
}

func askReset(t *testing.T, s *Service, u identity.User) {
	t.Helper()
	checkRecord(t, s.resets.Create(t.Context(), PasswordReset{ID: "request", UserID: u.ID, Email: u.Email, CreatedAt: s.now(), ExpiresAt: s.now().Add(time.Hour), TokenHash: HashRefreshToken("synthetic")}))
}

func expectEnded(t *testing.T, s *Service, id Identity) {
	t.Helper()
	if _, err := s.standing(t.Context(), id); !errors.Is(err, ErrSessionRevoked) {
		t.Fatalf("old session still standing: %v", err)
	}
}

func pendingBoot(t *testing.T, s *Service, u identity.User) {
	t.Helper()
	pending := identity.UserStatusPendingPasswordChange
	_, err := s.store.PatchUser(t.Context(), u.ID, identity.UserPatch{Status: &pending})
	checkRecord(t, err)
}

type failActAfterWrite struct{ credentialtx.Runner }

var errAbortAct = errors.New("injected abort after staged write")

func (r failActAfterWrite) Run(ctx context.Context, fn func(context.Context) error) error {
	return r.Runner.Run(ctx, func(tx context.Context) error {
		if err := fn(tx); err != nil {
			return err
		}
		return errAbortAct
	})
}

type movePasswordBeforeCommit struct {
	credentialtx.Runner
	service     *Service
	user        identity.User
	replacement string
	moved       bool
}

func (r *movePasswordBeforeCommit) Run(ctx context.Context, fn func(context.Context) error) error {
	if !r.moved {
		p := r.user.Provenance.Clone()
		if !p.RebindPassword(r.user.PasswordHash, r.replacement) {
			return errors.New("test setup could not rebind hash")
		}
		_, err := r.service.store.PatchUser(ctx, r.user.ID, identity.UserPatch{IfPasswordHash: &r.user.PasswordHash, PasswordHash: &r.replacement, Provenance: p, IfProvenance: &r.user.Provenance})
		if err != nil {
			return err
		}
		r.moved = true
	}
	return r.Runner.Run(ctx, fn)
}

func passwordWitnesses(t *testing.T) {
	t.Run("W1506/Atomic", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, false)
		actor := signInForAct(t, s, u, initialPassword)
		u = bootUser(t, s)
		rehashed, err := s.passwords.Hash(t.Context(), u.ID, initialPassword)
		checkRecord(t, err)
		r := &movePasswordBeforeCommit{Runner: s.records.acts.runner, service: s, user: u, replacement: rehashed}
		s.records.acts.runner = r
		_, err = s.ChangePassword(WithIdentity(t.Context(), actor), u.ID, initialPassword, replacementPassword, "agent", "")
		if !r.moved || !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("stale change committed after rehash: %v", err)
		}
		_, err = s.standing(t.Context(), actor)
		checkRecord(t, err)
		current := bootUser(t, s)
		if current.PasswordHash != rehashed || current.CredentialVersion != u.CredentialVersion {
			t.Fatal("stale change overwrote login rewrite")
		}
		signInForAct(t, s, current, initialPassword)
	})
	for _, name := range []string{"W1000", "W1305", "W1306"} {
		t.Run(name+"/Admin", func(t *testing.T) {
			s, u := unmanagedPasswordFixture(t, false)
			s.bootstrapAdminPassword = replacementPassword
			boot(t, s)
			s.bootstrapAdminPassword = ""
			installBootPassword(t, s, initialPassword, false)
			before := signInForAct(t, s, u, initialPassword)
			armBoot(t, s)
			if !bootUser(t, s).Provenance.Password.Designated {
				t.Fatal("blind marking did not designate")
			}
			switch name {
			case "W1000":
				res, err := s.ChangePassword(WithIdentity(t.Context(), before), u.ID, initialPassword, "third-password", "agent", "")
				checkRecord(t, err)
				if !res.Restricted || bootUser(t, s).Provenance.Password.Designated {
					t.Fatal("designation passed through replaced re-proof")
				}
			case "W1305":
				res, err := s.Login(t.Context(), u.Email, initialPassword, "agent", "")
				checkRecord(t, err)
				if !res.Restricted {
					t.Fatal("replaced declaration admitted at sign-in")
				}
			case "W1306":
				if _, err := s.BeginTOTP(t.Context(), before, mfa.TransportPQ); err == nil {
					t.Fatal("replaced proof authorized enrollment")
				}
			}
		})
	}
	t.Run("W1902/Atomic", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, false)
		id := signInForAct(t, s, u, initialPassword)
		askReset(t, s, u)
		result, err := s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "agent", "")
		checkRecord(t, err)
		expectEnded(t, s, id)
		if result.AccessToken == "" || result.Restricted || len(bootUser(t, s).Provenance.Password.Anchors) > 0 {
			t.Fatal("unprotected reset issued wrong session")
		}
	})
	t.Run("W1903/Atomic", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, true)
		askReset(t, s, u)
		before := s.records.acts.runner
		s.records.acts.runner = failActAfterWrite{before}
		_, err := s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "agent", "")
		if !errors.Is(err, errAbortAct) {
			t.Fatal("expected aborted reset")
		}
		s.records.acts.runner = before
		link, err := s.resets.GetByTokenHash(t.Context(), HashRefreshToken("synthetic"))
		checkRecord(t, err)
		if link.ConsumedAt != nil || bootUser(t, s).PasswordHash != u.PasswordHash {
			t.Fatal("failed act spent a reset or changed password")
		}
		res, err := s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "agent", "")
		checkRecord(t, err)
		if !res.Restricted || !bootUser(t, s).Provenance.Password.Anchors.Contains(mfa.Mail) {
			t.Fatal("marked account reset was untainted")
		}
		if _, err = s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "agent", ""); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatal("spent link accepted")
		}
	})
	t.Run("W1906/Atomic", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, false)
		actor := signInForAct(t, s, u, initialPassword)
		thief := signInForAct(t, s, u, initialPassword)
		res, err := s.ChangePassword(WithIdentity(t.Context(), actor), u.ID, initialPassword, replacementPassword, "agent", "")
		checkRecord(t, err)
		expectEnded(t, s, actor)
		expectEnded(t, s, thief)
		next, err := s.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		if _, err = s.standing(t.Context(), next); err != nil || next.SessionGeneration != actor.SessionGeneration+1 {
			t.Fatal("replacement session not live")
		}
	})
	t.Run("W1908/Atomic", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, false)
		id := signInForAct(t, s, u, initialPassword)
		s.bootstrapAdminPassword = replacementPassword
		if !boot(t, s).Rotated || bootUser(t, s).TokenRevocationFloor <= u.TokenRevocationFloor {
			t.Fatal("no revocation on dormant rotation")
		}
		expectEnded(t, s, id)
	})
	t.Run("W1909/Atomic", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, false)
		id := signInForAct(t, s, u, initialPassword)
		pendingBoot(t, s, u)
		_, err := s.ChangePasswordPending(t.Context(), u.Email, initialPassword, replacementPassword, "agent", "")
		checkRecord(t, err)
		expectEnded(t, s, id)
	})
	t.Run("W1700/Gate", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, false)
		id := signInForAct(t, s, u, initialPassword)
		old, _, err := s.sessions.LiveLineageSession(t.Context(), u.ID, id.SessionLineage)
		checkRecord(t, err)
		if _, err = s.ChangePassword(t.Context(), u.ID, initialPassword, replacementPassword, "agent", ""); !errors.Is(err, ErrNotDerivable) {
			t.Fatal("no actor accepted")
		}
		res, err := s.ChangePassword(WithIdentity(t.Context(), id), u.ID, initialPassword, replacementPassword, "agent", "")
		checkRecord(t, err)
		expectEnded(t, s, id)
		next, err := s.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		row, ok, err := s.sessions.LiveLineageSession(t.Context(), u.ID, next.SessionLineage)
		if err != nil || !ok || !reflect.DeepEqual(old.Assurance, row.Assurance) {
			t.Fatal("password change manufactured assurance")
		}
	})
	t.Run("W2005/Atomic", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, false)
		id := signInForAct(t, s, u, initialPassword)
		link := identity.OIDCLink{UserID: u.ID, Provider: "github", ProviderUserID: "subject", SessionLineage: id.SessionLineage, CreatedAt: s.now()}
		checkRecord(t, s.store.UpsertOIDCLink(t.Context(), link))
		res, err := s.ChangePassword(WithIdentity(t.Context(), id), u.ID, initialPassword, replacementPassword, "agent", "")
		checkRecord(t, err)
		next, err := s.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		updated, err := s.store.GetOIDCLink(t.Context(), link.Provider, link.ProviderUserID)
		checkRecord(t, err)
		if updated.SessionLineage != next.SessionLineage || updated.WriterGeneration != next.SessionGeneration || !updated.Bound() {
			t.Fatal("link did not move to replacement lineage")
		}
	})
	t.Run("W2803/Durable", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, true)
		pendingBoot(t, s, u)
		ctx, err := WithActID(t.Context(), "")
		checkRecord(t, err)
		submit := func(next string) (LoginResult, error) {
			return s.ChangePasswordPending(ctx, u.Email, initialPassword, next, "agent", "")
		}
		first, err := submit(replacementPassword)
		checkRecord(t, err)
		if first.Restricted || first.Replayed || first.AccessToken == "" {
			t.Fatal("rotation did not issue first session")
		}
		h := &testHistory{actHistory: s.records.acts.history, localOnly: true}
		s.records.acts.history = h
		if _, err = submit("different-password"); !errors.Is(err, ErrIdempotencyKeyMismatch) {
			t.Fatal("different password accepted on local record")
		}
		if _, err = submit(replacementPassword); !errors.Is(err, ErrCredentialNotDurable) {
			t.Fatal("local history acknowledged")
		}
		h.localOnly = false
		if _, err = submit("different-password"); !errors.Is(err, ErrIdempotencyKeyMismatch) {
			t.Fatal("different password accepted on majority record")
		}
		again, err := submit(replacementPassword)
		if err != nil || !again.Replayed || again.AccessToken != "" || again.RefreshToken != "" {
			t.Fatal("retry reminted session")
		}
	})
	t.Run("W1900/Admin", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, false)
		s.bootstrapAdminPassword = replacementPassword
		boot(t, s)
		installBootPassword(t, s, initialPassword, false)
		s.bootstrapAdminPassword = ""
		armBoot(t, s)
		pendingBoot(t, s, u)
		result, err := s.ChangePasswordPending(t.Context(), u.Email, initialPassword, "third-password", "agent", "")
		checkRecord(t, err)
		if !result.Restricted || bootUser(t, s).Provenance.Password.Designated {
			t.Fatal("forced rotation inherited a replaced declaration")
		}
	})
	t.Run("W1200/Admin", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, true)
		pendingBoot(t, s, u)
		result, err := s.ChangePasswordPending(t.Context(), u.Email, initialPassword, replacementPassword, "agent", "")
		checkRecord(t, err)
		if result.Restricted || !bootUser(t, s).Provenance.Password.Designated {
			t.Fatal("forced rotation lost designation")
		}
		enrollBoot(t, s)
	})
	t.Run("W277/Admin", func(t *testing.T) {
		s, u := unmanagedPasswordFixture(t, true)
		enrollBoot(t, s)
		askReset(t, s, u)
		result, err := s.ConfirmPasswordReset(t.Context(), "synthetic", replacementPassword, "agent", "")
		var pending *ChallengeError
		if !errors.As(err, &pending) || len(pending.Prompt.Methods) == 0 || result.AccessToken != "" || result.RefreshToken != "" {
			t.Fatalf("reset issued credential without factor: %v", err)
		}
		if !bootUser(t, s).Provenance.Password.Anchors.Contains(mfa.Mail) {
			t.Fatal("challenge rolled reset back")
		}
		s.bootstrapAdminPassword = initialPassword
		if boot(t, s).Rotated {
			t.Fatal("mail drift rotated factors")
		}
		checkBootFactors(t, s, 2)
		if _, err = s.Login(t.Context(), u.Email, initialPassword, "agent", ""); !errors.Is(err, ErrSecondFactor) {
			t.Fatal("leaked declaration no longer challenged")
		}
	})
}
