package auth

import (
	"context"
	"fmt"
	"reflect"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/mail"
)

// A replay returns neither codes nor a session.
type FactorResult struct {
	Replayed, Downgraded bool
	Codes                []string
	Session              *LoginResult
}
type factorAdmission struct {
	prior   policyState
	policy  mfa.Policy
	user    identity.User
	account mfa.Account
	binding mfa.Binding
	verdict mfa.Verdict
	request mfa.Request
}

// FactorInventory returns aggregate counts for the platform administrator.
// The tally includes active recovery batches, once per batch.
func (s *Service) FactorInventory(ctx context.Context) (map[mfa.InventoryItem]int64, error) {
	if s.records == nil {
		return nil, mfa.ErrRecordsDormant
	}
	return s.records.factors.Inventory(ctx)
}

func (s *Service) ListFactors(ctx context.Context, id Identity) ([]mfa.Credential, error) {
	held, _, err := s.FactorDisplay(ctx, id)
	return held, err
}

// FactorDisplay couples the owner-only renewal hint to the listed batch.
func (s *Service) FactorDisplay(ctx context.Context, id Identity) ([]mfa.Credential, string, error) {
	if s.records == nil {
		return nil, "", mfa.ErrRecordsDormant
	}
	if _, _, err := s.StandingFor(ctx, id, ""); err != nil {
		return nil, "", err
	}
	return s.factorView().FactorDisplay(ctx, id.UserID)
}

func (s *Service) factorAuthority(ctx context.Context, id Identity, act mfa.Act, targets ...string) (factorAdmission, error) {
	var f factorAdmission
	if s.records == nil || (!s.records.Armed() && act != mfa.RemoveFactor) {
		return f, mfa.ErrRecordsDormant
	}
	if id.Credential != CredentialAccessToken {
		return f, ErrNotDerivable
	}
	use, kind := mfa.StepUp, string(act)
	if act == "" {
		use, kind = mfa.Enroll, "enroll-totp"
	}
	target := id.UserID
	if len(targets) > 0 {
		target = targets[0]
	}
	action := mfa.Action{Operation: kind, Target: target, Scope: mfa.AccountScope(), Category: mfa.AccountSecurity, Use: use, Act: act}
	err := s.policyRead(ctx, func(tx context.Context) error {
		u, r, _, _, err := s.actionRequest(tx, id, action)
		if err != nil {
			return err
		}
		if act == "" && !r.Account.Enrolled() && r.Account.ResetPath() {
			return ErrResetPathRequired
		}
		if len(r.Carried.Proofs) == 0 {
			return ErrStepUp
		}
		v, err := evaluateAction(r)
		if err != nil {
			return err
		}
		f = factorAdmission{request: r, policy: r.Policy, user: u, account: r.Account, verdict: v, binding: mfa.Binding{UserID: u.ID, Root: r.Root, Generation: r.Generation, Primary: r.Carried.Proofs[0], Scope: r.Scope, Use: r.Use, Category: r.Category, Act: r.Act}}
		return nil
	})
	return f, err
}

// cappedCredentials counts the credentials of account a that the cap bounds
// (Config.MaxAccountCredentials): its second factors and its SSO links.
// The password, the recovery batch and the mailbox, at most one each,
// stand beside them.
func cappedCredentials(a mfa.Account) int {
	n := 0
	for _, c := range a.Credentials {
		switch c.Method {
		case mfa.KindPassword, mfa.KindRecovery, mfa.KindEmailOTP, mfa.KindStandIn:
		default:
			n++
		}
	}
	return n
}

// credentialRoom refuses one more second factor or SSO link on a, which
// already holds the cap (ErrCredentialLimit). It never removes one: an
// account above the cap keeps every credential it holds.
func (s *Service) credentialRoom(a mfa.Account) error {
	if n := cappedCredentials(a); n >= s.maxCredentials {
		return fmt.Errorf("%w (%d held, cap %d)", ErrCredentialLimit, n, s.maxCredentials)
	}
	return nil
}

// exemptRoom is credentialRoom for a write the cap exempts: it passes while
// a holds at most the cap plus over, so the exempt write leaves the account
// at most over+1 past the cap, however often the exemption's own predicate
// holds.
func (s *Service) exemptRoom(a mfa.Account, over int) error {
	if n := cappedCredentials(a); n > s.maxCredentials+over {
		return fmt.Errorf("%w (%d held, cap %d)", ErrCredentialLimit, n, s.maxCredentials)
	}
	return nil
}

