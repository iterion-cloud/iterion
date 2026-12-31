package mfa

import (
	"slices"
	"time"
)

// Act identifies the writes which must ask for proof before general
// step-ups are armed. Admin targets are read afresh in the transaction.
type Act string

const (
	IssueRecoveryCodes Act = "issue_recovery_codes"
	RemoveFactor       Act = "remove_factor"
	AdminReset         Act = "admin_reset"
	WritePlatformRole  Act = "write_platform_role"
	ChangeAdminStatus  Act = "change_admin_status"
	ChangeAdminAddress Act = "change_admin_address"
	EraseAdmin         Act = "erase_admin"
	EndOtherSessions   Act = "end_other_sessions"
)

// Request is assembled from trusted store and verifier results, never
// from access-token display claims. Verified contains only this challenge.
// The service validates the root, expiration and generation against the
// primary before evaluation and again at the write.
type Request struct {
	AccountID    string
	Generation   int64
	Root         string
	Use          Use
	Scope        Scope
	Account      Account
	Policy       Policy
	Carried      Assurance
	Verified     []Proof
	Now          time.Time
	RecordsArmed bool
	StepUpArmed  bool
	// Signals are the risk signals the deployment observed for this opening;
	// Risk is set from them and the effective rules when the policy is
	// resolved (resolvePolicy), or directly by a gate caller.
	Signals RiskSignals
	// RiskFailed marks that the evaluator could not answer; Risk is then
	// true whatever the configured rules. RiskFixed pins a risk verdict
	// resolved at opening (for challenge verification); Risk is kept as is.
	RiskFailed bool
	RiskFixed  bool
	Risk       bool
	// CheckOnly identifies preliminary admission or the restricted
	// account replacement after an enrollment proof. Enrollment itself
	// still requires its own verdict.
	CheckOnly Operation
	Action    Action
	Revoked   bool
	PAT       bool

	Category         Category
	Act              Act
	TargetAdmin      bool
	TargetEnrolled   bool
	ExcludeProviders []string
	ExcludeAnchors   Anchors
	// Untainted and TakesOthers are the action's (Action).
	Untainted   bool
	TakesOthers bool

	// projection marks a trial of the offer searches: its verified proofs
	// may carry projected evidence (evaluation.projected), which every
	// other evaluation refuses. Only this package sets it.
	projection bool
}

// Decision is a transaction plan. When it grants, the caller must commit
// every change and consumption before publishing the credential. ReplaceRoot
// requires moving the old lineage's links and retiring the old root.
type Decision struct {
	Outcome    Outcome
	Verdict    Verdict
	Candidates []string
	// Alone lists, among Candidates, the links whose projected proof alone
	// meets what the landing asks (a multi-factor link): a sign-in's ticket
	// offers them beside a primary that carries no mail (opensLink). It is
	// sorted and compacted, every member a link credential in Candidates.
	Alone       []string
	Changes     []Change
	Consume     []string
	ReplaceRoot bool
	ClearSticky bool
}

type evaluation struct {
	Request
	gate Gate
	// memo holds what the evaluation reads of its account, computed once
	// per account state (see memo); nil before prepare.
	memo *memo
	// outcomeOnly marks an evaluation whose caller reads its outcome and
	// verdict, never the candidates of a decision that asks: the landing
	// then judges whether it asks without listing Rule 10's offers (see
	// landingNeed).
	outcomeOnly bool
}

// Evaluate judges r. An interactive step-up or enrolment that asks for an
// answer (step_up_required with an operation) carries no candidates: what a
// ticket accepts is Answerable's to list, and only its offer search reads
// them. Every other decision carries the candidates the evaluation names.
func Evaluate(r Request) Decision { return compiled.Evaluate(r) }

func (g Gate) Evaluate(r Request) Decision {
	d := g.judge(r, interactive(r))
	if interactive(r) && d.Outcome == StepUpRequired {
		d.Candidates = nil
	}
	return d
}

// interactive reports a request whose asking decision carries the
// candidates of the offer search (search.evaluate), never the evaluation's
// own: an interactive step-up or enrolment.
func interactive(r Request) bool {
	return !r.PAT && r.Action.Operation != "" && (r.Use == StepUp || r.Use == Enroll)
}

