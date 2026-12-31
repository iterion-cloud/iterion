package mongo

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// Every competitor commits on a different client. No transaction error
// or standing verdict is synthesized. The interrupted service must either
// commit the admitted change or obtain a fresh snapshot and refuse it.
func TestPolicyCommit(t *testing.T) {
	for _, race := range []struct {
		name, competitor string
		actions          []string
		inside           bool
	}{
		{"W2200/SignOutAfterAdmission", "signout", []string{"rule", "age", "break", "exemption", "erase", "delete"}, false},
		{"W2401/DemoteAfterAdmission", "demote", []string{"rule", "exemption", "delete", "grant", "reset"}, false},
		{"W2401/DemoteAfterAdmission/transaction", "demote", []string{"grant", "reset"}, true},
		{"W2602/InTransactionConflict", "signout", []string{"rule"}, true},
		{"W2602/InTransactionConflict", "demote", []string{"exemption"}, true},
	} {
		for _, action := range race.actions {
			t.Run(race.name+"/"+action, func(t *testing.T) {
				f := newPolicyRace(t, action == "erase")
				f.administratorAction(action, race.competitor, race.inside)
			})
		}
	}
	t.Run("W2401/DemoteAfterAdmission/disableVsAddress", func(t *testing.T) { newPolicyRace(t, false).disableDuringAddress() })
	for _, outcome := range []string{"before", "transaction", "browserLogout"} {
		t.Run("W2600/PATWriteConflict/"+outcome, func(t *testing.T) { newPolicyRace(t, false).personalAction(outcome) })
	}
	t.Run("W2804/ScopedGrantRace", func(t *testing.T) {
		st, ctx := valueFormatMongo(t, false)
		scopedRoleWriteDuringAdminAct(t, st.DB(), otherClient(t, ctx).Database(st.DB().Name()))
	})
}

// CredentialActs selects its binding key after admission and receipt
// lookup. Only the act runner of pod A receives this decorator.
type admittedPolicyAct struct {
	auth.ActKeyRing
	after func()
	// outrun is set once the competitor has committed, and late counts the
	// attempts admitted from then on.
	outrun bool
	late   int
}

func (a *admittedPolicyAct) CurrentKeyID() string {
	if a.outrun {
		a.late++
	}
	if run := a.after; run != nil {
		a.after = nil
		run()
	}
	return a.ActKeyRing.CurrentKeyID()
}

// For an in-flight conflict the competing write lands just before the
// caller touches the actor. The first transaction already has a snapshot
// and has staged its target write, including any policy revision.
type policyCommitStore struct {
	identity.Store
	target string
	run    func()
}

func (s *policyCommitStore) WriteCredential(ctx context.Context, id string, w identity.CredentialWrite) (identity.User, error) {
	if run := s.run; run != nil && id == s.target && credentialtx.InTransaction(ctx) {
		s.run = nil
		run()
	}
	return s.Store.WriteCredential(ctx, id, w)
}

type policyRace struct {
	*testing.T
	a, b                 *auth.Service
	bdb                  *mongo.Database
	aRows, bRows         *pat.MongoStore
	adm                  *admittedPolicyAct
	actor, second, owner auth.Identity
	browser              auth.LoginResult
	target               identity.User
}

func (f *policyRace) check(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}
func newPolicyRace(t *testing.T, adminTarget bool) *policyRace {
	t.Helper()
	st, ctx := valueFormatMongo(t, false)
	ring, signer := accessFixtureKeys(t)
	f := &policyRace{T: t, bdb: otherClient(t, ctx).Database(st.DB().Name()), adm: &admittedPolicyAct{ActKeyRing: ring}}
	var log bytes.Buffer
	f.a, f.aRows = accessPod(t, st.DB(), &log, ring, f.adm, signer, steadyActBudget)
	f.b, f.bRows = accessPod(t, f.bdb, &log, ring, ring, signer, steadyActBudget)
	psaPATReader(f.a, f.aRows)
	psaPATReader(f.b, f.bRows)
	declared := map[string]bool{}
	register := func(address string, admin bool) (auth.Identity, auth.LoginResult) {
		const password = "only-a-synthetic-fixture"
		result, err := f.a.Register(ctx, address, password, "Fixture", "", "ua", "ip")
		f.check(err)
		if admin {
			u, e := f.a.Store().GetUser(ctx, result.User.ID)
			f.check(e)
			u.Provenance.SetPlatformRole(true, time.Now())
			_, e = f.a.Store().PatchUser(ctx, u.ID, identity.UserPatch{IsSuperAdmin: &admin, Provenance: u.Provenance})
			f.check(e)
			declared[u.ID] = true
			result, err = f.b.Login(ctx, address, password, "ua", "ip")
			f.check(err)
		}
		id, e := signer.Verify(result.AccessToken)
		f.check(e)
		if id.IsSuperAdmin != admin {
			t.Fatal("wrong platform role")
		}
		return id, result
	}
	f.actor, _ = register("actor@example.test", true)
	f.second, _ = register("other@example.test", true)
	f.owner, f.browser = register("member@example.test", adminTarget)
	now := time.Now().UTC().Truncate(time.Millisecond)
	f.check(f.a.ArmRecords(ctx, now, declared))
	f.check(f.b.ArmRecords(ctx, now, declared))
	var err error
	f.target, err = f.b.Store().GetUser(ctx, f.owner.UserID)
	f.check(err)
	return f
}
func (f *policyRace) request(id auth.Identity) context.Context {
	f.Helper()
	u, err := f.a.AdmissionStanding(f.Context(), id)
	f.check(err)
	req, err := auth.WithActID(auth.WithAdmission(auth.WithIdentity(f.Context(), id), u), "")
	f.check(err)
	return auth.WithTarget(req, f.target)
}

