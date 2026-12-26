package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// TestPolicyCommit exercises real overlapping Mongo writers. Here the two
// pods stop at deterministic points: after admission, or when an aborted
// transaction has run its callback and the act must admit the retry anew.
func TestPolicyStanding(t *testing.T) {
	for _, backend := range []struct {
		name string
		pods atomicPods
	}{{"Memory", memoryActPods}, {"Mongo", mongoActPods}} {
		for _, scenario := range []struct {
			name, competitor string
			actions          []string
			abort            bool
		}{
			{"Control", "", []string{"exemption", "rule", "age", "break", "erase", "delete", "grant", "reset"}, false},
			{"W2200/SignOutAfterAdmission", "signout", []string{"exemption", "rule", "age", "break", "erase", "delete"}, false},
			{"W2401/DemoteAfterAdmission", "demote", []string{"rule", "exemption", "delete", "grant", "reset"}, false},
			{"W2401/Conflict", "demote", []string{"grant", "reset"}, true},
			{"W2602/InTransactionConflict", "signout", []string{"rule"}, true},
			{"W2602/InTransactionConflict", "demote", []string{"exemption"}, true},
		} {
			for _, action := range scenario.actions {
				t.Run(scenario.name+"/"+backend.name+"/"+action, func(t *testing.T) {
					policyStandingCase(t, backend.pods, action, scenario.competitor, scenario.abort)
				})
			}
		}
		for _, outcome := range []string{"revoked", "retry", "browserLogout"} {
			t.Run("W2600/PATWriteConflict/"+backend.name+"/"+outcome, func(t *testing.T) {
				policyPATStanding(t, backend.pods, outcome)
			})
		}
		for _, action := range []string{"SignOut", "PasswordChange", "EraseActor"} {
			for _, stage := range []string{"Before", "After"} {
				t.Run("Tightening/"+backend.name+"/"+stage+"/"+action, func(t *testing.T) {
					policyTighteningBoundary(t, backend.pods, action, stage)
				})
			}
		}
		t.Run("ScopeAndReceipt/"+backend.name, func(t *testing.T) {
			policyScopeAndReceipt(t, backend.pods)
		})
	}
}

// A memory transaction holds a coordinator lock. Abort its staged effects
// (including its receipt) before running the competing pod. The same runner
// also verifies rollback and re-admission on the Mongo backend.
type retryPolicyAct struct {
	credentialtx.Runner
	competitor func()
}

func (r *retryPolicyAct) Run(ctx context.Context, write func(context.Context) error) error {
	if r.competitor == nil {
		return r.Runner.Run(ctx, write)
	}
	staged := false
	err := r.Runner.Run(ctx, func(tx context.Context) error {
		if err := write(tx); err != nil {
			return err
		}
		staged = true
		return credentialtx.ErrConflict
	})
	if staged && errors.Is(err, credentialtx.ErrConflict) {
		run := r.competitor
		r.competitor = nil
		run()
	}
	return err
}

func conflictAfterPolicyWrite(t *testing.T, s *Service, competitor func()) {
	t.Helper()
	r := &retryPolicyAct{Runner: s.records.acts.runner, competitor: competitor}
	s.records.acts.runner = r
	t.Cleanup(func() {
		if r.competitor != nil {
			t.Error("operation did not reach the simulated commit conflict")
		}
	})
}

func policyRequest(t *testing.T, s *Service, id Identity) context.Context {
	t.Helper()
	u, err := s.AdmissionStanding(t.Context(), id)
	checkRecord(t, err)
	req, err := WithActID(WithAdmission(WithIdentity(t.Context(), id), u), "")
	checkRecord(t, err)
	return req
}

func promoteForPolicy(t *testing.T, s *Service, actor Identity, target identity.User) identity.User {
	t.Helper()
	yes := true
	updated, _, err := s.ChangeAccount(WithTarget(t.Context(), target), actor, target, identity.UserPatch{IsSuperAdmin: &yes})
	checkRecord(t, err)
	if !updated.IsSuperAdmin {
		t.Fatal("administrator grant missing")
	}
	return updated
}

