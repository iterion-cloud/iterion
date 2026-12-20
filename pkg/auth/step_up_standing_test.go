package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

func TestStepUpStanding(t *testing.T)      { stepUpStanding(t, memoryActPods, false) }
func TestMongoStepUpStanding(t *testing.T) { stepUpStanding(t, mongoActPods, true) }

func stepUpStanding(t *testing.T, pods atomicPods, mongo bool) {
	t.Run("W2401/IndependentActs", func(t *testing.T) {
		for _, kind := range []string{"enroll", "reset", "disable"} {
			for _, order := range []string{"interleaved", "retry", "after"} {
				t.Run(kind+"/"+order, func(t *testing.T) { standingIndependent(t, pods, kind, order) })
			}
		}
		for _, kind := range []string{"rule", "exemption", "delete", "grant", "reset"} {
			for _, who := range []string{"control", "demote"} {
				t.Run(who+"/"+kind, func(t *testing.T) {
					competitor := ""
					if who == "demote" {
						competitor = who
					}
					policyStandingCase(t, standingAdminPods(pods, kind == "reset"), kind, competitor, false)
				})
			}
		}
		for _, kind := range []string{"grant", "reset"} {
			t.Run("conflict/"+kind, func(t *testing.T) { standingAdminConflict(t, pods, mongo, kind) })
		}
	})
	for _, test := range []string{"W1004/FirstEnrolment", "W2500/InviteDuringEnrolment"} {
		t.Run(test, func(t *testing.T) {
			kind := "sign-in-and-mint"
			if test == "W2500/InviteDuringEnrolment" {
				kind = "sign-in-and-invite"
			}
			standingIndependent(t, pods, kind, "interleaved")
		})
	}
	for _, name := range []string{"W292/ResetEnrolment", "W2104/ResetAdmission"} {
		t.Run(name, func(t *testing.T) { standingStaleReset(t, pods, mongo, name == "W292/ResetEnrolment") })
	}
	for _, kind := range []string{"exemption", "rule", "age", "break", "erase", "delete"} {
		t.Run("W2200/HeldPlatform/"+kind, func(t *testing.T) {
			policyStandingCase(t, standingAdminPods(pods, false), kind, "signout", false)
		})
	}
	for _, test := range []string{"W2209/Expiry", "W2300/RoleConflict", "W2202/MintConflict"} {
		for _, kind := range []string{"grant", "revoke", "disable", "enable", "address", "erase"} {
			if test == "W2202/MintConflict" && kind != "grant" && kind != "disable" && kind != "address" {
				continue
			}
			t.Run(test+"/"+kind, func(t *testing.T) { standingLateAdmin(t, pods, kind, test == "W2209/Expiry") })
		}
	}
	t.Run("W2300/RoleConflict/afterRead", func(t *testing.T) { standingAdminConflict(t, pods, mongo, "signout") })
	t.Run("W2300/RoleConflict/target", func(t *testing.T) {
		a, b, actor, u := standingAdminPods(pods, false)(t)
		u = promoteForPolicy(t, b, actor, u)
		ctx := t.Context()
		askReset(t, b, u)
		betweenAdmissionAndWrite(t, a, func() {
			_, err := b.ConfirmPasswordReset(ctx, "synthetic", replacementPassword, "ua", "ip")
			checkRecord(t, err)
		})
		next := "different@example.test"
		_, _, err := a.ChangeAccount(WithTarget(ctx, u), actor, u, identity.UserPatch{Email: &next})
		current := standingAccount(t, b, u.ID)
		if !errors.Is(err, ErrCredentialConflict) || current.Email != u.Email || current.CredentialVersion <= u.CredentialVersion {
			t.Fatal("address crossed the target's password reset")
		}
	})
	t.Run("W2405/NoRepeatedRaise", func(t *testing.T) { retiredPresentationContract(t, pods) })
	t.Run("W2601/RetiredAgain", func(t *testing.T) { standingRetired(t, pods) })
	standingGrants(t, pods)
}

