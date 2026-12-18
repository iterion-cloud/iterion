package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// gateDerivation wraps a handler that runs behind requireAuth with the
// credential-derivation chokepoint (auth.Service.CheckDerivation): the
// request's credential must still stand — its account active, its session
// not revoked, a personal access token's row usable — and its kind must be
// one that may do what mint names, or the route answers the refusal before
// next runs. On a grant the verdict travels: the request next runs under
// carries it in its context (auth.ContextWithMintVerdict), and the mint
// primitives the handler reaches (webhooks.MintToken, configshare.MintToken,
// auth.Service.CreateInvitation) refuse a call whose context has none —
// the class a team-token mint belongs to is closed at the route AND at the
// primitive, so no handler shape can carry a mint past the gate. Every route
// that changes or removes a credential of the account, or how an org's
// accounts sign in, or that mints a team-scoped token which outlives the
// credential it is minted from (a webhook, share-link or invitation token),
// is registered through it.
func (s *Server) gateDerivation(mint auth.Mint, next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := auth.FromContext(r.Context())
		// An access-only removal grants no mint verdict. A restricted
		// session can end its own access, never exercise platform power.
		if restricted, _ := r.Context().Value(restrictedProfileKey{}).(bool); restricted && mint == auth.ChangeCredential && s.requestPolicy(r).operation == mfa.RevokeAccess {
			id.IsSuperAdmin = false
			next(w, r.WithContext(auth.WithIdentity(r.Context(), id)))
			return
		}
		if _, err := s.checkDerivation(r.Context(), id, mint); err != nil {
			s.derivationError(w, r, err)
			return
		}
		verdict := auth.NewMintVerdict(mint, id.UserID)
		next(w, r.WithContext(auth.ContextWithMintVerdict(r.Context(), verdict)))
	})
}

// gateInvitationMint is gateDerivation for the two invitation routes: the
// mint it asks the chokepoint for is the one the presented credential may
// make (invitationMint) — an invitation delivered by email only for a
// personal access token, the team token shown as a link for a session — and
// the verdict it stamps names that mint, so the primitive the handler reaches
// (auth.Service.CreateEmailedInvitation or CreateInvitation) refuses the
// other.
func (s *Server) gateInvitationMint(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := auth.FromContext(r.Context())
		s.gateDerivation(invitationMint(id), next).ServeHTTP(w, r)
	})
}

// approveTeamTokenMint is the derivation chokepoint wired into the forge
// orchestrator's one mint (forge.Orchestrator.ApproveTeamTokenMint): the
// question a team-token mint owes is asked WHERE the mint is decided — inside
// the provisioning lease, once the reservation has found no sealed secret to
// reuse — rather than at the route's door. A door gate refuses every request
// the route can carry, and three of them (the documented reconcile, a
// settings-only PATCH, the approval of an update) mint nothing at all.
//
// The context it returns carries the verdict the ask granted
// (auth.ContextWithMintVerdict), and it is the context the mint runs under:
// webhooks.MintToken refuses a call whose context has none, so the class is
// closed at the ask AND at the primitive.
//
// A context with no identity is no credential's request (a direct
// orchestrator call in a test): nothing was approved, and the mint refuses —
// there is no minting without a verdict any more. Every HTTP path into
// Provision runs behind requireAuth, so a request always carries one.
func (s *Server) approveTeamTokenMint(ctx context.Context) (context.Context, error) {
	id, ok := auth.FromContext(ctx)
	if !ok {
		return ctx, errors.New("server: no credential in the context: nothing was derived, so nothing is approved to mint a team token")
	}
	if _, err := s.checkDerivation(ctx, id, auth.MintTeamToken); err != nil {
		return ctx, err
	}
	return auth.ContextWithMintVerdict(ctx, auth.NewMintVerdict(auth.MintTeamToken, id.UserID)), nil
}

