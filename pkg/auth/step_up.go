package auth

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// StepUpPrompt carries guidance for the refused operation, never permission
// to replay it. There may be no usable answer on this account or deployment.
// Scope, Minimum and ProofKind describe a resolved requirement or an issued
// challenge: a refusal that issues no challenge (a personal access token, a
// non-interactive client, a deployment without records) states only the
// category, the age and the guidance, so the generated schema does not
// require them.
type StepUpPrompt struct {
	ActID             string       `json:"act_id"`
	Category          mfa.Category `json:"category"`
	Scope             mfa.Scope    `json:"scope" openapi:"optional"`
	Minimum           mfa.Level    `json:"minimum" openapi:"optional"`
	ProofKind         string       `json:"proof_kind" openapi:"optional"`
	MaximumAgeSeconds int64        `json:"maximum_age_seconds"`
	Challenge         *mfa.Prompt  `json:"challenge,omitempty"`
}

// StepContinuation keeps the second question distinct from a sign-in
// challenge. The old session has not yet been replaced.
type StepContinuation struct{ Prompt StepUpPrompt }

func (*StepContinuation) Error() string { return ErrStepUp.Error() }
func (*StepContinuation) Unwrap() error { return ErrStepUp }

// stepPrompt describes the step-up r owes. An enrolled account owes a held
// factor ("held"), which a multi-factor sign-in through a trusted identity
// provider also proves (ADR-191 §2 Rule 8); an unenrolled one a primary
// credential.
func stepPrompt(r mfa.Request) StepUpPrompt {
	out := StepUpPrompt{Scope: r.Scope, Category: r.Category, Minimum: r.Policy.Minimum,
		ProofKind: "primary", MaximumAgeSeconds: int64(r.StepUpAge() / time.Second)}
	if r.Account.Enrolled() {
		out.ProofKind = "held"
	}
	if r.Use == mfa.Enroll {
		out.Minimum = ""
	}
	return out
}

// LinkCapabilities reports whether this deployment can resolve the connector
// and request the required authentication time. It does no provider exchange.
type LinkCapabilities func(context.Context, string, time.Duration) (bool, error)

