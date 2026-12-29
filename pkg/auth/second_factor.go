package auth

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

var (
	ErrSecondFactor = errors.New("auth: second factor required")
	ErrStepUp       = errors.New("auth: fresh proof required")
	ErrRestricted   = errors.New("auth: restricted session")
)

// The prompt can be returned to the initiating client. Neither the ticket
// nor any proof belongs in error strings or telemetry.
type ChallengeError struct {
	Prompt    mfa.Prompt
	AccountID string `json:"-"`
}

func (*ChallengeError) Error() string { return ErrSecondFactor.Error() }
func (*ChallengeError) Unwrap() error { return ErrSecondFactor }

type recordsEpoch struct {
	claim time.Time
	roles map[string]bool
}

// Records holds the local view of the records step. Store and history
// are shared between replicas. Arming is per serving process.
type Records struct {
	report         func(RecordEvent)
	bootstrap      sync.Mutex
	noRecordsClaim atomic.Bool
	store          mfa.Store
	factors        *mfa.Service
	acts           *CredentialActs
	backfill       Backfill
	epoch          atomic.Pointer[recordsEpoch]
}

func NewRecords(store mfa.Store, ring mfa.KeyRing, acts *CredentialActs, b Backfill, opts mfa.Options) (*Records, error) {
	if acts == nil || acts.ring == nil {
		return nil, errors.New("auth: missing credential acts")
	}
	r := &Records{store: store, acts: acts, backfill: b}
	r.backfill.Transactions = acts.runner
	// A linked account loads its hint rows from the store that holds its
	// credentials, in the same snapshot.
	if hints, ok := store.(mfa.EvidenceStore); ok && r.backfill.Hints == nil {
		r.backfill.Hints = hints.LinkEvidence
	}
	opts.RecordsArmed = r.Armed
	f, err := mfa.NewService(store, ring, opts)
	if err != nil {
		return nil, err
	}
	r.factors = f
	return r, nil
}

func (r *Records) Armed() bool { return r != nil && r.epoch.Load() != nil }

// RecordsArmed reports this replica's observation. Only an act's own
// admission decides whether it may proceed.
func (s *Service) RecordsArmed() bool { return s != nil && s.records.Armed() }

// CredentialActLifetime bounds a client's receipt reconciliation window.
func (s *Service) CredentialActLifetime() time.Duration {
	if !s.RecordsEnabled() || s.records.acts == nil {
		return 0
	}
	return s.records.acts.lifetime()
}

func (r *Records) publish(claim time.Time, roles map[string]bool) error {
	if r == nil || claim.IsZero() || roles == nil {
		return errors.New("auth: missing role snapshot or first claim time")
	}
	r.epoch.CompareAndSwap(nil, &recordsEpoch{claim: claim.UTC(), roles: maps.Clone(roles)})
	return nil
}

func landing(org, team string) mfa.Scope {
	if team != "" {
		return mfa.ScopeForTeam(org, team)
	}
	if org != "" {
		return mfa.ScopeForOrg(org)
	}
	return mfa.AccountScope()
}
func (l loginContext) scope() mfa.Scope { return landing(l.orgID, l.teamID) }

func (s *Service) facts(ctx context.Context, u identity.User) (identity.User, mfa.Account, error) {
	if s.records == nil {
		// An embedded service without an MFA store still evaluates every mint
		// against the account's primary and its explicit protection marks.
		a := mfa.Account{Disabled: u.Status.SignInRefused()}
		if p := u.Provenance; p != nil {
			a.Marked = p.Marked
			a.Sticky = p.Sticky
		}
		if u.PasswordHash != "" {
			c := mfa.Credential{ID: "password", Version: 1, Method: mfa.KindPassword, Level: mfa.AAL1, Anchors: mfa.Anchors{}}
			if p := u.Provenance; p != nil && p.PasswordStamp.Matches("password", u.PasswordHash) {
				c = p.Password.Clone()
			}
			a.Credentials = append(a.Credentials, c)
		}
		return u, a, nil
	}
	r := s.records
	var claim time.Time
	var held bool
	if epoch := r.epoch.Load(); epoch != nil {
		claim = epoch.claim
		held = epoch.roles[u.ID]
	}
	writers, err := s.writerEpoch()
	if err != nil {
		return identity.User{}, mfa.Account{}, err
	}
	b := r.backfill
	b.writers = writers
	b.trust = trustView{live: s.liveConfig, armed: r.Armed()}
	row, a, err := b.LoadProvenance(ctx, s.store, u.ID, claim, held)
	if err != nil {
		return identity.User{}, mfa.Account{}, err
	}
	factors, err := r.factors.WithWriterCheck(writers.known).Credentials(ctx, row.ID)
	if err != nil {
		return identity.User{}, mfa.Account{}, err
	}
	a.Credentials = append(a.Credentials, factors...)
	if row.Email != "" && s.EmailEnabled() {
		// The mailbox is read, never stored: the gate counts it only where
		// a policy allows the email OTP, and no inventory lists it.
		a.Credentials = append(a.Credentials, mfa.MailboxCredential(row.CredentialVersion))
	}
	return row, a, nil
}

