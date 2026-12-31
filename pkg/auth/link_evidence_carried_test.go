package auth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// carriedMember is an enrolled member of two teams whose session rests on
// one proof: a link whose verified evidence stood for both factors.
type carriedMember struct {
	*warningFixture
	put   trustWriter
	ext   oidc.ExternalUser
	open  LoginResult
	id    Identity
	clock *time.Time
	// uri is the held authenticator's.
	uri string
}

func newCarriedMember(t *testing.T) *carriedMember {
	t.Helper()
	ctx := t.Context()
	a, b, _, u := memoryActPods(t)
	enrolled, _ := enrollChallengeFixture(t, a, u)
	m := &carriedMember{warningFixture: warningFixtureOn(t, a, b), uri: enrolled.URI}
	for _, team := range []string{m.scope.TeamID, "other-team"} {
		checkRecord(t, a.store.UpsertMembership(ctx, identity.Membership{UserID: u.ID, TeamID: team, Role: identity.RoleMember, JoinedAt: m.now}))
	}
	u, err := a.store.GetUser(ctx, u.ID)
	checkRecord(t, err)
	p := u.Provenance.Clone()
	p.Password.Anchors = mfa.Anchors{}
	m.owner, err = a.store.PatchUser(ctx, u.ID, identity.UserPatch{DefaultTeamID: &m.scope.TeamID, Provenance: p})
	checkRecord(t, err)
	m.put, _, m.ext = timelineLink(t, m.warningFixture, mfa.FamilyEntra, []string{"hwk"})
	m.clock = proofClock(t, a, b)
	m.now = *m.clock
	b.SetTrustAudit(NoTrustAudit)
	m.ext.Email = m.owner.Email
	m.open, err = a.LoginWithExternal(ctx, m.ext, "ua", "ip")
	checkRecord(t, err)
	m.id, err = a.signer.Verify(m.open.AccessToken)
	checkRecord(t, err)
	if m.open.Restricted || m.id.TeamID != m.scope.TeamID {
		t.Fatal("the trusted link did not open an unrestricted session of its team")
	}
	m.carries(b, m.id)
	return m
}

// carries reads the durable proofs of id's session: the link's evidence,
// as the callback verified it.
func (m *carriedMember) carries(pod *Service, id Identity) []mfa.Proof {
	m.Helper()
	proofs := matrixProofs(m.T, pod, id)
	want := m.ext.Proof
	if p := proofs[0]; p.Method != mfa.KindLink || p.Level != mfa.AAL1 || p.IdP == nil || p.IdP.Projected ||
		p.IdP.Epoch != want.Generation.Epoch || p.IdP.Binding != want.Binding.Digest() || !p.IdP.ExchangeHTTPS ||
		p.IdP.Alg != want.Key.Alg || p.IdP.KeyUse != want.Key.Use || p.IdP.JWKSURL != want.Key.JWKSURL || len(p.IdP.AMR) != 2 {
		m.Fatalf("the carried proof is not the verified one: %+v", p)
	}
	return proofs
}

// stepUp answers a fresh-proof requirement with the held authenticator,
// once the link's own proof is too old for it.
func (m *carriedMember) stepUp() LoginResult {
	m.Helper()
	*m.clock = m.clock.Add(16 * time.Minute)
	m.now = *m.clock
	prompt := requireStep(m.T, m.b, m.id, enrollAction(m.id), mfa.KindTOTP, nil)
	res, err := m.a.VerifyStepUp(m.Context(), m.id, prompt.Ticket, mfa.KindTOTP, "", authenticatorCode(m.T, m.uri, m.now), "ua", "ip")
	checkRecord(m.T, err)
	return res
}

// dropFactors steps up, then removes every factor of the account, whose
// last removal replaces the session.
func (m *carriedMember) dropFactors() LoginResult {
	m.Helper()
	id, err := m.a.signer.Verify(m.stepUp().AccessToken)
	checkRecord(m.T, err)
	held, err := m.b.ListFactors(m.Context(), id)
	checkRecord(m.T, err)
	var res FactorResult
	for _, kind := range []mfa.Kind{mfa.KindRecovery, mfa.KindTOTP} {
		i := slices.IndexFunc(held, func(c mfa.Credential) bool { return c.Method == kind })
		if i < 0 {
			m.Fatalf("no %s to remove", kind)
		}
		res, err = m.b.RemoveFactor(m.Context(), id, held[i].ID, "ua", "ip")
		checkRecord(m.T, err)
	}
	if res.Session == nil {
		m.Fatal("the last factor's removal replaced no session")
	}
	return *res.Session
}

