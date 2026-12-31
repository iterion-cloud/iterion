package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ErrPasswordChangedSignIn answers a credential change whose new password was
// committed but whose new session could not be opened: the change is done,
// every session it ended stays ended, and the caller signs in with the new
// password. Its message is the one the caller is shown; the cause is wrapped
// beside it for the log (passwordChangedSignIn).
var ErrPasswordChangedSignIn = errors.New("password changed, but no session could be opened: sign in with the new password")

// ErrCredentialChangeBusy answers a credential change of an account another
// change of the same account still holds (ClaimCredentialChange) past the
// wait: the caller presents the request again.
var ErrCredentialChangeBusy = errors.New("auth: another credential change of this account is in progress: try again in a moment")

// passwordChangedSignIn wraps cause as ErrPasswordChangedSignIn.
func passwordChangedSignIn(cause error) error {
	return fmt.Errorf("%w: %w", ErrPasswordChangedSignIn, cause)
}

// revocationRecordTimeout bounds the record of a revocation — the one write a
// revocation's caller waits for and answers from.
const revocationRecordTimeout = sessionOpTimeout

// revocationPassAttempts and revocationPassBackoff pace the detached pass of
// a revocation: each attempt is bounded by revocationTimeout, and a pass that
// fails every attempt is logged — its record already refuses what it did not
// reach, and the next revocation of the same lineage or account runs it again.
const revocationPassAttempts = 3

var revocationPassBackoff = []time.Duration{time.Second, 4 * time.Second}

// revokeAccount records an account revocation — the generation raise, which
// is the revocation's commit point — and returns the generation it raised the
// account to; the pass over the account's live sessions runs detached
// (runPass). A record that fails is returned: nothing was revoked.
func (s *Service) revokeAccount(ctx context.Context, userID string) (int64, error) {
	return s.revokeAccountWith(ctx, userID, false)
}

// revokeAccountWith is revokeAccount; with floorLinks the same record raises
// the account's SSO link floor to the generation it raises (endMinted).
func (s *Service) revokeAccountWith(ctx context.Context, userID string, floorLinks bool) (int64, error) {
	rctx, cancel := detachedWithin(ctx, revocationRecordTimeout)
	defer cancel()
	now := s.now().UTC()
	generation, err := s.sessions.RecordAccountRevocation(rctx, userID, now, floorLinks)
	if err != nil {
		return 0, fmt.Errorf("auth: revoke every session of user %s: %w", userID, err)
	}
	// A pending address change was asked under the password or a session
	// this revocation answers (a credential change, a sign-out everywhere, a
	// disable, a refresh reuse, an erasure): its link ends with them, or
	// whoever knew the password could still move the account after the
	// owner's compromise response.
	if _, err := s.DeleteEmailChanges(rctx, userID); err != nil {
		return generation, fmt.Errorf("auth: end the pending email change of user %s: %w", userID, err)
	}
	s.runPass(ctx, fmt.Sprintf("the sessions of user %s below generation %d", userID, generation), func(pctx context.Context) (int64, error) {
		return s.sessions.RevokeAccountSessions(pctx, userID, generation, now)
	})
	return generation, nil
}

// revokeLineage records a lineage revocation — its commit point — and runs
// the pass over the lineage's live sessions detached (runPass). A record that
// fails is returned: nothing was revoked.
func (s *Service) revokeLineage(ctx context.Context, userID, lineageID string) error {
	rctx, cancel := detachedWithin(ctx, revocationRecordTimeout)
	defer cancel()
	now := s.now().UTC()
	if err := s.sessions.RecordLineageRevocation(rctx, userID, lineageID, now); err != nil {
		return err
	}
	s.runPass(ctx, fmt.Sprintf("the sessions of lineage %s", lineageID), func(pctx context.Context) (int64, error) {
		return s.sessions.RevokeLineageSessions(pctx, userID, lineageID, now)
	})
	return nil
}

// runPass runs the pass of a recorded revocation off the caller's path, under
// the caller's context values but not its cancellation: up to
// revocationPassAttempts attempts, each bounded by revocationTimeout, paced by
// revocationPassBackoff. The pass is idempotent and no answer depends on it —
// the record refuses every session it covers — so a pass that fails every
// attempt is logged and left to the next revocation of the same scope.
func (s *Service) runPass(ctx context.Context, what string, pass func(context.Context) (int64, error)) {
	parent := context.WithoutCancel(ctx)
	s.passes.Add(1)
	go func() {
		defer s.passes.Done()
		var err error
		for attempt := 0; attempt < revocationPassAttempts; attempt++ {
			if attempt > 0 {
				time.Sleep(revocationPassBackoff[min(attempt-1, len(revocationPassBackoff)-1)])
			}
			pctx, cancel := context.WithTimeout(parent, revocationTimeout)
			_, err = pass(pctx)
			cancel()
			if err == nil {
				return
			}
		}
		if s.logger != nil {
			s.logger.Error("auth: the revocation pass over %s failed %d times (last: %v); its record refuses those sessions, and the next revocation runs the pass again", what, revocationPassAttempts, err)
		}
	}()
}