func standingAccount(t *testing.T, s *Service, id string) identity.User {
	t.Helper()
	u, err := s.store.GetUser(t.Context(), id)
	checkRecord(t, err)
	return u
}

func standingAdminPods(pods atomicPods, enrolledTarget bool) atomicPods {
	return func(t *testing.T) (*Service, *Service, Identity, identity.User) {
		a, b, actor, u := pods(t)
		actor = completeEnrollment(t, b, actor)
		if enrolledTarget {
			enrollChallengeFixture(t, b, u)
			u = standingAccount(t, b, u.ID)
		}
		return a, b, actor, u
	}
}

// Admission and preparation have completed on A. A successful write by B
// must participate in conflict detection without consuming a credential
// version. Conversely a session retired by A cannot do the same work later.
func standingIndependent(t *testing.T, pods atomicPods, kind, order string) {
	t.Helper()
	interleave := order != "after"
	interpose := betweenAdmissionAndWrite
	if order == "retry" {
		interpose = conflictAfterPolicyWrite
	}
	a, b, admin, u := pods(t)
	ctx := t.Context()
	admin = completeEnrollment(t, b, admin)
	armProofs(a.now(), a, b)
	if kind == "disable" {
		other, err := b.Register(ctx, "ordinary@example.test", challengeFixturePassword, "Second", "", "ua", "ip")
		checkRecord(t, err)
		target := standingAccount(t, b, other.User.ID)
		original := standingAccount(t, a, admin.UserID)
		address := "new-address@example.test"
		move := func() {
			changed, _, e := b.ChangeAccount(WithTarget(ctx, target), admin, target, identity.UserPatch{Email: &address})
			checkRecord(t, e)
			if changed.Email != address {
				t.Fatal("address change not committed")
			}
		}
		if interleave {
			interpose(t, a, move)
		}
		disabled := identity.UserStatusDisabled
		_, _, err = a.ChangeAccount(WithTarget(ctx, u), admin, u, identity.UserPatch{Status: &disabled})
		checkRecord(t, err)
		if !interleave {
			move()
		}
		if standingAccount(t, b, u.ID).Status != disabled || standingAccount(t, a, target.ID).Email != address || standingAccount(t, a, admin.UserID).CredentialVersion != original.CredentialVersion {
			t.Fatal("independent administration moved the actor's version or lost a write")
		}
		return
	}
	var other Identity
	var commit func()
	if kind == "reset" {
		now := proofClock(t, a, b)
		first := completeEnrollment(t, b, signInForAct(t, b, u, challengeFixturePassword))
		// A second authenticator was planted on an already enrolled account.
		enrollment, err := b.BeginTOTP(ctx, first, mfa.TransportPQ)
		checkRecord(t, err)
		result, err := b.FinishTOTP(ctx, first, enrollment.ID, enrollment.Ticket, confirmBootEnrollment(t, enrollment.URI, b.now()), mfa.TransportPQ, "ua", "ip")
		checkRecord(t, err)
		if result.Session != nil || factorCount(t, a, u.ID) != 3 {
			t.Fatal("missing second authenticator")
		}
		*now = now.Add(time.Minute)
		login, err := b.Login(ctx, u.Email, challengeFixturePassword, "ua", "ip")
		prompt := mustChallengeOnly(t, login, err, mfa.KindTOTP)
		login, err = b.VerifySecondFactor(ctx, prompt.Ticket, mfa.KindTOTP, enrollment.ID, confirmBootEnrollment(t, enrollment.URI, b.now()), "ua", "ip")
		checkRecord(t, err)
		other, err = b.signer.Verify(login.AccessToken)
		checkRecord(t, err)
		u = standingAccount(t, b, u.ID)
		commit = func() {
			res, e := a.ResetAccount(WithTarget(ctx, u), admin, u)
			checkRecord(t, e)
			if res.Temporary == "" || factorCount(t, b, u.ID) != 0 || !standingAccount(t, b, u.ID).Provenance.Marked {
				t.Fatal("reset failed to remove the planted authenticator")
			}
		}
	} else {
		enrolling, _, finish := heldEnrollment(t, a, u)
		if kind == "enroll" {
			other = enrolling
		}
		commit = func() {
			res, e := finish()
			checkRecord(t, e)
			if res.Session == nil || factorCount(t, b, u.ID) != 2 {
				t.Fatal("concurrent write blocked enrollment")
			}
		}
	}
	before := standingAccount(t, b, u.ID)
	publish := func() {
		if other.UserID == "" {
			other = signInForAct(t, b, u, challengeFixturePassword)
		}
		if interleave {
			_, v, err := b.StandingAt(ctx, other, mfa.ScopeForTeam(other.OrgID, other.TeamID), "")
			checkRecord(t, err)
			if v.Restricted() {
				t.Fatal("fixture lineage restricted before write")
			}
		}
		if kind == "sign-in-and-mint" {
			p := partialPersonalRow(t, b, other)
			_, _, err := b.StandingAt(ctx, p, mfa.ScopeForTeam(other.OrgID, other.TeamID), "")
			checkRecord(t, err)
		} else {
			req := InvitationRequest{TeamID: other.TeamID, InvitedBy: other.UserID, Role: identity.RoleMember, Email: "other@example.test"}
			_, _, err := standingInvite(t, b, other, req)
			if !interleave {
				if !errors.Is(err, ErrSessionRevoked) && !errors.Is(err, ErrPasswordChangeRequired) {
					t.Fatal("retired lineage admitted a new invitation")
				}
				return
			}
			checkRecord(t, err)
			pending, err := a.store.PendingByInviter(ctx, u.ID)
			checkRecord(t, err)
			if len(pending) != 1 || pending[0].TeamID != req.TeamID || pending[0].Email != req.Email {
				t.Fatal("interleaved invitation did not commit")
			}
		}
		after := standingAccount(t, a, u.ID)
		if after.CredentialVersion != before.CredentialVersion || after.StandingStamp != before.StandingStamp || after.Touch <= before.Touch {
			t.Fatal("the independent write must only touch its actor")
		}
	}
	if interleave {
		interpose(t, a, publish)
	}
	commit()
	if !interleave {
		publish()
	}
	if kind == "reset" {
		if _, err := b.standing(ctx, other); !errors.Is(err, ErrSessionRevoked) && !errors.Is(err, ErrPasswordChangeRequired) {
			t.Fatal("planted session survived reset")
		}
	} else {
		expectEnded(t, b, other)
	}
}