// repoint moves the provider's signing keys to another document, which
// voids its trust.
func (m *carriedMember) repoint() {
	m.Helper()
	key := mfa.DeploymentKey(m.ext.Provider)
	fence, err := m.b.TrustFence(m.Context(), key)
	checkRecord(m.T, err)
	got, err := m.b.ObserveDiscovery(m.Context(), key, fence, oidc.Observation{Binding: rotatedBinding(m.T), EndpointsHTTPS: true})
	checkRecord(m.T, err)
	if !got.Written() {
		m.Fatal("the moved binding voided nothing")
	}
}

// flagRepointed sets the flag again, on the binding repoint moved to, and
// holds that it stands: the link's next callback there proves both factors.
func (m *carriedMember) flagRepointed() {
	m.Helper()
	on := m.put(mfa.TrustCauseFlagOn, m.now, func(r *mfa.ProviderTrust) {
		r.Family, r.RequiredAMR = mfa.FamilyEntra, [][]string{{"hwk"}}
		r.Binding, r.Enabled, r.LastEnabled = rotatedBinding(m.T), true, m.now
	})
	next, proof := m.ext, *m.ext.Proof
	proof.Binding, proof.Generation.Epoch, proof.Key.JWKSURL = on.Binding, on.Epoch, on.Binding.JWKS
	next.Proof = &proof
	res, err := m.a.LoginWithExternal(m.Context(), next, "ua", "ip")
	checkRecord(m.T, err)
	if res.Restricted || on.Epoch == m.ext.Proof.Generation.Epoch {
		m.Fatal("the flag set again does not stand on a new epoch")
	}
}

func rotatedBinding(t *testing.T) idpbind.Binding {
	t.Helper()
	return observedBinding(t, observeIssuer, observeIssuer+"/rotated")
}

func (m *carriedMember) session(pod *Service, res LoginResult, err error) string {
	m.Helper()
	var ask *ChallengeError
	if errors.As(err, &ask) {
		return "challenge"
	}
	checkRecord(m.T, err)
	id, err := pod.signer.Verify(res.AccessToken)
	checkRecord(m.T, err)
	m.carries(pod, id)
	if res.Restricted {
		return "restricted"
	}
	return "full"
}

func standingOutcome(t *testing.T, err error) string {
	t.Helper()
	switch {
	case err == nil:
		return "full"
	case errors.Is(err, ErrStepUp):
		return "step-up"
	case errors.Is(err, ErrPATPolicy):
		return "pat-policy"
	case errors.Is(err, ErrRestricted):
		return "restricted"
	case errors.Is(err, ErrResetPathRequired):
		return "reset-path"
	case errors.Is(err, ErrLinkProofRequired):
		return "link-proof"
	}
	t.Fatalf("unexpected refusal: %v", err)
	return ""
}

