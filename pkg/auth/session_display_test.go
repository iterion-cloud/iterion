package auth

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// A refresh or a switch must still display the authentication that
// established the lineage, even when another pod issues the bearer.
func TestAssuranceDisplayOnEveryAccessMint(t *testing.T) {
	a, b, _, u := memoryActPods(t)
	ctx := t.Context()
	_, r := enrollChallengeFixture(t, a, u)
	session := r.Session
	id, err := b.signer.Verify(session.AccessToken)
	checkRecord(t, err)
	live, found, err := a.sessions.LiveLineageSession(ctx, u.ID, id.SessionLineage)
	checkRecord(t, err)
	if !found || live.Assurance == nil || len(live.Assurance.Proofs) != 2 {
		t.Fatal("missing replacement lineage proofs")
	}
	authenticated := live.Assurance.Proofs[0].At.Unix()
	// Offset the issuing clock by one minute. An access mint is not a new verification.
	clock := a.signer.now
	a.signer.now = func() time.Time { return clock().Add(-time.Minute) }
	t.Cleanup(func() { a.signer.now = clock })
	refreshed, err := b.Refresh(ctx, session.RefreshToken, "ua", "ip")
	checkRecord(t, err)
	org, err := a.SwitchOrg(ctx, id, u.DefaultOrgID)
	checkRecord(t, err)
	team, err := b.SwitchTeam(ctx, id, u.DefaultTeamID)
	checkRecord(t, err)
	for route, raw := range map[string]string{
		"enroll": session.AccessToken, "refresh": refreshed.AccessToken,
		"org": org.AccessToken, "team": team.AccessToken,
	} {
		t.Run(route, func(t *testing.T) {
			_, err := a.signer.Verify(raw)
			checkRecord(t, err)
			var claims struct {
				jwt.RegisteredClaims
				AMR      []string         `json:"amr"`
				AuthTime *jwt.NumericDate `json:"auth_time"`
			}
			_, _, err = jwt.NewParser().ParseUnverified(raw, &claims)
			checkRecord(t, err)
			if claims.AuthTime == nil || claims.AuthTime.Unix() != authenticated || !slices.Equal(claims.AMR, []string{"pwd", "otp"}) {
				t.Fatal("display does not describe the original proofs")
			}
		})
	}
}

type removalRunner struct {
	credentialtx.Runner
	inside bool
}

func (r *removalRunner) Run(ctx context.Context, fn func(context.Context) error) error {
	return r.Runner.Run(ctx, func(tx context.Context) error {
		r.inside = true
		defer func() { r.inside = false }()
		return fn(tx)
	})
}

// An intervening re-seal keeps the credential version, but invalidates
// the prepared designation. Both Argon2 checks precede their transactions.
func TestLastRemovalPreparesBootstrapOutsideTransaction(t *testing.T) {
	s, u := passwordFixture(t, true)
	ctx := t.Context()
	id := completeEnrollment(t, s, signInForAct(t, s, u, initialPassword))
	factors, err := s.ListFactors(ctx, id)
	checkRecord(t, err)
	var totp, recovery string
	for _, c := range factors {
		switch c.Method {
		case mfa.KindTOTP:
			totp = c.ID
		case mfa.KindRecovery:
			recovery = c.ID
		}
	}
	_, err = s.RemoveFactor(ctx, id, recovery, "ua", "ip")
	checkRecord(t, err)
	u = bootUser(t, s)
	rehash, err := s.passwords.Hash(ctx, u.ID, initialPassword)
	checkRecord(t, err)
	move := &movePasswordBeforeCommit{Runner: s.records.acts.runner, service: s, user: u, replacement: rehash}
	watch := &removalRunner{Runner: move}
	s.records.acts.runner = watch
	var inside, outside int
	s.passwords.onDerive = func(argonParams) {
		if watch.inside {
			inside++
		} else {
			outside++
		}
	}
	out, err := s.RemoveFactor(ctx, id, totp, "ua", "ip")
	checkRecord(t, err)
	after := bootUser(t, s)
	if !move.moved || out.Session == nil || !after.Provenance.Marked || !after.Provenance.Password.Designated ||
		after.CredentialVersion != u.CredentialVersion+1 || after.PasswordHash != rehash {
		t.Fatal("last removal failed to commit the new designation exactly once")
	}
	if inside != 0 {
		t.Fatalf("Argon2 computations in transaction=%d", inside)
	}
	if outside < 2 {
		t.Fatal("designation was not refreshed after the re-seal")
	}
}