// offeredFactors are the credentials among ids (mfa.Answerable) this
// deployment can ask: a link whose connector can request the age, never a
// password beside a verified first answer.
func offeredFactors(ctx context.Context, r mfa.Request, ids []string, canOffer LinkCapabilities) ([]mfa.Credential, error) {
	var candidates []mfa.Credential
	for _, c := range r.Account.Credentials {
		if !slices.Contains(ids, c.ID) {
			continue
		}
		if c.Method == mfa.KindLink {
			if canOffer == nil {
				continue
			}
			ok, err := canOffer(ctx, c.Provider, r.StepUpAge())
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		if c.Method == mfa.KindPassword && len(r.Verified) > 0 {
			continue
		}
		candidates = append(candidates, c)
	}
	return candidates, nil
}

func (s *Service) IssueStepUp(ctx context.Context, id Identity, action mfa.Action, canOffer LinkCapabilities) (StepUpPrompt, error) {
	if s.records == nil || id.Credential != CredentialAccessToken || id.SessionLineage == "" || id.ExpiresAt.IsZero() {
		return StepUpPrompt{}, ErrNotDerivable
	}
	var out StepUpPrompt
	err := credentialtx.Retry(ctx, s.records.acts.timeout, func(attempt context.Context) error {
		return s.records.acts.runner.Run(attempt, func(tx context.Context) error {
			_, r, err := s.stepRequest(tx, id, action)
			if err != nil {
				return err
			}
			out = stepPrompt(r)
			out.ActID = ActID(ctx)
			d := mfa.Evaluate(r)
			if d.Outcome != mfa.StepUpRequired || len(r.Carried.Proofs) == 0 {
				return nil
			}
			b := mfa.Binding{UserID: id.UserID, Root: id.SessionLineage, Generation: id.SessionGeneration,
				Use: r.Use, Scope: r.Scope, Category: r.Category, Act: r.Act, Primary: r.Carried.Proofs[0],
				Step: &mfa.StepBinding{Action: r.Action.Clone(), MaximumAge: r.StepUpAge(),
					AccessExpires: id.ExpiresAt, TeamID: id.TeamID, OrgID: id.OrgID, Admin: id.IsSuperAdmin, ActID: out.ActID}}
			ids, _ := s.records.factors.Answerable(b, r)
			candidates, err := offeredFactors(tx, r, ids, canOffer)
			if err != nil || len(candidates) == 0 {
				return err
			}
			// A step flow admits its links whatever alone says.
			prompt, err := s.records.factors.Challenge(tx, b, candidates, nil)
			if err != nil {
				return err
			}
			out.Challenge = &prompt
			return s.touch(tx, id, identity.CredentialWrite{})
		})
	})
	if err != nil {
		return StepUpPrompt{}, err
	}
	return out, nil
}

func (s *Service) VerifyStepUp(ctx context.Context, id Identity, ticket string, kind mfa.Kind, factorID, code, ua, ip string) (LoginResult, error) {
	if id.Credential != CredentialAccessToken || id.UserID == "" || id.SessionLineage == "" || id.ExpiresAt.IsZero() {
		return LoginResult{}, ErrNotDerivable
	}
	return s.verifyAnswer(ctx, &id, ticket, kind, factorID, code, ua, ip)
}

// stepSnapshot reads the account of step-up ticket b and evaluates the
// ticket's action on it. The account is the one the evaluation read, loss
// state folded: an answer admitted on it is compared with the account its
// own transaction reads.
func (s *Service) stepSnapshot(ctx context.Context, actor Identity, b mfa.Binding) (identity.User, mfa.Request, error) {
	if b.Step == nil || actor.Credential != CredentialAccessToken || actor.UserID != b.UserID ||
		actor.SessionLineage != b.Root || actor.SessionGeneration != b.Generation ||
		(b.Use != mfa.StepUp && b.Use != mfa.Enroll && b.Use != mfa.ProveLink) || !s.now().Before(b.Step.AccessExpires) {
		return identity.User{}, mfa.Request{}, mfa.ErrExpiredChallenge
	}
	var u identity.User
	var r mfa.Request
	err := s.policyRead(ctx, func(tx context.Context) error {
		var err error
		u, r, err = s.stepRequest(tx, actor, b.Step.Action)
		if err != nil {
			return err
		}
		age := r.StepUpAge()
		if b.Use == mfa.ProveLink {
			age = linkProofAge(r)
		}
		if !r.Action.Equal(b.Step.Action) || age != b.Step.MaximumAge {
			return mfa.ErrExpiredChallenge
		}
		return nil
	})
	return u, r, err
}

func (s *Service) commitStep(tx context.Context, answer *signInAnswer, final *finalCodeAdmission, u identity.User, r mfa.Request) error {
	p := answer.proof
	b, proof := p.Binding(), p.Proof()
	// A ticket whose evaluation no longer asks accepts nothing (no ids).
	if ids, _ := s.records.factors.Answerable(b, r); !slices.Contains(ids, proof.FactorID) {
		return mfa.ErrExpiredChallenge
	}
	r.Verified = append(b.Verified(), proof)
	d := mfa.Evaluate(r)
	if d.Outcome == mfa.StepUpRequired {
		// The answer is one the ticket accepts and the step-up is still
		// owed: it continues on a ticket that carries the answer, its single
		// use spent in this transaction (ADR-191 Rule 10, step_up_required
		// afterwards; Rule 11, the held factor beside the mailbox).
		carried, ok := b.With(proof)
		if !ok {
			return mfa.ErrExpiredChallenge
		}
		ids, _ := s.records.factors.Answerable(carried, r)
		candidates, err := offeredFactors(tx, r, ids, nil)
		if err != nil || len(candidates) == 0 {
			return mfa.ErrExpiredChallenge
		}
		next, err := p.ContinueStep(tx, b, candidates)
		if err != nil {
			return err
		}
		out := stepPrompt(r)
		out.ActID = b.Step.ActID
		out.Challenge = &next
		answer.stepNext = &StepContinuation{Prompt: out}
		return s.touch(tx, *answer.actor, identity.CredentialWrite{})
	}
	if !d.ReplaceRoot || !d.Verdict.ValidAction(b.Step.Action) ||
		(d.Verdict.Restricted() && b.Use != mfa.Enroll) || proof.Method == mfa.KindRecovery && !slices.Contains(d.Consume, proof.FactorID) {
		return mfa.ErrBadCode
	}
	if err := s.commitProof(tx, u, r.Account, p, d, final); err != nil {
		return err
	}
	if err := s.recordLinkAnswers(tx, u.ID, r.Verified); err != nil {
		return err
	}
	next, err := s.replaceProvingSession(tx, b, u, d.Verdict.Assurance(), answer.userAgent, answer.ip)
	if err != nil {
		return err
	}
	if now := s.now(); !now.Before(answer.actor.ExpiresAt) || !now.Before(b.Step.AccessExpires) {
		return ErrTokenExpired
	}
	answer.result = next
	answer.verified = slices.Clone(r.Verified)
	// All standing writers touch this same account document. A concurrent
	// transaction that read the old root must retry before it can commit.
	return s.touch(tx, *answer.actor, identity.CredentialWrite{IfVersion: &u.CredentialVersion, Advance: p.LastCode(), Protection: p.LastCode()})
}

// Retire only the lineage that presented the proof. A refresh in flight
// cannot escape the lineage revocation, and no other device changes roots.
func (s *Service) replaceProvingSession(tx context.Context, b mfa.Binding, u identity.User, assurance mfa.Assurance, ua, ip string) (LoginResult, error) {
	id := stepStarter(b)
	root, err := NewSessionRoot(tx, s.sessions, id.UserID)
	if err != nil {
		return LoginResult{}, err
	}
	if root.Generation != id.SessionGeneration {
		return LoginResult{}, ErrSessionRevoked
	}
	now := s.now().UTC()
	if err := s.sessions.RecordLineageRevocation(tx, id.UserID, id.SessionLineage, now); err != nil {
		return LoginResult{}, err
	}
	if _, err := s.sessions.RevokeLineageSessions(tx, id.UserID, id.SessionLineage, now); err != nil {
		return LoginResult{}, err
	}
	if err := s.moveLinks(tx, id, root, false); err != nil {
		return LoginResult{}, err
	}
	if err := s.records.factors.MoveLinkReceipts(tx, id.UserID, id.SessionLineage, root.ID, root.Generation); err != nil {
		return LoginResult{}, err
	}
	u, account, err := s.facts(tx, u)
	if err != nil {
		return LoginResult{}, err
	}
	lc, err := s.stepLogin(tx, u, id)
	if err != nil {
		return LoginResult{}, err
	}
	v, err := s.carry(tx, u, account, root, assurance, mfa.Replace, lc.scope(), false)
	if errors.Is(err, ErrStepUp) {
		// The prior team can require a different proof. Keep the new
		// session at the account landing until its own switch succeeds.
		lc.teamID, lc.role, lc.orgID, lc.orgRole = "", "", "", ""
		request := mfa.Request{AccountID: u.ID, Root: root.ID, Generation: root.Generation, Use: mfa.Replace, Scope: lc.scope(), Account: account, Carried: assurance, Now: s.now().UTC(), RecordsArmed: s.records.Armed()}
		if b.Use == mfa.Enroll {
			request.CheckOnly = mfa.EnrollFactor
		}
		v, err = s.evaluatePresentation(tx, u, request)
	}
	if err != nil {
		return LoginResult{}, err
	}
	lc, err = s.signLogin(lc, root, v, mfa.Replace)
	if err != nil {
		return LoginResult{}, err
	}
	result, err := s.commitLogin(tx, lc, u, ua, ip)
	if err != nil {
		return LoginResult{}, err
	}
	result.ReplacementLineage = root.ID
	return result, nil
}

// A step-up keeps its starter's selection, including an org with no
// active team. Resolve roles from live grants. A lost team grant never
// picks a default team elsewhere or invokes a platform override.
func (s *Service) stepLogin(tx context.Context, u identity.User, id Identity) (loginContext, error) {
	memberships, err := s.store.ListMembershipsByUser(tx, u.ID)
	if err != nil {
		return loginContext{}, err
	}
	orgs, err := s.store.ListOrgMembershipsByUser(tx, u.ID)
	if err != nil {
		return loginContext{}, err
	}
	lc := loginContext{user: u, memberships: memberships, orgMemberships: orgs}
	for _, m := range orgs {
		if m.OrgID == id.OrgID {
			lc.orgID, lc.orgRole = m.OrgID, m.Role
			break
		}
	}
	if id.TeamID != "" {
		for _, m := range memberships {
			if m.TeamID == id.TeamID {
				lc.orgID, lc.teamID, lc.role = id.OrgID, m.TeamID, m.Role
				return lc, nil
			}
		}
		// As in SwitchTeam, only an administrator of this team's
		// declared parent can stand in for a missing team grant. The
		// team row must still exist and name that parent: a selected
		// team deleted while the challenge was outstanding leaves the
		// selection at the org, as for an ordinary member.
		if lc.orgRole.AtLeast(identity.OrgRoleAdmin) {
			team, err := s.store.GetTeam(tx, id.TeamID)
			if err != nil && !errors.Is(err, identity.ErrNotFound) {
				return loginContext{}, err
			}
			if err == nil && lc.orgID != "" && team.OrgID == lc.orgID {
				lc.teamID, lc.role = id.TeamID, identity.RoleAdmin
			}
		}
	}
	return lc, nil
}
