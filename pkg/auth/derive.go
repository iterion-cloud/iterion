package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// CredentialKind names the credential an Identity was read from. Every reader
// of a presented credential sets it: JWTSigner.Verify, the personal-access-
// token resolution, the WS-ticket redemption and the dev-mode principal. An
// Identity built anywhere else carries none, and derives nothing
// (CheckDerivation).
type CredentialKind string

const (
	// CredentialAccessToken is an access JWT a login, a refresh or a switch
	// minted.
	CredentialAccessToken CredentialKind = "access_token"
	// CredentialPAT is a personal access token (pkg/pat).
	CredentialPAT CredentialKind = "personal_access_token"
	// CredentialWSTicket is a single-use WebSocket ticket: what a redeemed
	// ticket authenticates as once its WebSocket opens.
	CredentialWSTicket CredentialKind = "ws_ticket"
	// CredentialDevMode is the principal a server running without
	// authentication (DisableAuth) synthesizes for every request.
	CredentialDevMode CredentialKind = "dev_mode"
)

// Mint names what a route does with the credential presented to it: mint a
// credential from it, change or remove a credential of its account, or
// exercise platform authority. CheckDerivation answers each the same way for
// the presented credential's standing, and decides per kind what that
// credential may do at all.
type Mint string

const (
	// MintAccessToken is the team and org switches: an access token
	// re-scoped from the presented one.
	MintAccessToken Mint = "an access token"
	// MintPAT is POST /api/me/tokens, and the two acts that put a personal
	// access token back in its owner's hands: POST
	// /api/me/tokens/{id}/regenerate (a replacement minted) and POST
	// /api/me/tokens/{id}/enable (a disabled token re-armed).
	MintPAT Mint = "a personal access token"
	// MintWSTicket is POST /api/ws/ticket, and the redemption of the ticket
	// it minted, which re-asks the question for the credential that minted
	// it.
	MintWSTicket Mint = "a WebSocket ticket"
	// MintSSOLink is the start of an SSO link from the account settings,
	// and its callback, which links an IdP identity to the account — before
	// and after it writes the link.
	MintSSOLink Mint = "an SSO link"
	// MintPassword is the admin password reset of the presented
	// credential's own account (POST /api/admin/users/{id}/reset-password):
	// a temporary password its holder signs in with. The reset of another
	// account is ExercisePlatformAuthority.
	MintPassword Mint = "a password"
	// MintTeamToken is the mint of a team-scoped self-authenticating token
	// that outlives the credential it is minted from and is bound to
	// nothing of it: a webhook token (POST /api/teams/{id}/webhooks and its
	// rotate; POST /api/teams/{id}/forge/repo-bots and the PATCH that
	// re-provisions it, where the orchestrator mints the repo's hook token;
	// POST /api/orgs/{id}/provision-approvals/{approval_id}/approve, which
	// replays that enable), a config share-link token (POST
	// /api/teams/{id}/config-shares and its rotate), a team invitation token
	// handed back to the minter (POST /api/teams/{id}/invitations, POST
	// /api/orgs/{id}/invitations, from a session — a personal access token
	// mints MintEmailedInvitation there instead). It is also the re-aim of
	// such a token's channel, which outlives the credential that writes it
	// exactly as the token does: the update of a webhook (PATCH
	// /api/teams/{id}/webhooks/{webhook_id} — its forge host, the stored
	// keys and secrets it spends) and the pin of a forge connection's hook
	// base (PATCH /api/teams/{id}/forge/connections/{conn_id} with a
	// webhook_base_url), where the next reconcile re-registers the hook
	// secret — and every other choice of which stored credential a team
	// lane presents or where its hook secret goes: a bot binding (POST and
	// PATCH /api/teams/{id}/bots/{bot_id}/bindings), a trigger
	// subscription's key or secret pins (POST/PUT /api/teams/{id}/triggers
	// and /api/v1/triggers), the rename of a team secret (PATCH
	// /api/teams/{id}/secrets/{secret_id}), its delete and its creation
	// under a forge secret name (DELETE and POST /api/teams/{id}/secrets),
	// a binding's delete, a project-board binding (PUT /api/teams/{id}/
	// board-binding), a schedule's key pins, routing, pool or repository
	// (POST/PATCH /api/teams/{id}/schedules), the rotation of a team
	// secret a lane presents to a forge (PATCH /api/teams/{id}/secrets/
	// {secret_id}), a repo integration's routing or pool (POST/PATCH
	// /api/teams/{id}/forge/repo-bots), a pool attachment at every level,
	// a pool's audience, switch or entries (PUT /api/pools/{id}[/entries]),
	// the org pool policy and a pledge (PUT /api/teams/{id}/pool, PUT
	// /api/me/pool/{source}/{ref}), a tenant routing policy, the platform
	// credential settings, a shared api key's default flag, audience,
	// gateway (base_url) or delete (/api/teams/{id}/api-keys and its org and
	// platform twins), a bot source write that changes its credential facts
	// (/api/teams/{id}/bot-sources and its file, fork, import, platform,
	// create and assistant-commit twins), the approval of a parked
	// provisioning (POST /api/orgs/{id}/provision-approvals/{approval_id}/
	// approve), an OAuth app's
	// hook base every connection inherits (POST /api/teams/{id}/forge/
	// oauth-apps, POST /api/admin/forge/oauth-apps), and a reconcile that
	// moves an existing hook to another origin (forge.Orchestrator.
	// Provision).
	// None of them authenticates AS the account, but each opens a door that
	// stays open after the minter's session is gone — a delivery channel that
	// launches runs, a public read of the team's configuration, a
	// membership whoever holds the token joins with — so the mint asks the
	// chokepoint, and a personal access token (pinned to its team and its
	// own expiry) does not make one.
	//
	// The set is defined by the VERB, not by the route's name: webhooks.
	// MintToken, configshare.MintToken and Service.CreateInvitation demand
	// the verdict in the context they are called with
	// (RequireMintVerdict — a mint without one refuses), the verdict is
	// stamped only where the chokepoint granted (pkg/server's
	// derivation_gate.go), and internal/sweep/mintchokepoint's
	// TestEveryTeamTokenMintPrimitiveDemandsTheVerdict reads the demand in
	// each primitive's own body while
	// TestEveryMintPrimitiveCallerLivesInTheGuardsGraph fails on a caller
	// the guards do not read.
	MintTeamToken Mint = "a team token (webhook, share link or invitation)"
	// MintEmailedInvitation is an invitation whose token only its address's
	// mailbox receives (Service.CreateEmailedInvitation, the
	// invitation routes when a personal access token presents itself): the
	// minting credential gets the row and never the token, accepting it is
	// bound to the address, and it lives no longer than the credential
	// (expiry capped, and an accept refuses it once the credential no longer
	// stands — Invitation.MintedWith). It is the one team-scoped mint a
	// personal access token makes — it hands its holder nothing that
	// outlives it — while the rank caps every invitation answers stay where
	// they are (ADR-174).
	MintEmailedInvitation Mint = "an invitation delivered by email only"
	// MintAgoraDevice is the approval of an Agora device (POST
	// /api/me/agora/devices): the code its client trades for a device token.
	// It takes a session, like MintPAT.
	MintAgoraDevice Mint = "an Agora device token"
	// ChangeCredential is a route that changes or removes a credential of
	// the presented credential's account: POST /api/me/password, POST
	// /api/me/sessions/revoke-all, DELETE /api/me/tokens/{id}, POST
	// /api/me/tokens/{id}/disable, POST /api/me/tokens/{id}/purge, DELETE
	// /api/me/sso/links/{provider}/{subject}, DELETE
	// /api/me/agora/devices/{device_id}.
	ChangeCredential Mint = "a change of the account's credentials"
	// ChangeSignIn is a route that changes how an org's accounts sign in:
	// its SSO providers and its verified email domains (create, update,
	// delete, verify) — an auto-linking provider signs in as the accounts of
	// a verified domain.
	ChangeSignIn Mint = "a change of how an org's accounts sign in"
	// ExercisePlatformAuthority is every platform-admin route
	// (requireSuperAdmin): the super-admin's authority over every account —
	// granting super-admin, disabling, re-enabling, resetting a password —
	// and over the platform. Derivation.User says whether the account is
	// still a super-admin.
	ExercisePlatformAuthority Mint = "platform authority"
)

