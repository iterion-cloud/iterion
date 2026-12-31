package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// A sign-in has no standing session. The ticket names the prospective root,
// generation, account and destination. Read the generation before the primary
// credentials on admission and again inside the committing transaction.
func (s *Service) challengeAccount(ctx context.Context, b mfa.Binding) (identity.User, mfa.Account, error) {
	if b.Use != mfa.Open {
		return identity.User{}, mfa.Account{}, mfa.ErrExpiredChallenge
	}
	generation, err := s.sessions.SessionGeneration(ctx, b.UserID)
	if err != nil {
		return identity.User{}, mfa.Account{}, err
	}
	if generation != b.Generation {
		return identity.User{}, mfa.Account{}, ErrSessionRevoked
	}
	u, a, err := s.facts(ctx, identity.User{ID: b.UserID})
	if errors.Is(err, identity.ErrNotFound) {
		// facts reads an erased account as absent: the account the
		// challenge names may no longer sign in.
		return identity.User{}, mfa.Account{}, ErrAccountErased
	}
	if err != nil {
		return identity.User{}, mfa.Account{}, err
	}
	return u, a, sessionRefusal(u)
}

type signInAnswer struct {
	proof         *mfa.PreparedVerification
	userAgent, ip string
	original      identity.User
	result        LoginResult
	next          *ChallengeError
	actor         *Identity
	stepNext      *StepContinuation
	// verified are the proofs the committing evaluation counted for the
	// session it published: every answer the ticket verified, then this one.
	verified []mfa.Proof
}

func (s *Service) VerifySecondFactor(ctx context.Context, ticket string, kind mfa.Kind, factorID, code, ua, ip string) (LoginResult, error) {
	return s.verifyAnswer(ctx, nil, ticket, kind, factorID, code, ua, ip)
}

func (s *Service) readAnswer(ctx context.Context, actor *Identity, b mfa.Binding) (identity.User, mfa.Account, mfa.Request, error) {
	if actor != nil {
		u, r, err := s.stepSnapshot(ctx, *actor, b)
		return u, r.Account, r, err
	}
	u, a, err := s.challengeAccount(ctx, b)
	return u, a, mfa.Request{}, err
}

func (s *Service) verifyAnswer(ctx context.Context, actor *Identity, ticket string, kind mfa.Kind, factorID, code, ua, ip string) (LoginResult, error) {
	if s.records == nil || code == "" {
		return LoginResult{}, mfa.ErrExpiredChallenge
	}
	factors := s.records.factors
	b, err := factors.BindingFor(ctx, ticket, false)
	if ActID(ctx) != "" && (errors.Is(err, mfa.ErrExpiredChallenge) || err == nil && kind == mfa.KindRecovery) {
		// A second, still-valid ticket might name the same batch. Check an
		// existing id before the absence of the consumed batch masks a mismatch.
		result, receiptErr := s.replayFinalCode(ctx, actor, ticket, kind, factorID)
		if receiptErr != nil || result.Replayed {
			return result, receiptErr
		}
	}
	if err != nil {
		return LoginResult{}, err
	}
	u, a, _, err := s.readAnswer(ctx, actor, b)
	if err != nil {
		return LoginResult{}, err
	}
	answer := signInAnswer{original: u, actor: actor, userAgent: ua, ip: ip}
	switch kind {
	case mfa.KindPassword:
		answer.proof, err = factors.PreparePassword(ctx, ticket, factorID, func(bound mfa.Binding, choice mfa.Choice) (mfa.Proof, error) {
			c, err := findCredential(a, choice.ID)
			if err != nil || c.Version != choice.Version || c.Method != mfa.KindPassword || c.Unusable || !reflect.DeepEqual(bound, b) {
				return mfa.Proof{}, mfa.ErrExpiredChallenge
			}
			if err = s.provePassword(ctx, u, code); err != nil {
				return mfa.Proof{}, err
			}
			if err = s.checkReplaced(ctx, u, code); err != nil {
				if errors.Is(err, ErrBootstrapReplaced) {
					return mfa.Proof{}, mfa.ErrBadCode
				}
				return mfa.Proof{}, err
			}
			return c.Proof(s.now().UTC().Truncate(time.Millisecond)), nil
		})
	case mfa.KindEmailOTP:
		// Checked against the mailbox this read sees: an absent one still
		// spends the attempt and refuses the answer.
		box, _ := mailboxOf(u, a)
		answer.proof, err = factors.PrepareMailedCode(ctx, ticket, factorID, code, box)
	default:
		answer.proof, err = factors.PrepareVerify(ctx, ticket, kind, factorID, code)
	}
	if err != nil {
		return LoginResult{}, err
	}
	if !reflect.DeepEqual(b, answer.proof.Binding()) {
		return LoginResult{}, mfa.ErrExpiredChallenge
	}

	if answer.proof.LastCode() {
		return s.consumeFinalCode(ctx, &answer, ticket, factorID)
	}
	// No version bump or history for an ordinary sign-in. Keep the attempt
	// reservation and verified answer across transient write conflicts.
	return s.finishAnswer(ctx, answer)
}