func demoteDuringPolicyAct(t *testing.T, s *Service, admin Identity) func() {
	t.Helper()
	ctx := t.Context()
	member, err := s.Register(ctx, "other-admin@example.test", challengeFixturePassword, "Other", "", "ua", "ip")
	checkRecord(t, err)
	u, err := s.store.GetUser(ctx, member.User.ID)
	checkRecord(t, err)
	other := signInForAct(t, s, promoteForPolicy(t, s, admin, u), challengeFixturePassword)
	before, err := s.CheckStanding(ctx, admin)
	checkRecord(t, err)
	return func() {
		no := false
		after, _, err := s.ChangeAccount(WithTarget(ctx, before), other, before, identity.UserPatch{IsSuperAdmin: &no})
		checkRecord(t, err)
		if after.IsSuperAdmin || after.StandingStamp <= before.StandingStamp {
			t.Fatal("demotion did not commit")
		}
	}
}

func policyStandingCase(t *testing.T, pods atomicPods, action, competitor string, retry bool) {
	t.Helper()
	ctx := t.Context()
	a, b, actor, target := pods(t)
	if action == "erase" {
		target = promoteForPolicy(t, b, actor, target)
	}
	var interrupt func()
	switch competitor {
	case "signout":
		interrupt = func() { signOutEverywhere(t, b, actor) }
	case "demote":
		interrupt = demoteDuringPolicyAct(t, b, actor)
	}
	req := WithTarget(policyRequest(t, a, actor), target)
	if retry {
		conflictAfterPolicyWrite(t, a, interrupt)
	} else if interrupt != nil {
		betweenAdmissionAndWrite(t, a, interrupt)
	}
	allowed := interrupt == nil
	var err error
	switch action {
	case "exemption":
		change := mfa.ExemptionChange{ExpiresAt: time.Now().Add(time.Hour), Reason: "temporary replacement"}
		var view mfa.ExemptionView
		view, err = a.PutMFAExemption(req, actor, target.ID, change)
		if view.Active != allowed {
			t.Fatal("unexpected exemption response")
		}
		row, e := b.records.store.ReadTimeline(ctx, target.ID)
		checkRecord(t, e)
		if (row.Exemption.Revision == 1) != allowed || (!allowed && (!row.Exemption.ExpiresAt.IsZero() || row.ExemptionAct != "")) {
			t.Fatal("unexpected stored exemption")
		}
	case "rule", "age", "break":
		no, zero := false, int64(0)
		proposal := map[string]mfa.PolicySpec{
			"rule":  {Roles: map[string]mfa.RoleRule{"super_admin": {Required: &no}}},
			"age":   {Categories: map[mfa.Category]mfa.CategoryRule{mfa.Credentials: {MaxAgeSeconds: &zero}}},
			"break": {Broken: []mfa.Class{mfa.Symmetric}},
		}[action]
		var view mfa.PolicyView
		view, err = a.PutMFAPolicy(req, actor, mfa.PlatformScope(), mfa.PolicyChange{Policy: &proposal})
		rows, e := b.records.store.PolicySnapshot(ctx, []string{"platform"}, 0)
		checkRecord(t, e)
		effective := rows.Effective(mfa.PlatformScope())
		if !allowed {
			if view.Scope != "" || len(rows.Current) != 0 || len(rows.Changes) != 0 ||
				!*effective.Roles["super_admin"].Required || *effective.Categories[mfa.Credentials].MaxAgeSeconds == 0 || len(effective.Broken) != 0 {
				t.Fatal("refusal returned or committed policy data")
			}
		} else if view.Revision != 1 || len(rows.Changes) != 1 ||
			(action == "rule" && *effective.Roles["super_admin"].Required) ||
			(action == "age" && *effective.Categories[mfa.Credentials].MaxAgeSeconds != 0) ||
			(action == "break" && (len(effective.Broken) != 1 || effective.Broken[0] != mfa.Symmetric)) {
			t.Fatalf("positive policy control failed: %v", err)
		}
	case "delete":
		key := target.DefaultOrgID
		_, err = a.GrantMutation(req, actor, GrantChange{Kind: "delete_org", PlatformOnly: true, BindingFields: []string{key}}, func(tx context.Context) error {
			_, e := a.MarkOrgForDeletion(tx, key, time.Hour)
			return e
		})
		org, e := b.store.GetOrg(ctx, key)
		checkRecord(t, e)
		if org.PendingDeletion() != allowed || (org.PurgeAfter != nil) != allowed {
			t.Fatalf("unexpected organization deletion state: %v", err)
		}
	case "erase", "grant", "reset":
		switch action {
		case "erase":
			_, err = a.EraseUser(req, target.ID, EraseOptions{})
		case "grant":
			yes := true
			_, _, err = a.ChangeAccount(req, actor, target, identity.UserPatch{IsSuperAdmin: &yes})
		case "reset":
			var result ResetResult
			result, err = a.ResetAccount(req, actor, target)
			if (result.Temporary != "") != allowed {
				t.Fatal("unexpected reset delivery")
			}
		}
		after, e := b.store.GetUser(ctx, target.ID)
		checkRecord(t, e)
		if !allowed {
			if after.Status != target.Status || after.IsSuperAdmin != target.IsSuperAdmin ||
				after.Email != target.Email || after.CredentialVersion != target.CredentialVersion || after.PasswordHash != target.PasswordHash {
				t.Fatal("refused operation changed the target")
			}
		} else if (action == "erase" && after.Status != identity.UserStatusErased) ||
			(action == "grant" && !after.IsSuperAdmin) || (action == "reset" && !after.Provenance.Marked) {
			t.Fatalf("positive account control failed: %v", err)
		}
	default:
		t.Fatal("unrecognized action")
	}
	if allowed {
		checkRecord(t, err)
	} else if !errors.Is(err, ErrSessionRevoked) && !errors.Is(err, ErrNotDerivable) {
		t.Fatalf("expected a standing refusal, got %v", err)
	}
	_, found, e := b.records.acts.history.lookup(ctx, ActID(req), true)
	checkRecord(t, e)
	// Successful erasure also scrubs the target's receipts, including its own.
	if found != (allowed && action != "erase") {
		t.Fatal("unexpected act receipt")
	}
}