func findCredential(a mfa.Account, id string) (mfa.Credential, error) {
	for _, c := range a.Credentials {
		if c.ID == id {
			return c.Clone(), nil
		}
	}
	return mfa.Credential{}, ErrInvalidCredentials
}

func (s *Service) primary(ctx context.Context, u identity.User, credentialID string) (mfa.Proof, error) {
	c, _, err := s.primaryFacts(ctx, u, credentialID)
	if err != nil {
		return mfa.Proof{}, err
	}
	return c.Proof(s.now().UTC().Truncate(time.Millisecond)), nil
}

func (s *Service) primaryFacts(ctx context.Context, u identity.User, credentialID string) (mfa.Credential, mfa.Account, error) {
	row, a, err := s.facts(ctx, u)
	if err != nil {
		return mfa.Credential{}, mfa.Account{}, err
	}
	if credentialID == "password" && row.PasswordHash != u.PasswordHash {
		return mfa.Credential{}, mfa.Account{}, ErrCredentialConflict
	}
	if s.records == nil && credentialID != "password" {
		links, err := s.store.ListOIDCLinksByUser(ctx, u.ID)
		if err != nil {
			return mfa.Credential{}, mfa.Account{}, err
		}
		for _, link := range links {
			if identity.LinkCredentialID(link.Provider, link.ProviderUserID) == credentialID {
				return historicLink(link, u.CreatedAt, ""), a, nil
			}
		}
	}
	c, err := findCredential(a, credentialID)
	if err != nil {
		return mfa.Credential{}, mfa.Account{}, err
	}
	return c, a, nil
}

func (s *Service) opening(ctx context.Context, lc loginContext, root SessionRoot, primary mfa.Proof) (loginContext, error) {
	var req mfa.Request
	var decision mfa.Decision
	original := lc
	// The adaptive signals are read once per attempt, outside the posting
	// transaction; a failed read counts every signal (fail closed).
	signals := mfa.RiskSignals(0)
	riskFailed := false
	if s.riskEval != nil {
		in := riskInputsFrom(ctx)
		in.AccountID = lc.user.ID
		if in.Now.IsZero() {
			in.Now = s.now()
		}
		got, err := s.riskEval.Signals(ctx, in)
		if err != nil {
			signals = mfa.AllSignals()
			riskFailed = true
			if s.logger != nil {
				s.logger.Warn("auth: risk signals for account %s unavailable, keeping the held-factor challenge: %v", lc.user.ID, err)
			}
		} else {
			signals = got
		}
	}
	err := s.policyRead(ctx, func(ctx context.Context) error {
		lc = original
		row, a, err := s.facts(ctx, lc.user)
		if err != nil {
			return err
		}
		if s.records == nil && primary.Method == mfa.KindLink {
			a.Credentials = append(a.Credentials, mfa.Credential{ID: primary.FactorID, Version: primary.FactorVersion, Method: mfa.KindLink, Level: mfa.AAL1, Anchors: primary.Anchors, Provider: primary.Provider, ProviderAnchor: primary.ProviderAnchor, Unproven: primary.Unproven})
		}
		if s.RecordsEnabled() {
			resolved, err := s.prepareLogin(ctx, row, lc.teamID)
			if err != nil {
				return err
			}
			if resolved.scope() != lc.scope() {
				return ErrCredentialConflict
			}
			lc = resolved
		}
		lc.user = row
		req = mfa.Request{AccountID: row.ID, Root: root.ID, Generation: root.Generation, Use: mfa.Open, Scope: lc.scope(), Account: a, Verified: []mfa.Proof{primary}, Now: s.now().UTC(), RecordsArmed: s.records.Armed(), Signals: signals, RiskFailed: riskFailed}
		decision, err = s.policyDecision(ctx, row, &req)
		return err
	})
	if err != nil {
		return loginContext{}, err
	}
	switch decision.Outcome {
	case mfa.Full, mfa.Restricted:
		return s.signLogin(lc, root, decision.Verdict, mfa.Open)
	case mfa.ChallengeRequired:
		return loginContext{}, s.challenge(ctx, req, decision)
	default:
		return loginContext{}, ErrInvalidCredentials
	}
}

func (s *Service) openPassword(ctx context.Context, lc loginContext, root SessionRoot) (loginContext, error) {
	primary, err := s.primary(ctx, lc.user, "password")
	if err != nil {
		return loginContext{}, err
	}
	return s.opening(ctx, lc, root, primary)
}