// BeginLinkAnswer selects an existing identity. The caller cannot supply a
// provider or subject to change the destination of the challenge.
func (s *Service) BeginLinkAnswer(ctx context.Context, ticket, factorID string) (oidc.LinkAnswer, error) {
	if s.records == nil {
		return oidc.LinkAnswer{}, mfa.ErrExpiredChallenge
	}
	id, b, choice, err := s.records.factors.LinkChallenge(ctx, ticket, factorID)
	if err != nil {
		return oidc.LinkAnswer{}, err
	}
	_, a, err := s.challengeAccount(ctx, b)
	if err != nil {
		return oidc.LinkAnswer{}, err
	}
	c, err := findCredential(a, choice.ID)
	if err != nil || c.Method != mfa.KindLink || c.Provider == "" || c.Version != choice.Version || c.Unusable {
		return oidc.LinkAnswer{}, mfa.ErrExpiredChallenge
	}
	return oidc.LinkAnswer{Challenge: id, Factor: choice.ID, Provider: c.Provider}, nil
}

// FinishLinkAnswer never provisions, grants, or links. It takes the identity
// returned by the connector and commits the original challenge transaction.
func (s *Service) FinishLinkAnswer(ctx context.Context, pending oidc.LinkAnswer, ext oidc.ExternalUser, ua, ip string) (LoginResult, error) {
	if s.records == nil || pending.Provider == "" || pending.Provider != ext.Provider || ext.Subject == "" {
		return LoginResult{}, mfa.ErrExpiredChallenge
	}
	prepared, err := s.records.factors.PrepareLink(ctx, pending.Challenge, pending.Factor, func(b mfa.Binding, choice mfa.Choice) (mfa.Proof, error) {
		if choice.ID != identity.LinkCredentialID(ext.Provider, ext.Subject) {
			return mfa.Proof{}, mfa.ErrBadCode
		}
		_, a, err := s.challengeAccount(ctx, b)
		if err != nil {
			return mfa.Proof{}, err
		}
		c, err := findCredential(a, choice.ID)
		if err != nil || c.Provider != ext.Provider || c.Unusable {
			return mfa.Proof{}, mfa.ErrExpiredChallenge
		}
		return s.linkProof(c, a.IdPTrust[c.ID], ext, s.now())
	})
	if err != nil {
		return LoginResult{}, err
	}
	return s.finishAnswer(ctx, signInAnswer{proof: prepared, userAgent: ua, ip: ip})
}

func (s *Service) finishAnswer(ctx context.Context, answer signInAnswer) (LoginResult, error) {
	err := credentialtx.Retry(ctx, s.records.acts.timeout, func(attempt context.Context) error {
		return s.records.acts.runner.Run(attempt, func(tx context.Context) error {
			return s.commitAnswer(tx, &answer, nil)
		})
	})
	if err != nil {
		return LoginResult{}, err
	}
	if answer.stepNext != nil {
		return LoginResult{}, answer.stepNext
	}
	if answer.next != nil {
		return LoginResult{}, answer.next
	}
	if answer.proof != nil {
		s.settleCloneWarning(ctx, answer.result.Restricted, answer.verified, answer.proof.Binding().UserID)
	}
	return answer.result, nil
}