func policyPATStanding(t *testing.T, pods atomicPods, outcome string) {
	t.Helper()
	ctx := t.Context()
	a, b, _, owner := pods(t)
	login, err := a.Login(ctx, owner.Email, challengeFixturePassword, "ua", "ip")
	checkRecord(t, err)
	browser, err := a.signer.Verify(login.AccessToken)
	checkRecord(t, err)
	// Exercise auth's PATReader and PATWriter seam. The concrete concurrent
	// PAT document update is exercised against Mongo in TestPolicyCommit.
	personal := partialPersonalRow(t, a, browser)
	row := a.writePAT.(*partialPAT)
	row.row.ID, row.row.TeamID = personal.CredentialID, personal.TeamPin
	req := policyRequest(t, a, personal)
	revoke := func() {
		n, e := row.RevokeAllByUser(ctx, owner.ID, time.Now())
		checkRecord(t, e)
		if n != 1 {
			t.Fatal("PAT was not revoked")
		}
	}
	switch outcome {
	case "revoked":
		betweenAdmissionAndWrite(t, a, revoke)
	case "retry":
		conflictAfterPolicyWrite(t, a, revoke)
	case "browserLogout":
		betweenAdmissionAndWrite(t, a, func() { checkRecord(t, b.Logout(ctx, login.RefreshToken)) })
	}
	yes := true
	scope := mfa.ScopeForTeam(owner.DefaultOrgID, owner.DefaultTeamID)
	change := mfa.PolicyChange{Policy: &mfa.PolicySpec{Roles: map[string]mfa.RoleRule{"team:viewer": {Required: &yes}}}}
	_, err = a.PutMFAPolicy(req, personal, scope, change)
	if outcome == "browserLogout" {
		checkRecord(t, err)
		if _, e := b.CheckStanding(ctx, browser); !errors.Is(e, ErrSessionRevoked) {
			t.Fatal("browser session still active")
		}
		relax := mfa.PolicyChange{Revision: 1, Policy: &mfa.PolicySpec{}}
		if _, e := a.PutMFAPolicy(policyRequest(t, a, personal), personal, scope, relax); !errors.Is(e, ErrStepUp) || StepUpCategory(e) != mfa.SignInConfig {
			t.Fatalf("expected a fresh sign-in policy proof, got %v", e)
		}
	} else if !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("expected PAT revocation, got %v", err)
	}
	rows, err := b.records.store.PolicySnapshot(ctx, []string{scope.PolicyKey()}, 0)
	checkRecord(t, err)
	if *rows.Effective(scope).Roles["team:viewer"].Required != (outcome == "browserLogout") {
		t.Fatal("unexpected tightening by a personal access token")
	}
}