func standingInvite(t *testing.T, s *Service, actor Identity, req InvitationRequest) (string, identity.Invitation, error) {
	t.Helper()
	ctx := WithIdentity(t.Context(), actor)
	mint := MintTeamToken
	if actor.Credential == CredentialPAT {
		mint = MintEmailedInvitation
	}
	if _, err := s.CheckDerivation(ctx, actor, mint); err != nil {
		return "", identity.Invitation{}, err
	}
	ctx = ContextWithMintVerdict(policyRequest(t, s, actor), NewMintVerdict(mint, actor.CredentialID))
	team, err := s.store.GetTeam(ctx, req.TeamID)
	checkRecord(t, err)
	change := GrantChange{Kind: "mint_invitation", Role: string(req.Role), InvitationOrgRole: req.OrgRole, OrgID: team.OrgID, TeamID: req.TeamID, BindingFields: []string{req.Email, string(req.Role), string(req.OrgRole), string(mint), actor.CredentialID}}
	var value string
	var inv identity.Invitation
	_, err = s.GrantMutation(ctx, actor, change, func(tx context.Context) error {
		if mint == MintEmailedInvitation {
			sealed, e := s.CreateEmailedInvitation(tx, req)
			if e == nil {
				value, inv = sealed.seal.token, sealed.Invitation
			}
			return e
		}
		var err error
		value, inv, err = s.CreateInvitation(tx, req)
		return err
	})
	if err != nil {
		return "", identity.Invitation{}, err
	}
	inv, err = s.store.GetInvitation(t.Context(), inv.ID)
	return value, inv, err
}