// settleCloneWarning clears the clone warning after a full sign-in that
// proved a held factor (mfa.StrongProof) among the proofs it verified,
// whichever answer it was: never after a restricted one, nor on primary
// credentials' proofs or an email OTP alone, which stands beside the
// factors.
func (s *Service) settleCloneWarning(ctx context.Context, restricted bool, verified []mfa.Proof, userID string) {
	if !restricted && slices.ContainsFunc(verified, mfa.StrongProof) {
		s.ClearCloneWarning(ctx, userID)
	}
}

// The receipt binds the account, the ticket, the kind, the factor and
// whether a step-up or an opening consumed the code. It never binds the
// lineage: a step-up ends the caller's lineage itself, so the retry from
// its successor or from a new sign-in must still find the record.
func finalCodeBinding(actor *Identity, userID, ticket string, kind mfa.Kind, factorID string) actBinding {
	b := actBinding{actor: userID, target: userID, kind: "mfa.consume_last_code", inputs: []string{mfa.ChallengeID(ticket), string(kind), factorID}}
	if actor != nil {
		b.inputs = append(b.inputs, "step-up", actor.UserID)
	}
	return b
}

// Once committed neither the ticket nor the batch exists. The opaque
// ticket contains an independent random public id. A retry must match the
// keyed binding of that id for this account, method and factor. A receipt
// discloses no identity or session. A local-only record never answers done.
func (s *Service) replayFinalCode(ctx context.Context, actor *Identity, ticket string, kind mfa.Kind, factorID string) (LoginResult, error) {
	if mfa.ChallengeID(ticket) == "" {
		return LoginResult{}, mfa.ErrExpiredChallenge
	}
	acts := s.records.acts
	foundReceipt := false
	err := credentialtx.Retry(ctx, acts.timeout, func(attempt context.Context) error {
		for _, majority := range []bool{true, false} {
			record, found, err := acts.history.lookup(attempt, ActID(attempt), majority)
			if err != nil {
				return ErrCredentialNotDurable
			}
			if !found {
				continue
			}
			if err = acts.validateBinding(record, ActID(attempt), finalCodeBinding(actor, record.UserID, ticket, kind, factorID)); err != nil {
				return err
			}
			if !majority {
				return ErrCredentialNotDurable
			}
			foundReceipt = true
			return nil
		}
		return nil
	})
	return LoginResult{Replayed: foundReceipt && err == nil}, err
}

type finalCodeAdmission struct {
	user    identity.User
	marking *identity.AccountProvenance
}

func (s *Service) consumeFinalCode(ctx context.Context, answer *signInAnswer, ticket, factorID string) (LoginResult, error) {
	b := answer.proof.Binding()
	if mfa.ChallengeID(ticket) == "" {
		return LoginResult{}, mfa.ErrExpiredChallenge
	}
	ctx, release, err := s.claimCredentialChange(ctx, b.UserID)
	if err != nil {
		return LoginResult{}, err
	}
	defer release()
	binding := finalCodeBinding(answer.actor, b.UserID, ticket, mfa.KindRecovery, factorID)
	first := true
	replayed, err := s.records.acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		u, a, _, err := s.readAnswer(attempt, answer.actor, b)
		if err != nil {
			return binding, nil, err
		}
		if first {
			first = false
			if u.CredentialVersion != answer.original.CredentialVersion {
				return binding, nil, ErrCredentialConflict
			}
		}
		return binding, func(pre context.Context) (func(context.Context) error, error) {
			c, err := findCredential(a, answer.proof.Proof().FactorID)
			if err != nil {
				return nil, err
			}
			admission := finalCodeAdmission{user: u}
			if !a.AfterRemoval(c, mfa.Authority{}).Enrolled() && s.records.Armed() {
				// The bootstrap designation may need Argon2. Bind all of its
				// inputs before entering the transaction, including re-seals.
				admission.marking = u.Provenance.Clone()
				if err = s.markBootstrap(pre, u, admission.marking); err != nil {
					return nil, err
				}
			}
			return func(tx context.Context) error { return s.commitAnswer(tx, answer, &admission) }, nil
		}, nil
	})
	if err != nil || replayed {
		return LoginResult{Replayed: replayed}, err
	}
	s.settleCloneWarning(ctx, answer.result.Restricted, answer.verified, b.UserID)
	return answer.result, nil
}