// A committed tightening survives loss of standing. Its protected response does not.
type afterPolicyCommit struct {
	credentialtx.Runner
	after func()
}

func (r *afterPolicyCommit) Run(ctx context.Context, write func(context.Context) error) error {
	err := r.Runner.Run(ctx, write)
	if err == nil && r.after != nil {
		run := r.after
		r.after = nil
		run()
	}
	return err
}

func policyTighteningBoundary(t *testing.T, pods atomicPods, action, stage string) {
	t.Helper()
	a, b, actor, member := pods(t)
	refusal := ErrSessionRevoked
	compete := func() { signOutEverywhere(t, b, actor) }
	switch action {
	case "PasswordChange":
		compete = func() {
			_, err := b.ChangePassword(WithIdentity(t.Context(), actor), actor.UserID, challengeFixturePassword, replacementPassword, "ua", "ip")
			checkRecord(t, err)
		}
	case "EraseActor":
		admin := actor
		member = promoteForPolicy(t, b, admin, member)
		actor = signInForAct(t, a, member, challengeFixturePassword)
		compete = func() {
			_, err := b.EraseUser(WithIdentity(t.Context(), admin), actor.UserID, EraseOptions{})
			checkRecord(t, err)
		}
		refusal = ErrAccountErased
	}
	req := policyRequest(t, a, actor)
	committed := stage == "After"
	if committed {
		r := &afterPolicyCommit{Runner: a.records.acts.runner, after: compete}
		a.records.acts.runner = r
		t.Cleanup(func() {
			if r.after != nil {
				t.Error("operation did not reach commit")
			}
		})
	} else {
		betweenAdmissionAndWrite(t, a, compete)
	}
	yes := true
	change := mfa.PolicyChange{Policy: &mfa.PolicySpec{Roles: map[string]mfa.RoleRule{"team:viewer": {Required: &yes}}}}
	view, err := a.PutMFAPolicy(req, actor, mfa.PlatformScope(), change)
	if (view.CommittedRevision == 1) != committed || view.Revision != 0 || len(view.Effective.Roles) != 0 {
		t.Fatal("audit receipt and protected data not separated")
	}
	if !errors.Is(err, refusal) || view.Scope != "" {
		t.Fatalf("expected a standing refusal without a protected response, got %v", err)
	}
	rows, err := b.records.store.PolicySnapshot(t.Context(), []string{"platform"}, 0)
	checkRecord(t, err)
	wantRows := 0
	if committed {
		wantRows = 1
	}
	if len(rows.Current) != wantRows || len(rows.Changes) != wantRows ||
		*rows.Effective(mfa.PlatformScope()).Roles["team:viewer"].Required != committed {
		t.Fatal("loss of standing and policy commit were not ordered")
	}
}