// enrolmentRoom is credentialRoom for a second-factor enrolment through
// id's session. A session that may only enrol can neither remove a factor
// nor disconnect a link, so the cap would leave it no way out: the session
// is restricted, and Policy.Restriction reads "enrol" under the policy of
// the scope it lands on, whose requirement restricts it. Its enrolment
// passes while the account holds at most one past the cap, the one place a
// restricted relink may already have taken (exemptRoom), so the account
// passes the cap by two at most; and, whatever it holds, while the account
// is not enrolled. The first enrolment ends that condition, so an account
// that held more before the cap applied passes what it held by one.
func (s *Service) enrolmentRoom(ctx context.Context, id Identity, f factorAdmission) error {
	capErr := s.credentialRoom(f.account)
	if capErr == nil {
		return nil
	}
	_, v, err := s.StandingFor(ctx, id, mfa.EnrollFactor)
	if err != nil {
		return err
	}
	if !v.Restricted() {
		return capErr
	}
	r := mfa.Request{Account: f.account, Scope: resolvedLanding(ctx, id)}
	if _, err := s.resolvePolicy(ctx, f.user, &r); err != nil {
		return err
	}
	if r.Policy.Restriction(f.account) != "enrol" {
		return capErr
	}
	if !f.account.Enrolled() {
		return nil
	}
	return s.exemptRoom(f.account, 1)
}

// CheckCredentialRoom answers ErrCredentialLimit when the account of id
// already holds its cap of second factors and SSO links: the link start
// refuses before it sends the browser to the identity provider. The one
// link a restricted session may start (MayProveRemovedLink) passes while
// the account holds at most its cap: it restores an identity a removal
// took, and the callback's write admits it on that identity's proof only
// (restrictedRelink), under the same bound.
func (s *Service) CheckCredentialRoom(ctx context.Context, id Identity, provider string) error {
	if s.records == nil {
		return nil
	}
	u, err := s.store.GetUser(ctx, id.UserID)
	if err != nil {
		return err
	}
	_, a, err := s.facts(ctx, u)
	if err != nil {
		return err
	}
	if s.MayProveRemovedLink(ctx, id, provider) {
		return s.exemptRoom(a, 0)
	}
	return s.credentialRoom(a)
}

func (s *Service) BeginTOTP(ctx context.Context, actor Identity, transport mfa.Transport) (mfa.Enrollment, error) {
	if s.records == nil || !s.records.Armed() {
		return mfa.Enrollment{}, mfa.ErrRecordsDormant
	}
	var out mfa.Enrollment
	err := credentialtx.Retry(ctx, s.records.acts.timeout, func(attempt context.Context) error {
		return s.records.acts.runner.Run(attempt, func(tx context.Context) error {
			f, err := s.factorAuthority(tx, actor, "")
			if err != nil {
				return err
			}
			if err := s.enrolmentRoom(tx, actor, f); err != nil {
				return err
			}
			// Advice, before a secret is shown: FinishTOTP judges again.
			if _, err := s.requireLinkProofs(tx, f.request, firstEnrolmentProof(actor), ""); err != nil {
				return err
			}
			if !f.policy.TOTPAllowed(mfa.SHA512, transport) && !f.policy.TOTPAllowed(mfa.SHA1, transport) {
				return ErrPolicyNotMet
			}
			out, err = s.records.factors.BeginEnroll(tx, f.binding, transport, f.verdict)
			if err != nil {
				return err
			}
			return s.touch(tx, actor, identity.CredentialWrite{})
		})
	})
	if err != nil {
		return mfa.Enrollment{}, err
	}
	return out, nil
}

type commitFactor func(context.Context, factorAdmission) (FactorResult, error)
type factorMutation struct {
	kind    string
	act     mfa.Act
	inputs  []string
	prepare func(context.Context, factorAdmission) (commitFactor, error)
}