// ErrNotDerivable refuses a mint the presented credential may never make: a
// personal access token asked for a credential of its own account (an access
// token, another personal access token, an SSO link, a password), a WS ticket
// asked for anything, a synthetic principal. The HTTP layer answers 403. An
// access token that names no session is not refused here: it does not stand
// (ErrTokenInvalid, 401).
var ErrNotDerivable = errors.New("auth: this credential cannot mint that credential")

// notDerivable is an ErrNotDerivable whose message tells the caller what to
// do instead.
type notDerivable struct{ msg string }

func (e notDerivable) Error() string        { return e.msg }
func (e notDerivable) Is(target error) bool { return target == ErrNotDerivable }

// ErrAdminThroughProvider is the ErrNotDerivable of an act on a
// provider by an account whose own role in the organization came through that
// provider (ADR-191 §3). Neither a proof nor the platform's authority lifts it.
var ErrAdminThroughProvider error = notDerivable{msg: "auth: your role in this organization came through this identity provider: another administrator changes it"}

// Derivation is what a route may mint from a presented credential.
type Derivation struct {
	// User is the account as the store reads it now — dev mode excepted,
	// where it is the synthesized principal.
	User identity.User
	// NotAfter is the instant the presented credential stops
	// authenticating; zero when it names none (a personal access token
	// without an expiry, dev mode). A minted credential that is derived from
	// the presented one for the same use — a switched access token, a WS
	// ticket — expires no later than it.
	NotAfter time.Time
}