// WaitRevocationPasses blocks until every detached revocation pass started
// so far has returned. No answer depends on a pass: what waits for one reads
// the session rows themselves.
func (s *Service) WaitRevocationPasses() { s.passes.Wait() }

// credentialChangeTTL is how long a credential change holds its account's
// claim (SessionStore.ClaimCredentialChange); credentialChangeBound bounds
// the work done under it, well inside the TTL, so a holder never outlives its
// claim; credentialChangeWait is how long a change waits for another change
// of the same account to release it.
const (
	credentialChangeTTL  = time.Minute
	credentialChangeWait = 20 * time.Second
	credentialChangePoll = 100 * time.Millisecond
)

var credentialChangeBound = 40 * time.Second

// claimCredentialChange takes the account's credential-change claim, waiting
// up to credentialChangeWait for another change of the account to release
// it. It returns the context the change runs under — bounded by
// credentialChangeBound — and the release the caller defers. A claim that
// cannot be read is returned as the failure it is.
func (s *Service) claimCredentialChange(ctx context.Context, userID string) (context.Context, func(), error) {
	if s.records.Armed() {
		return ctx, func() {}, nil
	}
	owner := uuid.NewString()
	deadline := time.Now().Add(credentialChangeWait)
	for {
		cctx, cancel := context.WithTimeout(ctx, sessionOpTimeout)
		claimed, err := s.sessions.ClaimCredentialChange(cctx, userID, owner, credentialChangeTTL)
		cancel()
		if err != nil {
			return nil, nil, fmt.Errorf("auth: claim the credential change of user %s: %w", userID, err)
		}
		if claimed {
			break
		}
		if time.Now().After(deadline) {
			return nil, nil, ErrCredentialChangeBusy
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(credentialChangePoll):
		}
	}
	bounded, cancel := context.WithTimeout(ctx, credentialChangeBound)
	release := func() {
		cancel()
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), sessionOpTimeout)
		defer rcancel()
		if err := s.sessions.ReleaseCredentialChange(rctx, userID, owner); err != nil && s.logger != nil {
			s.logger.Warn("auth: release the credential change of user %s: %v (it expires within %s)", userID, err, credentialChangeTTL)
		}
	}
	return bounded, release, nil
}

// MintedLinks selects the SSO links an end of an account's sessions
// removes (EndSessionsAndWhatTheyMinted, GrantUnderRevocation).
type MintedLinks int

const (
	// NoSSOLinks keeps every link.
	NoSSOLinks MintedLinks = iota
	// SessionSSOLinks removes the links a signed-in session wrote from the
	// account settings (RemoveSessionSSOLinks): an account that signs in
	// through SSO only keeps its sign-in.
	SessionSSOLinks
	// AllSSOLinks removes every link, the SSO sign-ins' own included
	// (RemoveAllSSOLinks).
	AllSSOLinks
)

// MintedEnd counts what an end of an account's sessions ended. Raised
// reports that the session generation raise landed: from then on every
// session the account held is refused at its next use.
type MintedEnd struct {
	Raised                      bool
	PATs, SSOLinks, Invitations int64
	// Devices counts the Agora devices revoked (SetDeviceRevoker).
	Devices int64
}

// EndSessionsAndWhatTheyMinted is the account's compromise response ("sign
// out everywhere", an admin disable): every session of userID ends, and
// what they minted that outlives them — every personal access token (pats,
// nil for none), every Agora device, every SSO link a signed-in session wrote and every pending
// invitation a session created. See endMinted for the order.
func (s *Service) EndSessionsAndWhatTheyMinted(ctx context.Context, userID string, pats PATRevoker) (MintedEnd, error) {
	if s.records != nil {
		return s.endAccountAccess(ctx, userID, pats)
	}
	return s.endMinted(ctx, userID, SessionSSOLinks, pats)
}

// afterWriteBackoff paces a revocation that follows a landed write — a
// grant's pass after its write, a credential change's raise after its
// commit: tried once, then again after each pause, so a store that blips
// for less than their sum does not leave a session the write meant to end.
var afterWriteBackoff = []time.Duration{100 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second}