// decision is the evaluation of r: its outcome, its verdict, and the
// candidates the evaluation itself names, before any offer search.
func (g Gate) decision(r Request) Decision { return g.judge(r, false) }

// judge evaluates r; outcomeOnly drops the candidates of a decision that
// asks, which the caller never reads, and keeps its outcome and verdict.
func (g Gate) judge(r Request, outcomeOnly bool) Decision {
	return g.judgeWith(r, outcomeOnly, &memo{})
}

// judgeWith is judge reading the account through m, set once prepare is
// done. A nil m reads the account afresh at every step: the memo never
// changes a decision, so the two evaluations decide alike.
func (g Gate) judgeWith(r Request, outcomeOnly bool, m *memo) Decision {
	e := evaluation{Request: r, gate: g, outcomeOnly: outcomeOnly}
	if !e.prepare() {
		return Decision{Outcome: Refused}
	}
	e.memo = m
	return e.decide()
}

// memo is what an evaluation reads of its account, each computed at most
// once for one account state: the credential index, the account trust (a
// walk of every primary), whether the account is enrolled, whether it holds
// a second factor a requirement accepts, and the holds (awards) naming each
// credential. Each depends on the evaluation's account, policy and time
// alone; decide starts a new memo when it applies the re-anchoring changes,
// so every read after that sees the changed credentials. One evaluation
// thus walks its account a bounded number of times, where each counted
// proof or pair otherwise walks it again.
type memo struct {
	index      map[string]int
	trust      Anchors
	trustRead  bool
	enrolled   int8
	heldSecond map[Requirement]bool
	awards     map[string][]Award
}

// find is Account.find through the memo's index.
func (e evaluation) find(id string) (Credential, bool) {
	if e.memo == nil {
		return e.Account.find(id)
	}
	if e.memo.index == nil {
		visited(len(e.Account.Credentials))
		e.memo.index = make(map[string]int, len(e.Account.Credentials))
		for i, c := range e.Account.Credentials {
			if _, ok := e.memo.index[c.ID]; !ok {
				e.memo.index[c.ID] = i
			}
		}
	}
	visited(1)
	i, ok := e.memo.index[id]
	if !ok {
		return Credential{}, false
	}
	return e.Account.Credentials[i], true
}

// accountTrust is Account.AccountTrust, read once per account state.
func (e evaluation) accountTrust() Anchors {
	if e.memo == nil {
		return e.Account.AccountTrust()
	}
	if !e.memo.trustRead {
		e.memo.trust, e.memo.trustRead = e.Account.AccountTrust(), true
	}
	return e.memo.trust
}

// enrolled is Account.Enrolled, read once per account state.
func (e evaluation) enrolled() bool {
	if e.memo == nil {
		return e.Account.Enrolled()
	}
	if e.memo.enrolled == 0 {
		e.memo.enrolled = 1
		if e.Account.Enrolled() {
			e.memo.enrolled = 2
		}
	}
	return e.memo.enrolled == 2
}

// protected is Account.Protected through the memo.
func (e evaluation) protected() bool {
	return e.Account.Marked || e.Account.Sticky || e.enrolled() || len(e.Account.FlaggedSources()) > 0
}

// awardsOf lists the holds of the policy naming the credential id: an award
// names only the credential of its ID (Award.names), so a proof's holds
// are among them.
func (e evaluation) awardsOf(id string) []Award {
	if e.memo == nil {
		return e.Policy.awards
	}
	if e.memo.awards == nil {
		e.memo.awards = make(map[string][]Award, len(e.Policy.awards))
		for _, a := range e.Policy.awards {
			e.memo.awards[a.ID] = append(e.memo.awards[a.ID], a)
		}
	}
	return e.memo.awards[id]
}

