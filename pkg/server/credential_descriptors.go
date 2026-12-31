package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/credusage"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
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
		d.scopeAdmin = s.mayExercisePlatform(ctx, id)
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

// credentialUsageDescriptors decides, per usage row, whether id reads the
// row's fingerprint. A row is metered under the team that SPENT the
// credential (its TenantID), not the scope that HOLDS it, so the verdict is
// taken over the row's tier: a team's own credential (TierTeam) by the
// team's administrators, an org-tier credential (TierOrg) by the
// administrators of the spending team's org, a platform credential and a
// pool donor's (TierPlatform, TierPool — the row does not name the donor) by
// super-admins only. A tier this code does not know is judged as the
// platform's. Verdicts are memoised per scope for the one listing.
func (s *Server) credentialUsageDescriptors(ctx context.Context, id auth.Identity) func(credusage.MonthlyUsage) bool {
	verdicts := map[string]bool{}
	verdict := func(scope string) bool {
		v, ok := verdicts[scope]
		if !ok {
			v = s.credentialDescriptorsFor(ctx, id, scope).visible("")
			verdicts[scope] = v
		}
		return v
	}
	orgs := map[string]string{}
	return func(row credusage.MonthlyUsage) bool {
		switch row.Tier {
		case credusage.TierTeam:
			return row.TenantID != "" && verdict(row.TenantID)
		case credusage.TierOrg:
			orgID, ok := orgs[row.TenantID]
			if !ok {
				orgID = s.teamOrgID(ctx, row.TenantID)
				orgs[row.TenantID] = orgID
			}
			if orgID == "" {
				return verdict(secrets.PlatformTenantID)
			}
			return verdict(secrets.OrgTierTenantID(orgID))
		default:
			return verdict(secrets.PlatformTenantID)
		}
	}
}

// runCredentials is one caller's verdict over one run's credential
// identities: the fingerprints of the credentials it spends (the snapshot's
// cred_fingerprints, the credroute.EventKeyFingerprint keys of its events)
// and the ambient session labels that carry the deployment's own inherited
// credential ("anthropic-env:<fingerprint>"). The zero value shows none.
type runCredentials struct {
	// all: every identity is shown — a super-admin, or the local studio's
	// one operator.
	all bool
	// shown are the fingerprints shown when all is false: the run's stamp
	// (Run.CredFingerprints), when every tier that funded the run is one the
	// caller administers. nil shows none.
	shown map[string]bool
}

// showsFingerprint reports whether the credential fingerprint fp is served.
func (v runCredentials) showsFingerprint(fp string) bool {
	return v.all || v.shown[fp]
}

// runCredentialsFor resolves the verdict for id over a run of tenantID whose
// latest resolution sealed fingerprints, funded by tiers (Run.CredentialTiers).
//
// A run's fingerprints are not all its team's: the same stamp lists a key of
// the team beside an org-tier key, a pool donor's credential or the
// platform's, and the run does not record which fingerprint came from which
// tier. So the stamp is shown to an administrator of the run's team only when
// every funding tier is one they administer as well: the team's own (byok,
// oauth-forfait), the org's when they administer the team's org. A run funded
// by the pool or the platform, or whose tiers are unknown, shows its
// fingerprints to super-admins only. An event fingerprint outside the stamp
// (an earlier attempt's, the pod's ambient credential) is shown to
// super-admins only, for the same reason. Every read is fail-closed.
func (s *Server) runCredentialsFor(ctx context.Context, id auth.Identity, tenantID string, fingerprints, tiers []string) runCredentials {
	if s.credentialDescriptorsFor(ctx, id, secrets.PlatformTenantID).visible("") {
		return runCredentials{all: true}
	}
	if len(fingerprints) == 0 || len(tiers) == 0 || !s.credentialDescriptorsFor(ctx, id, tenantID).visible("") {
		return runCredentials{}
	}
	for _, tier := range tiers {
		switch tier {
		case store.CredentialTierBYOK, store.CredentialTierOAuthForfait:
		case store.CredentialTierOrg:
			orgID := s.teamOrgID(ctx, tenantID)
			if orgID == "" || !s.credentialDescriptorsFor(ctx, id, secrets.OrgTierTenantID(orgID)).visible("") {
				return runCredentials{}
			}
		default:
			return runCredentials{}
		}
	}
	shown := make(map[string]bool, len(fingerprints))
	for _, fp := range fingerprints {
		shown[fp] = true
	}
	return runCredentials{shown: shown}
}