func (s *Service) commitAnswer(tx context.Context, answer *signInAnswer, final *finalCodeAdmission) error {
	answer.result, answer.next, answer.stepNext, answer.verified = LoginResult{}, nil, nil, nil
	p := answer.proof
	b := p.Binding()
	u, a, step, err := s.readAnswer(tx, answer.actor, b)
	if err != nil {
		return err
	}
	proof := p.Proof()
	if p.LastCode() != (final != nil) {
		return mfa.ErrBadCode
	}
	if final != nil && (final.user.CredentialVersion != u.CredentialVersion || final.user.Email != u.Email ||
		final.user.PasswordHash != u.PasswordHash || !reflect.DeepEqual(final.user.Provenance, u.Provenance)) {
		return ErrCredentialConflict
	}
	if proof.Method == mfa.KindPassword && (u.CredentialVersion != answer.original.CredentialVersion || u.PasswordHash != answer.original.PasswordHash || !reflect.DeepEqual(u.Provenance, answer.original.Provenance) || passwordProofLocked(s.now(), u)) {
		return mfa.ErrExpiredChallenge
	}
	if answer.actor != nil {
		return s.commitStep(tx, answer, final, u, step)
	}
	lc, err := s.prepareLogin(tx, u, b.Scope.TeamID)
	if err != nil {
		return err
	}
	if lc.scope() != b.Scope {
		return mfa.ErrExpiredChallenge
	}
	req := signInRequest(u, a, b, s.now(), s.records.Armed())
	if _, err := s.policyDecision(tx, u, &req); err != nil {
		return err
	}
	// A ticket whose evaluation no longer asks accepts nothing (no ids).
	if ids, _ := s.records.factors.Answerable(b, req); !slices.Contains(ids, proof.FactorID) {
		return mfa.ErrExpiredChallenge
	}
	req.Verified = append(req.Verified, proof)
	d := mfa.Evaluate(req)
	if d.Outcome == mfa.ChallengeRequired {
		// The answer is one the ticket accepts and the gate still asks for
		// more: the sign-in continues on a ticket that carries it (ADR-191
		// Rule 10, a challenge at sign-in; Rule 11, the held factor first).
		next, err := p.Continue(tx, b, req)
		if err != nil {
			return err
		}
		answer.next = &ChallengeError{Prompt: next, AccountID: b.UserID}
	} else {
		if !d.Verdict.ValidFor(u.ID, b.Root, mfa.Open, b.Scope) || proof.Method == mfa.KindRecovery && !slices.Contains(d.Consume, proof.FactorID) {
			return mfa.ErrBadCode
		}
		if err = s.commitProof(tx, u, a, p, d, final); err != nil {
			return err
		}
		if err := s.recordLinkAnswers(tx, u.ID, req.Verified[1:]); err != nil {
			return err
		}
		lc, err = s.signLogin(lc, SessionRoot{ID: b.Root, Generation: b.Generation}, d.Verdict, mfa.Open)
		if err != nil {
			return err
		}
		answer.result, err = s.commitLogin(tx, lc, u, answer.userAgent, answer.ip)
		if err != nil {
			return err
		}
		answer.verified = slices.Clone(req.Verified)
		// Consumption can leave the declared account without any factor
		// and mark it in this transaction. Report what the first use sees.
		if p.LastCode() {
			row, current, err := s.facts(tx, u)
			if err != nil {
				return err
			}
			view, err := s.carry(tx, row, current, lc.root, d.Verdict.Assurance(), mfa.Check, b.Scope, false)
			if err != nil {
				return err
			}
			answer.result.User = row
			answer.result.Restricted = view.Restricted()
		}
	}
	_, err = s.store.WriteCredential(tx, u.ID, identity.CredentialWrite{IfVersion: &u.CredentialVersion, Advance: p.LastCode(), Protection: p.LastCode()})
	return err
}

// signInRequest is the committing evaluation's request for a sign-in
// ticket: its pinned root, generation, scope and risk, beside every proof
// the ticket verified.
func signInRequest(u identity.User, a mfa.Account, b mfa.Binding, now time.Time, armed bool) mfa.Request {
	return mfa.Request{AccountID: u.ID, Root: b.Root, Generation: b.Generation, Scope: b.Scope, Use: mfa.Open, Account: a,
		Verified: b.Verified(), Now: now, RecordsArmed: armed, Risk: b.Risk, RiskFixed: b.RiskKnown}
}