func (e *evaluation) prepare() bool {
	countEvaluation()
	if e.Generation < 0 || e.AccountID == "" || e.Root == "" || !e.Scope.Valid() || e.Now.IsZero() || e.Account.Disabled || e.Revoked {
		return false
	}
	if e.Policy.Minimum != "" && e.Policy.Minimum.rank() == 0 || e.Policy.MaximumAge < 0 {
		return false
	}
	for _, req := range e.Policy.Binding {
		if !req.Scope.Valid() || !e.Scope.includes(req.Scope) || req.Minimum.rank() == 0 {
			return false
		}
	}
	if e.PAT && (e.Use == Open || e.Use == Renew || e.Use == Enroll || len(e.Verified) > 0) {
		return false
	}
	switch e.Use {
	case Open:
		if len(e.Verified) == 0 || !e.Verified[0].Method.primary() ||
			e.Carried.Version != 0 || len(e.Carried.Proofs) > 0 {
			return false
		}
	case Renew, Rescope, Check, Replace:
		if len(e.Verified) > 0 {
			return false
		}
	case StepUp, Enroll:
	default:
		return false
	}
	if !e.prepareCategory() || (e.Action.Operation != "" && !e.Action.matches(e.Request)) {
		return false
	}
	if e.PAT && e.Use == StepUp && (!e.StepUpArmed || e.Act != "" || e.StepUpAge() != 0 || !e.Action.matches(e.Request)) {
		return false
	}
	if e.Use != Open && !e.storedValid() {
		return false
	}
	if !e.RecordsArmed {
		e.Account.Marked = false
	}

	ids := make(map[string]bool, len(e.Account.Credentials))
	visited(len(e.Account.Credentials))
	for _, c := range e.Account.Credentials {
		if c.ID == "" || ids[c.ID] || c.Method == KindStandIn {
			return false
		}
		ids[c.ID] = true
	}
	for i, p := range e.Verified {
		if !ids[p.FactorID] || p.At.IsZero() || p.At.After(e.Now) {
			return false
		}
		delete(ids, p.FactorID)
		c, _ := e.find(p.FactorID)
		if c.Unusable || c.Version != p.FactorVersion || c.Method != p.Method || !p.Anchors.Equal(c.Anchors) ||
			(c.ProviderAnchor != "" && !c.Anchors.Contains(c.ProviderAnchor)) {
			return false
		}
		if !e.accepted(c.Proof(p.At), PlatformScope()) {
			return false
		}
		// Evidence rides only on a link proof, in its minted shape, of the
		// provider and trust key of the verified credential; projected
		// evidence only in a trial of the offer searches.
		if ev := p.IdP; ev != nil && (c.Method != KindLink || !ev.valid() || ev.Provider != c.Provider ||
			ev.TrustKey != LinkKey(c.Provider, c.ProviderAnchor) || ev.Projected && !e.projection) {
			return false
		}
		if i == 0 {
			e.Verified = cloneProofs(e.Verified)
		}
		// Take all decision fields from the verified credential's current
		// row. In particular a link can never assert itself as a factor.
		q := c.Proof(p.At)
		q.IdP = p.IdP.Clone()
		q.AssertedTime = p.AssertedTime
		q.Replaced = p.Replaced
		q.Opening = e.Use == Open
		q.Challenge = e.Carried.lastChallenge() + 1
		if q.Challenge <= 0 {
			return false
		}
		e.Verified[i] = q
	}
	return true
}

func (e *evaluation) prepareCategory() bool {
	if e.Use == Enroll {
		if !e.RecordsArmed || e.Scope != AccountScope() || e.Act != "" {
			return false
		}
		e.Category = AccountSecurity
		return true
	}
	if e.Use != StepUp {
		return e.Category == "" && e.Act == ""
	}
	switch e.Act {
	case "":
		if e.Action.Operation == MeetBinding {
			return e.Category == "" && !e.PAT && len(e.Policy.Binding) > 0
		}
		if _, ok := e.Category.MaximumAge(); !ok {
			return false
		}
	case IssueRecoveryCodes, RemoveFactor:
		if !e.enrolled() || (e.Act == IssueRecoveryCodes && !e.RecordsArmed) || e.Scope != AccountScope() {
			return false
		}
		e.Category = AccountSecurity
	case AdminReset:
		if e.Scope != PlatformScope() {
			return false
		}
		if !e.TargetAdmin && (!e.RecordsArmed || !e.TargetEnrolled) {
			// An ordinary account's pre-records reset, or a target with
			// no factors, requires standing and authority alone.
			e.Category = ""
			return len(e.Verified) == 0
		}
		e.Category = Platform
	case WritePlatformRole, ChangeAdminStatus, ChangeAdminAddress, EraseAdmin, EndOtherSessions:
		e.Category = Platform
	default:
		return false
	}
	return (e.Category == Platform) == (e.Scope == PlatformScope())
}