// runCredentialsOfRun is runCredentialsFor over a stored run, read through
// load only when the caller is not shown everything anyway. A run that could
// not be read shows nothing below super-admin, and the failure is logged.
func (s *Server) runCredentialsOfRun(ctx context.Context, id auth.Identity, runID string, load func() (*store.Run, error)) runCredentials {
	if s.credentialDescriptorsFor(ctx, id, secrets.PlatformTenantID).visible("") {
		return runCredentials{all: true}
	}
	run, err := load()
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("server: run %s: read the run to judge its credential identities: %v — none shown", runID, err)
		}
		return runCredentials{}
	}
	return s.runCredentialsFor(ctx, id, run.TenantID, run.CredFingerprints, run.CredentialTiers)
}

// runEventsView is a run's events as the request's caller reads them
// (runCredentials over the run load reads).
func (s *Server) runEventsView(r *http.Request, runID string, load func() (*store.Run, error), events []*store.Event) []*store.Event {
	id, _ := auth.FromContext(r.Context())
	return s.runCredentialsOfRun(r.Context(), id, runID, load).events(events)
}

// withoutCredentialFingerprints is the view of events that shows no
// credential identity at all (runCredentials' zero value).
func withoutCredentialFingerprints(events []*store.Event) []*store.Event {
	return runCredentials{}.events(events)
}

