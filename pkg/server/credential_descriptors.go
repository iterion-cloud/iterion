package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/backend/credroute"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// A credential's DESCRIPTORS are what identifies its value without being it:
// the last four characters and the fingerprint (an unsalted digest of the
// value, or of the account behind a subscription). Anyone holding a token
// elsewhere can compute both and confirm that this very token is stored here,
// which team it funds and which runs spend it — so the descriptors are served
// to the people who administer the credential, not to everyone who may list
// it. Below that rank the fields are OMITTED from the answer (never blanked
// with a placeholder): the row stays listable, its identity does not.
//
// credentialDescriptorsFor is the one decision every view that can carry a
// descriptor takes; a view never re-derives it.

// credentialDescriptors is the verdict for one caller over one credential
// scope.
type credentialDescriptors struct {
	// scopeAdmin is true when the caller administers the scope: an
	// admin/owner of the team, an admin/owner of the team's org (or of the
	// org for an org-tier scope), a super-admin.
	scopeAdmin bool
	// userID is the caller's account, which owns its personal records
	// whatever its rank. Empty for a synthetic principal.
	userID string
}

// visible reports whether the descriptors of a record owned by ownerUserID
// ("" for a record of the scope itself) may be served.
func (d credentialDescriptors) visible(ownerUserID string) bool {
	return d.scopeAdmin || (ownerUserID != "" && ownerUserID == d.userID)
}

// apply clears last4 and fingerprint (either may be nil) when the record's
// descriptors are not visible; the fields are omitempty on every view, so a
// cleared field is absent from the answer.
func (d credentialDescriptors) apply(ownerUserID string, last4, fingerprint *string) {
	if d.visible(ownerUserID) {
		return
	}
	if last4 != nil {
		*last4 = ""
	}
	if fingerprint != nil {
		*fingerprint = ""
	}
}

// credentialDescriptorsFor resolves the verdict for id over scope:
//
//   - a team id: canManageTeam (team admin/owner, org admin/owner, super-admin);
//   - an org-tier scope (secrets.OrgTierTenantID): canManageOrg;
//   - the platform scope: super-admins only;
//   - "" (a personal record): the owner only, and super-admins.
//
// A server with no identity service outside cloud mode (the local studio) has
// no role ladder: its one operator owns every credential its runs spend. In
// cloud mode the same absence shows nothing. Every read the decision needs is
// fail-closed: a store failure hides.
func (s *Server) credentialDescriptorsFor(ctx context.Context, id auth.Identity, scope string) credentialDescriptors {
	if s.authSvc == nil {
		// Cloud mode without one has no standing to read: nothing is shown.
		return credentialDescriptors{scopeAdmin: s.cfg.Mode != "cloud"}
	}
	if id.IsSynthetic() {
		return credentialDescriptors{}
	}
	d := credentialDescriptors{userID: id.UserID}
	switch {
	case scope == "", scope == secrets.PlatformTenantID:
		d.scopeAdmin = id.IsSuperAdmin
	case secrets.IsOrgTierScope(scope):
		orgID, _ := secrets.OrgIDFromTierScope(scope)
		d.scopeAdmin = s.canManageOrg(ctx, id, orgID)
	default:
		d.scopeAdmin = s.canManageTeam(ctx, id, scope)
	}
	return d
}

// oauthDescriptorScope maps an OAuth owner key to the credential scope
// credentialDescriptorsFor takes: "org:<team>" is a TEAM's forfait
// (secrets.OrgOwnerKey), the org-tier and platform keys share their scope's
// literal, and any other key is a person's (personal scope "").
func oauthDescriptorScope(ownerKey string) string {
	switch {
	case strings.HasPrefix(ownerKey, secrets.OrgOwnerPrefix):
		return strings.TrimPrefix(ownerKey, secrets.OrgOwnerPrefix)
	case secrets.IsOrgTierScope(ownerKey), ownerKey == secrets.PlatformOwnerKey:
		return ownerKey
	default:
		return ""
	}
}

// withoutCredentialFingerprints returns events with every
// credroute.EventKeyFingerprint key removed from their payloads, at the top
// level and in nested objects (a delegate event's folded_spend slices carry
// one per slice). An event that carries none is returned as is; one that does
// is copied, never edited: the same pointers fan out to every subscriber of
// the run.
func withoutCredentialFingerprints(events []*store.Event) []*store.Event {
	var out []*store.Event
	for i, evt := range events {
		data, changed := stripCredentialFingerprint(evt.Data)
		if !changed {
			if out != nil {
				out = append(out, evt)
			}
			continue
		}
		if out == nil {
			out = make([]*store.Event, i, len(events))
			copy(out, events[:i])
		}
		cp := *evt
		cp.Data = data.(map[string]any)
		out = append(out, &cp)
	}
	if out == nil {
		return events
	}
	return out
}

// stripCredentialFingerprint walks a JSON-shaped value (the shape every store
// decodes event payloads to, and the live payloads are built in) and returns
// a copy without credroute.EventKeyFingerprint keys, or v itself and false
// when it holds none.
func stripCredentialFingerprint(v any) (any, bool) {
	switch t := v.(type) {
	case map[string]any:
		var out map[string]any
		for k, val := range t {
			nv, changed := stripCredentialFingerprint(val)
			if k != credroute.EventKeyFingerprint && !changed {
				continue
			}
			if out == nil {
				out = make(map[string]any, len(t))
				for ck, cv := range t {
					out[ck] = cv
				}
			}
			if k == credroute.EventKeyFingerprint {
				delete(out, k)
				continue
			}
			out[k] = nv
		}
		if out == nil {
			return v, false
		}
		return out, true
	case []any:
		var out []any
		for i, val := range t {
			nv, changed := stripCredentialFingerprint(val)
			if !changed {
				continue
			}
			if out == nil {
				out = append([]any(nil), t...)
			}
			out[i] = nv
		}
		if out == nil {
			return v, false
		}
		return out, true
	case []map[string]any:
		var out []map[string]any
		for i, val := range t {
			nv, changed := stripCredentialFingerprint(val)
			if !changed {
				continue
			}
			if out == nil {
				out = append([]map[string]any(nil), t...)
			}
			out[i] = nv.(map[string]any)
		}
		if out == nil {
			return v, false
		}
		return out, true
	default:
		return v, false
	}
}

// applyRunSnapshotDescriptors drops the run's credential fingerprints from a
// snapshot about to be served when the caller does not administer the run's
// team. The snapshot is the request's own (attachRunViewer stamps it too);
// the stored run is untouched.
func (s *Server) applyRunSnapshotDescriptors(r *http.Request, snap *runview.RunSnapshot) {
	id, _ := auth.FromContext(r.Context())
	if !s.credentialDescriptorsFor(r.Context(), id, snap.Run.TenantID).visible("") {
		snap.Run.CredFingerprints = nil
	}
}

// runEventsView is a run's events as the caller reads them: without their
// credential fingerprints unless the caller administers the run's team. A
// run-addressed route serves under the identity the run-scope choke point
// re-scoped to the run's team (ADR-103), so that identity's team is the
// run's.
func (s *Server) runEventsView(r *http.Request, events []*store.Event) []*store.Event {
	id, _ := auth.FromContext(r.Context())
	if s.credentialDescriptorsFor(r.Context(), id, id.TeamID).visible("") {
		return events
	}
	return withoutCredentialFingerprints(events)
}