func standingStaleReset(t *testing.T, pods atomicPods, mongo, inside bool) {
	t.Helper()
	a, b, admin, u := pods(t)
	a.signer.accessTTL = 4 * 24 * time.Hour
	admin = signInForAct(t, a, standingAccount(t, a, admin.UserID), challengeFixturePassword)
	now := a.now().Add(3 * 24 * time.Hour)
	a.now = func() time.Time { return now }
	_, _, finish := heldEnrollment(t, b, u)
	enroll := func() {
		res, err := finish()
		checkRecord(t, err)
		if res.Session == nil {
			t.Fatal("enrollment did not commit")
		}
	}
	switch {
	case !inside:
		betweenAdmissionAndWrite(t, a, enroll)
	case mongo:
		hook := &standingActorTouch{a.store, u.ID, enroll}
		a.store = hook
		t.Cleanup(func() {
			if hook.other != nil {
				t.Error("did not reach the reset write")
			}
		})
	default:
		conflictAfterPolicyWrite(t, a, enroll)
	}
	result, err := a.ResetAccount(WithTarget(t.Context(), u), admin, u)
	if !errors.Is(err, ErrCredentialConflict) || result.Temporary != "" {
		t.Fatal("stale target reset accepted")
	}
	after := standingAccount(t, b, u.ID)
	result, err = a.ResetAccount(WithTarget(t.Context(), after), admin, after)
	if !errors.Is(err, ErrStepUp) || result.Temporary != "" || factorCount(t, b, u.ID) != 2 {
		t.Fatal("newly enrolled target was not protected")
	}
}

func standingLateAdmin(t *testing.T, pods atomicPods, kind string, expiry bool) {
	t.Helper()
	a, b, admin, u := standingAdminPods(pods, false)(t)
	ctx := t.Context()
	yes, no := true, false
	disabled, active := identity.UserStatusDisabled, identity.UserStatusActive
	address := "moved@example.test"
	if kind != "grant" {
		u = promoteForPolicy(t, b, admin, u)
	}
	if kind == "enable" {
		_, _, e := b.ChangeAccount(WithTarget(ctx, u), admin, u, identity.UserPatch{Status: &disabled})
		checkRecord(t, e)
		u = standingAccount(t, b, u.ID)
	}
	req := WithTarget(policyRequest(t, a, admin), u)
	before := standingAccount(t, b, admin.UserID)
	refusal := ErrSessionRevoked
	if expiry {
		refusal = ErrTokenExpired
	}
	betweenAdmissionAndWrite(t, a, func() {
		if expiry {
			a.now = func() time.Time { return admin.ExpiresAt }
		} else {
			signOutEverywhere(t, b, admin)
		}
	})
	var err error
	if kind == "erase" {
		_, err = a.EraseUser(req, u.ID, EraseOptions{})
	} else {
		patch := map[string]identity.UserPatch{"grant": {IsSuperAdmin: &yes}, "revoke": {IsSuperAdmin: &no}, "disable": {Status: &disabled}, "enable": {Status: &active}, "address": {Email: &address}}[kind]
		_, _, err = a.ChangeAccount(req, admin, u, patch)
	}
	if !errors.Is(err, refusal) {
		t.Fatal("missing late standing refusal")
	}
	after := standingAccount(t, b, u.ID)
	if after.CredentialVersion != u.CredentialVersion || after.Email != u.Email || after.IsSuperAdmin != u.IsSuperAdmin || after.Status != u.Status || after.PasswordHash != u.PasswordHash || standingAccount(t, b, admin.UserID).CredentialVersion != before.CredentialVersion {
		t.Fatal("held request mutated account")
	}
}

type standingActorTouch struct {
	identity.Store
	actor string
	other func()
}

func (s *standingActorTouch) WriteCredential(ctx context.Context, id string, w identity.CredentialWrite) (identity.User, error) {
	if id == s.actor && s.other != nil && credentialtx.InTransaction(ctx) {
		other := s.other
		s.other = nil
		other()
	}
	return s.Store.WriteCredential(ctx, id, w)
}

