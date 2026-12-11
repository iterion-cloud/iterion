package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

type forgeDeliveryVerdict struct {
	OK     bool   `json:"ok"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// This read-only capability check authenticates the same scoped run grant as
// forge publishing. It never mints a broader token or tries a write operation.
func (s *Server) handleForgeDeliveryPreflight(w http.ResponseWriter, r *http.Request) {
	if s.forgePublishTokens == nil || s.forgeConnections == nil {
		httpError(w, http.StatusNotFound, "forge delivery preflight is unavailable")
		return
	}
	grantToken := r.Header.Get("X-Iterion-Run")
	grant, ok, err := s.pullRequestGrant(grantToken)
	if err != nil {
		s.refuseUnboundGrant(w, r, "delivery preflight", err)
		return
	}
	if !ok {
		httpError(w, http.StatusUnauthorized, "unknown or expired run token")
		return
	}
	var req struct {
		// RunID names the run presenting the grant; empty means the
		// grant's one run (grantRunFor).
		RunID string `json:"run_id"`
		PRURL string `json:"pr_url"`
		// CredentialSHA256 names the connection's managed credential by its
		// digest. Absent, the question is about the RUN's own credential:
		// the per-run token the server sealed for the run the request names,
		// the one its git gateway pushes with — the run holds no token to
		// digest.
		CredentialSHA256 string `json:"credential_sha256"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid preflight request")
		return
	}
	runCredential := strings.TrimSpace(req.CredentialSHA256) == ""
	if !runCredential {
		digest, err := hex.DecodeString(req.CredentialSHA256)
		if err != nil || len(digest) != 32 {
			httpError(w, http.StatusBadRequest, "credential_sha256 must be a full SHA256 digest")
			return
		}
	}
	host, repo, number, err := forge.ParsePullURL(req.PRURL)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid pr_url")
		return
	}
	if !strings.EqualFold(repo, grant.Repo) {
		httpError(w, http.StatusForbidden, "run token is scoped to another repository")
		return
	}
	// The run presenting the grant: bound to it, trusted, of its tenant,
	// still running — and the pull request the grant's own. A refusal is a
	// status, never a verdict: it says nothing about the credential.
	call, ok := s.authorizePullRequestCall(w, r, grantToken, req.RunID, repo, number, "delivery preflight")
	if !ok {
		return
	}
	ctx := store.WithTenant(r.Context(), grant.TeamID)
	conn, err := s.forgeConnections.Get(ctx, grant.TeamID, grant.ConnectionID)
	if err != nil {
		httpError(w, http.StatusNotFound, "connection not found")
		return
	}
	if !connectionOnHost(conn.BaseURL(), host) {
		httpError(w, http.StatusForbidden, "pr_url host is outside the run grant")
		return
	}
	// A verdict is an answer ABOUT A CREDENTIAL, and it is the only shape a
	// caller may publish as a blocking check on a pull request. This
	// service's own store, sealer, configuration or connection record failing
	// establishes nothing about anybody's token, so those paths leave with a
	// status and never with a verdict: a caller reads a non-200 as "the
	// preflight did not answer" and ends on a relaunch instead of on
	// somebody's permission. Exactly ONE site below refuses — the permission
	// map the provider recorded when it minted the very token this run
	// mounted — and every other term of every record leaves with a status;
	// TestForgeDeliveryPreflightRefusesOnlyFromTheProvidersAnswer pins that
	// count and sweeps every field of the records read here against a granting
	// provider map — each field moved to every value its own type declares, to
	// every string value this file spells, and to the absent and the
	// unexpected: a second refusal site here is a statement about somebody's
	// credential that nobody answered, published as a blocking check on a
	// third party's pull request.
	deny := func(reason string) {
		writeJSON(w, forgeDeliveryVerdict{Code: "FORGE_PERMISSION_DENIED", Reason: reason})
	}
	// The run's own credential on any other connection is the connection's
	// stored value, which no App installation restriction binds: the
	// restriction this endpoint proves does not apply, and a push the forge
	// refuses for another reason reports its own refusal.
	if runCredential && (conn.Provider != forge.ProviderGitHub || conn.Kind != forge.KindGitHubApp) {
		writeJSON(w, forgeDeliveryVerdict{OK: true, Reason: "the run's credential is not a GitHub App installation token, so the App workflows restriction does not apply; the push reports its own refusal"})
		return
	}
	if s.genericSecrets == nil || s.sealer == nil {
		httpError(w, http.StatusServiceUnavailable, "the managed credential store is unavailable, so no delivery permission can be read")
		return
	}
	// The connection RECORD is this service's bookkeeping too. Which kind of
	// credential a connection holds says what this endpoint can read, not what
	// a forge granted; and the record reading active says only that the last
	// refresh of the connection's own admin credential worked — one 401 there
	// flips it to StatusNeedsReauth (forge.RefreshWorker.markRevoked) or, on a
	// permission mismatch, to StatusDegraded (markDegraded), while the
	// installation token the run mounted stays live, with its mint proof, for
	// the rest of its hour. The run's own credential is its per-run token,
	// which the connection record does not describe: it is read from the
	// run's record, and its mint proof alone answers.
	// rec is the credential the question is about: the run's own per-run
	// token, or the connection's managed one the digest names.
	var rec secrets.GenericSecret
	if runCredential {
		var status int
		var reason string
		rec, status, reason = s.runDeliveryCredential(ctx, grant, call.run)
		if status != 0 {
			httpError(w, status, "%s", reason)
			return
		}
	} else {
		if conn.Provider != forge.ProviderGitHub || conn.Kind != forge.KindGitHubApp {
			httpError(w, http.StatusConflict, "this connection's runtime credential is not a managed GitHub App token, so its delivery permission cannot be read here")
			return
		}
		if conn.Status != forge.StatusActive || conn.ManagedSecretID == "" {
			httpError(w, http.StatusServiceUnavailable, "this connection holds no active managed credential, so its delivery permission is unknown")
			return
		}
		managed, err := s.genericSecrets.Get(ctx, conn.ManagedSecretID)
		if err != nil {
			httpError(w, http.StatusServiceUnavailable, "the managed runtime credential could not be read")
			return
		}
		if managed.TenantID != grant.TeamID {
			httpError(w, http.StatusForbidden, "the managed runtime credential is outside the run grant")
			return
		}
		rec = managed
	}
	token, err := secrets.UseGenericSecret(ctx, s.credentialUses(), s.sealer, rec)
	if err != nil {
		httpError(w, http.StatusServiceUnavailable, "the runtime credential could not be opened")
		return
	}
	defer clear(token)
	proof := rec.ForgeTokenProof
	if !runCredential {
		// A verdict needs a live mint proof OF THE TOKEN THIS RUN MOUNTED, and
		// holding one is this service's own bookkeeping rather than a fact about
		// anybody's grant: iterion rewrites the managed credential's plaintext in
		// place at every point of use (forge.Orchestrator.EnsureManagedSecret ->
		// narrowGitHubAppSecret, best-effort and with no freshness guard) and five
		// minutes before the installation token's hour runs out
		// (forge.RefreshWorker), while a run re-reads its mounted file every
		// runner.fileSecretRefreshInterval -- so a run legitimately holds the
		// previous live token of its own App for minutes at a time. Of the four
		// terms of secrets.TokenPermissionProof.Allows only the permission map the
		// provider answered at mint time is a fact about the grant; the other
		// three leave with a status, so the caller relaunches instead of
		// publishing a hold about a credential nothing was established about.
		if secrets.TokenSHA256(string(token)) != strings.ToLower(req.CredentialSHA256) {
			httpError(w, http.StatusConflict, "the token mounted in this run is not the credential currently stored for this connection, so its delivery permission is unknown")
			return
		}
	}
	now := time.Now()
	if proof == nil || proof.SHA256 != secrets.TokenSHA256(string(token)) || !now.Before(proof.ExpiresAt) {
		httpError(w, http.StatusServiceUnavailable, "no live mint proof for the credential this connection stores, so its delivery permission is unknown")
		return
	}
	for _, permission := range []string{"workflows", "contents"} {
		if !proof.Allows(string(token), permission, now) {
			deny(permission + ":write is missing or unverified on the runtime token; an operator must approve the App's delivery permissions, refresh its token and relaunch")
			return
		}
	}
	writeJSON(w, forgeDeliveryVerdict{OK: true, Reason: "runtime token has confirmed workflows:write and contents:write"})
}

