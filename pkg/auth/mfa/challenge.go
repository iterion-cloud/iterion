package mfa

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// Options are local to a service. Tickets carry their own expiry and
// attempt budget so another replica cannot reset either limit.
type Options struct {
	RecordsArmed                func() bool
	Now                         func() time.Time
	ChallengeTTL, EnrollmentTTL time.Duration
	MaxAttempts                 int
	ClockWindow                 *int // allowed steps either side of now. A nil window means one.
}

type Service struct {
	writer  func(time.Time, []string) bool
	store   Store
	ring    KeyRing
	opts    Options
	methods map[Kind]Method
}

func NewService(store Store, ring KeyRing, opts Options) (*Service, error) {
	if store == nil || ring == nil || ring.CurrentKeyID() == "" {
		return nil, ErrKeyUnavailable
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.RecordsArmed == nil {
		opts.RecordsArmed = func() bool { return false }
	}
	if opts.ChallengeTTL == 0 {
		opts.ChallengeTTL = 5 * time.Minute
	}
	if opts.EnrollmentTTL == 0 {
		opts.EnrollmentTTL = 10 * time.Minute
	}
	if opts.MaxAttempts == 0 {
		opts.MaxAttempts = 5
	}
	window := int64(1)
	if opts.ClockWindow != nil {
		window = int64(*opts.ClockWindow)
	}
	if opts.ChallengeTTL < time.Millisecond || opts.EnrollmentTTL < time.Millisecond || opts.MaxAttempts < 1 || window < 0 || window > math.MaxInt64/stepSeconds {
		return nil, errors.New("mfa: invalid challenge limits")
	}
	return &Service{store: store, ring: ring, opts: opts, methods: map[Kind]Method{
		KindTOTP: totp{ring: ring, window: window}, KindRecovery: recovery{ring: ring}, KindEmailOTP: emailOTP{ring: ring},
	}}, nil
}

// Use Mongo's time precision on both twins, including on the primary proof.
func (s *Service) now() time.Time { return s.opts.Now().UTC().Truncate(time.Millisecond) }

// Binding is read from the account and the initiating request. Root names
// the prospective lineage at sign-in and the caller's lineage otherwise.
type Binding struct {
	UserID     string `bson:"user_id"`
	Root       string `bson:"root"`
	Generation int64  `bson:"generation"`
	Primary    Proof  `bson:"primary"`
	// A designated password can be required beside an SSO proof before
	// the gate asks for a held factor. Only a verified continuation sets it.
	Password *Proof `bson:"password,omitempty"`
	// Answers are the other verified answers of a sign-in or a step-up
	// whose evaluation still asked for more (a held factor, a recovery code,
	// the mailbox, at a sign-in a link), in answer order. Only a verified
	// continuation sets them, after committing each answer's single use.
	Answers  []Proof  `bson:"answers,omitempty"`
	Use      Use      `bson:"use"`
	Scope    Scope    `bson:"scope"`
	Category Category `bson:"category"`
	Act      Act      `bson:"act"`
	// Risk and RiskKnown pin the opening's resolved risk verdict so
	// verifying a held-factor challenge re-evaluates the same decision.
	Risk      bool         `bson:"risk,omitempty"`
	RiskKnown bool         `bson:"risk_known,omitempty"`
	Step      *StepBinding `bson:"step,omitempty"`
}

// StepBinding distinguishes an authenticated proof challenge from an
// enrollment ticket and an opening exchange. The presence of this record
// is significant even at the initial generation (zero).
type StepBinding struct {
	Action        Action        `bson:"action"`
	MaximumAge    time.Duration `bson:"maximum_age"`
	AccessExpires time.Time     `bson:"access_expires"`
	TeamID        string        `bson:"team_id"`
	OrgID         string        `bson:"org_id"`
	Admin         bool          `bson:"admin"`
	ActID         string        `bson:"act_id,omitempty"`
	First         *Proof        `bson:"first,omitempty"`
	// For is what a ProveLink flow's proof serves, nil on every other.
	For *LinkProofFor `bson:"for,omitempty"`
}

func (b Binding) stepAnswer() bool {
	return b.Step != nil && (b.Use == StepUp || b.Use == Enroll)
}

func (b Binding) clone() Binding {
	if b.Step != nil {
		step := *b.Step
		step.Action = step.Action.Clone()
		if step.First != nil {
			first := storedProof(*step.First)
			step.First = &first
		}
		if step.For != nil {
			serves := *step.For
			step.For = &serves
		}
		step.AccessExpires = step.AccessExpires.UTC().Truncate(time.Millisecond)
		b.Step = &step
	}
	if b.Password != nil {
		proof := storedProof(*b.Password)
		b.Password = &proof
	}
	if b.Answers != nil {
		answers := make([]Proof, len(b.Answers))
		for i, p := range b.Answers {
			answers[i] = storedProof(p)
		}
		b.Answers = answers
	}
	b.Primary = storedProof(b.Primary)
	return b
}

// storedProof is a deep copy of p in the form a store round trip gives:
// its times UTC and millisecond-truncated, its anchors canonical.
func storedProof(p Proof) Proof {
	p = p.Clone()
	p.At = p.At.UTC().Truncate(time.Millisecond)
	p.Anchors = Union(p.Anchors)
	if p.IdP != nil {
		p.IdP.VerifiedAt = p.IdP.VerifiedAt.UTC().Truncate(time.Millisecond)
	}
	return p
}

// proofs lists every proof the binding holds.
func (b Binding) proofs() []Proof {
	out := []Proof{b.Primary}
	if b.Password != nil {
		out = append(out, *b.Password)
	}
	if b.Step != nil && b.Step.First != nil {
		out = append(out, *b.Step.First)
	}
	return append(out, b.Answers...)
}

// projected reports a binding that holds projected evidence: a trial of
// the offer searches builds one (With), and no ticket is ever issued on it.
func (b Binding) projected() bool {
	return slices.ContainsFunc(b.proofs(), func(p Proof) bool { return p.IdP != nil && p.IdP.Projected })
}
func (b Binding) equal(current Binding) bool { return reflect.DeepEqual(b.clone(), current.clone()) }
func (b Binding) valid() bool {
	if b.UserID == "" || b.Root == "" || b.Generation < 0 || !b.Scope.Valid() || !b.Primary.Method.primary() {
		return false
	}
	// Evidence rides only on a link proof, in its minted shape: a sign-in's
	// primary or link answer, a step-up's first answer.
	if slices.ContainsFunc(b.proofs(), func(p Proof) bool { return p.IdP != nil && (p.Method != KindLink || !p.IdP.valid()) }) {
		return false
	}
	if b.Primary.Method != KindStandIn && (b.Primary.FactorID == "" || b.Primary.At.IsZero()) {
		return false
	}
	if p := b.Password; p != nil && (b.Use != Open || b.Primary.Method != KindLink || p.Method != KindPassword || p.FactorID != "password" || p.FactorVersion < 1 || p.At.IsZero() || p.Replaced) {
		return false
	}
	for i, p := range b.Answers {
		if b.Use != Open && !b.stepAnswer() || b.Step != nil && (!b.stepAnswer() || p.Method.primary()) ||
			p.Method == KindPassword || p.Method == KindStandIn || p.Method == "" ||
			p.FactorID == "" || p.FactorVersion < 1 || p.At.IsZero() || p.Replaced || p.FactorID == b.Primary.FactorID ||
			slices.ContainsFunc(b.Answers[:i], func(q Proof) bool { return q.FactorID == p.FactorID }) {
			return false
		}
	}
	if b.Step != nil {
		if p := b.Step.First; p != nil && (p.Method != KindPassword && p.Method != KindLink || p.FactorID == "" || p.FactorVersion < 1 || p.At.IsZero() || p.Replaced) {
			return false
		}
		a := b.Step.Action
		if b.Step.MaximumAge < 0 || b.Step.AccessExpires.IsZero() ||
			a.Operation == "" || a.Target == "" || a.Scope != b.Scope || a.Category != b.Category || a.Act != b.Act {
			return false
		}
		if b.provesLink() {
			if b.Step.For == nil || !b.Step.For.valid() || b.Step.First != nil || b.Step.MaximumAge == 0 || a.Use != StepUp && a.Use != Enroll {
				return false
			}
		} else if !b.stepAnswer() || b.Step.For != nil || a.Use != b.Use {
			return false
		}
	}
	switch b.Use {
	case Open:
		return b.Primary.Method != KindStandIn && b.Category == "" && b.Act == ""
	case Enroll:
		return b.Scope == AccountScope() && b.Category == AccountSecurity && b.Act == ""
	case StepUp:
		if b.Step != nil && b.Step.Action.Operation == MeetBinding {
			return b.Category == "" && b.Act == ""
		}
		_, ok := b.Category.MaximumAge()
		return ok
	case ProveLink:
		_, ok := b.Category.MaximumAge()
		return ok && b.Step != nil
	}
	return false
}
func sameProof(got, want Proof) bool {
	return got.FactorID == want.FactorID && got.FactorVersion == want.FactorVersion && got.Method == want.Method &&
		got.AssertedTime == want.AssertedTime && got.At.UTC().Truncate(time.Millisecond).Equal(want.At.UTC().Truncate(time.Millisecond)) &&
		sameEvidence(got.IdP, want.IdP)
}

// sameEvidence compares two proofs' evidence by value: both absent, or the
// same content verified at the same millisecond, projected alike.
func sameEvidence(got, want *IdPEvidence) bool {
	if got == nil || want == nil {
		return got == want
	}
	return SameEvidenceContent(*got, *want) && got.Projected == want.Projected &&
		got.VerifiedAt.UTC().Truncate(time.Millisecond).Equal(want.VerifiedAt.UTC().Truncate(time.Millisecond))
}
func (b Binding) authorized(v Verdict) bool {
	if !b.valid() || !v.ValidFor(b.UserID, b.Root, b.Use, b.Scope) || !v.ValidGeneration(b.Generation) || v.Category() != b.Category || v.Act() != b.Act {
		return false
	}
	if b.Step != nil && (!v.ValidAction(b.Step.Action) || b.Category != "" && !v.Authority().Met) {
		return false
	}
	if b.Step != nil {
		return len(v.assurance.Proofs) > 0 && sameProof(v.assurance.Proofs[0], b.Primary)
	}
	// A sign-in's verdict starts with every proof the ticket verified, in the
	// order Verified lists them.
	verified := b.Verified()
	if len(v.assurance.Proofs) < len(verified) {
		return false
	}
	for i, p := range verified {
		if !sameProof(v.assurance.Proofs[i], p) {
			return false
		}
	}
	return true
}

// Verified lists the proofs this ticket verified that the committing
// evaluation counts beside the answer, in answer order: a sign-in's
// primary, its designated password and its other answers; a step-up's
// first answer and its other answers. A step-up's primary comes from the
// session, so it is not among them.
func (b Binding) Verified() []Proof {
	var out []Proof
	if b.Step != nil {
		if b.Step.First != nil {
			out = append(out, b.Step.First.Clone())
		}
	} else {
		out = append(out, b.Primary.Clone())
		if b.Password != nil {
			out = append(out, b.Password.Clone())
		}
	}
	for _, p := range b.Answers {
		out = append(out, p.Clone())
	}
	return out
}

// With is the binding a continuation issues once p is verified: a step-up's
// first answer (a primary, before any other), a sign-in's designated
// password, or another answer of either. It reports false where no
// continuation may carry p.
func (b Binding) With(p Proof) (Binding, bool) {
	b = b.clone()
	p = p.Clone()
	switch {
	case b.Step != nil && p.Method.primary():
		if !b.stepAnswer() || b.Step.First != nil || len(b.Answers) > 0 || p.Method != KindLink && p.Method != KindPassword {
			return Binding{}, false
		}
		b.Step.First = &p
	case p.Method == KindPassword:
		if b.Use != Open || b.Primary.Method != KindLink || b.Password != nil {
			return Binding{}, false
		}
		b.Password = &p
	default:
		b.Answers = append(b.Answers, p)
	}
	b = b.clone()
	return b, b.valid()
}

// Choice contains no account or credential material. Version stays internal
// and is checked again after the user picks a method.
type Choice struct {
	ID      string `bson:"id" json:"id"`
	Kind    Kind   `bson:"kind" json:"kind"`
	Version int64  `bson:"version" json:"-"`
	// Alone marks an opening link the issuing evaluation offered alone
	// (Decision.Alone): its reader admits it beside a primary that carries
	// no mail (opensLink). Only issue writes it.
	Alone bool `bson:"alone,omitempty" json:"-"`
}
type Prompt struct {
	Ticket    string    `json:"ticket" bson:"-"`
	Methods   []Kind    `json:"methods"`
	Factors   []Choice  `json:"factors"`
	ExpiresAt time.Time `json:"expires_at"`
}
type ChallengeRequest struct {
	Binding    Binding
	Credential Credential
}

func (r ChallengeRequest) prompt(kind Kind) (Prompt, error) {
	c := r.Credential
	if c.ID == "" || c.Version < 1 || c.Method != kind || c.Unusable {
		return Prompt{}, ErrFactorChanged
	}
	return Prompt{Methods: []Kind{kind}, Factors: []Choice{{ID: c.ID, Kind: kind, Version: c.Version}}}, nil
}
func ticketDigest(ticket string) string {
	h := sha512.Sum384([]byte(ticket))
	return hex.EncodeToString(h[:])
}

// ChallengeID is the public half of a challenge ticket. A last-code
// receipt binds this identifier, never the ticket capability or the code.
// Both halves together are required for every proof, including a retry
// without a committed receipt.
func ChallengeID(ticket string) string {
	id, capability, ok := strings.Cut(ticket, ".")
	if !ok || capability == "" || len(id) > 128 {
		return ""
	}
	return id
}

// Challenge offers only candidates the gate selected; alone lists the links
// among them the issuing evaluation offered alone (Decision.Alone, through
// AnswerableAlone), which a sign-in's ticket opens beside a primary that
// carries no mail. Issuance goes through the same standing transaction as
// an enrollment start, preventing creation after an erasure. No credential
// has been issued at this point.
func (s *Service) Challenge(ctx context.Context, b Binding, candidates []Credential, alone []string) (Prompt, error) {
	return s.issue(ctx, b, candidates, alone, time.Time{})
}

func (s *Service) issue(ctx context.Context, b Binding, candidates []Credential, alone []string, deadline time.Time) (Prompt, error) {
	if err := inAct(ctx); err != nil {
		return Prompt{}, err
	}
	if !b.valid() || b.projected() {
		return Prompt{}, ErrExpiredChallenge
	}
	var result Prompt
	visited(len(candidates))
	for _, c := range candidates {
		lone := slices.Contains(alone, c.ID)
		prompt, ok := s.offer(b, c, lone)
		if !ok {
			continue
		}
		if c.Method == KindLink && !b.stepAnswer() {
			prompt.Factors[0].Alone = lone
		}
		result.Factors = append(result.Factors, prompt.Factors...)
		if !slices.Contains(result.Methods, c.Method) {
			result.Methods = append(result.Methods, c.Method)
		}
	}
	if len(result.Factors) == 0 {
		return Prompt{}, ErrFactorChanged
	}
	result.Ticket = rand.Text() + "." + rand.Text()
	now := s.now()
	result.ExpiresAt = now.Add(s.opts.ChallengeTTL).Truncate(time.Millisecond)
	if b.Step != nil && (deadline.IsZero() || b.Step.AccessExpires.Before(deadline)) {
		deadline = b.Step.AccessExpires.UTC().Truncate(time.Millisecond)
	}
	if !deadline.IsZero() && result.ExpiresAt.After(deadline) {
		result.ExpiresAt = deadline
		if !now.Before(deadline) {
			return Prompt{}, ErrExpiredChallenge
		}
	}
	f := flow{ID: ticketDigest(result.Ticket), Binding: b.clone(), Factors: result.Factors, MaxAttempts: s.opts.MaxAttempts, ExpiresAt: result.ExpiresAt}
	if err := s.store.putFlow(ctx, f, now); err != nil {
		return Prompt{}, err
	}
	return result, nil
}

// offer is the choice a ticket bound to b lists for the candidate c, or
// false where b cannot ask c; alone marks a link the evaluation offered
// alone.
func (s *Service) offer(b Binding, c Credential, alone bool) (Prompt, bool) {
	if b.provesLink() && c.Method != KindLink {
		return Prompt{}, false
	}
	request := ChallengeRequest{Binding: b, Credential: c}
	var prompt Prompt
	var err error
	if method, ok := s.methods[c.Method]; ok {
		prompt, err = method.Challenge(request)
	} else if c.Method == KindPassword && c.ID == "password" && (b.stepAnswer() || b.Use == Open && b.Primary.Method == KindLink && b.Password == nil) {
		prompt, err = request.prompt(KindPassword)
	} else if c.Method == KindLink && c.Provider != "" && (b.Step != nil || b.opensLink(c.ID, alone)) {
		prompt, err = request.prompt(KindLink)
	} else {
		return Prompt{}, false
	}
	return prompt, err == nil
}

// opensLink is the one opening-link predicate: a sign-in's ticket asks the
// link id, other than its primary, beside a primary that carries the mail
// anchor (Rule 11, a fresh proof beside the mailbox), or alone where the
// issuing evaluation offered it so (a multi-factor link, Rule 8).
func (b Binding) opensLink(id string, alone bool) bool {
	return b.Use == Open && id != b.Primary.FactorID && (b.Primary.Anchors.Contains(Mail) || alone)
}

// Answerable lists the candidates the evaluator asks of a ticket bound to b
// whose answer that ticket accepts: r is the ticket's request with its
// policy resolved, evaluated beside the proofs b verified (Verified). An
// answer is accepted when the evaluation with it beside those proofs
// completes (a session, restricted at a sign-in; a full step-up, or an
// enrolment's met authority), or asks again and the continuation that
// carries it has an answer accepted in turn. The evaluator alone judges
// each step, so the offer at issue, the send of a mailed code and the
// commit agree, and no candidate offered is a dead end. The second result
// reports whether the evaluation beside b's proofs still asks for an
// answer at all.
//
// An answer is accepted when the ceremony completes with it and at most
// MaxFurtherAnswers-1 further answers, each one the gate asks of the
// continuation before it (see MaxFurtherAnswers for the residual). One
// search serves every continuation: each set of proofs is evaluated once
// and judged once by its profiles, so answers of interchangeable
// credentials (one profile) are judged once, and a continuation stops at
// the first answer it accepts.
func (s *Service) Answerable(b Binding, r Request) ([]string, bool) {
	ids, _, asks := s.AnswerableAlone(b, r)
	return ids, asks
}

// AnswerableAlone is Answerable with, among the answers accepted, the
// links its evaluation offered alone (Decision.Alone): the alone list a
// sign-in's Challenge takes, from the same evaluation as its answers.
func (s *Service) AnswerableAlone(b Binding, r Request) ([]string, []string, bool) {
	r.Verified = b.Verified()
	return s.answerable(b, r, newSearch(compiled, r, b.Primary.FactorID), false)
}

// answerable lists the answers a ticket bound to b accepts, through the
// search sr, and apart those offered alone; first stops it at the first
// one, for a continuation whose caller asks only whether it accepts any.
func (s *Service) answerable(b Binding, r Request, sr *search, first bool) ([]string, []string, bool) {
	r.Verified = b.Verified()
	d := sr.evaluate(r)
	if d.Outcome != asked(r.Use) {
		return nil, nil, false
	}
	e := evaluation{Request: r, gate: sr.gate}
	var ids, alone []string
	for _, id := range d.Candidates {
		c, ok := sr.profiles.find(id)
		if !ok {
			continue
		}
		lone := slices.Contains(d.Alone, id)
		if _, ok := s.offer(b, c, lone); !ok {
			continue
		}
		p := e.projected(c)
		trial := append(b.Verified(), p)
		if !sr.completes(r, trial) {
			if len(trial) >= sr.limit {
				continue
			}
			next, ok := b.With(p)
			if !ok {
				continue
			}
			key := sr.profiles.set(trial, "")
			more, seen := sr.open[key]
			if !seen {
				sr.open[key] = false // a continuation never re-enters its own set
				// The continuation verifies a projected proof: its
				// evaluation is a trial.
				trialRequest := r
				trialRequest.projection = true
				ids, _, _ := s.answerable(next, trialRequest, sr, true)
				more = len(ids) > 0
				sr.open[key] = more
			}
			if !more {
				continue
			}
		}
		ids = append(ids, id)
		if lone {
			alone = append(alone, id)
		}
		if first {
			break
		}
	}
	return ids, alone, true
}

// asked is the outcome by which the evaluator asks for another answer.
func asked(use Use) Outcome {
	if use == Open {
		return ChallengeRequired
	}
	return StepUpRequired
}

// completes reports an evaluation that ends the ceremony: a sign-in's
// session, restricted or not; a step-up's full verdict; an enrolment's
// verdict whose authority is met.
func completes(r Request, d Decision) bool {
	switch d.Outcome {
	case Full:
		return true
	case Restricted:
		return r.Use == Open || r.Use == Enroll && d.Verdict.Authority().Met
	}
	return false
}

// BindingFor allows the caller to validate ownership before spending an
// attempt. The caller must re-read standing when consuming the ticket.
func (s *Service) BindingFor(ctx context.Context, ticket string, enrollment bool) (Binding, error) {
	f, err := s.store.getFlow(ctx, ticketDigest(ticket), enrollment, false, s.now())
	if err != nil {
		return Binding{}, err
	}
	return f.Binding.clone(), nil
}

// Reserve an attempt before any expensive proof work. An invalid answer or a
// transaction rollback never refunds an attempt.
func (s *Service) attempt(ctx context.Context, ticket string, enrollment bool) (flow, error) {
	if credentialtx.InTransaction(ctx) {
		return flow{}, credentialtx.ErrNested
	}
	f, err := s.store.getFlow(ctx, ticketDigest(ticket), enrollment, true, s.now())
	if err != nil {
		return flow{}, err
	}
	if !f.Binding.valid() {
		return flow{}, ErrExpiredChallenge
	}
	return f, nil
}

func (f flow) choice(kind Kind, id string) (Choice, error) {
	var selected Choice
	for _, c := range f.Factors {
		if c.Kind == kind && (id == "" || c.ID == id) {
			if selected.ID != "" {
				return Choice{}, ErrBadCode
			}
			selected = c
		}
	}
	if selected.ID == "" {
		return Choice{}, ErrBadCode
	}
	return selected, nil
}

// LinkChallenge returns a reference for the server-side OIDC state.
func (s *Service) LinkChallenge(ctx context.Context, ticket, factorID string) (string, Binding, Choice, error) {
	id := ticketDigest(ticket)
	b, choice, err := s.LinkAnswerBinding(ctx, id, factorID)
	if err != nil {
		return "", Binding{}, Choice{}, err
	}
	return id, b, choice, nil
}

// LinkAnswerBinding resolves the reference retained in server-side OIDC
// state. A native callback defers PrepareLink and consumption to redemption.
func (s *Service) LinkAnswerBinding(ctx context.Context, digest, factorID string) (Binding, Choice, error) {
	f, choice, err := s.linkChoice(ctx, digest, factorID, false, Binding.opening)
	if err != nil {
		return Binding{}, Choice{}, err
	}
	return f.Binding.clone(), choice, nil
}

// StepLinkChallenge returns an opaque reference only to the authenticated
// branch. An opening ticket cannot enter this exchange or vice versa.
func (s *Service) StepLinkChallenge(ctx context.Context, ticket, factorID string) (string, Binding, Choice, error) {
	id := ticketDigest(ticket)
	b, choice, err := s.StepLinkBinding(ctx, id, factorID)
	if err != nil {
		return "", Binding{}, Choice{}, err
	}
	return id, b, choice, nil
}

func (s *Service) StepLinkBinding(ctx context.Context, id, factorID string) (Binding, Choice, error) {
	f, choice, err := s.linkChoice(ctx, id, factorID, false, Binding.stepAnswer)
	if err != nil {
		return Binding{}, Choice{}, err
	}
	return f.Binding.clone(), choice, nil
}

// linkChoice reads the flow id names, of the one kind accept admits: a
// reader of one kind never takes another's answer.
func (s *Service) linkChoice(ctx context.Context, id, factorID string, attempt bool, accept func(Binding) bool) (flow, Choice, error) {
	if id == "" || factorID == "" || credentialtx.InTransaction(ctx) {
		return flow{}, Choice{}, ErrExpiredChallenge
	}
	f, err := s.store.getFlow(ctx, id, false, attempt, s.now())
	if err != nil {
		return flow{}, Choice{}, err
	}
	if !f.Binding.valid() || !accept(f.Binding) {
		return flow{}, Choice{}, ErrExpiredChallenge
	}
	choice, err := f.choice(KindLink, factorID)
	if f.Binding.opening() && !f.Binding.opensLink(choice.ID, choice.Alone) {
		// A failed lookup's zero choice opens nothing beside a primary that
		// carries no mail.
		return flow{}, Choice{}, ErrExpiredChallenge
	}
	return f, choice, err
}

// PrepareLink is only called on return from a verified connector exchange.
// The service resolves the subject to the same live credential again in the
// transaction. An identity provider supplies a primary proof here, never AMR.
func (s *Service) PrepareLink(ctx context.Context, id, factorID string, verify func(Binding, Choice) (Proof, error)) (*PreparedVerification, error) {
	return s.prepareLink(ctx, id, factorID, time.Time{}, Binding.opening, verify)
}

// PrepareStepLink keeps the provider request clock separate from both
// the signed authentication time and the time of the eventual action.
func (s *Service) PrepareStepLink(ctx context.Context, id, factorID string, started time.Time, verify func(Binding, Choice) (Proof, error)) (*PreparedVerification, error) {
	if started.IsZero() || started.After(s.now()) {
		return nil, ErrExpiredChallenge
	}
	return s.prepareLink(ctx, id, factorID, started, Binding.stepAnswer, verify)
}

func (s *Service) prepareLink(ctx context.Context, id, factorID string, started time.Time, accept func(Binding) bool, verify func(Binding, Choice) (Proof, error)) (*PreparedVerification, error) {
	f, choice, err := s.linkChoice(ctx, id, factorID, true, accept)
	if err != nil {
		return nil, err
	}
	if verify == nil {
		return nil, ErrBadCode
	}
	p, err := verify(f.Binding.clone(), choice)
	if err != nil {
		return nil, err
	}
	if p.Method != KindLink || p.FactorID != choice.ID || p.FactorVersion != choice.Version || p.At.IsZero() || p.Replaced ||
		p.At.After(s.now()) {
		return nil, ErrBadCode
	}
	if step := f.Binding.Step; step != nil && step.MaximumAge > 0 && (!p.AssertedTime || p.At.Before(started.Add(-step.MaximumAge))) {
		return nil, ErrBadCode
	}
	return &PreparedVerification{service: s, f: f, candidate: Verification{Proof: p.Clone()}}, nil
}

type PreparedVerification struct {
	service   *Service
	f         flow
	candidate Verification
	count     int
}

func (p *PreparedVerification) Binding() Binding { return p.f.Binding.clone() }
func (p *PreparedVerification) Proof() Proof     { return p.candidate.Proof.Clone() }
func (p *PreparedVerification) LastCode() bool   { return p.count == 1 }

func (s *Service) PrepareVerify(ctx context.Context, ticket string, kind Kind, factorID, code string) (*PreparedVerification, error) {
	if kind == KindEmailOTP {
		return nil, ErrBadCode // checked against the account's mailbox: PrepareMailedCode
	}
	f, err := s.attempt(ctx, ticket, false)
	if err != nil {
		return nil, err
	}
	choice, err := f.choice(kind, factorID)
	if err != nil {
		return nil, err
	}
	method, ok := s.methods[kind]
	if !ok {
		return nil, ErrBadCode
	}
	request := VerifyRequest{At: s.now(), Code: code}
	if kind == KindRecovery {
		b, err := s.store.Recovery(ctx, f.Binding.UserID)
		if err != nil {
			return nil, err
		}
		if b.ID != choice.ID || b.Version != choice.Version || !b.valid() {
			return nil, ErrFactorChanged
		}
		request.Batch = b
	} else {
		factor, err := s.factor(ctx, f.Binding.UserID, choice.ID)
		if err != nil {
			return nil, err
		}
		if factor.Method != choice.Kind || factor.Version != choice.Version || !factor.valid() {
			return nil, ErrFactorChanged
		}
		request.Factor = factor
	}
	candidate, err := method.Verify(request)
	if err != nil {
		return nil, err
	}
	return &PreparedVerification{service: s, f: f, candidate: candidate, count: len(request.Batch.Digests)}, nil
}

// PreparePassword spends the same attempt budget as every other answer.
// The caller supplies its usual password verifier, including the account
// lock and bootstrap checks. No password crosses this package boundary.
func (s *Service) PreparePassword(ctx context.Context, ticket, factorID string, verify func(Binding, Choice) (Proof, error)) (*PreparedVerification, error) {
	f, err := s.attempt(ctx, ticket, false)
	if err != nil {
		return nil, err
	}
	choice, err := f.choice(KindPassword, factorID)
	if err != nil || choice.ID != "password" || !f.Binding.stepAnswer() && (f.Binding.Use != Open || f.Binding.Primary.Method != KindLink || f.Binding.Password != nil) || verify == nil {
		return nil, ErrBadCode
	}
	proof, err := verify(f.Binding.clone(), choice)
	if err != nil {
		return nil, err
	}
	if proof.Method != KindPassword || proof.FactorID != choice.ID || proof.FactorVersion != choice.Version || proof.At.IsZero() || proof.Replaced {
		return nil, ErrBadCode
	}
	return &PreparedVerification{service: s, f: f, candidate: Verification{Proof: proof.Clone()}}, nil
}

// Continue replaces a sign-in challenge in the caller's transaction once
// its verified answer leaves the evaluation asking for more: it commits the
// answer's single use as Commit does (a TOTP step, a recovery code, the
// mailed code's revision), then issues a ticket that carries the answer
// beside the proofs the first one verified. No credential was issued. The
// new ticket cannot outlive the first challenge, and offers what it would
// accept (Answerable), r being the committing request with its policy
// resolved. A last recovery code never continues: spending it removes the
// credential its proof names.
func (p *PreparedVerification) Continue(ctx context.Context, current Binding, r Request) (Prompt, error) {
	if err := inAct(ctx); err != nil {
		return Prompt{}, err
	}
	if p.LastCode() {
		return Prompt{}, ErrLastCodeLeavesChallenge
	}
	proof := p.Proof()
	next, ok := current.With(proof)
	if current.Use != Open || current.Step != nil || !ok || !p.f.Binding.equal(current) {
		return Prompt{}, ErrExpiredChallenge
	}
	// The continuation offers its own evaluation's alone links, never the
	// first challenge's.
	ids, alone, _ := p.service.AnswerableAlone(next, r)
	var candidates []Credential
	visited(len(r.Account.Credentials))
	for _, c := range r.Account.Credentials {
		if slices.Contains(ids, c.ID) {
			candidates = append(candidates, c)
		}
	}
	if err := p.spend(ctx, current); err != nil {
		return Prompt{}, err
	}
	return p.service.issue(ctx, next, candidates, alone, p.f.ExpiresAt)
}

// ContinueStep replaces a step-up challenge in the caller's transaction
// once its verified answer leaves the step-up owed: it commits the
// answer's single use as Commit does, then issues, under the same
// deadline, a ticket that carries the answer and asks candidates (the
// caller's Answerable selection), never a primary: no carried proof can
// supply one. A last recovery code never continues, as at a sign-in.
func (p *PreparedVerification) ContinueStep(ctx context.Context, current Binding, candidates []Credential) (Prompt, error) {
	if err := inAct(ctx); err != nil {
		return Prompt{}, err
	}
	if p.LastCode() {
		return Prompt{}, ErrLastCodeLeavesChallenge
	}
	next, ok := current.With(p.Proof())
	visited(len(candidates))
	if !ok || current.Step == nil || !p.f.Binding.equal(current) ||
		slices.ContainsFunc(candidates, func(c Credential) bool { return c.Method.primary() }) {
		return Prompt{}, ErrExpiredChallenge
	}
	if err := p.spend(ctx, current); err != nil {
		return Prompt{}, err
	}
	// A step flow admits its links whatever alone says.
	return p.service.issue(ctx, next, candidates, nil, p.f.ExpiresAt)
}

// Commit requires a fresh verdict containing the verified answer, not a
// session proof carried from an earlier challenge. The transaction owner
// also records Rule 5 changes, the final-code protection transition, any
// resulting lineage and the audit. Any error aborts all writes.
func (p *PreparedVerification) Commit(ctx context.Context, current Binding, v Verdict) error {
	if err := inAct(ctx); err != nil {
		return err
	}
	proof := p.candidate.Proof
	// A step-up's verdict carries every answer its ticket verified in the
	// challenge it adds; a sign-in's (authorized) starts with them.
	if current.stepAnswer() && slices.ContainsFunc(current.Verified(), func(want Proof) bool {
		return !slices.ContainsFunc(v.assurance.Latest(), func(q Proof) bool { return sameProof(q, want) })
	}) {
		return ErrExpiredChallenge
	}
	if !p.f.Binding.equal(current) || !current.authorized(v) ||
		!slices.ContainsFunc(v.assurance.Latest(), func(q Proof) bool { return sameProof(q, proof) }) {
		return ErrExpiredChallenge
	}
	return p.spend(ctx, current)
}

// spend consumes the challenge and the answer's single use in the caller's
// transaction.
func (p *PreparedVerification) spend(ctx context.Context, current Binding) error {
	proof := p.candidate.Proof
	s := p.service
	// A mailed code consumes the challenge only under the code revision it
	// was checked against, and within its lifetime.
	mailed := proof.Method == KindEmailOTP
	if mailed && (p.f.Mailed == nil || !s.now().Before(p.f.Mailed.SentAt.Add(EmailOTPLifetime))) {
		return ErrExpiredChallenge
	}
	if err := s.store.consumeFlow(ctx, p.f, s.now(), mailed); err != nil {
		return err
	}
	if proof.Method == KindPassword || proof.Method == KindLink || mailed {
		return nil // The verifier and the gate checked the same credential version.
	}
	if proof.Method == KindRecovery {
		return p.consumeCode(ctx)
	}
	f, err := s.factor(ctx, current.UserID, proof.FactorID)
	if err != nil {
		return err
	}
	if !f.valid() || f.Version != proof.FactorVersion || !f.Anchors.Equal(proof.Anchors) || f.Algorithm != proof.Algorithm || f.Method != proof.Method {
		return ErrFactorChanged
	}
	if f.LastStep >= p.candidate.step {
		return ErrBadCode
	}
	next := f.clone()
	next.LastStep = p.candidate.step
	next.rebind()
	return s.store.putFactor(ctx, &f, next)
}

func (p *PreparedVerification) consumeCode(ctx context.Context) error {
	proof := p.candidate.Proof
	b, err := p.service.store.Recovery(ctx, p.f.Binding.UserID)
	if err != nil {
		return err
	}
	if b.ID != proof.FactorID || b.Version != proof.FactorVersion || !b.valid() || !b.Anchors.Equal(proof.Anchors) || len(b.Digests) != p.count {
		return ErrFactorChanged
	}
	// Re-check the cardinality too. Another successful use must never turn a
	// non-terminal consumption into the final use outside a credential act.
	i := slices.IndexFunc(b.Digests, func(d []byte) bool { return bytes.Equal(d, p.candidate.digest) })
	if i < 0 {
		return ErrBadCode
	}
	if p.LastCode() {
		return p.service.store.RemoveRecovery(ctx, b.UserID, b.ID)
	}
	b.Digests = slices.Delete(b.Digests, i, i+1)
	b.rebind()
	return p.service.store.putRecovery(ctx, b.ID, b)
}