// PATState answers whether the personal access token id still authenticates
// at now: its row exists, is not revoked nor disabled and has not expired
// (pat.Token.Usable). An error is a
// read that did not complete.
type PATState func(ctx context.Context, id string, now time.Time) (usable bool, err error)

// SetPATState registers the reader CheckDerivation and CheckStanding ask about
// a personal access token — presented, or the minter of a WS ticket. The
// server registers its own (its pat.Store) when it is built on this service;
// a service with none refuses every personal access token it is asked about.
func (s *Service) SetPATState(fn PATState) { s.patState = fn }

// CheckDerivation is the one check every route that mints a credential from
// the credential presented to it, changes or removes a credential of its
// account, or exercises platform authority runs before it acts (Mint lists
// them), and that the redemption of a WS ticket and the SSO link callback run
// again. It refuses what a refresh refuses — an account disabled or pending a
// password change (sessionRefusal), a session a revocation covers: its
// lineage signed out or reuse-revoked, its account signed out everywhere or
// its password changed (SessionStore.SessionRevoked) — a personal access
// token whose row is revoked, disabled, expired or gone, and a presented credential
// past its own expiry; and it refuses, whatever the account's state, what the
// presented kind may never do (ErrNotDerivable): a personal access token
// mints no credential of its own account but a WS ticket, nor a team token
// but an invitation delivered by email only (MintEmailedInvitation) — it is
// pinned to its team and to its own expiry, and a switch, a child token, an
// SSO link, a password or a token handed back to it would escape both — a WS
// ticket mints nothing.
//
// An access token stands only while its session does: one that names no
// session, or whose session holds no credential any more
// (SessionStore.LineageStanding), is refused whatever it asks.
//
// It answers the account as the store reads it now and the expiry a credential
// derived for the same use must not outlive (Derivation.NotAfter). A read
// that fails is returned: the route acts on nothing.
func (s *Service) CheckDerivation(ctx context.Context, presented Identity, mint Mint) (Derivation, error) {
	switch presented.Credential {
	case CredentialDevMode:
		return devModeDerivation(presented), nil
	case CredentialAccessToken:
		// May ask for every mint: its session decides (standing, below).
	case CredentialPAT:
		switch mint {
		case MintWSTicket, MintEmailedInvitation, ChangeCredential, ChangeSignIn, ExercisePlatformAuthority:
		default:
			return Derivation{}, notDerivable{msg: "a personal access token cannot mint another credential: sign in to mint one"}
		}
	case CredentialWSTicket:
		return Derivation{}, notDerivable{msg: "a WebSocket ticket opens one WebSocket and mints nothing"}
	default:
		if presented.IsSynthetic() || presented.IsMachine() {
			return Derivation{}, notDerivable{msg: "this principal mints no credential"}
		}
		return Derivation{}, fmt.Errorf("auth: %s from a credential of unknown kind %q", mint, presented.Credential)
	}
	scope := resolvedLanding(ctx, presented)
	if mint == ExercisePlatformAuthority {
		scope = mfa.PlatformScope()
	}
	u, v, err := s.presentation(ctx, presented, scope, mfa.Check)
	if err == nil && v.Restricted() {
		return Derivation{}, restrictedAt{scope}
	}
	if err != nil {
		return Derivation{}, err
	}
	return Derivation{User: u, NotAfter: presented.ExpiresAt}, nil
}