// platformAuthorityStands asks the chokepoint whether the request's
// credential may still exercise platform authority
// (auth.ExercisePlatformAuthority) and reads the super-admin flag from the
// account as the store has it now, not from the credential: the access token
// of a revoked session, of a disabled or pending account, of an account no
// longer a super-admin, and a revoked personal access token are refused. It
// answers the refusal itself and reports whether the caller may go on. A
// server without authentication has no store to ask: the synthesized (or
// test-injected) identity's own flag decides — dev mode stamps a
// super-admin, so production behaviour is unchanged.
func (s *Server) platformAuthorityStands(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.DisableAuth {
		if id, ok := auth.FromContext(r.Context()); ok {
			if !id.IsSuperAdmin {
				httpError(w, http.StatusForbidden, "super-admin only")
				return false
			}
			return true
		}
		return true
	}
	id, _ := auth.FromContext(r.Context())
	d, err := s.checkDerivation(r.Context(), id, auth.ExercisePlatformAuthority)
	if err != nil {
		s.derivationError(w, r, err)
		return false
	}
	if !d.User.IsSuperAdmin {
		httpError(w, http.StatusForbidden, "super-admin only")
		return false
	}
	return true
}

// accessTokenAdmission asks the standing of an access token where the
// identity is established (auth.Service.AdmissionStanding), on every request it
// authenticates: its session not revoked and still holding a credential, its
// account active. It answers the identity whose IsSuperAdmin is the token's
// claim AND the account's flag as the store reads it NOW — a demoted
// super-admin's token loses
// platform authority at once, the admin routes and the team/org RBAC escape
// hatches included; a promotion waits for the next mint. A refusal (a
// revoked or purged session, a disabled, erased or pending account) is
// returned for the caller to answer 401; a read that fails is returned
// wrapped, and mapAuthErrorStatus answers it 5xx. Nothing is stripped and
// let through.
func (s *Server) accessTokenAdmission(ctx context.Context, id auth.Identity) (auth.Identity, identity.User, error) {
	if s.authSvc == nil {
		return auth.Identity{}, identity.User{}, errors.New("auth not configured: no service to read the standing of an access token")
	}
	u, err := s.authSvc.AdmissionStanding(ctx, id)
	if err != nil {
		if mapAuthErrorStatus(err) >= http.StatusInternalServerError {
			return auth.Identity{}, identity.User{}, fmt.Errorf("read the standing of the access token of %s: %w", id.UserID, err)
		}
		return auth.Identity{}, identity.User{}, err
	}
	id.IsSuperAdmin = id.IsSuperAdmin && u.IsSuperAdmin
	return id, u, nil
}

// platformAuthority answers the in-handler super-admin gates the way
// requireSuperAdmin does: the identity middleware re-derived the claim at
// the identity (accessTokenAdmission) and refused a credential that no longer
// stands, so the re-derived flag decides (403). A principal no credential
// reader built — a handler called from a test, the dev-mode stamp — is
// judged on the flag it carries. The routes this gates put it FIRST, so a
// plain caller reaches its own org/role refusal without a derivation
// round-trip.
func (s *Server) platformAuthority(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.DisableAuth {
		if id, ok := auth.FromContext(r.Context()); ok && !id.IsSuperAdmin {
			httpError(w, http.StatusForbidden, "super-admin only")
			return false
		}
		return true
	}
	id, _ := auth.FromContext(r.Context())
	if !id.IsSuperAdmin {
		httpError(w, http.StatusForbidden, "super-admin only")
		return false
	}
	if s.authSvc.RecordsEnabled() {
		return s.platformAuthorityStands(w, r)
	}
	return true
}

// platformBranch checks the platform scope, independently of the team's
// scope at bearer admission. A store failure cannot open a privileged arm.
func (s *Server) platformBranch(ctx context.Context, id auth.Identity) (bool, error) {
	if !id.IsSuperAdmin || s.cfg.DisableAuth || !s.authSvc.RecordsEnabled() {
		return id.IsSuperAdmin, nil
	}
	if id.Credential == auth.CredentialWSTicket {
		// A ticket can use its minter's authority only on this socket.
		live, _, err := s.authSvc.StandingAt(ctx, id, mfa.PlatformScope(), "")
		return err == nil && live.IsSuperAdmin, err
	}
	d, err := s.checkDerivation(ctx, id, auth.ExercisePlatformAuthority)
	if err != nil {
		return false, err
	}
	return d.User.IsSuperAdmin, nil
}

func (s *Server) mayExercisePlatform(ctx context.Context, id auth.Identity) bool {
	ok, _ := s.platformBranch(ctx, id)
	return ok
}
