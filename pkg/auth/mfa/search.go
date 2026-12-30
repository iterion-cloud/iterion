package mfa

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
)

// evaluationHook, when set, runs at the start of every evaluation the gate
// prepares. Tests set it to count the evaluations a search costs; it stays
// nil in production.
var evaluationHook atomic.Pointer[func()]

func countEvaluation() {
	if f := evaluationHook.Load(); f != nil {
		(*f)()
	}
}

// CountEvaluationsForTest runs f at the start of every evaluation the gate
// prepares, in this process, until the returned restore runs. A test of
// another package counts with it the evaluations a request costs.
func CountEvaluationsForTest(f func()) (restore func()) {
	old := evaluationHook.Swap(&f)
	return func() { evaluationHook.Store(old) }
}

// visitHook, when set, receives the number of credentials, or of holds, each
// walk of an evaluation or a search visits. Tests set it to measure the
// work an evaluation does; it stays nil in production.
var visitHook func(int)

func visited(n int) {
	if visitHook != nil {
		visitHook(n)
	}
}

// MaxFurtherAnswers is the length of a ceremony the offer searches explore:
// the gate offers an answer, and a ticket accepts one, when the evaluation
// completes with it and at most MaxFurtherAnswers-1 further answers beside
// the proofs the ticket already verified. Three is the longest chain the
// current methods need: a fresh primary (the carried one is untrusted or
// carries the mail anchor, Rule 6), a held factor (Rule 11, or a risk
// debt) and the mailbox (an email-OTP level, Rule 10). Within that length
// both searches are exact: they offer what a search over every set of at
// most that many further answers offers.
//
// The residual (ADR-191 Rule 10): a requirement that only a longer chain
// meets gets no offer for it. A team stricter than its org can need a
// fresh primary, its Rule 5 partner, a witness the team accepts and that
// witness's partner (four answers); the gate then answers step_up_required
// with no candidate, so the step-up issues no challenge and the request
// stays refused, neither restricted nor offered an enrolment
// (TestOfferSearchResidualBeyondTheLength). At a sign-in, the ticket leaves
// out an answer whose every ceremony is longer and accepts the others
// (TestSignInResidualWithholdsTheAnswerThatNeedsFourMore); a sign-in left
// with no answer to offer issues no ticket and is refused
// auth.ErrPolicyNotMet, 403 mfa_policy_not_met
// (TestPasswordSignInWithNothingAnswerableIsRefusedPolicyNotMet). A longer chain
// needs a larger constant, and the cost grows as the number of distinct
// credential profiles to that power.
const MaxFurtherAnswers = 3

// search is what one offer search learns, shared by the gate's
// interactive candidates and by Answerable's continuations: whether a set
// of proofs completes (one evaluation per set, whichever answer the set is
// searched for), whether a set reaches completion through further factors
// that need one of its members, and whether a continuation verifying a set
// has an answer accepted in turn. Every table is keyed by the set's
// profiles. No set it explores verifies more than limit proofs, so each
// table holds O(p^3) sets for p distinct profiles, whatever the number of
// binding requirements, risk debts or authorities.
type search struct {
	gate     Gate
	profiles profiles
	limit    int
	done     map[string]bool
	reached  map[string]bool
	open     map[string]bool
}

// newSearch starts a search beside the proofs r verified; primary is the
// ticket's primary, which an offer compares, or "" for the gate alone.
func newSearch(g Gate, r Request, primary string) *search {
	return &search{gate: g, profiles: newProfiles(r, primary), limit: len(r.Verified) + MaxFurtherAnswers,
		done: map[string]bool{}, reached: map[string]bool{}, open: map[string]bool{}}
}

// completes reports whether r's evaluation beside exactly proofs ends the
// ceremony (see completes); each set is evaluated once per search, for
// its outcome alone.
func (s *search) completes(r Request, proofs []Proof) bool {
	key := s.profiles.set(proofs, "")
	if done, ok := s.done[key]; ok {
		return done
	}
	trial := r
	trial.Verified = proofs
	trial.projection = true
	done := completes(trial, s.gate.judge(trial, true))
	s.done[key] = done
	return done
}

// evaluate is the gate's Evaluate, its interactive candidates searched
// through s.
func (s *search) evaluate(r Request) Decision {
	d := s.gate.judge(r, interactive(r))
	if interactive(r) && d.Outcome == StepUpRequired {
		d.Candidates = s.candidates(r)
	}
	return d
}

// profiles describes each credential of a request without its ID: two
// credentials with the same profile are interchangeable for prepare, decide
// and an offer, so a search explores one of them where it could pick
// either. The profile holds every credential field (the evaluator reads
// each: its method profile, level, class, algorithm and transport for the
// acceptance, its anchors, provider and caps for trust and narrowing, its
// flags for standing and holds, its version against a proof) and every
// relation of the ID with the rest of the request: the awards (holds) and
// the carried proofs that name it, the link's provider trust and hint
// (Account.IdPTrust, Account.IdPEvidence), and the IDs an offer compares
// (the password, the mailbox, the ticket's primary).
type profiles struct {
	account Account
	byID    map[string]string
	index   map[string]int
}