// CheckStanding asks whether the credential an identity was read from still
// stands — what CheckDerivation asks of it, without the question of what its
// kind may do: its account active, its session not revoked and still holding
// a credential, a personal access token's row usable, the credential not past
// its expiry. The identity middleware asks it of every access token it
// verifies, so it runs on every such request. A WS ticket is
// asked as the credential that minted it (Identity.MintedBy). An open
// WebSocket asks it again with the expiry left out (StandingOfOpenSocket).
//
// It answers the account as the store reads it now. A read that fails is
// returned: the caller acts on nothing.
func (s *Service) CheckStanding(ctx context.Context, presented Identity) (identity.User, error) {
	if presented.Credential == CredentialWSTicket {
		presented.Credential = presented.MintedBy
		presented.MintedBy = ""
	}
	switch presented.Credential {
	case CredentialDevMode:
		return devModeDerivation(presented).User, nil
	case CredentialAccessToken, CredentialPAT:
		u, _, err := s.StandingFor(ctx, presented, "")
		return u, err
	case CredentialWSTicket:
		return identity.User{}, fmt.Errorf("auth: a WS ticket minted by a WS ticket: %w", ErrTokenInvalid)
	default:
		return identity.User{}, fmt.Errorf("auth: the standing of a credential of unknown kind %q", presented.Credential)
	}
}

// StandingOfOpenSocket is the identity an open WebSocket asks CheckStanding
// about: the credential it was opened with, its expiry left out. A WebSocket
// outlives the access token it was opened with by design (the client renews
// its tokens over HTTP); its session, its account and a personal access
// token's row are what still decide.
func StandingOfOpenSocket(id Identity) Identity {
	id.ExpiresAt = time.Time{}
	return id
}

// devModeDerivation is the derivation of the principal a server without
// authentication synthesizes.
func devModeDerivation(presented Identity) Derivation {
	return Derivation{User: identity.User{
		ID:           presented.UserID,
		Email:        presented.Email,
		IsSuperAdmin: presented.IsSuperAdmin,
		Status:       identity.UserStatusActive,
	}}
}

// standing reads what decides whether an access token or a personal access
// token still stands: its expiry and its account (accountStanding), then
// for an access token its session (sessionNotRevoked, sessionStands), for a
// personal access token its row.
func (s *Service) standing(ctx context.Context, presented Identity) (identity.User, error) {
	u, now, err := s.accountStanding(ctx, presented)
	if err != nil {
		return identity.User{}, err
	}
	switch presented.Credential {
	case CredentialAccessToken:
		if err := s.sessionNotRevoked(ctx, u, presented); err != nil {
			return identity.User{}, err
		}
		if err := s.sessionStands(ctx, u, presented); err != nil {
			return identity.User{}, err
		}
	case CredentialPAT:
		if presented.CredentialID == "" {
			return identity.User{}, fmt.Errorf("auth: a personal access token credential that names no token: %w", ErrTokenInvalid)
		}
		if s.readPAT != nil {
			return u, nil
		}
		if s.patState == nil {
			return identity.User{}, errors.New("auth: no reader of personal access tokens is registered")
		}
		cctx, cancel := context.WithTimeout(ctx, sessionOpTimeout)
		defer cancel()
		usable, err := s.patState(cctx, presented.CredentialID, now.UTC())
		if err != nil {
			return identity.User{}, fmt.Errorf("auth: read the personal access token %s: %w", presented.CredentialID, err)
		}
		if !usable {
			return identity.User{}, fmt.Errorf("%w: the personal access token is revoked, disabled or expired", ErrTokenRevoked)
		}
	}
	return u, nil
}