func (s *Service) applyProofChanges(tx context.Context, u identity.User, a mfa.Account, decision mfa.Decision, prepared *mfa.PreparedVerification, final *finalCodeAdmission) error {
	p := u.Provenance.Clone()
	changed := false
	account := a
	if decision.ClearSticky {
		out := account.AfterStickyCleared()
		if err := s.writeProtectionLoss(tx, u.ID, a, p, out); err != nil {
			return err
		}
		account, changed = out.Account, true
	}
	for _, ch := range decision.Changes {
		c, err := findCredential(a, ch.ID)
		if err != nil {
			return err
		}
		s.reportRecord(tx, RecordEvent{AccountID: u.ID, Action: "mfa.reanchored", Method: c.Method})
		switch c.Method {
		case mfa.KindPassword:
			if !ch.Apply(&p.Password) {
				return ErrCredentialConflict
			}
			changed = true
		case mfa.KindLink:
			links, err := s.store.ListOIDCLinksByUser(tx, u.ID)
			if err != nil {
				return err
			}
			found := false
			for _, l := range links {
				if !l.Bound() || l.Provenance.Credential.ID != c.ID {
					continue
				}
				next := l.Provenance.Clone()
				if !ch.Apply(&next.Credential) {
					return ErrCredentialConflict
				}
				if err = s.store.AnnotateOIDCLink(tx, l, next); err != nil {
					return err
				}
				l.Provenance = next
				if !p.NarrowLink(l) {
					return ErrCredentialConflict
				}
				found = true
			}
			if !found {
				return ErrCredentialConflict
			}
			changed = true
		default:
			if prepared.LastCode() && ch.ID == prepared.Proof().FactorID {
				continue
			}
			if err = s.records.factors.Reanchor(tx, u.ID, c, ch.After); err != nil {
				return err
			}
		}
	}
	if prepared.LastCode() {
		c, err := findCredential(a, prepared.Proof().FactorID)
		if err != nil {
			return err
		}
		// Consumption is authorized by this challenge's proofs, after Rule 5.
		// It never clears a protection an earlier act kept: only the step-up
		// that ends one does, above.
		out := account.AfterProtectionLoss(mfa.ProtectionLoss{Taken: []string{c.ID}, Authority: mfa.Authority{Met: true, Proofs: decision.Verdict.Assurance().Latest()}, Cause: mfa.ProtectionFactorRemoval}, s.now())
		if !out.Account.Enrolled() && s.records.Armed() {
			if final == nil || final.marking == nil {
				return ErrCredentialConflict
			}
			if final.marking.Marked {
				p.Mark()
				out = out.Marked()
			}
			p.Password.Designated = final.marking.Password.Designated
		}
		if err = s.writeProtectionLoss(tx, u.ID, a, p, out); err != nil {
			return err
		}
		changed = true
	}
	if !changed {
		return nil
	}
	_, err := s.store.PatchUser(tx, u.ID, identity.UserPatch{Provenance: p, IfProvenance: &u.Provenance})
	if errors.Is(err, identity.ErrProvenanceChanged) {
		return ErrCredentialConflict
	}
	return err
}

// commitProof couples the single use and every resulting provenance
// change to the same transaction that publishes a session.
func (s *Service) commitProof(tx context.Context, u identity.User, a mfa.Account, p *mfa.PreparedVerification, d mfa.Decision, final *finalCodeAdmission) error {
	b := p.Binding()
	var err error
	var prior policyState
	if len(d.Changes) > 0 || p.LastCode() || d.ClearSticky {
		prior, err = s.beforeFactsChange(tx, u, a, b.Scope)
		if err != nil {
			return err
		}
	}
	if err = p.Commit(tx, b, d.Verdict); err != nil {
		return err
	}
	if err = s.applyProofChanges(tx, u, a, d, p, final); err != nil {
		return err
	}
	if len(d.Changes) > 0 || p.LastCode() || d.ClearSticky {
		if err = s.afterChange(tx, prior, mfa.ProvedRemoval); err != nil {
			return err
		}
		if err := s.reportRecovery(tx, u, a); err != nil {
			return err
		}
	}
	return nil
}
