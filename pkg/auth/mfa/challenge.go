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
		KindTOTP: totp{ring: ring, window: window}, KindRecovery: recovery{ring: ring},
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
	Password *Proof   `bson:"password,omitempty"`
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
}

func (b Binding) stepAnswer() bool {
	return b.Step != nil && (b.Use == StepUp || b.Use == Enroll)
}

func (b Binding) clone() Binding {
	if b.Step != nil {
		step := *b.Step
		step.Action = step.Action.Clone()
		if step.First != nil {
			first := step.First.Clone()
			step.First = &first
		}
		step.AccessExpires = step.AccessExpires.UTC().Truncate(time.Millisecond)
		b.Step = &step
	}
	if b.Password != nil {
		proof := b.Password.Clone()
		proof.At = proof.At.UTC().Truncate(time.Millisecond)
		proof.Anchors = Union(proof.Anchors)
		b.Password = &proof
	}
	b.Primary = b.Primary.Clone()
	b.Primary.At = b.Primary.At.UTC().Truncate(time.Millisecond)
	b.Primary.Anchors = Union(b.Primary.Anchors)
	return b
}
func (b Binding) equal(current Binding) bool { return reflect.DeepEqual(b.clone(), current.clone()) }
func (b Binding) valid() bool {
	if b.UserID == "" || b.Root == "" || b.Generation < 0 || !b.Scope.Valid() || !b.Primary.Method.primary() {
		return false
	}
	if b.Primary.Method != KindStandIn && (b.Primary.FactorID == "" || b.Primary.At.IsZero()) {
		return false
	}
	if p := b.Password; p != nil && (b.Use != Open || b.Primary.Method != KindLink || p.Method != KindPassword || p.FactorID != "password" || p.FactorVersion < 1 || p.At.IsZero() || p.Replaced) {
		return false
	}
	if b.Step != nil {
		if p := b.Step.First; p != nil && (p.Method != KindPassword && p.Method != KindLink || p.FactorID == "" || p.FactorVersion < 1 || p.At.IsZero() || p.Replaced) {
			return false
		}
		a := b.Step.Action
		if !b.stepAnswer() || b.Step.MaximumAge < 0 || b.Step.AccessExpires.IsZero() ||
			a.Operation == "" || a.Target == "" || a.Use != b.Use || a.Scope != b.Scope || a.Category != b.Category || a.Act != b.Act {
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
	}
	return false
}
func sameProof(got, want Proof) bool {
	return got.FactorID == want.FactorID && got.FactorVersion == want.FactorVersion && got.Method == want.Method &&
		got.AssertedTime == want.AssertedTime && got.At.UTC().Truncate(time.Millisecond).Equal(want.At.UTC().Truncate(time.Millisecond))
}
func (b Binding) authorized(v Verdict) bool {
	if !b.valid() || !v.ValidFor(b.UserID, b.Root, b.Use, b.Scope) || !v.ValidGeneration(b.Generation) || v.Category() != b.Category || v.Act() != b.Act {
		return false
	}
	if b.Step != nil && (!v.ValidAction(b.Step.Action) || b.Category != "" && !v.Authority().Met) {
		return false
	}
	if len(v.assurance.Proofs) == 0 || !sameProof(v.assurance.Proofs[0], b.Primary) {
		return false
	}
	return b.Password == nil || len(v.assurance.Proofs) > 1 && sameProof(v.assurance.Proofs[1], *b.Password)
}

// Choice contains no account or credential material. Version stays internal
// and is checked again after the user picks a method.
type Choice struct {
	ID      string `bson:"id" json:"id"`
	Kind    Kind   `bson:"kind" json:"kind"`
	Version int64  `bson:"version" json:"-"`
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

// Challenge offers only candidates the gate selected. Issuance goes through
// the same standing transaction as an enrollment start, preventing creation
// after an erasure. No credential has been issued at this point.
func (s *Service) Challenge(ctx context.Context, b Binding, candidates []Credential) (Prompt, error) {
	return s.issue(ctx, b, candidates, time.Time{})
}

func (s *Service) issue(ctx context.Context, b Binding, candidates []Credential, deadline time.Time) (Prompt, error) {
	if err := inAct(ctx); err != nil {
		return Prompt{}, err
	}
	if !b.valid() {
		return Prompt{}, ErrExpiredChallenge
	}
	var result Prompt
	for _, c := range candidates {
		request := ChallengeRequest{Binding: b, Credential: c}
		var prompt Prompt
		var err error
		if method, ok := s.methods[c.Method]; ok {
			prompt, err = method.Challenge(request)
		} else if c.Method == KindPassword && c.ID == "password" && (b.stepAnswer() || b.Use == Open && b.Primary.Method == KindLink && b.Password == nil) {
			prompt, err = request.prompt(KindPassword)
		} else if c.Method == KindLink && c.Provider != "" && (b.stepAnswer() || b.Use == Open && b.Primary.Anchors.Contains(Mail) && c.ID != b.Primary.FactorID) {
			prompt, err = request.prompt(KindLink)
		} else {
			continue
		}
		if err != nil {
			continue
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
	if b.stepAnswer() && (deadline.IsZero() || b.Step.AccessExpires.Before(deadline)) {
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
	f, choice, err := s.linkChoice(ctx, digest, factorID, false, false)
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
	f, choice, err := s.linkChoice(ctx, id, factorID, false, true)
	if err != nil {
		return Binding{}, Choice{}, err
	}
	return f.Binding.clone(), choice, nil
}

func (s *Service) linkChoice(ctx context.Context, id, factorID string, attempt, step bool) (flow, Choice, error) {
	if id == "" || factorID == "" || credentialtx.InTransaction(ctx) {
		return flow{}, Choice{}, ErrExpiredChallenge
	}
	f, err := s.store.getFlow(ctx, id, false, attempt, s.now())
	if err != nil {
		return flow{}, Choice{}, err
	}
	if !f.Binding.valid() || step != f.Binding.stepAnswer() || !step && (f.Binding.Use != Open || !f.Binding.Primary.Anchors.Contains(Mail)) {
		return flow{}, Choice{}, ErrExpiredChallenge
	}
	choice, err := f.choice(KindLink, factorID)
	return f, choice, err
}

// PrepareLink is only called on return from a verified connector exchange.
// The service resolves the subject to the same live credential again in the
// transaction. An identity provider supplies a primary proof here, never AMR.
func (s *Service) PrepareLink(ctx context.Context, id, factorID string, verify func(Binding, Choice) (Proof, error)) (*PreparedVerification, error) {
	return s.prepareLink(ctx, id, factorID, time.Time{}, verify)
}

// PrepareStepLink keeps the provider request clock separate from both
// the signed authentication time and the time of the eventual action.
func (s *Service) PrepareStepLink(ctx context.Context, id, factorID string, started time.Time, verify func(Binding, Choice) (Proof, error)) (*PreparedVerification, error) {
	if started.IsZero() || started.After(s.now()) {
		return nil, ErrExpiredChallenge
	}
	return s.prepareLink(ctx, id, factorID, started, verify)
}

func (s *Service) prepareLink(ctx context.Context, id, factorID string, started time.Time, verify func(Binding, Choice) (Proof, error)) (*PreparedVerification, error) {
	f, choice, err := s.linkChoice(ctx, id, factorID, true, !started.IsZero())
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

// Continue replaces a challenge in the caller's transaction. No credential
// was issued. The new ticket cannot outlive the first challenge.
func (p *PreparedVerification) Continue(ctx context.Context, current Binding, candidates []Credential) (Prompt, error) {
	if err := inAct(ctx); err != nil {
		return Prompt{}, err
	}
	proof := p.Proof()
	if current.Use != Open || proof.Method != KindPassword || !p.f.Binding.equal(current) || current.Password != nil {
		return Prompt{}, ErrExpiredChallenge
	}
	if err := p.service.store.consumeFlow(ctx, p.f, p.service.now()); err != nil {
		return Prompt{}, err
	}
	current.Password = &proof
	return p.service.issue(ctx, current, candidates, p.f.ExpiresAt)
}

// ContinueStep replaces a verified primary with a held-factor challenge
// under the same deadline. No carried proof can supply that primary.
func (p *PreparedVerification) ContinueStep(ctx context.Context, current Binding, candidates []Credential) (Prompt, error) {
	if err := inAct(ctx); err != nil {
		return Prompt{}, err
	}
	proof := p.Proof()
	if !current.stepAnswer() || current.Step.First != nil || !p.f.Binding.equal(current) ||
		(proof.Method != KindLink && proof.Method != KindPassword) || slices.ContainsFunc(candidates, func(c Credential) bool { return c.Method.primary() }) {
		return Prompt{}, ErrExpiredChallenge
	}
	if err := p.service.store.consumeFlow(ctx, p.f, p.service.now()); err != nil {
		return Prompt{}, err
	}
	current = current.clone()
	current.Step.First = &proof
	return p.service.issue(ctx, current, candidates, p.f.ExpiresAt)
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
	if current.stepAnswer() && current.Step.First != nil &&
		!slices.ContainsFunc(v.assurance.Latest(), func(q Proof) bool { return sameProof(q, *current.Step.First) }) {
		return ErrExpiredChallenge
	}
	if !p.f.Binding.equal(current) || !current.authorized(v) ||
		!slices.ContainsFunc(v.assurance.Latest(), func(q Proof) bool { return sameProof(q, proof) }) {
		return ErrExpiredChallenge
	}
	s := p.service
	if err := s.store.consumeFlow(ctx, p.f, s.now()); err != nil {
		return err
	}
	if proof.Method == KindPassword || proof.Method == KindLink {
		return nil // The verifier and the gate checked the same primary credential version.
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