func newProfiles(r Request, primary string) profiles {
	n := len(r.Account.Credentials)
	ps := profiles{account: r.Account, byID: make(map[string]string, n), index: make(map[string]int, n)}
	awards := make(map[string][]Award, len(r.Policy.awards))
	for _, a := range r.Policy.awards {
		awards[a.ID] = append(awards[a.ID], a)
	}
	visited(len(r.Account.Credentials))
	for i, c := range r.Account.Credentials {
		ps.byID[c.ID] = credentialProfile(r, c, primary, awards[c.ID])
		if _, ok := ps.index[c.ID]; !ok {
			ps.index[c.ID] = i
		}
	}
	return ps
}

// find is Account.find through the index.
func (ps profiles) find(id string) (Credential, bool) {
	visited(1)
	i, ok := ps.index[id]
	if !ok {
		return Credential{}, false
	}
	return ps.account.Credentials[i], true
}

// credentialProfile is c's profile in r; awards are the holds of r's
// policy naming c's ID. A link adds what the evaluation reads of its
// provider trust and the content of its projected evidence (the newest of
// the request's and the hint's), by value: never a watermark, a first
// sight, a cursor or a pointer, which no decision reads and which would
// split one profile into many.
func credentialProfile(r Request, c Credential, primary string, awards []Award) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d|%q|%q|%q|%q|%q|%#v|%q|%q|%#v|%#v|%t|%t|%t|%t",
		c.Version, c.Method, c.Class, c.Algorithm, c.Transport, c.Level, c.Anchors, c.Provider, c.ProviderAnchor,
		c.AccountCap, c.StandsFor, c.Designated, c.SessionWritten, c.Unproven, c.Unusable)
	fmt.Fprintf(&b, "|%t|%t|%t", c.ID == "password", c.ID == MailboxID, c.ID == primary)
	if c.Method == KindLink {
		t, trusted := r.Account.IdPTrust[c.ID]
		fmt.Fprintf(&b, "|%t:%q|%q|%q|%d|%t|%q|%q|%t|%t|%s", trusted, t.Key, t.Issuer, t.Binding, t.Epoch, t.Flagged, t.Family, t.RequiredAMR, t.TransportOK, t.PlaintextAllowed,
			evidenceContent(evaluation{Request: r}.projected(c).IdP))
	}
	var held []string
	for _, a := range awards {
		a.ID = ""
		held = append(held, fmt.Sprintf("%#v", a))
	}
	slices.Sort(held)
	fmt.Fprintf(&b, "|%q", held)
	for i, p := range r.Carried.Proofs {
		if p.FactorID == c.ID {
			p.FactorID = ""
			fmt.Fprintf(&b, "|%d:%s", i, proofValue(p))
		}
	}
	return b.String()
}

// proofValue prints a proof with its evidence's content.
func proofValue(p Proof) string {
	ev := p.IdP
	p.IdP = nil
	return fmt.Sprintf("%#v|%s", p, evidenceContent(ev))
}

// evidenceContent prints what a decision reads of an evidence: the
// fields the predicates and prepare read, its minted shape and whether it
// is projected; never its watermark, key id, algorithm, JWKS location or
// acr, which no decision reads. "nil" when absent.
func evidenceContent(ev *IdPEvidence) string {
	if ev == nil {
		return "nil"
	}
	return fmt.Sprintf("%q|%q|%q|%q|%d|%q|%q|%q|%t|%t|%t", ev.Provider, ev.TrustKey, ev.Issuer, ev.Binding, ev.Epoch,
		ev.KeyUse, ev.KeyClasses, ev.AMR, ev.ExchangeHTTPS, ev.valid(), ev.Projected)
}

// proof is the profile of a proof: its credential's profile and what
// prepare takes from the proof itself (its time, asserted time and
// replacement) or checks against the credential.
func (ps profiles) proof(p Proof) string {
	c, ok := ps.find(p.FactorID)
	if !ok {
		p.FactorID = ""
		return "unknown|" + proofValue(p)
	}
	return fmt.Sprintf("%s|%d|%t|%t|%t|%s", ps.byID[c.ID], p.At.UnixNano(), p.AssertedTime, p.Replaced,
		c.Version == p.FactorVersion && c.Method == p.Method && p.Anchors.Equal(c.Anchors), evidenceContent(p.IdP))
}

// set is the canonical key of a set of proofs: the sorted profiles of its
// members, the member mark aside. A search memoises on it.
func (ps profiles) set(proofs []Proof, mark string) string {
	if !distinct(proofs) {
		// prepare refuses every set that names a credential twice, and no
		// continuation carries one: such sets share one key.
		return "\x02duplicate"
	}
	keys := make([]string, 0, len(proofs))
	marked := ""
	for _, p := range proofs {
		if p.FactorID == mark && marked == "" {
			marked = ps.proof(p)
			continue
		}
		keys = append(keys, ps.proof(p))
	}
	slices.Sort(keys)
	return marked + "\x01" + strings.Join(keys, "\x00")
}

// distinct reports proofs that name each credential once; prepare refuses
// any set that names one twice, and every superset of it.
func distinct(proofs []Proof) bool {
	for i, p := range proofs {
		if slices.ContainsFunc(proofs[:i], func(q Proof) bool { return q.FactorID == p.FactorID }) {
			return false
		}
	}
	return true
}