func standingAdminConflict(t *testing.T, pods atomicPods, mongo bool, kind string) {
	t.Helper()
	a, b, admin, u := standingAdminPods(pods, kind == "reset")(t)
	ctx := t.Context()
	req := WithTarget(policyRequest(t, a, admin), u)
	var compete func()
	switch {
	case kind == "signout":
		compete = func() { signOutEverywhere(t, b, admin) }
	case !mongo:
		compete = demoteDuringPolicyAct(t, b, admin)
	default:
		// Current administrator writers also take the policy fence. Exercise
		// the independent standing conflict with the earlier writer protocol.
		compete = func() {
			checkRecord(t, b.records.acts.runner.Run(ctx, func(tx context.Context) error {
				row, err := b.store.WriteCredential(tx, admin.UserID, identity.CredentialWrite{Standing: true})
				if err != nil {
					return err
				}
				no := false
				row.Provenance.SetPlatformRole(false, b.now())
				_, err = b.store.PatchUser(tx, admin.UserID, identity.UserPatch{IsSuperAdmin: &no, Provenance: row.Provenance})
				return err
			}))
		}
	}
	if mongo {
		hook := &standingActorTouch{a.store, admin.UserID, compete}
		a.store = hook
		t.Cleanup(func() {
			if hook.other != nil {
				t.Error("did not reach the actor touch")
			}
		})
	} else {
		conflictAfterPolicyWrite(t, a, compete)
	}
	var err error
	if kind == "reset" {
		var result ResetResult
		result, err = a.ResetAccount(req, admin, u)
		if result.Temporary != "" || factorCount(t, b, u.ID) != 2 {
			t.Fatal("conflicting reset changed the target")
		}
	} else {
		yes := true
		_, _, err = a.ChangeAccount(req, admin, u, identity.UserPatch{IsSuperAdmin: &yes})
	}
	after := standingAccount(t, b, u.ID)
	if (!errors.Is(err, ErrNotDerivable) && !errors.Is(err, ErrSessionRevoked)) || after.IsSuperAdmin || after.Status != u.Status || after.CredentialVersion != u.CredentialVersion {
		t.Fatal("lost authority committed an administrator action")
	}
	_, found, e := b.records.acts.history.lookup(ctx, ActID(req), true)
	checkRecord(t, e)
	if found {
		t.Fatal("refusal published an act receipt")
	}
}

func standingRetired(t *testing.T, pods atomicPods) {
	t.Helper()
	a, b, _, u := pods(t)
	ctx := t.Context()
	login, id := openedStep(t, a, u)
	_, err := a.Refresh(ctx, login.RefreshToken, "ua", "ip")
	checkRecord(t, err)
	old, err := a.sessionByHash(ctx, HashRefreshToken(login.RefreshToken))
	checkRecord(t, err)
	empty := ""
	_, err = b.store.PatchUser(ctx, u.ID, identity.UserPatch{PasswordHash: &empty})
	checkRecord(t, err)
	for i, provider := range []string{"google", "github"} {
		row := identity.OIDCLink{UserID: u.ID, Provider: provider, ProviderUserID: provider, SessionLineage: id.SessionLineage, CreatedAt: u.CreatedAt.Add(time.Duration(i) * time.Second)}
		checkRecord(t, b.store.UpsertOIDCLink(ctx, row))
	}
	before := standingAccount(t, a, u.ID)
	again := func() {
		if !errors.Is(b.reuseDetected(ctx, old), ErrSessionRevoked) {
			t.Fatal("retired credential accepted")
		}
		current := standingAccount(t, b, u.ID)
		links, e := b.store.ListOIDCLinksByUser(ctx, u.ID)
		checkRecord(t, e)
		if len(links) != 1 || links[0].Provider != "google" || current.StandingStamp != before.StandingStamp+1 {
			t.Fatal("repeated removal rewrote standing or lost the oldest link")
		}
	}
	again()
	again()
	next := verifiedLinkLogin(t, a, oidc.ExternalUser{Provider: "google", Subject: "google", Email: u.Email})
	betweenAdmissionAndWrite(t, a, again)
	completeEnrollment(t, a, next)
	if factorCount(t, b, u.ID) != 2 {
		t.Fatal("repeated reuse blocked enrollment")
	}
}