func (s *Service) challenge(ctx context.Context, r mfa.Request, d mfa.Decision) error {
	if s.records == nil {
		return ErrSecondFactor
	}
	var prompt mfa.Prompt
	issue := func(tx context.Context) error {
		u, err := s.store.GetUser(tx, r.AccountID)
		if err != nil {
			return err
		}
		if err = sessionRefusal(u); err != nil {
			return err
		}
		generation, err := s.sessions.SessionGeneration(tx, u.ID)
		if err != nil {
			return err
		}
		if generation != r.Generation {
			return ErrSessionRevoked
		}
		u, current, err := s.facts(tx, u)
		if err != nil {
			return err
		}
		r.Account = current
		r.Now = s.now()
		fresh, err := s.policyDecision(tx, u, &r)
		if err != nil {
			return err
		}
		if fresh.Outcome != d.Outcome {
			return ErrCredentialConflict
		}
		b := mfa.Binding{UserID: r.AccountID, Root: r.Root, Generation: r.Generation, Primary: r.Verified[0], Use: r.Use, Scope: r.Scope, Category: r.Category, Act: r.Act, Risk: r.Risk, RiskKnown: true}
		// The ticket offers what it would accept: an answer that completes
		// the sign-in or continues it (mfa.Answerable).
		ids, alone, _ := s.records.factors.AnswerableAlone(b, r)
		if len(ids) == 0 {
			// The gate asks and no answer completes the sign-in or
			// continues it within the offer's bound (mfa.MaxFurtherAnswers):
			// the sign-in is refused, and no ticket that accepts nothing is
			// issued.
			return fmt.Errorf("%w: the sign-in asks a second answer and none can be offered", ErrPolicyNotMet)
		}
		var candidates []mfa.Credential
		for _, c := range current.Credentials {
			if slices.Contains(ids, c.ID) {
				candidates = append(candidates, c)
			}
		}
		prompt, err = s.records.factors.Challenge(tx, b, candidates, alone)
		if err != nil {
			return err
		}
		_, err = s.store.WriteCredential(tx, u.ID, identity.CredentialWrite{})
		return err
	}
	var err error
	if credentialtx.InTransaction(ctx) {
		err = issue(ctx)
	} else {
		err = s.records.acts.runner.Run(ctx, issue)
	}
	if err != nil {
		return err
	}
	return &ChallengeError{Prompt: prompt, AccountID: r.AccountID}
}

func (s *Service) renew(ctx context.Context, lc loginContext, prev Session) (loginContext, error) {
	var result loginContext
	err := s.policyRead(ctx, func(tx context.Context) error {
		var err error
		result, err = s.renewIn(tx, lc, prev)
		return err
	})
	return result, err
}

func (s *Service) renewIn(ctx context.Context, lc loginContext, prev Session) (loginContext, error) {
	row, a, err := s.facts(ctx, lc.user)
	if err != nil {
		return loginContext{}, err
	}
	if s.records != nil {
		lc, err = s.prepareLogin(ctx, row, "")
		if err != nil {
			return loginContext{}, err
		}
	}
	if s.records != nil && (!sessionProof(prev).valid("session") || !s.trustedStamp(prev.ProofStamp)) {
		prev, err = s.sessionByHash(ctx, prev.TokenHash)
		if err != nil {
			return loginContext{}, err
		}
	}
	carried := s.carriedSession(prev)
	v, err := s.carry(ctx, row, a, prev.root(), carried, mfa.Renew, lc.scope(), false)
	if err != nil {
		return loginContext{}, err
	}
	lc.user = row
	return s.signLogin(lc, prev.root(), v, mfa.Renew)
}
func (s *Service) carriedSession(session Session) mfa.Assurance {
	if sessionProof(session).valid("session") && s.trustedStamp(session.ProofStamp) {
		return session.Assurance.Clone()
	}
	if s.records != nil {
		return mfa.MissingAssurance()
	}
	return mfa.LegacyAssurance(nil)
}

func (s *Service) carry(ctx context.Context, u identity.User, a mfa.Account, root SessionRoot, carried mfa.Assurance, use mfa.Use, scope mfa.Scope, pat bool) (mfa.Verdict, error) {
	return s.evaluatePresentation(ctx, u, mfa.Request{AccountID: u.ID, Root: root.ID, Generation: root.Generation, Use: use, Scope: scope, Account: a, Carried: carried, Now: s.now().UTC(), RecordsArmed: s.records.Armed(), PAT: pat})
}

func (s *Service) evaluatePresentation(ctx context.Context, u identity.User, r mfa.Request) (mfa.Verdict, error) {
	d, err := s.policyDecision(ctx, u, &r)
	if err != nil {
		return mfa.Verdict{}, err
	}
	if r.PAT && d.Outcome == mfa.Refused {
		return mfa.Verdict{}, ErrPATPolicy
	}
	if d.Outcome == mfa.StepUpRequired {
		if !r.PAT && (r.Use == mfa.Check || r.Use == mfa.Rescope) {
			g := u.Grants(r.Scope.OrgID, r.Scope.TeamID)
			return mfa.Verdict{}, proofNeeded{mfa.Action{Operation: mfa.MeetBinding, Target: u.ID, Scope: r.Scope, Destination: r.Scope, Authority: "use", Use: mfa.StepUp, AuthorityVersion: u.AuthorityVersion, TeamVersion: g.Team, OrgVersion: g.Org}}
		}
		return mfa.Verdict{}, ErrStepUp
	}
	if !d.Verdict.ValidFor(u.ID, r.Root, r.Use, r.Scope) || !d.Verdict.ValidGeneration(r.Generation) {
		return mfa.Verdict{}, ErrTokenRevoked
	}
	return d.Verdict, nil
}