func (s *Service) changeFactor(ctx context.Context, id Identity, m factorMutation) (FactorResult, error) {
	if s.records == nil {
		return FactorResult{}, mfa.ErrRecordsDormant
	}
	if id.Credential != CredentialAccessToken {
		return FactorResult{}, ErrNotDerivable
	}
	ctx, release, err := s.claimCredentialChange(ctx, id.UserID)
	if err != nil {
		return FactorResult{}, err
	}
	defer release()
	var result FactorResult
	var notify string
	initial, fromRequest := ctx.Value(admissionKey{}).(admission)
	replayed, err := s.records.acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		b := actBinding{actor: id.UserID, target: id.UserID, kind: m.kind, inputs: m.inputs}
		var operation mfa.Operation
		if m.act == "" {
			operation = mfa.EnrollFactor
		}
		u, _, err := s.StandingFor(attempt, id, operation)
		if err != nil {
			return b, nil, err
		}
		version := u.CredentialVersion
		if fromRequest {
			fromRequest = false
			if initial.id != id.UserID {
				return b, nil, ErrTokenInvalid
			}
			version = initial.version
		}
		return b, func(pre context.Context) (func(context.Context) error, error) {
			f, err := s.factorAuthority(pre, id, m.act, m.inputs...)
			if err != nil {
				return nil, err
			}
			if f.user.CredentialVersion != version {
				return nil, ErrCredentialConflict
			}
			apply, err := m.prepare(pre, f)
			if err != nil {
				return nil, err
			}
			return func(tx context.Context) error {
				live, err := s.factorAuthority(tx, id, m.act, m.inputs...)
				if err != nil {
					return err
				}
				if live.user.CredentialVersion != version {
					return ErrCredentialConflict
				}
				pre, err := s.beforeFactsChange(tx, live.user, live.account, mfa.AccountScope())
				if err != nil {
					return err
				}
				live.prior = pre
				notify = live.user.Email
				result, err = apply(tx, live)
				if err != nil {
					return err
				}
				if !id.ExpiresAt.IsZero() && !s.now().Before(id.ExpiresAt) {
					return ErrTokenExpired
				}
				if err := s.reportRecovery(tx, live.user, live.account); err != nil {
					return err
				}
				return s.touch(tx, id, identity.CredentialWrite{IfVersion: &version, Advance: true, Protection: true, DisableTokens: m.act == "" && !live.account.Enrolled()})
			}, nil
		}, nil
	})
	if err != nil || replayed {
		return FactorResult{Replayed: replayed}, err
	}
	// Only the winning attempt knows the address at commitment. A
	// lost response or a mail outage never repeats a credential write.
	if s.EmailEnabled() && notify != "" {
		detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), noticeSendTimeout)
		defer cancel()
		if err := s.mailer.Send(detached, mail.RenderFactorChanged(notify)); err != nil && s.logger != nil {
			s.logger.Warn("auth: could not deliver a second-factor change notice")
		}
	}
	return result, nil
}

func (s *Service) FinishTOTP(ctx context.Context, id Identity, pendingID, ticket, code string, transport mfa.Transport, ua, ip string) (FactorResult, error) {
	if pendingID == "" {
		return FactorResult{}, mfa.ErrExpiredChallenge
	}
	return s.changeFactor(ctx, id, factorMutation{kind: "enroll-totp", inputs: []string{pendingID}, prepare: func(pre context.Context, f factorAdmission) (commitFactor, error) {
		binding, err := s.records.factors.BindingFor(pre, ticket, true)
		if err != nil || binding.UserID != id.UserID || binding.Root != id.SessionLineage {
			return nil, mfa.ErrExpiredChallenge
		}
		first := !f.account.Enrolled()
		if _, err := s.requireLinkProofs(pre, f.request, firstEnrolmentProof(id), ""); err != nil {
			return nil, err
		}
		p, err := s.records.factors.PrepareEnroll(pre, ticket, code, mfa.ProofAnchors(f.verdict.Authority().Proofs), transport, first)
		if err != nil {
			return nil, err
		}
		if p.ID() != pendingID {
			return nil, mfa.ErrExpiredChallenge
		}
		return func(tx context.Context, live factorAdmission) (FactorResult, error) {
			if err := s.enrolmentRoom(tx, id, live); err != nil {
				return FactorResult{}, err
			}
			if !live.policy.CanEnrol(p.Proof()) || (first && !live.policy.CanEnrol(recoveryProfile(transport))) {
				return FactorResult{}, ErrPolicyNotMet
			}
			if err := s.consumeLinkProofs(tx, live.request, firstEnrolmentProof(id), ""); err != nil {
				return FactorResult{}, err
			}
			if err := p.Commit(tx, live.binding, live.verdict); err != nil {
				return FactorResult{}, err
			}
			result := FactorResult{Downgraded: p.Downgraded(), Codes: p.Codes()}
			if first {
				prov := live.user.Provenance.Clone()
				prov.Marked, prov.FlagKept = false, nil
				if live.verdict.Authority().Untainted() {
					prov.Sticky = false
				}
				u, err := s.store.PatchUser(tx, id.UserID, identity.UserPatch{Provenance: prov, IfProvenance: &live.user.Provenance})
				if err != nil {
					return FactorResult{}, err
				}
				if err = s.afterChange(tx, live.prior, mfa.Evaluation); err != nil {
					return FactorResult{}, err
				}
				next, err := s.replaceSession(tx, id, u, live.verdict.Assurance(), p.Proof(), true, ua, ip)
				if err != nil {
					return FactorResult{}, err
				}
				result.Session = &next
			} else if err = s.afterChange(tx, live.prior, mfa.Evaluation); err != nil {
				return FactorResult{}, err
			}
			return result, nil
		}, nil
	}})
}

