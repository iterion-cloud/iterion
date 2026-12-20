package mfa

import (
	"slices"
	"time"
)

// Action identifies a server-selected operation. Destination records the
// actual resource even when a platform override changes the landing scope.
// It contains no request body, user-supplied challenge or bearer.
type Action struct {
	Operation        string
	Target           string
	Scope            Scope
	Destination      Scope
	Use              Use
	Category         Category
	Act              Act
	Always           bool
	Grant            string
	Authority        string
	TeamVersion      int64
	OrgVersion       int64
	AuthorityVersion int64
	ExcludeProviders []string
	ExcludeAnchors   Anchors
}

// Grant names the minimum permission the operation requires. The selected
// authority is recorded separately and must survive until commit.
const (
	PinnedMember     = "pinned_member"
	MeetBinding      = "meet_binding"
	Manage           = "manage"
	ManageOrg        = "manage_org"
	Own              = "own"
	View             = "view"
	Participate      = "participate"
	EditConfig       = "edit_config"
	EditBots         = "edit_bots"
	AcceptInvitation = "accept_invitation"
	RequirePlatform  = "require_platform"
)

func (a Action) Clone() Action {
	a.ExcludeProviders = slices.Clone(a.ExcludeProviders)
	a.ExcludeAnchors = slices.Clone(a.ExcludeAnchors)
	return a
}

func (a Action) Equal(b Action) bool {
	return a.Operation == b.Operation && a.Target == b.Target && a.Scope == b.Scope &&
		a.Destination == b.Destination && a.Use == b.Use && a.Category == b.Category &&
		a.Act == b.Act && a.Always == b.Always && a.Grant == b.Grant && a.Authority == b.Authority &&
		a.TeamVersion == b.TeamVersion && a.OrgVersion == b.OrgVersion && a.AuthorityVersion == b.AuthorityVersion &&
		slices.Equal(a.ExcludeProviders, b.ExcludeProviders) && slices.Equal(a.ExcludeAnchors, b.ExcludeAnchors)
}

func (a Action) matches(r Request) bool {
	return a.Operation != "" && a.Target != "" && a.Scope == r.Scope && a.Use == r.Use &&
		a.Category == r.Category && a.Act == r.Act && slices.Equal(a.ExcludeProviders, r.ExcludeProviders) &&
		slices.Equal(a.ExcludeAnchors, r.ExcludeAnchors)
}

// StepUpAge distinguishes a resolved zero (no age) from the absence of a
// policy. Before activation the earlier mandatory acts keep their cap.
func (r Request) StepUpAge() time.Duration {
	age, _ := r.Category.MaximumAge()
	if r.StepUpArmed && r.Category != "" && r.Policy.ageCategory == r.Category || r.Policy.MaximumAge > 0 && (age == 0 || r.Policy.MaximumAge < age) {
		return r.Policy.MaximumAge
	}
	return age
}

// interactiveCandidates projects the actual gate on an independent copy.
// A primary can also start a fresh pair. Once one was verified, only the
// completing factor is offered. No projection applies a change or use.
func (g Gate) interactiveCandidates(r Request) []string {
	if len(r.Verified) > 1 || len(r.Verified) == 1 && !r.Verified[0].Method.primary() {
		return nil
	}
	e := evaluation{Request: r, gate: g}
	allowed := func(c Credential) bool {
		return !c.Unusable && !c.Unproven && !e.excluded(c.Proof(r.Now)) &&
			(c.Method != KindRecovery || r.Category == AccountSecurity) && c.Method != KindStandIn
	}
	project := func(proofs ...Proof) bool {
		trial := r
		trial.Verified = proofs
		test := evaluation{Request: trial, gate: g}
		if !test.prepare() {
			return false
		}
		d := test.decide()
		return d.Outcome == Full || r.Use == Enroll && d.Outcome == Restricted && d.Verdict.Authority().Met
	}
	var choices []string
	var starts, completions []Proof
	for _, c := range r.Account.Credentials {
		if !allowed(c) || len(r.Verified) > 0 && c.Method.primary() {
			continue
		}
		proof := c.Proof(r.Now)
		proof.AssertedTime = c.Method == KindLink
		if project(proof) {
			if len(r.Verified) == 0 {
				choices = append(choices, c.ID)
			}
			// When no binding applies, a factor that works alone needs no
			// primary. A different factor may still need Rule 5.
			if c.Method.primary() || r.Use == Enroll || len(r.Policy.Binding) == 0 {
				continue
			}
		}
		switch {
		case c.Method.primary():
			starts = append(starts, proof)
		case len(r.Verified) == 0:
			completions = append(completions, proof)
		case project(r.Verified[0], proof):
			choices = append(choices, c.ID)
		}
	}
	for _, primary := range starts {
		for _, factor := range completions {
			if project(primary, factor) {
				choices = append(choices, primary.FactorID)
				break
			}
		}
	}
	slices.Sort(choices)
	return choices
}