// events returns events as v lets its caller read them: every
// credroute.EventKeyFingerprint key v does not show removed, at the top level
// and in nested objects (a delegate event's folded_spend slices carry one per
// slice), and, below all, every fingerprinted ambient session label reduced
// to its family (store.WithoutAmbientSourceFingerprints) wherever a string
// carries one — the delegate events' `fingerprint`, a node output's
// `_session_fingerprint`. The subject of a capacity park's
// run_retry_scheduled (the key whose place was lost, written by runners
// that predate credroute.EventKeyFingerprint there) is judged like a
// credential fingerprint, and every string goes through v.text. An event
// that changes nothing is returned as is; one that does is copied, never
// edited: the same pointers fan out to every subscriber of the run.
func (v runCredentials) events(events []*store.Event) []*store.Event {
	if v.all {
		return events
	}
	var out []*store.Event
	for i, evt := range events {
		data, changed := v.redact(evt.Data)
		if subject, ok := evt.Data["subject"].(string); ok && evt.Type == store.EventRunRetryScheduled &&
			evt.Data["reason"] == store.RetryReasonCredSlot && !v.showsFingerprint(subject) {
			if !changed {
				data = maps.Clone(evt.Data)
			}
			delete(data.(map[string]any), "subject")
			changed = true
		}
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

// text returns s as v lets its caller read it, and whether it changed: the
// key named by a lost-capacity-place sentence (a run's Error, written by
// runners that named it there) unnamed unless v shows that fingerprint, and
// every fingerprinted ambient session label reduced to its family. Callers
// take v.all out first: it changes nothing.
func (v runCredentials) text(s string) (string, bool) {
	out, parked := store.WithoutParkedCapacityFingerprints(s, v.showsFingerprint)
	out, ambient := store.WithoutAmbientSourceFingerprints(out)
	return out, parked || ambient
}

// redact walks a JSON-shaped value (the shape every store decodes event
// payloads to, and the live payloads are built in) and returns a copy without
// the credential identities v does not show, or val itself and false when it
// holds none. A value of another type (a struct a live payload carries) is
// judged through its JSON form.
func (v runCredentials) redact(val any) (any, bool) {
	switch t := val.(type) {
	case nil, bool, float64, int, int64, json.Number:
		return val, false
	case string:
		return v.text(t)
	case map[string]any:
		var out map[string]any
		for k, item := range t {
			drop := false
			nv, changed := item, false
			if k == credroute.EventKeyFingerprint {
				fp, _ := item.(string)
				drop = !v.showsFingerprint(fp)
			} else {
				nv, changed = v.redact(item)
			}
			if !drop && !changed {
				continue
			}
			if out == nil {
				out = maps.Clone(t)
			}
			if drop {
				delete(out, k)
				continue
			}
			out[k] = nv
		}
		if out == nil {
			return val, false
		}
		return out, true
	case []any:
		var out []any
		for i, item := range t {
			nv, changed := v.redact(item)
			if !changed {
				continue
			}
			if out == nil {
				out = slices.Clone(t)
			}
			out[i] = nv
		}
		if out == nil {
			return val, false
		}
		return out, true
	case []map[string]any:
		var out []map[string]any
		for i, item := range t {
			nv, changed := v.redact(item)
			if !changed {
				continue
			}
			if out == nil {
				out = slices.Clone(t)
			}
			out[i] = nv.(map[string]any)
		}
		if out == nil {
			return val, false
		}
		return out, true
	default:
		raw, err := json.Marshal(val)
		if err != nil {
			// Not JSON-encodable: no reader receives it either.
			return val, false
		}
		var generic any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&generic); err != nil {
			return val, false
		}
		if nv, changed := v.redact(generic); changed {
			return nv, true
		}
		return val, false
	}
}

// snapshot returns snap as v lets its caller read it: the run's stamp
// dropped unless v shows it, every string through v.text wherever the
// snapshot carries one — the header's error and nodes_served, the
// diagnostic's message, the executions' errors, the checkpoint's outputs and
// session fields.
// The snapshot is the request's own; the stored run is untouched. The answer
// is snap itself, or the JSON of the redacted snapshot.
func (v runCredentials) snapshot(snap *runview.RunSnapshot) (any, error) {
	if v.all {
		return snap, nil
	}
	if v.shown == nil {
		snap.Run.CredFingerprints = nil
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return nil, fmt.Errorf("encode the run snapshot to redact its session labels: %w", err)
	}
	if !store.ContainsAmbientSourceFingerprint(raw) && !store.ContainsParkedCapacityFingerprint(raw) {
		return snap, nil
	}
	var generic any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		return nil, fmt.Errorf("decode the run snapshot to redact its session labels: %w", err)
	}
	redacted, _ := v.redact(generic)
	return redacted, nil
}

// diagnostic returns d as v lets its caller read it: its message (the run's
// Error, or the latest failure event's "error") and every string of its
// evidence details through v.text, the snapshot's rule for the same
// projection (RunSnapshot.Diagnostic). d is the request's own projection
// (runview.BuildDiagnostic builds one per call): it is edited in place.
func (v runCredentials) diagnostic(d *runview.DiagnosticProjection) *runview.DiagnosticProjection {
	if v.all || d == nil {
		return d
	}
	d.Message, _ = v.text(d.Message)
	for i := range d.Evidence {
		for k, val := range d.Evidence[i].Details {
			d.Evidence[i].Details[k], _ = v.text(val)
		}
	}
	return d
}

// runDiagnosticView is d as the request's caller reads it (runCredentials
// over the run load reads).
func (s *Server) runDiagnosticView(r *http.Request, runID string, load func() (*store.Run, error), d *runview.DiagnosticProjection) *runview.DiagnosticProjection {
	id, _ := auth.FromContext(r.Context())
	return s.runCredentialsOfRun(r.Context(), id, runID, load).diagnostic(d)
}

// runSnapshotView is snap as the request's caller reads it (runCredentials
// over the snapshot's own run header).
func (s *Server) runSnapshotView(r *http.Request, snap *runview.RunSnapshot) (any, error) {
	id, _ := auth.FromContext(r.Context())
	return s.runCredentialsFor(r.Context(), id, snap.Run.TenantID, snap.Run.CredFingerprints, snap.Run.CredentialTiers).snapshot(snap)
}