// The protected projection can be read later than the write. Its
// revision must never be attributed to an earlier actor in the audit.
func TestPolicyExemptionReceipt(t *testing.T) {
	for _, tc := range []struct {
		name string
		pods atomicPods
	}{{"Memory", memoryActPods}, {"Mongo", mongoActPods}} {
		for _, revoke := range []bool{false, true} {
			name := "Superseded"
			if revoke {
				name = "SignedOut"
			}
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				a, b, actor, target := tc.pods(t)
				req := policyRequest(t, a, actor)
				after := func() {
					if revoke {
						signOutEverywhere(t, b, actor)
						return
					}
					_, err := b.PutMFAExemption(policyRequest(t, b, actor), actor, target.ID, mfa.ExemptionChange{Revision: 1, Revoke: true})
					checkRecord(t, err)
				}
				a.records.acts.runner = &afterPolicyCommit{Runner: a.records.acts.runner, after: after}
				v, err := a.PutMFAExemption(req, actor, target.ID, mfa.ExemptionChange{ExpiresAt: time.Now().Add(time.Hour), Reason: "temporary"})
				if v.CommittedRevision != 1 {
					t.Fatal("audit revision did not identify original grant")
				}
				if revoke {
					if !errors.Is(err, ErrSessionRevoked) || v.Reason != "" || v.Revision != 0 {
						t.Fatal("protected data returned after sign-out")
					}
				} else if err != nil || v.Revision != 2 || v.Active {
					t.Fatal("did not return the live projection")
				}
			})
		}
	}
}

func policyScopeAndReceipt(t *testing.T, pods atomicPods) {
	t.Helper()
	a, b, actor, member := pods(t)
	self := mfa.ExemptionChange{ExpiresAt: time.Now().Add(time.Hour), Reason: "replacement"}
	if _, err := a.PutMFAExemption(policyRequest(t, a, actor), actor, actor.UserID, self); !errors.Is(err, ErrNotDerivable) {
		t.Fatal("self exemption accepted")
	}
	owner := signInForAct(t, a, member, challengeFixturePassword)
	req := policyRequest(t, a, owner)
	scope := mfa.ScopeForTeam(member.DefaultOrgID, member.DefaultTeamID)
	org := mfa.ScopeForOrg(member.DefaultOrgID)
	for _, valid := range []mfa.Scope{scope, org} {
		if _, err := a.GetMFAPolicy(req, owner, valid); err != nil {
			t.Fatalf("owner denied: %v", err)
		}
	}
	wrong := mfa.ScopeForTeam("wrong-org", member.DefaultTeamID)
	for _, invalid := range []mfa.Scope{wrong, mfa.PlatformScope()} {
		if _, err := a.GetMFAPolicy(req, owner, invalid); !errors.Is(err, ErrNotDerivable) {
			t.Fatal("invalid authority accepted")
		}
	}
	yes := true
	change := mfa.PolicyChange{Policy: &mfa.PolicySpec{Roles: map[string]mfa.RoleRule{"team:viewer": {Required: &yes}}}}
	first, err := a.PutMFAPolicy(req, owner, scope, change)
	checkRecord(t, err)
	again, err := b.PutMFAPolicy(req, owner, scope, change)
	checkRecord(t, err)
	if first.Revision != 1 || !again.Replayed || again.Revision != first.Revision {
		t.Fatal("same request did not recover its receipt")
	}
	changed := mfa.PolicyChange{Policy: &mfa.PolicySpec{Methods: []mfa.Kind{}}}
	if _, err := b.PutMFAPolicy(req, owner, scope, changed); !errors.Is(err, ErrIdempotencyKeyMismatch) {
		t.Fatal("receipt did not bind the method set")
	}
	signOutEverywhere(t, b, owner)
	if view, err := a.PutMFAPolicy(req, owner, scope, change); !errors.Is(err, ErrSessionRevoked) || view.Scope != "" {
		t.Fatal("revoked caller received a protected replay")
	}
}