// firstEnrolmentProof is what a flagged link's proof serves at id's first
// enrolment.
func firstEnrolmentProof(id Identity) mfa.LinkProofFor {
	return mfa.LinkProofFor{Purpose: mfa.ForFirstEnrolment, Target: id.UserID}
}

func recoveryProfile(transport mfa.Transport) mfa.Proof {
	return mfa.Proof{Method: mfa.KindRecovery, Class: mfa.Symmetric, Algorithm: mfa.HMACSHA384, Transport: transport}
}
func (s *Service) RegenerateRecovery(ctx context.Context, id Identity, transport mfa.Transport) (FactorResult, error) {
	return s.changeFactor(ctx, id, factorMutation{kind: "issue-recovery", act: mfa.IssueRecoveryCodes, prepare: func(pre context.Context, f factorAdmission) (commitFactor, error) {
		prior, err := s.records.store.Recovery(pre, id.UserID)
		if err != nil {
			return nil, err
		}
		p, err := s.records.factors.PrepareRecovery(f.binding, mfa.ProofAnchors(f.verdict.Authority().Proofs), transport)
		if err != nil {
			return nil, err
		}
		return func(tx context.Context, live factorAdmission) (FactorResult, error) {
			if !live.policy.CanEnrol(recoveryProfile(transport)) {
				return FactorResult{}, ErrPolicyNotMet
			}
			if err := p.Commit(tx, prior.ID, live.binding, live.verdict); err != nil {
				return FactorResult{}, err
			}
			return FactorResult{Codes: p.Codes()}, s.afterChange(tx, live.prior, mfa.ProvedRemoval)
		}, nil
	}})
}