// accountStanding reads what decides whether the account a presented
// credential names may still be acted for: the credential not past its
// expiry, the account present, neither disabled, erased nor pending a
// password change. It answers the account and the instant it judged the
// expiry at.
func (s *Service) accountStanding(ctx context.Context, presented Identity) (identity.User, time.Time, error) {
	if presented.UserID == "" {
		return identity.User{}, time.Time{}, fmt.Errorf("%w: a presented credential that names no account", ErrTokenInvalid)
	}
	now := s.now()
	if !presented.ExpiresAt.IsZero() && !now.Before(presented.ExpiresAt) {
		return identity.User{}, time.Time{}, ErrTokenExpired
	}
	u, err := s.store.GetUser(ctx, presented.UserID)
	if errors.Is(err, identity.ErrNotFound) {
		return identity.User{}, time.Time{}, fmt.Errorf("%w: its account no longer exists", ErrSessionNotFound)
	}
	if err != nil {
		return identity.User{}, time.Time{}, fmt.Errorf("auth: read the account of a presented credential: %w", err)
	}
	if refusal := sessionRefusal(u); refusal != nil {
		return identity.User{}, time.Time{}, refusal
	}
	return u, now, nil
}

// sessionNotRevoked refuses an access token that names no session — a
// revocation, a sign-out and a purge all act on the session, so one that
// names none answers to nothing; every mint names one (a login, a refresh,
// a switch), so an absent one is forged or predates sessions — and one
// whose session a revocation record covers: its lineage signed out or
// reuse-revoked, its account signed out everywhere or its password changed
// since the generation it names. The covered session answers
// ErrSessionRevoked itself, unwrapped: an open WebSocket closes with its
// text.
func (s *Service) sessionNotRevoked(ctx context.Context, u identity.User, presented Identity) error {
	if presented.SessionLineage == "" {
		return fmt.Errorf("%w: an access token that names no session", ErrTokenInvalid)
	}
	cctx, cancel := context.WithTimeout(ctx, sessionOpTimeout)
	defer cancel()
	revoked, err := s.sessions.SessionRevoked(cctx, Session{
		ID:         presented.SessionLineage,
		UserID:     u.ID,
		LineageID:  presented.SessionLineage,
		Generation: presented.SessionGeneration,
	})
	if err != nil {
		return fmt.Errorf("auth: check the session of an access token against its revocations: %w", err)
	}
	if revoked {
		return ErrSessionRevoked
	}
	return nil
}

// sessionStands refuses an access token whose session holds no credential
// any more (SessionStore.LineageStanding): a revocation record is not the
// only way a session ends — DeleteAccountSessions and the expiry sweep
// remove rows without writing one, a sign-out of one session clears its
// row, and a lineage id can be invented outright. A lineage whose refresh
// retired its last row and has not written the successor yet still stands,
// within the horizon that refresh completes it in (rotationStandingWindow).
func (s *Service) sessionStands(ctx context.Context, u identity.User, presented Identity) error {
	cctx, cancel := context.WithTimeout(ctx, sessionOpTimeout)
	defer cancel()
	state, err := s.sessions.LineageStanding(cctx, u.ID, presented.SessionLineage, s.rotationStandingWindow())
	if err != nil {
		return fmt.Errorf("auth: read the session of an access token: %w", err)
	}
	if state == LineageDead {
		return fmt.Errorf("%w: its session no longer holds a credential", ErrSessionRevoked)
	}
	return nil
}

// rotationStandingWindow is how long after a rotation a lineage whose
// successor is not written yet still stands: the horizon its retired token
// still completes the successor within (refreshRetired), or zero when the
// reuse grace is disabled — every later presentation of the retired token
// is then reuse, and the lineage holds no credential.
func (s *Service) rotationStandingWindow() time.Duration {
	if s.refreshReuseGrace <= 0 {
		return 0
	}
	return s.completionWithin()
}
