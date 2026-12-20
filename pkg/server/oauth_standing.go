package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// This mismatch survives transaction retries. Ask the client to restart
// with fresh intent instead of retrying against the stale snapshot.
var errOAuthTargetChanged = errors.New("OAuth connection changed")

type oauthSlot struct {
	Owner string
	Kind  secrets.OAuthKind
	Rank  int
}

func (slot oauthSlot) id() string { return secrets.OAuthRecordID(slot.Owner, slot.Kind, slot.Rank) }

func (slot oauthSlot) matches(row secrets.OAuthRecord) bool {
	return row.UserID == slot.Owner && row.Kind == slot.Kind && row.Rank == slot.Rank && row.ID != ""
}

// An absent target is as much a precondition as an existing one. The
// ciphertext revision catches two reconnects in the same store-clock tick.
type oauthRevision struct {
	ID        string
	Version   string
	UpdatedAt time.Time
}

func (s *Server) oauthRevision(ctx context.Context, slot oauthSlot) (oauthRevision, error) {
	rec, err := s.resolveOAuthRecord(ctx, slot.Owner, slot.Kind, slot.Rank)
	if errors.Is(err, secrets.ErrOAuthNotFound) {
		// New records upsert by deterministic id. Absence of the requested
		// slot must never authorize the replacement of a different owner.
		_, err = s.oauthStore.GetByID(ctx, slot.id())
		if err == nil {
			return oauthRevision{}, errOAuthTargetChanged
		}
		if !errors.Is(err, secrets.ErrOAuthNotFound) {
			return oauthRevision{}, err
		}
		return oauthRevision{}, nil
	}
	if err != nil {
		return oauthRevision{}, err
	}
	if !slot.matches(rec) {
		return oauthRevision{}, errOAuthTargetChanged
	}
	return oauthRevision{rec.ID, rec.CredentialVersion(), rec.UpdatedAt.UTC()}, nil
}

func (s *Server) oauthStarter(ctx context.Context, slot oauthSlot, operation string) (auth.Starter, error) {
	id, ok := auth.FromContext(ctx)
	a := mfa.Action{Operation: operation, Target: slot.id(), Scope: mfa.AccountScope(), Category: mfa.Credentials}
	switch {
	case slot.Owner == secrets.PlatformOwnerKey:
		a.Scope, a.Category = mfa.PlatformScope(), mfa.Platform
	case secrets.IsOrgTierScope(slot.Owner):
		orgID, _ := secrets.OrgIDFromTierScope(slot.Owner)
		a.Scope, a.Grant = mfa.ScopeForOrg(orgID), mfa.Manage
	case strings.HasPrefix(slot.Owner, secrets.OrgOwnerPrefix):
		a.Scope, a.Grant = mfa.ScopeForTeam("", strings.TrimPrefix(slot.Owner, secrets.OrgOwnerPrefix)), mfa.Manage
	case slot.Owner != id.UserID:
		return auth.Starter{}, auth.ErrNotDerivable
	}
	if !ok || id.UserID == "" {
		return auth.Starter{}, auth.ErrNotDerivable
	}
	if id.Credential == auth.CredentialAccessToken && id.ExpiresAt.IsZero() {
		return auth.Starter{}, auth.ErrTokenExpired
	}
	if !s.storedStanding(ctx) {
		binding := auth.Starter{Version: 1, UserID: id.UserID, Action: a, Root: id.SessionLineage, Generation: id.SessionGeneration, Credential: id.Credential, ExpiresAt: id.ExpiresAt, TeamPin: id.TeamPin, OrgPin: id.OrgPin}
		if id.Credential == auth.CredentialPAT {
			binding.Root = id.CredentialID
			binding.Generation = 0
		}
		return binding, nil
	}
	return s.authSvc.PlanAction(ctx, id, a)
}

func (s *Server) oauthMutation(ctx context.Context, starter auth.Starter, inputs []string, fn func(secrets.OAuthWrite) error) (bool, error) {
	run := func(tx context.Context) error { return secrets.InOAuthWrite(tx, s.oauthStore, s.oauthPending, fn) }
	if !s.storedStanding(ctx) {
		return false, credentialtx.SharedMemory().Run(ctx, run)
	}
	return s.authSvc.WriteStarter(ctx, starter, inputs, func(w auth.Write) error { return run(w.Context()) })
}

func (s *Server) oauthStands(w http.ResponseWriter, r *http.Request, starter auth.Starter) bool {
	if s.storedStanding(r.Context()) {
		if _, err := s.authSvc.CheckStarter(r.Context(), starter); err != nil {
			s.authError(w, r, err)
			return false
		}
	}
	return true
}

func (s *Server) oauthAdmit(w http.ResponseWriter, r *http.Request, slot oauthSlot, operation string, inputs []string) (auth.Starter, bool) {
	ctx := r.Context()
	starter, err := s.oauthStarter(ctx, slot, operation)
	if err == nil && s.storedStanding(ctx) {
		var replay bool
		replay, err = s.authSvc.StarterReplay(ctx, starter, inputs)
		if err == nil && replay {
			actDone(w, r)
			return starter, false
		}
	}
	if err != nil {
		s.authError(w, r, err)
		return starter, false
	}
	return starter, true
}