func (e evaluation) storedValid() bool {
	a := e.Carried
	if a.Version != AssuranceVersion {
		return false
	}
	// Evidence rides only on a link proof, in its minted shape, never
	// projected: a carried assurance of any kind, a post-claim one
	// included, never hands a verdict other evidence.
	if slices.ContainsFunc(a.Proofs, func(p Proof) bool {
		return p.IdP != nil && (p.Method != KindLink || !p.IdP.valid() || p.IdP.Projected)
	}) {
		return false
	}
	if a.PostClaim {
		return true
	}
	if len(a.Proofs) == 0 || !a.Proofs[0].Method.primary() {
		return false
	}
	for _, p := range a.Proofs {
		if p.Challenge <= 0 || p.Method == "" || p.Level.rank() == 0 || p.Anchors == nil ||
			(p.Method != KindStandIn && (p.FactorID == "" || p.At.IsZero())) ||
			(p.ProviderAnchor != "" && !p.Anchors.Contains(p.ProviderAnchor)) {
			return false
		}
	}
	return true
}

func (e evaluation) decide() Decision {
	a := e.Carried.Clone()
	if e.Use == StepUp && e.marked(a) {
		return Decision{Outcome: Refused}
	}
	var changes []Change
	var fresh []Proof
	skipped := false
	if e.Use == Open {
		a = Assurance{Version: AssuranceVersion}
		var d Decision
		var done bool
		skipped, d, done = e.opening(&a)
		if done {
			return d
		}
	}
	if len(e.Verified) > 0 {
		fresh, changes = e.narrow(e.Verified)
		if len(changes) > 0 {
			visited(len(e.Account.Credentials))
			e.Account.Credentials = slices.Clone(e.Account.Credentials)
			for _, ch := range changes {
				visited(len(e.Account.Credentials))
				for i := range e.Account.Credentials {
					if ch.Apply(&e.Account.Credentials[i]) {
						break
					}
				}
			}
			// The account trust the memo holds reads the anchors just
			// changed: the reads after this point start afresh.
			if e.memo != nil {
				e.memo = &memo{}
			}
		}
		if skipped {
			for i := range fresh {
				fresh[i].RiskSkipped = true
			}
		}
		a.Proofs = append(a.Proofs, fresh...)
	}
	outcome, offers, alone := e.landing(a, e.landingNeed())
	if e.PAT && outcome != Full {
		return Decision{Outcome: Refused}
	}
	if e.Use == StepUp || e.Use == Enroll {
		if e.Use == StepUp && (outcome != Full || e.marked(a)) {
			return Decision{Outcome: StepUpRequired, Candidates: offers, Alone: alone}
		}
		if e.Use == Enroll && (a.PostClaim || e.Account.ResetPath() || (e.Account.Marked && !e.designated(a.Proofs))) {
			return Decision{Outcome: Refused}
		}
		if e.Category != "" {
			authority, ok := e.authorize(a)
			if !ok {
				if e.PAT {
					return Decision{Outcome: Refused}
				}
				if e.outcomeOnly {
					return Decision{Outcome: StepUpRequired}
				}
				return Decision{Outcome: StepUpRequired, Candidates: e.stepCandidates()}
			}
			// Enrollment is itself allowed through a restricted bearer.
			// That verdict cannot issue an unrestricted session.
			return e.grant(a, outcome != Full, authority, changes, fresh)
		}
	}
	if outcome == StepUpRequired {
		if e.Scope == AccountScope() && (e.Use == Check && (e.CheckOnly == EnrollFactor || e.CheckOnly == ProveHeldFactor) ||
			e.Use == Replace && e.CheckOnly == EnrollFactor) {
			// Enrollment owes the second condition alone (ADR-191 §4).
			// Preserve a pending binding across the restricted account
			// replacement that carries the newly verified proof.
			d := e.grant(a, true, Authority{}, nil, nil)
			d.Verdict.only = e.CheckOnly
			return d
		}
		if e.Use == Open {
			outcome = ChallengeRequired
		}
		return Decision{Outcome: outcome, Candidates: offers, Alone: alone}
	}
	authority := Authority{Proofs: a.Latest()}
	if e.PAT {
		authority.Proofs = a.Proofs
	}
	return e.grant(a, outcome == Restricted, authority, changes, fresh)
}