func (f *policyRace) interrupt(id string, inside bool, other func()) {
	f.Helper()
	competitor := func() {
		other()
		f.adm.outrun = true
	}
	if inside {
		f.a.SetStoreForTest(&policyCommitStore{Store: f.a.Store(), target: id, run: competitor})
	} else {
		f.adm.after = competitor
	}
	f.Cleanup(func() {
		if !f.adm.outrun {
			f.Error("second client never committed")
		}
	})
}

func (f *policyRace) administratorAction(action, competitor string, inside bool) {
	f.Helper()
	ctx := f.Context()
	req := f.request(f.actor)
	before, err := f.b.Store().GetUser(ctx, f.actor.UserID)
	f.check(err)
	f.interrupt(f.actor.UserID, inside, func() {
		if competitor == "signout" {
			end, err := f.b.EndSessionsAndWhatTheyMinted(auth.WithIdentity(ctx, f.actor), f.actor.UserID, f.bRows)
			f.check(err)
			if !end.Raised {
				f.Fatal("session floor did not rise")
			}
			return
		}
		no := false
		if !inside {
			_, _, err := f.b.ChangeAccount(auth.WithTarget(ctx, before), f.second, before, identity.UserPatch{IsSuperAdmin: &no})
			f.check(err)
		} else {
			// Current policy writers serialize on the platform fence.
			// A rolling-upgrade peer can still change platform standing
			// without it. Exercise that writer's independent actor fence.
			f.check(credentialtx.NewMongo(f.bdb).Run(ctx, func(tx context.Context) error {
				u, e := f.b.Store().WriteCredential(tx, before.ID, identity.CredentialWrite{Standing: true})
				if e != nil {
					return e
				}
				u.Provenance.SetPlatformRole(false, time.Now())
				_, e = f.b.Store().PatchUser(tx, u.ID, identity.UserPatch{IsSuperAdmin: &no, Provenance: u.Provenance})
				return e
			}))
		}
		u, e := f.b.Store().GetUser(ctx, before.ID)
		f.check(e)
		if u.IsSuperAdmin || u.StandingStamp <= before.StandingStamp {
			f.Fatal("platform authority still held")
		}
	})
	no, yes, zero := false, true, int64(0)
	switch action {
	case "rule", "age", "break":
		spec := map[string]mfa.PolicySpec{
			"rule":  {Roles: map[string]mfa.RoleRule{"super_admin": {Required: &no}}},
			"age":   {Categories: map[mfa.Category]mfa.CategoryRule{mfa.Credentials: {MaxAgeSeconds: &zero}}},
			"break": {Broken: []mfa.Class{mfa.Symmetric}},
		}[action]
		var result mfa.PolicyView
		result, err = f.a.PutMFAPolicy(req, f.actor, mfa.PlatformScope(), mfa.PolicyChange{Policy: &spec})
		snap, e := mfa.NewMongoStore(f.bdb).PolicySnapshot(ctx, []string{"platform"}, 0)
		f.check(e)
		if result.Scope != "" || len(snap.Current) != 0 || len(snap.Changes) != 0 || !*snap.Effective(mfa.PlatformScope()).Roles["super_admin"].Required {
			f.Fatal("refused platform edit survived")
		}
	case "exemption":
		var result mfa.ExemptionView
		result, err = f.a.PutMFAExemption(req, f.actor, f.target.ID, mfa.ExemptionChange{ExpiresAt: time.Now().Add(time.Hour), Reason: "replacement"})
		row, e := mfa.NewMongoStore(f.bdb).ReadTimeline(ctx, f.target.ID)
		f.check(e)
		if result.Active || row.Exemption.Revision != 0 || row.ExemptionAct != "" {
			f.Fatal("refused exemption survived")
		}
	case "delete":
		orgID := f.target.DefaultOrgID
		_, err = f.a.GrantMutation(req, f.actor, auth.GrantChange{Kind: "delete_org", PlatformOnly: true, BindingFields: []string{orgID}}, func(tx context.Context) error {
			_, e := f.a.MarkOrgForDeletion(tx, orgID, time.Hour)
			return e
		})
		org, e := f.b.Store().GetOrg(ctx, orgID)
		f.check(e)
		if org.PendingDeletion() || org.PurgeAfter != nil {
			f.Fatal("deletion scheduled")
		}
	case "grant":
		_, _, err = f.a.ChangeAccount(req, f.actor, f.target, identity.UserPatch{IsSuperAdmin: &yes})
	case "erase":
		_, err = f.a.EraseUser(req, f.target.ID, auth.EraseOptions{})
	case "reset":
		var result auth.ResetResult
		result, err = f.a.ResetAccount(req, f.actor, f.target)
		if result.Temporary != "" {
			f.Fatal("reset released a replacement")
		}
	default:
		f.Fatal("unknown action")
	}
	if !errors.Is(err, auth.ErrSessionRevoked) && !errors.Is(err, auth.ErrNotDerivable) {
		f.Fatalf("standing refusal expected, got %v after %d late admissions", err, f.adm.late)
	}
	// A retry reads what the competitor changed at its own admission. One
	// admitted on the earlier facts would conflict again until its time ran out.
	if f.adm.late != 0 {
		f.Fatalf("%d attempts were admitted after the competitor committed", f.adm.late)
	}
	after, e := f.b.Store().GetUser(ctx, f.target.ID)
	f.check(e)
	if after.Status != f.target.Status || after.IsSuperAdmin != f.target.IsSuperAdmin || after.CredentialVersion != f.target.CredentialVersion || after.Email != f.target.Email || after.PasswordHash != f.target.PasswordHash {
		f.Fatal("refused operation changed target")
	}
}
func (f *policyRace) disableDuringAddress() {
	f.Helper()
	req := f.request(f.actor)
	f.interrupt(f.target.ID, true, func() {
		status := identity.UserStatusDisabled
		_, _, e := f.b.ChangeAccount(auth.WithTarget(f.Context(), f.target), f.second, f.target, identity.UserPatch{Status: &status})
		f.check(e)
	})
	moved := "moved@example.test"
	_, _, err := f.a.ChangeAccount(req, f.actor, f.target, identity.UserPatch{Email: &moved})
	after, e := f.b.Store().GetUser(f.Context(), f.target.ID)
	f.check(e)
	if !errors.Is(err, auth.ErrCredentialConflict) || after.Status != identity.UserStatusDisabled || after.Email != f.target.Email {
		f.Fatalf("disable did not fence the address change: %v", err)
	}
}
func (f *policyRace) personalAction(outcome string) {
	f.Helper()
	ctx := f.Context()
	team, org, user := f.target.DefaultTeamID, f.target.DefaultOrgID, f.target.ID
	_, err := f.a.PATWrite(ctx, f.owner, team, "new_pat", []string{"owner"}, func(w auth.Write) error {
		a := w.Assurance()
		return f.aRows.Create(w.Context(), pat.Token{ID: "owner", Name: "owner", TokenHash: "synthetic-owner", TeamID: team, UserID: user, CreatedAt: time.Now(), Assurance: &a, ProofStamp: identity.StampProvenance(time.Now(), "pat", user, "owner")})
	})
	f.check(err)
	id := auth.Identity{Credential: auth.CredentialPAT, CredentialID: "owner", UserID: user, TeamID: team, TeamPin: team, OrgID: org, OrgPin: org, Role: identity.RoleOwner}
	req := f.request(id)
	keep := outcome == "browserLogout"
	f.interrupt(user, outcome == "transaction", func() {
		if keep {
			f.check(f.b.Logout(ctx, f.browser.RefreshToken))
			if _, err := f.b.CheckStanding(ctx, f.owner); !errors.Is(err, auth.ErrSessionRevoked) {
				f.Fatal("the browser session still stands")
			}
			return
		}
		_, err := f.b.RemovePAT(ctx, f.bRows, id, user, id.CredentialID, false)
		f.check(err)
		row, e := f.bRows.Get(ctx, id.CredentialID)
		f.check(e)
		if row.Usable(time.Now(), time.Hour) {
			f.Fatal("the PAT still stands")
		}
	})
	yes := true
	scope := mfa.ScopeForTeam(org, team)
	change := mfa.PolicyChange{Policy: &mfa.PolicySpec{Roles: map[string]mfa.RoleRule{"team:viewer": {Required: &yes}}}}
	_, err = f.a.PutMFAPolicy(req, id, scope, change)
	if keep {
		f.check(err)
	} else if !errors.Is(err, auth.ErrTokenRevoked) {
		f.Fatalf("expected revoked PAT refusal, got %v", err)
	}
	snap, e := mfa.NewMongoStore(f.bdb).PolicySnapshot(ctx, []string{scope.PolicyKey()}, 0)
	f.check(e)
	if *snap.Effective(scope).Roles["team:viewer"].Required != keep {
		f.Fatal("unexpected persisted policy")
	}
}