// TestCarriedIdPProofPaths: every path that carries a link proof carries
// its evidence whole, and judges it on the provider's trust as it stands
// then. What the callback once granted never outlives that trust.
func TestCarriedIdPProofPaths(t *testing.T) {
	type path struct {
		name string
		// lost is the outcome once the evidence no longer stands.
		lost string
		// voided is the outcome once a void took the flag, and flagged once
		// the flag stands again without the evidence, where either differs
		// from lost.
		voided, flagged string
		// prepare runs before the trust changes, present after it.
		prepare func(*carriedMember) (present func() string)
	}
	paths := []path{
		{"Refresh", "step-up", "", "", func(m *carriedMember) func() string {
			return func() string {
				res, err := m.b.Refresh(m.Context(), m.open.RefreshToken, "ua", "ip")
				if err != nil {
					return standingOutcome(m.T, err)
				}
				return m.session(m.b, res, nil)
			}
		}},
		{"Rescope", "step-up", "", "", func(m *carriedMember) func() string {
			moved, err := m.a.SwitchTeam(m.Context(), m.id, "other-team")
			checkRecord(m.T, err)
			elsewhere, err := m.a.signer.Verify(moved.AccessToken)
			checkRecord(m.T, err)
			return func() string {
				_, err := m.b.SwitchTeam(m.Context(), elsewhere, m.scope.TeamID)
				return standingOutcome(m.T, err)
			}
		}},
		{"CheckStanding", "step-up", "", "", func(m *carriedMember) func() string {
			return func() string {
				_, _, err := m.b.StandingAt(m.Context(), m.id, m.scope, "list-runs")
				return standingOutcome(m.T, err)
			}
		}},
		// The authenticator's answer stands by itself, whatever the provider
		// became: these three rows hold what the replaced session carries.
		{"StepUpLineage", "full", "", "", func(m *carriedMember) func() string {
			return func() string {
				return m.session(m.a, m.stepUp(), nil)
			}
		}},
		{"Replace", "full", "", "", func(m *carriedMember) func() string {
			return func() string {
				return m.session(m.b, m.dropFactors(), nil)
			}
		}},
		// Without its flag the link is a fresh single-factor proof, enough to
		// enrol; a flag a void took still protects the account, whose first
		// enrolment takes the reset path. The flag set again protects it
		// through the link, which the replaced binding's evidence no longer
		// proves.
		{"Enroll", "full", "reset-path", "link-proof", func(m *carriedMember) func() string {
			m.dropFactors()
			open, err := m.a.LoginWithExternal(m.Context(), m.ext, "ua", "ip")
			checkRecord(m.T, err)
			id, err := m.a.signer.Verify(open.AccessToken)
			checkRecord(m.T, err)
			return func() string {
				e, err := m.b.BeginTOTP(m.Context(), id, mfa.TransportPQ)
				if err != nil {
					return standingOutcome(m.T, err)
				}
				res, err := m.a.FinishTOTP(m.Context(), id, e.ID, e.Ticket, authenticatorCode(m.T, e.URI, m.now), mfa.TransportPQ, "ua", "ip")
				if err != nil {
					return standingOutcome(m.T, err)
				}
				if res.Session == nil {
					m.Fatal("the first enrolment replaced no session")
				}
				return m.session(m.a, *res.Session, nil)
			}
		}},
		{"DesktopRedemption", "challenge", "", "", func(m *carriedMember) func() string {
			pending, err := m.a.LoginWithExternalDesktop(m.Context(), m.ext, "ua", "ip")
			checkRecord(m.T, err)
			return func() string {
				res, err := m.b.RedeemDesktopLogin(m.Context(), pending, "ua", "ip")
				return m.session(m.b, res, err)
			}
		}},
		{"PAT", "pat-policy", "", "", func(m *carriedMember) func() string {
			u, err := m.a.store.GetUser(m.Context(), m.owner.ID)
			checkRecord(m.T, err)
			frozen := mfa.Assurance{Version: mfa.AssuranceVersion, Proofs: m.carries(m.a, m.id)}
			row := PATSnapshot{ID: "grant", UserID: u.ID, TeamID: m.scope.TeamID, Usable: true, Floor: u.TokenFloor, RevocationFloor: u.TokenRevocationFloor,
				Assurance: &frozen, Stamp: identity.StampProvenance(m.now, "pat", u.ID, "grant")}
			m.b.SetPATReader(func(context.Context, string, time.Time) (PATSnapshot, error) { return row, nil }, nil)
			id := Identity{UserID: u.ID, Credential: CredentialPAT, CredentialID: row.ID, TeamID: row.TeamID, TeamPin: row.TeamID}
			return func() string {
				_, _, err := m.b.StandingAt(m.Context(), id, m.scope, "list-runs")
				return standingOutcome(m.T, err)
			}
		}},
	}
	changes := []struct {
		name   string
		stands bool
		change func(*carriedMember)
	}{
		{"Unchanged", true, func(*carriedMember) {}},
		{"AfterFlagOff", false, func(m *carriedMember) {
			m.put(mfa.TrustCauseFlagOff, m.now, func(r *mfa.ProviderTrust) { r.Enabled, r.LastDisabled = false, m.now })
		}},
		{"AfterRequiredAMRNarrowed", false, func(m *carriedMember) {
			m.put(mfa.TrustCauseRequiredAMR, m.now, func(r *mfa.ProviderTrust) { r.RequiredAMR = [][]string{{"fido"}} })
		}},
		{"AfterRepoint", false, (*carriedMember).repoint},
		// The flag set again on the new binding vouches for its own
		// observations, never for the ones of the binding it replaced.
		{"AfterRepointAndFlagOn", false, func(m *carriedMember) {
			m.repoint()
			m.flagRepointed()
		}},
	}
	for _, p := range paths {
		for _, c := range changes {
			t.Run(p.name+"/"+c.name, func(t *testing.T) {
				m := newCarriedMember(t)
				present := p.prepare(m)
				c.change(m)
				want := "full"
				if !c.stands {
					want = p.lost
				}
				switch {
				case c.name == "AfterRepoint" && p.voided != "":
					want = p.voided
				case c.name == "AfterRepointAndFlagOn" && p.flagged != "":
					want = p.flagged
				}
				if got := present(); got != want {
					t.Fatalf("got %s, want %s", got, want)
				}
			})
		}
	}
}