func (e evaluation) grant(a Assurance, restricted bool, auth Authority, changes []Change, fresh []Proof) Decision {
	d := Decision{
		Outcome: Full, Changes: changes, ReplaceRoot: e.Use != Open && len(fresh) > 0,
		ClearSticky: e.Account.Sticky && !e.Account.Marked && !e.Account.VoidStands && e.Category == AccountSecurity && auth.Untainted(),
		Verdict: Verdict{account: e.AccountID, root: e.Root, use: e.Use, scope: e.Scope, category: e.Category, generation: e.Generation, act: e.Act,
			restricted: restricted, assurance: a, authority: auth, action: e.Action.Clone()},
	}
	if restricted {
		d.Outcome = Restricted
	}
	for _, p := range fresh {
		if p.Method == KindRecovery {
			d.Consume = append(d.Consume, p.FactorID)
		}
	}
	return d
}

// opening checks Rule 11 before considering re-anchoring. A pending
// challenge always returns an empty verdict. Where no answer exists, only
// the primary proof reaches the restricted credential. Under on_risk with no
// risk signal and a primary proof that counts at the account level, the
// challenge is skipped and the proofs are marked RiskSkipped (first return
// value): the debt is owed before landing where a level holds a requirement.
func (e evaluation) opening(a *Assurance) (bool, Decision, bool) {
	restrictOrAsk := func(match func(Credential) bool, marked bool) (bool, Decision, bool) {
		ids := e.matching(match)
		if len(ids) > 0 {
			return false, Decision{Outcome: ChallengeRequired, Candidates: ids}, true
		}
		a.Proofs = cloneProofs(e.Verified[:1])
		a.MarkedRestricted = marked
		return false, e.grant(*a, true, Authority{}, nil, nil), true
	}
	if e.Account.Marked && !e.designated(e.Verified) {
		return restrictOrAsk(func(c Credential) bool {
			return c.Method == KindPassword && c.Designated && !c.Unusable && !slices.ContainsFunc(e.Verified, func(p Proof) bool {
				return p.FactorID == c.ID && p.Replaced
			})
		}, true)
	}
	if e.enrolled() && !slices.ContainsFunc(e.Verified, e.heldProof) && !e.multiFactorOpening() {
		if e.canSkipOpening() {
			return true, Decision{}, false
		}
		return restrictOrAsk(e.held, false)
	}
	primary := e.Verified[0]
	if e.protected() && primary.Anchors.Contains(Mail) {
		clean := func(c Credential) bool {
			return !c.Unusable && c.ID != primary.FactorID && (e.held(c) ||
				c.Method.primary() && e.counts(c.Proof(e.Now), AccountScope()))
		}
		if !slices.ContainsFunc(e.Verified[1:], func(p Proof) bool { c, _ := e.find(p.FactorID); return clean(c) }) {
			return restrictOrAsk(clean, false)
		}
	}
	return false, Decision{}, false
}

// multiFactorOpening reports an opening whose primary proof is a
// multi-factor link proof that counts at the account level: it stands for
// the held factor Rule 11 asks (ADR-191 §2 Rule 8). It is judged before
// canSkipOpening, so such an opening owes no skipped factor.
func (e evaluation) multiFactorOpening() bool {
	return len(e.Verified) > 0 && e.multiFactor(e.Verified[0]) && e.counts(e.Verified[0], AccountScope())
}

// canSkipOpening reports whether Rule 11's held-factor challenge may be
// skipped under on_risk: a risk signal, a primary proof that does not count
// at the account level, an unproven link or a credential that wrote no
// proof each keeps the challenge (ADR-191 §2 Rule 11, §4).
func (e evaluation) canSkipOpening() bool {
	if !e.Policy.OnRisk || e.Risk || len(e.Verified) == 0 {
		return false
	}
	primary := e.Verified[0]
	if !primary.Method.primary() || primary.Method == KindStandIn || primary.Unproven {
		return false
	}
	if c, ok := e.find(primary.FactorID); ok && (c.Unproven || c.Unusable) {
		return false
	}
	return e.counts(primary, AccountScope())
}