// retryAfterWrite runs attempt until it succeeds or afterWriteBackoff is
// spent, answering its last error. The pauses ignore the caller's
// cancellation — the write already landed, and what follows it must run —
// but not ctx's deadline: a pause that would end past it is not taken, so
// the work a credential-change claim bounds ends inside the claim.
func retryAfterWrite(ctx context.Context, attempt func() error) error {
	deadline, bounded := ctx.Deadline()
	for i := 0; ; i++ {
		err := attempt()
		if err == nil || i == len(afterWriteBackoff) {
			return err
		}
		if bounded && time.Now().Add(afterWriteBackoff[i]).After(deadline) {
			return err
		}
		time.Sleep(afterWriteBackoff[i])
	}
}

// detachedWithin is ctx without its cancellation, bounded by bound from now
// — or by ctx's own deadline when that comes first: the work runs whether or
// not the caller still waits, and never past the bound the caller holds (a
// credential-change claim's, a refresh reuse's).
func detachedWithin(ctx context.Context, bound time.Duration) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(bound)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	return context.WithDeadline(context.WithoutCancel(ctx), deadline)
}

// endMintedTimeout bounds an end of what an account's sessions minted:
// both passes and the raise between them, run whether or not the caller
// still waits.
const endMintedTimeout = 60 * time.Second

// endMinted ends every session of account userID and what they minted: the
// SSO links (links), the personal access tokens (pats, nil for none), the
// Agora devices and the pending invitations a session created are removed, the session generation
// is raised — with links set, in the same
// write as the account's SSO link floor (revokeAccountWith) — and the links,
// tokens and invitations are removed again. From the raise on, a link a session wrote
// under an older generation is void (stillLinked), whenever it was written —
// before the call, or by a session still live during it — so an SSO sign-in
// whose root follows the raise finds no link to sign in through, and one
// whose root predates it mints a session the raise refuses. The passes tidy
// what the floor and the raise already void.
//
// It runs detached from the caller's cancellation, bounded by
// endMintedTimeout or the caller's own deadline when that comes first (a
// credential-change claim's): a client gone mid-call leaves no step undone,
// and the work never outlives the claim it runs under. A step
// that fails does not stop the ones after it — the raise runs whatever the
// pass before it answered, and the pass after runs whatever the raise
// answered, tried again after each pause of afterWriteBackoff — and every
// failure is returned, joined; MintedEnd.Raised says
// whether the raise landed (a raise whose record landed and whose
// follow-up failed counts as landed).
func (s *Service) endMinted(ctx context.Context, userID string, links MintedLinks, pats PATRevoker) (MintedEnd, error) {
	ctx, cancel := detachedWithin(ctx, endMintedTimeout)
	defer cancel()
	var end MintedEnd
	pass := func(when string) error {
		var errs []error
		n, err := s.removeMintedLinks(ctx, userID, links)
		end.SSOLinks += n
		if err != nil {
			errs = append(errs, err)
		}
		// A pending invitation a session created seats its invitee with
		// nothing of that session read at acceptance: it ends with the
		// sessions. One a token minted ends with the token's revocation.
		n, err = s.store.DeletePendingSessionInvitations(ctx, userID)
		end.Invitations += n
		if err != nil {
			errs = append(errs, fmt.Errorf("auth: end the pending invitations the sessions of user %s created %s they end: %w", userID, when, err))
		}
		n, err = s.devices.account(ctx, userID, s.now().UTC())
		end.Devices += n
		if err != nil {
			errs = append(errs, fmt.Errorf("%s its sessions end: %w", when, err))
		}
		if pats != nil {
			n, err := pats.RevokeAllByUser(ctx, userID, s.now().UTC())
			end.PATs += n
			if err != nil {
				errs = append(errs, fmt.Errorf("auth: revoke the personal access tokens of user %s %s its sessions end: %w", userID, when, err))
			}
		}
		return errors.Join(errs...)
	}
	before := pass("before")
	generation, err := s.revokeAccountWith(ctx, userID, links != NoSSOLinks)
	end.Raised = generation > 0
	// The pass after the raise is tried again after each pause of
	// afterWriteBackoff: a store that blips leaves no token standing.
	after := retryAfterWrite(ctx, func() error { return pass("after") })
	return end, errors.Join(before, err, after)
}

// removeMintedLinks removes the SSO links of userID links selects.
func (s *Service) removeMintedLinks(ctx context.Context, userID string, links MintedLinks) (int64, error) {
	switch links {
	case SessionSSOLinks:
		return s.RemoveSessionSSOLinks(ctx, userID)
	case AllSSOLinks:
		return s.RemoveAllSSOLinks(ctx, userID)
	}
	return 0, nil
}
