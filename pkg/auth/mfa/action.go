package mfa

import (
	"slices"
	"strings"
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
	// Untainted counts no proof that sits on an anchor: an act that widens
	// what a provider's ID tokens assert (ADR-191 §3). Like TakesOthers, it
	// is stored only when set: a flow is spent by an exact match of its
	// stored binding, which a binary without the field wrote or matches.
	Untainted bool `bson:"untainted,omitempty"`
	// TakesOthers marks an act that takes a source of protection from
	// another account than the actor's: a primary credential's proof alone
	// never makes it, whatever the actor holds (ADR-191 §3).
	TakesOthers bool `bson:"takesothers,omitempty"`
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
	// ManageGateway administers the LLM gateway at the action's scope: what
	// Manage takes there, or the gateway's own role (ADR-196).
	ManageGateway = "manage_gateway"
)

func (a Action) Clone() Action {
	a.ExcludeProviders = slices.Clone(a.ExcludeProviders)
	a.ExcludeAnchors = slices.Clone(a.ExcludeAnchors)
	return a
}

// Exclude counts no proof made through the provider slug, nor one that sits
// on anchor when there is one.
func (a *Action) Exclude(slug, anchor string) {
	a.ExcludeProviders = append(slices.Clone(a.ExcludeProviders), slug)
	slices.Sort(a.ExcludeProviders)
	a.ExcludeProviders = slices.Compact(a.ExcludeProviders)
	if anchor != "" {
		a.ExcludeAnchors = Union(a.ExcludeAnchors, Anchors{anchor})
	}
}

// ExcludeProvider excludes the provider k names, with its anchor for an
// org's provider, and reports whether k names one.
func (a *Action) ExcludeProvider(k ProviderKey) bool {
	_, slug, deployment, ok := k.Parse()
	if !ok {
		return false
	}
	anchor := string(k)
	if deployment {
		anchor = ""
	}
	a.Exclude(slug, anchor)
	return true
}

func (a Action) Equal(b Action) bool {
	return a.Operation == b.Operation && a.Target == b.Target && a.Scope == b.Scope &&
		a.Destination == b.Destination && a.Use == b.Use && a.Category == b.Category &&
		a.Act == b.Act && a.Always == b.Always && a.Grant == b.Grant && a.Authority == b.Authority &&
		a.TeamVersion == b.TeamVersion && a.OrgVersion == b.OrgVersion && a.AuthorityVersion == b.AuthorityVersion &&
		slices.Equal(a.ExcludeProviders, b.ExcludeProviders) && slices.Equal(a.ExcludeAnchors, b.ExcludeAnchors) &&
		a.Untainted == b.Untainted && a.TakesOthers == b.TakesOthers
}

func (a Action) matches(r Request) bool {
	return a.Operation != "" && a.Target != "" && a.Scope == r.Scope && a.Use == r.Use &&
		a.Category == r.Category && a.Act == r.Act && slices.Equal(a.ExcludeProviders, r.ExcludeProviders) &&
		slices.Equal(a.ExcludeAnchors, r.ExcludeAnchors) && a.Untainted == r.Untainted && a.TakesOthers == r.TakesOthers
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

// candidates are the interactive candidates of the gate, projected on an
// independent copy. A primary can start a fresh sequence, and only as its
// first answer. A factor is offered that completes the answers verified so
// far, or leads to completion through further factors, which a
// continuation asks in turn; no set explored verifies more than s.limit
// proofs (MaxFurtherAnswers beside the verified ones). No projection
// applies a change or use.
func (s *search) candidates(r Request) []string {
	e := evaluation{Request: r, gate: s.gate}
	allowed := func(c Credential) bool {
		return !c.Unusable && !c.Unproven && !e.excluded(c.Proof(r.Now)) &&
			(c.Method != KindRecovery || r.Category == AccountSecurity) && c.Method != KindStandIn
	}
	project := func(proofs ...Proof) bool { return s.completes(r, proofs) }
	answered := func(proofs []Proof, c Credential) bool {
		return slices.ContainsFunc(proofs, func(p Proof) bool { return p.FactorID == c.ID })
	}
	// reaches reports whether further factors beside proofs complete in a
	// set that needs the answer need: without it the set would not
	// complete, so a continuation never asks an answer another one makes
	// superfluous. It explores one credential of each profile at each
	// step: credentials of one profile are interchangeable, so sets with
	// the same profiles reach alike and each is searched once per search.
	// The pool is sorted by ID, so the credential explored for a profile is
	// its first unanswered one.
	visited(len(r.Account.Credentials))
	pool := slices.DeleteFunc(slices.Clone(r.Account.Credentials), func(c Credential) bool {
		return !allowed(c) || c.Method.primary()
	})
	visited(len(pool))
	slices.SortFunc(pool, func(a, b Credential) int { return strings.Compare(a.ID, b.ID) })
	var reaches func(proofs []Proof, need string) bool
	reaches = func(proofs []Proof, need string) bool {
		if len(proofs) >= s.limit {
			return false
		}
		key := s.profiles.set(proofs, need)
		if found, ok := s.reached[key]; ok {
			return found
		}
		s.reached[key] = false // a search never re-enters its own set
		explored := map[string]bool{}
		visited(len(pool))
		for _, c := range pool {
			if answered(proofs, c) || explored[s.profiles.byID[c.ID]] {
				continue
			}
			explored[s.profiles.byID[c.ID]] = true
			next := append(slices.Clone(proofs), e.projected(c))
			if project(next...) {
				if !project(slices.DeleteFunc(slices.Clone(next), func(p Proof) bool { return p.FactorID == need })...) {
					s.reached[key] = true
					return true
				}
				continue
			}
			if reaches(next, need) {
				s.reached[key] = true
				return true
			}
		}
		return false
	}
	var choices []string
	var starts, completions []Proof
	visited(len(r.Account.Credentials))
	for _, c := range r.Account.Credentials {
		// A credential already verified is never offered again: every trial
		// that names it twice fails prepare, which takes each proof once.
		if !allowed(c) || len(r.Verified) > 0 && c.Method.primary() {
			continue
		}
		proof := e.projected(c)
		if len(r.Verified) == 0 && project(proof) {
			choices = append(choices, c.ID)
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
			if reaches([]Proof{proof}, c.ID) {
				choices = append(choices, c.ID)
			}
		default:
			// Beside answers already verified, the factor is judged with
			// them.
			next := append(slices.Clone(r.Verified), proof)
			if project(next...) || reaches(next, c.ID) {
				choices = append(choices, c.ID)
			}
		}
	}
	for _, primary := range starts {
		for _, factor := range completions {
			if project(primary, factor) || reaches([]Proof{primary, factor}, primary.FactorID) {
				choices = append(choices, primary.FactorID)
				break
			}
		}
	}
	slices.Sort(choices)
	return slices.Compact(choices)
}