func (s *Service) RemoveFactor(ctx context.Context, id Identity, factorID, ua, ip string) (FactorResult, error) {
	return s.changeFactor(ctx, id, factorMutation{kind: "remove-factor", act: mfa.RemoveFactor, inputs: []string{factorID}, prepare: func(pre context.Context, f factorAdmission) (commitFactor, error) {
		removed, err := findCredential(f.account, factorID)
		if err != nil || (removed.Method != mfa.KindRecovery && removed.Method != mfa.KindTOTP) {
			return nil, mfa.ErrFactorChanged
		}
		// The last removal can require Argon2. Prepare the designation
		// outside the transaction and compare its inputs at commit, even
		// for a re-seal that left the credential version unchanged.
		var marking *identity.AccountProvenance
		if !f.account.AfterRemoval(removed, f.verdict.Authority()).Enrolled() && s.records.Armed() {
			marking = f.user.Provenance.Clone()
			if err = s.markBootstrap(pre, f.user, marking); err != nil {
				return nil, err
			}
		}
		return func(tx context.Context, live factorAdmission) (FactorResult, error) {
			c, err := findCredential(live.account, factorID)
			if err != nil {
				return FactorResult{}, mfa.ErrFactorChanged
			}
			switch c.Method {
			case mfa.KindRecovery:
				err = s.records.store.RemoveRecovery(tx, id.UserID, c.ID)
			case mfa.KindTOTP:
				err = s.records.store.RemoveFactor(tx, id.UserID, c.ID, c.Version)
			default:
				return FactorResult{}, mfa.ErrFactorChanged
			}
			if err != nil {
				return FactorResult{}, err
			}
			out := live.account.AfterProtectionLoss(mfa.ProtectionLoss{Taken: []string{c.ID}, Authority: live.verdict.Authority(), Cause: mfa.ProtectionFactorRemoval}, s.now())
			prov := live.user.Provenance.Clone()
			if !out.Account.Enrolled() && s.records.Armed() {
				if marking == nil || live.user.Email != f.user.Email || live.user.PasswordHash != f.user.PasswordHash ||
					!reflect.DeepEqual(live.user.Provenance, f.user.Provenance) {
					return FactorResult{}, ErrCredentialConflict
				}
				if marking.Marked {
					prov.Mark()
					out = out.Marked()
				}
				prov.Password.Designated = marking.Password.Designated
			}
			if err = s.writeProtectionLoss(tx, id.UserID, live.account, prov, out); err != nil {
				return FactorResult{}, err
			}
			u, err := s.store.PatchUser(tx, id.UserID, identity.UserPatch{Provenance: prov, IfProvenance: &live.user.Provenance})
			if err != nil {
				return FactorResult{}, err
			}
			if err = s.afterChange(tx, live.prior, mfa.ProvedRemoval); err != nil {
				return FactorResult{}, err
			}
			if out.Account.Enrolled() {
				return FactorResult{}, nil
			}
			next, err := s.replaceSession(tx, id, u, live.verdict.Assurance(), mfa.Proof{}, false, ua, ip)
			if err != nil {
				return FactorResult{}, err
			}
			return FactorResult{Session: &next}, nil
		}, nil
	}})
}

func (s *Service) moveLinks(ctx context.Context, id Identity, root SessionRoot, first bool) error {
	links, err := s.store.ListOIDCLinksByUser(ctx, id.UserID)
	if err != nil {
		return err
	}
	for _, l := range links {
		if l.SessionLineage == "" {
			continue
		}
		if l.SessionLineage == id.SessionLineage {
			l.SessionLineage = root.ID
			l.WriterGeneration = root.Generation
		} else if first && l.Bound() {
			l.Provenance.Credential.Unproven = true
		} else {
			continue
		}
		if err = s.store.UpsertOIDCLink(ctx, l); err != nil {
			return err
		}
	}
	return nil
}

// Transfer links only from the lineage that authorized the change.
func (s *Service) replaceSession(tx context.Context, id Identity, u identity.User, a mfa.Assurance, proof mfa.Proof, first bool, ua, ip string) (LoginResult, error) {
	generation, err := s.raiseInTransaction(tx, id.UserID, false)
	if err != nil {
		return LoginResult{}, err
	}
	root := RevokedAccountRoot(generation)
	if err = s.moveLinks(tx, id, root, first); err != nil {
		return LoginResult{}, err
	}
	u, account, err := s.facts(tx, u)
	if err != nil {
		return LoginResult{}, err
	}
	if proof.Method != "" {
		proof.Challenge = 1
		for _, p := range a.Proofs {
			if p.Challenge >= proof.Challenge {
				proof.Challenge = p.Challenge + 1
			}
		}
		a.Proofs = append(a.Proofs, proof)
		a.MarkedRestricted = false
	}
	lc, err := s.prepareLogin(tx, u, id.TeamID)
	if err != nil {
		return LoginResult{}, err
	}
	d, err := s.policyDecision(tx, u, &mfa.Request{AccountID: u.ID, Root: root.ID, Generation: generation, Use: mfa.Replace, Scope: lc.scope(), Account: account, Carried: a, Now: s.now(), RecordsArmed: s.records.Armed()})
	if err != nil {
		return LoginResult{}, err
	}
	lc, err = s.signLogin(lc, root, d.Verdict, mfa.Replace)
	if err != nil {
		return LoginResult{}, err
	}
	return s.commitLogin(tx, lc, u, ua, ip)
}