func (e evaluation) matching(match func(Credential) bool) []string {
	var ids []string
	visited(len(e.Account.Credentials))
	for _, c := range e.Account.Credentials {
		if match(c) {
			ids = append(ids, c.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

func (e evaluation) designatedVersion(p Proof) bool {
	if p.Method != KindPassword {
		return false
	}
	c, ok := e.find(p.FactorID)
	return ok && c.Method == KindPassword && c.Version == p.FactorVersion && c.Designated && !c.Unusable
}

func (e evaluation) designated(proofs []Proof) bool {
	return slices.ContainsFunc(proofs, func(p Proof) bool { return !p.Replaced && e.designatedVersion(p) })
}

func (e evaluation) marked(a Assurance) bool {
	// Standing compares the version that opened the lineage. A blind
	// marking can designate that version after sign-in. Fresh proofs
	// and enrollment additionally check replaced verifiers (W1000,
	// W1305, W1306). A sign-in already restricted stays restricted.
	return a.MarkedRestricted || e.Account.Marked && !slices.ContainsFunc(a.Proofs, e.designatedVersion)
}

// landingNeed is what decide reads of the landing. A step-up or an
// enrolment reads only whether it is full (decide asks again, or restricts
// the enrolment's verdict, on any other outcome); every other use tells a
// landing that asks from a restricted one. An evaluation whose caller
// reads the candidates needs Rule 10's offers listed.
func (e evaluation) landingNeed() landingNeed {
	switch {
	case !e.outcomeOnly:
		return needOffers
	case e.Use == StepUp || e.Use == Enroll:
		return needFull
	}
	return needAsks
}

// landingNeed is how much of the landing an evaluation computes.
type landingNeed int

const (
	// needOffers lists Rule 10's offers of a landing that asks.
	needOffers landingNeed = iota
	// needAsks tells a landing that asks from a restricted one (an unmet
	// requirement no fresh pair meets) without listing the offers.
	needAsks
	// needFull tells only a full landing from any other.
	needFull
)

func (e evaluation) landing(a Assurance, need landingNeed) (Outcome, []string, []string) {
	if a.PostClaim || e.marked(a) || (e.enrolled() && !slices.ContainsFunc(e.Account.Credentials, e.held)) {
		return Restricted, nil, nil
	}
	// A lineage that skipped the held factor under on_risk owes it before
	// it lands where a level holds the account to a requirement, until a
	// proof of that lineage proves a held factor (ADR-191 §4).
	if e.riskDebt(a.Proofs) && (e.Policy.LandingRequired || len(e.Policy.Binding) > 0) {
		if need != needOffers {
			return StepUpRequired, nil, nil
		}
		return StepUpRequired, e.matching(e.held), nil
	}
	if e.protected() && !slices.ContainsFunc(a.Proofs, func(p Proof) bool {
		return p.Method.primary() && !p.Anchors.Contains(Mail) || e.heldProof(p)
	}) {
		return Restricted, nil, nil
	}
	// A fresh proof of the mailbox joins the carried set, and beside a
	// carried proof that carries mail it counts nowhere (Rule 6): the gate
	// never asks it there, while the rest of its pair stays asked.
	mailed := slices.ContainsFunc(e.Carried.Proofs, func(p Proof) bool { return p.Anchors.Contains(Mail) })
	var offers, alone []string
	asks := false
	for _, req := range e.Policy.Binding {
		if e.meets(req, a.Proofs) {
			continue
		}
		switch need {
		case needFull:
			return StepUpRequired, nil, nil
		case needAsks:
			// Each offer names its pair's primary, which the mailbox
			// filter below never drops: a requirement with an offer keeps
			// the landing asking.
			if !e.offersAny(req) {
				return Restricted, nil, nil
			}
			asks = true
			continue
		}
		ids, lone := e.offers(req)
		if len(ids) == 0 {
			return Restricted, nil, nil
		}
		alone = append(alone, lone...)
		if mailed {
			ids = slices.DeleteFunc(ids, func(id string) bool {
				c, _ := e.find(id)
				return e.gate.mailAnchored(c.Method)
			})
		}
		offers = append(offers, ids...)
	}
	if asks {
		return StepUpRequired, nil, nil
	}
	if len(offers) > 0 {
		slices.Sort(offers)
		slices.Sort(alone)
		return StepUpRequired, slices.Compact(offers), slices.Compact(alone)
	}
	return Full, nil, nil
}

// riskDebt reports a skipped-factor opening proof with no held proof
// beside it in the carried assurance.
func (e evaluation) riskDebt(proofs []Proof) bool {
	skipped := false
	for _, p := range proofs {
		if e.heldProof(p) {
			return false
		}
		if p.RiskSkipped {
			skipped = true
		}
	}
	return skipped
}

// excluded reports a proof the request's action never counts. It is the one
// predicate the authority, the step-up offers and the interactive offers
// read, so an answer is never asked that would not count.
func (e evaluation) excluded(p Proof) bool {
	if e.Untainted && len(p.Anchors) > 0 {
		return true
	}
	if p.Provider != "" && slices.Contains(e.ExcludeProviders, p.Provider) {
		return true
	}
	for _, anchor := range e.ExcludeAnchors {
		if p.Anchors.Contains(anchor) {
			return true
		}
	}
	return false
}

func (e evaluation) owed(p Proof) bool {
	if !e.enrolled() && !e.TakesOthers {
		return p.Method.primary() && p.Method != KindStandIn
	}
	if p.Method == KindRecovery {
		// A consumed code may no longer be present in the inventory.
		return e.Category == AccountSecurity
	}
	// A multi-factor link proof stands for the held factor an enrolled
	// account owes (ADR-191 §2 Rule 8).
	return !p.Method.primary() && e.heldProof(p) || e.multiFactor(p)
}

func (e evaluation) stepCandidates() []string {
	return e.matching(func(c Credential) bool {
		p := e.projected(c)
		return !c.Unusable && !c.Unproven && !e.excluded(p) && e.owed(p) && e.countsOnPath(p, true) &&
			(e.Use == Enroll || e.level(p).rank() >= e.Policy.Minimum.rank()) &&
			(!e.Account.Marked || e.designated([]Proof{p}))
	})
}

func (e evaluation) authorize(a Assurance) (Authority, bool) {
	proofs := slices.DeleteFunc(slices.Clone(a.Proofs), e.excluded)
	if e.Use != Enroll {
		for _, req := range e.Policy.Binding {
			if !e.meets(req, proofs) {
				return Authority{}, false
			}
		}
	}
	age := e.StepUpAge()
	var challenge int64
	for _, p := range proofs {
		if c, ok := e.find(p.FactorID); ok && c.Version == p.FactorVersion && c.Unproven {
			continue
		}
		if p.Challenge <= challenge || !e.owed(p) || p.Unproven || p.Replaced ||
			(e.Use != Enroll && e.level(p).rank() < e.Policy.Minimum.rank()) || !e.countsOnPath(p, true) {
			continue
		}
		if age > 0 && !p.Within(age, e.Now) {
			continue
		}
		if age > 0 && p.Method == KindLink && !p.AssertedTime &&
			(e.Use != Enroll || e.enrolled() || !p.Opening) {
			continue
		}
		if e.Account.Marked && !e.designated([]Proof{p}) {
			continue
		}
		challenge = p.Challenge
	}
	if challenge == 0 {
		return Authority{}, false
	}
	if e.PAT {
		return Authority{Met: true, Proofs: a.Proofs}, true
	}
	group := challengeProofs(proofs, challenge)
	if e.Use == Enroll {
		// The mailbox's code meets no category (ADR-191 §2, Rule 6), so it
		// authorizes no enrolment: the factor records what the proofs that do
		// carry, as the same password alone would leave it.
		group = slices.DeleteFunc(group, func(p Proof) bool { return e.gate.mailAnchored(p.Method) })
	}
	return Authority{Met: true, Proofs: group}, true
}