// runDeliveryCredential returns the per-run token record of run — the
// credential its git gateway pushes with — or the status and reason to
// leave with. Every miss is a status: nothing is established about the
// credential, so no verdict is answered. The newest record of the run is its
// live one (a resume mints again and retires the earlier ones).
func (s *Server) runDeliveryCredential(ctx context.Context, grant ForgePublishGrant, run *store.Run) (secrets.GenericSecret, int, string) {
	if run == nil || strings.TrimSpace(run.ID) == "" {
		return secrets.GenericSecret{}, http.StatusServiceUnavailable, "the run presenting the grant is unknown, so its own credential cannot be read"
	}
	lister, ok := s.genericSecrets.(secrets.RunCloneTokenLister)
	if !ok {
		return secrets.GenericSecret{}, http.StatusServiceUnavailable, "the credential store cannot list per-run tokens, so the run's own credential cannot be read"
	}
	recs, err := lister.ListRunCloneTokens(ctx, run.ID)
	if err != nil {
		return secrets.GenericSecret{}, http.StatusServiceUnavailable, "the run's per-run token could not be listed"
	}
	newest, found := newestRunCloneTokens(recs)[run.ID]
	if !found {
		return secrets.GenericSecret{}, http.StatusServiceUnavailable, "no per-run token is recorded for run " + run.ID + ", so its delivery permission is unknown"
	}
	for _, rec := range recs {
		if rec.ID != newest {
			continue
		}
		if rec.TenantID != grant.TeamID || rec.RunClone == nil || rec.RunClone.ConnectionID != grant.ConnectionID {
			return secrets.GenericSecret{}, http.StatusForbidden, "the run's per-run token is outside the run grant"
		}
		return rec, 0, ""
	}
	return secrets.GenericSecret{}, http.StatusServiceUnavailable, "no per-run token is recorded for run " + run.ID + ", so its delivery permission is unknown"
}