func (s *Server) oauthCommitted(w http.ResponseWriter, r *http.Request, starter auth.Starter, replay bool, err error) bool {
	switch {
	case errors.Is(err, errOAuthTargetChanged):
		s.credentialError(w, r, http.StatusConflict, "oauth_changed", "The connection changed. Restart the operation.")
	case errors.Is(err, secrets.ErrOAuthPendingNotFound):
		s.credentialError(w, r, http.StatusBadRequest, "oauth_restart", "Restart the OAuth authorization.")
	case err != nil:
		s.authError(w, r, err)
	case replay:
		actDone(w, r)
	default:
		return s.oauthStands(w, r, starter)
	}
	return false
}

// A marker in the fresh state itself distinguishes a missing annotation
// from an old start. A pre-slice Mongo $set can also leave an old sealed
// annotation on a new state. Binding the state as AAD rejects that pair.
const oauthStartPrefix = "v1."

type oauthStart struct {
	Slot        oauthSlot
	Revision    oauthRevision
	Actor       auth.Starter
	ClientID    string
	RedirectURI string
	ExpiresAt   time.Time
}

func (s *Server) bindOAuthStart(ctx context.Context, slot oauthSlot, starter auth.Starter, p *secrets.OAuthPending) error {
	revision, err := s.oauthRevision(ctx, slot)
	if err != nil {
		return err
	}
	binding := oauthStart{slot, revision, starter, s.cfg.AnthropicOAuthClientID, p.RedirectURI, p.ExpiresAt}
	encoded, err := json.Marshal(binding)
	if err != nil {
		return err
	}
	p.StarterID = starter.UserID
	p.SealedStarter, err = secrets.SealOAuthStarter(s.sealer, p.State, encoded)
	return err
}

func (s *Server) openOAuthStart(ctx context.Context, slot oauthSlot, p secrets.OAuthPending, presenter auth.Starter) (oauthStart, error) {
	if p.OwnerKey != slot.Owner || p.Kind != slot.Kind || p.State == "" || p.RedirectURI == "" ||
		!time.Now().Before(p.ExpiresAt) {
		return oauthStart{}, secrets.ErrOAuthPendingNotFound
	}
	if !strings.HasPrefix(p.State, oauthStartPrefix) {
		// Only an actual unannotated legacy row may use the currently
		// authenticated presenter. Never reconstruct a lost modern binding.
		if !secrets.IsOAuthState(p.State) || p.StarterID != "" || p.SealedStarter != nil || s.authSvc.StepUpArmed() {
			return oauthStart{}, secrets.ErrOAuthPendingNotFound
		}
		revision, err := s.oauthRevision(ctx, slot)
		return oauthStart{slot, revision, presenter, s.cfg.AnthropicOAuthClientID, p.RedirectURI, p.ExpiresAt}, err
	}
	var start oauthStart
	raw, err := secrets.OpenOAuthStarter(s.sealer, p.State, p.SealedStarter)
	if err != nil || json.Unmarshal(raw, &start) != nil || start.Slot != slot || start.ClientID != s.cfg.AnthropicOAuthClientID ||
		start.RedirectURI != p.RedirectURI || !start.ExpiresAt.Equal(p.ExpiresAt) || p.StarterID == "" ||
		p.StarterID != start.Actor.UserID || start.Actor.UserID != presenter.UserID ||
		start.Actor.Action.Operation != "oauth-start" || start.Actor.Action.Target != slot.id() {
		return oauthStart{}, secrets.ErrOAuthPendingNotFound
	}
	// Compare the complete encoding, including legitimate zero counters.
	// A field omitted in a new binding must never be treated as a zero.
	canonical, err := json.Marshal(start)
	if err != nil || !bytes.Equal(raw, canonical) || start.Actor.Credential == auth.CredentialAccessToken && start.Actor.ExpiresAt.IsZero() {
		return oauthStart{}, secrets.ErrOAuthPendingNotFound
	}
	id, _ := auth.FromContext(ctx)
	start.Actor.Action.Operation = presenter.Action.Operation
	if (!s.cfg.DisableAuth || id.Credential != auth.CredentialDevMode) && (!start.Actor.Matches(id) || !start.Actor.Action.Equal(presenter.Action)) {
		return oauthStart{}, auth.ErrNotDerivable
	}
	return start, nil
}

func (s *Server) checkOAuthRevision(ctx context.Context, slot oauthSlot, want oauthRevision) error {
	current, err := s.oauthRevision(ctx, slot)
	if err != nil {
		return err
	}
	if current != want {
		return errOAuthTargetChanged
	}
	return nil
}

func (s *Server) checkOAuthStart(ctx context.Context, p secrets.OAuthPending, start oauthStart) error {
	if !time.Now().Before(start.ExpiresAt) || !strings.HasPrefix(p.State, oauthStartPrefix) && s.authSvc.StepUpArmed() {
		return secrets.ErrOAuthPendingNotFound
	}
	return s.checkOAuthRevision(ctx, start.Slot, start.Revision)
}
