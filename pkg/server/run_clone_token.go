package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/eventbus"
	"github.com/iterion-cloud/iterion/pkg/forge"
	forgegithub "github.com/iterion-cloud/iterion/pkg/forge/github"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// Per-run forge tokens (step 10, slice S4).
//
// A repo-targeted run whose clone credential is a GitHub App connection's
// managed secret clones and pushes with its OWN installation token: minted at
// publication for the run's one repository, with the permissions its sealed
// push allowance needs and nothing else, stored in a per-run generic-secret
// record (secrets.RunCloneScopeTeam) the runner re-reads at claim and every
// few minutes (CloneCredential.Ref). The forge-credential sweep re-mints it
// before expiry while the run can still use it, and revokes it once the run
// cannot; the run-terminal event revokes it at once.

const (
	// runCloneTokenRefreshLead is how long before its expiry a live run's
	// token is re-minted. GitHub mints for an hour and the sweep ticks every
	// forgeRefreshTick (10 min), so a token is replaced between 40 and 50
	// minutes into its life, and the runner — which re-reads the record every
	// 5 minutes — always holds a valid one.
	runCloneTokenRefreshLead = 20 * time.Minute
	// runCloneTokenPostRunGrace is how long a run's token outlives the run's
	// last live status. The engine writes the run's final status, then the
	// runner banks the run's work to the forge with this token (an outcome's
	// storage branch, a pause's attempt ref, a warm hold's park), bounded by
	// its live bank budget — twice the default 15-minute git operation
	// bound.
	runCloneTokenPostRunGrace = 30 * time.Minute
	// runCloneTokenOrphanGrace is how long a record is kept for a run the
	// store does not show live yet: the publication mints before the run
	// record exists (and a resume before it flips the run back to queued),
	// and a launch that fails after the mint leaves a record no run claims.
	runCloneTokenOrphanGrace = 15 * time.Minute
	// runCloneTokenRevokeName is the eventbus subscriber name (the NATS queue
	// group), so one replica revokes each finished run's token.
	runCloneTokenRevokeName = "run-clone-token-revoke"
)

// errRunCloneTokenUnavailable is the typed refusal of a launch whose per-run
// token cannot be minted or recorded: the run never falls back to the
// connection-wide token.
var errRunCloneTokenUnavailable = errors.New("per-run forge token unavailable")

// runClonePermissions is the exact permission set of a per-run installation
// token: reading the repository, and writing its contents only when the run
// writes there — its allowance lets it push, or its runner banks host-side
// (repositoryWrite: the served manifest declares repository write, or the
// served workflow declares `worktree: auto`). The token
// stays host-side; the git gateway bounds the agent's pushes by the
// allowance. Nothing else — the run's API reads and writes go through the
// server's capabilities.
func runClonePermissions(gp *secrets.GitPushAllowance, repositoryWrite bool) (map[string]string, error) {
	mode := secrets.GitPushNone
	if gp != nil && gp.Mode != "" {
		mode = gp.Mode
	}
	read := map[string]string{"contents": "read", "metadata": "read"}
	write := map[string]string{"contents": "write", "metadata": "read"}
	switch mode {
	case secrets.GitPushNone:
		if repositoryWrite {
			return write, nil
		}
		return read, nil
	case secrets.GitPushBranches, secrets.GitPushPRHead, secrets.GitPushStateRef:
		return write, nil
	}
	return nil, fmt.Errorf("%w: push allowance mode %q maps to no token permission set", secrets.ErrGitPushMalformed, mode)
}

// runCloneRepository is the repository a per-run token is minted for: the
// short name the mint takes, from the run's clone URL on the connection's
// forge. The URL's owner must be the installation's account when the
// connection knows it — a token is minted inside one installation, and a
// clone URL naming another account would be a token for a namesake.
func runCloneRepository(conn forge.Connection, repoURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil {
		return "", fmt.Errorf("repository URL %q does not parse: %w", repoURL, err)
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("repository URL %q does not name one owner/repository on GitHub", repoURL)
	}
	if account := strings.TrimSpace(conn.InstallationAccount); account != "" && !strings.EqualFold(account, parts[0]) {
		return "", fmt.Errorf("repository %s/%s is not in the installation of connection %s, which belongs to %s", parts[0], parts[1], conn.ID, account)
	}
	return parts[1], nil
}

// RunCloneTokenMinter is the publisher's per-run clone token minter
// (cloudpublisher.SetRunCloneTokenMinter).
func (s *Server) RunCloneTokenMinter() cloudpublisher.RunCloneTokenMinter {
	return s.mintRunCloneToken
}

// runCloneTokenStore is the generic-secret store as the per-run token needs
// it: listable across tenants, with the sealer that seals the records. An
// absent capability refuses, never degrades to the connection-wide token.
func (s *Server) runCloneTokenStore() (secrets.RunCloneTokenLister, error) {
	if s.genericSecrets == nil || s.sealer == nil {
		return nil, fmt.Errorf("%w: this server has no generic-secret store or sealer to hold per-run tokens", errRunCloneTokenUnavailable)
	}
	if !s.forgeTokenRefreshStarts() {
		return nil, fmt.Errorf("%w: this server runs no forge credential sweep, so no per-run token would be refreshed or revoked", errRunCloneTokenUnavailable)
	}
	lister, ok := s.genericSecrets.(secrets.RunCloneTokenLister)
	if !ok {
		return nil, fmt.Errorf("%w: the generic-secret store (%T) cannot list per-run tokens, so none could be refreshed or revoked", errRunCloneTokenUnavailable, s.genericSecrets)
	}
	return lister, nil
}

// mintRunCloneToken mints req's run its own installation token when its clone
// credential is a GitHub App connection's managed secret, records it, and
// retires the run's earlier records (a resume mints again). Any other
// provenance mints nothing and keeps the stored value.
func (s *Server) mintRunCloneToken(ctx context.Context, req cloudpublisher.RunCloneTokenRequest) (cloudpublisher.RunCloneTokenGrant, bool, error) {
	if strings.TrimSpace(req.RunID) == "" {
		return cloudpublisher.RunCloneTokenGrant{}, false, fmt.Errorf("%w: no run id to mint for", errRunCloneTokenUnavailable)
	}
	conn, managed, err := s.forgeSecretOwner(ctx, req.TenantID, req.SecretID)
	if err != nil {
		return cloudpublisher.RunCloneTokenGrant{}, false, err
	}
	if !managed || conn.Kind != forge.KindGitHubApp {
		return cloudpublisher.RunCloneTokenGrant{}, false, nil
	}
	lister, err := s.runCloneTokenStore()
	if err != nil {
		return cloudpublisher.RunCloneTokenGrant{}, false, err
	}
	perms, err := runClonePermissions(req.GitPush, req.RepositoryWrite)
	if err != nil {
		return cloudpublisher.RunCloneTokenGrant{}, false, err
	}
	repo, err := runCloneRepository(conn, req.RepoURL)
	if err != nil {
		return cloudpublisher.RunCloneTokenGrant{}, false, fmt.Errorf("%w: %v", errRunCloneTokenUnavailable, err)
	}
	tok, err := s.mintRunCloneInstallationToken(ctx, conn, repo, perms)
	if err != nil {
		return cloudpublisher.RunCloneTokenGrant{}, false, err
	}
	now := time.Now().UTC()
	rec := secrets.GenericSecret{
		ID:          secrets.NewGenericSecretID(),
		TenantID:    req.TenantID,
		ScopeTeamID: secrets.RunCloneScopeTeam,
		Name:        secrets.RunCloneTokenSecretName,
		CreatedBy:   "iterion:run:" + req.RunID,
		CreatedAt:   now,
		// The egress lock the connection's managed secret carries.
		AllowedHosts: runCloneTokenHosts(conn),
		RunClone: &secrets.RunCloneToken{
			RunID:        req.RunID,
			ConnectionID: conn.ID,
			ForgeBaseURL: conn.BaseURL(),
			Repository:   repo,
			Permissions:  maps.Clone(perms),
			MintedAt:     now,
			ExpiresAt:    tok.ExpiresAt,
			RefreshedAt:  now,
		},
	}
	if err := secrets.SealInto(s.sealer, &rec, tok.AccessToken); err != nil {
		return cloudpublisher.RunCloneTokenGrant{}, false, s.revokeUnrecordedRunCloneToken(ctx, conn, tok.AccessToken, fmt.Errorf("%w: seal the per-run token of run %s: %v", errRunCloneTokenUnavailable, req.RunID, err))
	}
	rec.ForgeTokenProof = tok.TokenProof
	if err := s.genericSecrets.Create(store.WithTenant(ctx, req.TenantID), rec); err != nil {
		return cloudpublisher.RunCloneTokenGrant{}, false, s.revokeUnrecordedRunCloneToken(ctx, conn, tok.AccessToken, fmt.Errorf("%w: record the per-run token of run %s: %v", errRunCloneTokenUnavailable, req.RunID, err))
	}
	// The run's earlier records (a resume mints again) are retired now; one
	// this cannot retire is retired by the next sweep (superseded records).
	if err := s.retireSupersededRunCloneTokens(ctx, lister, req.RunID); err != nil {
		s.warnf("run clone token: run %s: retiring the tokens its earlier attempts held failed — the next forge credential sweep retries: %v", req.RunID, err)
	}
	return cloudpublisher.RunCloneTokenGrant{Token: tok.AccessToken, ExpiresAt: tok.ExpiresAt, Ref: rec.ID}, true, nil
}

// runCloneTokenHosts is a per-run token's egress lock: its connection's
// forge host.
func runCloneTokenHosts(conn forge.Connection) []string {
	if h := conn.Host(); h != "" {
		return []string{h}
	}
	return nil
}

// mintRunCloneInstallationToken mints one installation token for repo with
// exactly perms, and refuses a token GitHub answered with any permission
// beyond them.
func (s *Server) mintRunCloneInstallationToken(ctx context.Context, conn forge.Connection, repo string, perms map[string]string) (forge.RefreshedToken, error) {
	cfg, _, err := s.githubAppConfigForConnection(ctx, conn)
	if err != nil {
		return forge.RefreshedToken{}, fmt.Errorf("%w: connection %s: %v", errRunCloneTokenUnavailable, conn.ID, err)
	}
	out, err := forgegithub.MintInstallationTokenWithPermissions(ctx, s.forgeConnectionEgressClient(conn),
		forgegithub.APIBaseFor(conn.BaseURL()), cfg, conn.InstallationID, time.Now().UTC(),
		&forgegithub.InstallationTokenOptions{Repositories: []string{repo}, Permissions: maps.Clone(perms)})
	if err != nil {
		return forge.RefreshedToken{}, fmt.Errorf("%w: mint an installation token for %s on connection %s: %w", errRunCloneTokenUnavailable, repo, conn.ID, err)
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return forge.RefreshedToken{}, fmt.Errorf("%w: the installation token minted for %s on connection %s came back empty", errRunCloneTokenUnavailable, repo, conn.ID)
	}
	if out.TokenProof != nil {
		for name, level := range out.TokenProof.Permissions {
			if perms[name] != level {
				return forge.RefreshedToken{}, s.revokeUnrecordedRunCloneToken(ctx, conn, out.AccessToken,
					fmt.Errorf("%w: GitHub minted the token for %s with %s=%s, beyond the requested %v", errRunCloneTokenUnavailable, repo, name, level, perms))
			}
		}
	}
	return out, nil
}

// revokeUnrecordedRunCloneToken revokes a minted token nothing will record,
// and returns cause with the revocation's failure joined: a token only the
// forge knows about lives out its hour, and the error says so.
func (s *Server) revokeUnrecordedRunCloneToken(ctx context.Context, conn forge.Connection, token string, cause error) error {
	if err := s.revokeRunCloneValue(ctx, conn.TenantID, conn.BaseURL(), token); err != nil {
		return fmt.Errorf("%w (and revoking the minted token failed, it lives until its expiry: %v)", cause, err)
	}
	return cause
}

// revokeRunCloneValue revokes one installation token at the forge it was
// minted on, through that forge's egress binding.
func (s *Server) revokeRunCloneValue(ctx context.Context, tenantID, forgeBaseURL, token string) error {
	conn := forge.Connection{TenantID: tenantID, Provider: forge.ProviderGitHub, Kind: forge.KindGitHubApp, ForgeBaseURL: forgeBaseURL}
	cred := forgeCredentialForConnection(conn, token, s.outboundStrict())
	return forgegithub.RevokeInstallationToken(ctx, s.forgeEgressClient(cred), forgegithub.APIBaseFor(conn.BaseURL()), cred.token)
}

// runCloneVerdict is what the sweep does with one record.
type runCloneVerdict int

const (
	runCloneKeep runCloneVerdict = iota
	runCloneRefresh
	runCloneRetire
)

// runCloneTokenLive reports whether run may still use its clone token at now:
// queued or running; held warm at a human gate; or failed with its message
// still in the queue (a runner picks it back up on the same bundle). Every
// other status reaches a new token through a resume, which mints again.
func runCloneTokenLive(run *store.Run, now time.Time) bool {
	switch run.Status {
	case store.RunStatusQueued, store.RunStatusRunning:
		return true
	case store.RunStatusPausedWaitingHuman:
		return run.WarmHoldLive(now)
	case store.RunStatusFailedResumable:
		return run.ContinuationState == store.ContinuationRedeliveryPending
	}
	return false
}

// runCloneLeftLiveAt is when run last stopped being live: its last write, or
// the end of its warm hold when that came later.
func runCloneLeftLiveAt(run *store.Run) time.Time {
	at := run.UpdatedAt
	if run.WarmHold != nil && run.WarmHold.Until.After(at) {
		at = run.WarmHold.Until
	}
	return at
}

// judgeRunCloneToken decides one record's fate at now. run is nil when the
// store has no such run. A record minted after the run left its live
// statuses is a resume's, kept until the orphan grace has passed.
func judgeRunCloneToken(run *store.Run, meta *secrets.RunCloneToken, now time.Time, grace time.Duration) runCloneVerdict {
	age := now.Sub(meta.MintedAt)
	if run == nil {
		if age > runCloneTokenOrphanGrace {
			return runCloneRetire
		}
		return runCloneKeep
	}
	if runCloneTokenLive(run, now) {
		if meta.ExpiresAt.Sub(now) < runCloneTokenRefreshLead {
			return runCloneRefresh
		}
		return runCloneKeep
	}
	left := runCloneLeftLiveAt(run)
	if meta.MintedAt.After(left) {
		if age > runCloneTokenOrphanGrace {
			return runCloneRetire
		}
		return runCloneKeep
	}
	if now.Sub(left) > grace {
		return runCloneRetire
	}
	return runCloneKeep
}

// runClonePostRunGrace is runCloneTokenPostRunGrace, unless a test shortened
// it.
func (s *Server) runClonePostRunGrace() time.Duration {
	if s != nil && s.runCloneGrace > 0 {
		return s.runCloneGrace
	}
	return runCloneTokenPostRunGrace
}

// loadRunForCloneToken reads the run a record serves through the door
// (store.ObserveRun); nil, nil when the store has none, or only its deletion
// marker.
func (s *Server) loadRunForCloneToken(ctx context.Context, runID string) (*store.Run, error) {
	if s.cfg.Store == nil {
		return nil, fmt.Errorf("no run store to judge run %s's clone token by", runID)
	}
	_, run, err := store.ObserveRun(store.WithoutRunDataBinding(store.WithoutTenantFilter(ctx)), s.cfg.Store, runID)
	if errors.Is(err, store.ErrRunNotFound) || errors.Is(err, store.ErrRunDeleted) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load run %s: %w", runID, err)
	}
	return run, nil
}

// sweepRunCloneTokens is one pass over every per-run token record: a live
// run's token is re-minted before it expires, a record its run can no longer
// use — or that a newer record of the same run superseded — is revoked and
// deleted. Returns how many it renewed or retired; every failure is
// collected, and its record is met again by the next pass.
func (s *Server) sweepRunCloneTokens(ctx context.Context, now time.Time) (int, error) {
	lister, err := s.runCloneTokenStore()
	if err != nil {
		return 0, err
	}
	recs, err := lister.ListRunCloneTokens(ctx, "")
	if err != nil {
		return 0, err
	}
	newest := newestRunCloneTokens(recs)
	done := 0
	var errs []error
	for _, rec := range recs {
		meta := rec.RunClone
		if newest[meta.RunID] != rec.ID {
			if err := s.retireRunCloneToken(ctx, rec, now); err != nil {
				errs = append(errs, err)
				continue
			}
			done++
			continue
		}
		run, err := s.loadRunForCloneToken(ctx, meta.RunID)
		if err != nil {
			errs = append(errs, fmt.Errorf("run clone token %s: %w", rec.ID, err))
			continue
		}
		switch judgeRunCloneToken(run, meta, now, s.runClonePostRunGrace()) {
		case runCloneRefresh:
			err = s.refreshRunCloneToken(ctx, rec, now)
		case runCloneRetire:
			err = s.retireRunCloneToken(ctx, rec, now)
		default:
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		done++
	}
	return done, errors.Join(errs...)
}

// newestRunCloneTokens names, per run, the record its latest mint wrote: the
// latest MintedAt, the id breaking a tie, so two passes over the same set
// agree whatever order the store listed it in.
func newestRunCloneTokens(recs []secrets.GenericSecret) map[string]string {
	out := map[string]string{}
	at := map[string]secrets.GenericSecret{}
	for _, rec := range recs {
		meta := rec.RunClone
		if meta == nil {
			continue
		}
		cur, seen := at[meta.RunID]
		if !seen || meta.MintedAt.After(cur.RunClone.MintedAt) ||
			(meta.MintedAt.Equal(cur.RunClone.MintedAt) && rec.ID > cur.ID) {
			at[meta.RunID] = rec
			out[meta.RunID] = rec.ID
		}
	}
	return out
}

// retireSupersededRunCloneTokens revokes and deletes every record of runID
// but its newest.
func (s *Server) retireSupersededRunCloneTokens(ctx context.Context, lister secrets.RunCloneTokenLister, runID string) error {
	recs, err := lister.ListRunCloneTokens(ctx, runID)
	if err != nil {
		return err
	}
	newest := newestRunCloneTokens(recs)
	var errs []error
	now := time.Now().UTC()
	for _, rec := range recs {
		if rec.ID == newest[runID] {
			continue
		}
		if err := s.retireRunCloneToken(ctx, rec, now); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// refreshRunCloneToken re-mints a live run's token with the record's own
// repository and permissions, and rewrites the record. The replaced token is
// kept sealed beside it, valid until its own expiry — the runner re-reads the
// record every few minutes — and revoked with the current one when the run
// ends.
func (s *Server) refreshRunCloneToken(ctx context.Context, rec secrets.GenericSecret, now time.Time) error {
	meta := *rec.RunClone
	tctx := store.WithTenant(ctx, rec.TenantID)
	conn, err := s.forgeConnections.Get(tctx, rec.TenantID, meta.ConnectionID)
	if err != nil {
		return fmt.Errorf("run clone token %s (run %s): load connection %s to re-mint: %w — the run's token dies at %s", rec.ID, meta.RunID, meta.ConnectionID, err, meta.ExpiresAt.Format(time.RFC3339))
	}
	tok, err := s.mintRunCloneInstallationToken(ctx, conn, meta.Repository, meta.Permissions)
	if err != nil {
		return fmt.Errorf("run clone token %s (run %s): %w", rec.ID, meta.RunID, err)
	}
	// The replaced token's sealed blob moves aside as it is: same record,
	// same seal, never opened here.
	prev := slices.Clone(rec.SealedSecret)
	if err := secrets.SealInto(s.sealer, &rec, tok.AccessToken); err != nil {
		return s.revokeUnrecordedRunCloneToken(ctx, conn, tok.AccessToken, fmt.Errorf("run clone token %s (run %s): seal the re-minted token: %w", rec.ID, meta.RunID, err))
	}
	rec.ForgeTokenProof = tok.TokenProof
	meta.PreviousSealed = prev
	meta.PreviousExpiresAt = meta.ExpiresAt
	meta.ExpiresAt = tok.ExpiresAt
	meta.RefreshedAt = now
	rec.RunClone = &meta
	if err := s.genericSecrets.Update(tctx, rec); err != nil {
		return s.revokeUnrecordedRunCloneToken(ctx, conn, tok.AccessToken, fmt.Errorf("run clone token %s (run %s): record the re-minted token: %w", rec.ID, meta.RunID, err))
	}
	return nil
}

// retireRunCloneToken revokes a record's current token, and the one it
// replaced while that is still valid, then deletes the record. Idempotent: a
// token already revoked or expired revokes as done. A revocation that fails
// keeps the record, so the next pass revokes again.
func (s *Server) retireRunCloneToken(ctx context.Context, rec secrets.GenericSecret, now time.Time) error {
	meta := rec.RunClone
	if meta == nil {
		return fmt.Errorf("run clone token %s carries no run clone metadata", rec.ID)
	}
	// The current token, then the one the last refresh replaced: each while
	// it is still valid, both sealed under the record's id.
	for _, held := range []struct {
		what   string
		sealed []byte
		exp    time.Time
	}{
		{"token", rec.SealedSecret, meta.ExpiresAt},
		{"replaced token", meta.PreviousSealed, meta.PreviousExpiresAt},
	} {
		if len(held.sealed) == 0 || !held.exp.After(now) {
			continue
		}
		sealed := rec
		sealed.SealedSecret = held.sealed
		tok, err := secrets.UseGenericSecret(ctx, s.credentialUses(), s.sealer, sealed)
		if err != nil {
			return fmt.Errorf("run clone token %s (run %s): open the %s to revoke it: %w", rec.ID, meta.RunID, held.what, err)
		}
		if err := s.revokeRunCloneValue(ctx, rec.TenantID, meta.ForgeBaseURL, string(tok)); err != nil {
			return fmt.Errorf("run clone token %s (run %s): revoke the %s: %w — it stays live until %s unless the next sweep revokes it", rec.ID, meta.RunID, held.what, err, held.exp.Format(time.RFC3339))
		}
	}
	if err := s.genericSecrets.Delete(store.WithTenant(ctx, rec.TenantID), rec.ID); err != nil && !errors.Is(err, secrets.ErrGenericSecretNotFound) {
		return fmt.Errorf("run clone token %s (run %s): revoked, but deleting its record failed: %w", rec.ID, meta.RunID, err)
	}
	return nil
}

// retireRunCloneTokensForRun is the run-terminal hook: every record of runID
// its run can no longer use is revoked and deleted now. One still inside the
// post-run grace is met again once the grace has passed, and by the sweep in
// any case.
func (s *Server) retireRunCloneTokensForRun(ctx context.Context, runID string) error {
	if runID == "" {
		return nil
	}
	lister, err := s.runCloneTokenStore()
	if err != nil {
		return err
	}
	recs, err := lister.ListRunCloneTokens(ctx, runID)
	if err != nil {
		return fmt.Errorf("run clone token: list the tokens of run %s: %w", runID, err)
	}
	if len(recs) == 0 {
		return nil
	}
	run, err := s.loadRunForCloneToken(ctx, runID)
	if err != nil {
		return fmt.Errorf("run clone token: %w", err)
	}
	now := time.Now().UTC()
	newest := newestRunCloneTokens(recs)
	var errs []error
	var wait time.Duration
	for _, rec := range recs {
		if rec.ID == newest[runID] {
			switch judgeRunCloneToken(run, rec.RunClone, now, s.runClonePostRunGrace()) {
			case runCloneRetire:
			case runCloneKeep, runCloneRefresh:
				if run != nil && !runCloneTokenLive(run, now) {
					wait = max(wait, runCloneLeftLiveAt(run).Add(s.runClonePostRunGrace()).Sub(now))
				}
				continue
			}
		}
		if err := s.retireRunCloneToken(ctx, rec, now); err != nil {
			errs = append(errs, err)
		}
	}
	if wait > 0 {
		s.retireRunCloneTokensLater(runID, wait+time.Second)
	}
	return errors.Join(errs...)
}

// retireRunCloneTokensLater meets runID's records again once its post-run
// grace has passed. Lost with the process; the sweep is the net under it.
func (s *Server) retireRunCloneTokensLater(runID string, after time.Duration) {
	s.goUntilShutdown("server.runCloneTokenRetire", func(ctx context.Context) {
		t := time.NewTimer(after)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.retireRunCloneTokensForRun(ctx, runID); err != nil {
			s.warnf("run clone token: %v — the next forge credential sweep retries", err)
		}
	})
}

// startRunCloneTokenRevocation attaches the terminal-run hook to the event
// spine.
func (s *Server) startRunCloneTokenRevocation() {
	if s == nil || s.cfg.Store == nil {
		return
	}
	if _, err := s.runCloneTokenStore(); err != nil {
		return
	}
	bus := s.eventsBus()
	if bus == nil {
		return
	}
	cancel, err := s.attachRunCloneTokenRevocation(bus)
	if err != nil {
		s.warnf("server: run clone token revocation subscribe failed: %v — a finished run's forge token is revoked by the forge credential sweep only (every %s)", err, forgeRefreshTick)
		return
	}
	s.runCloneRevokeCancel = cancel
}

// attachRunCloneTokenRevocation subscribes the revocation to run-terminal
// events — the ones the publish-grant reaper consumes.
func (s *Server) attachRunCloneTokenRevocation(bus eventbus.Bus) (func(context.Context), error) {
	if s == nil || bus == nil {
		return func(context.Context) {}, nil
	}
	return bus.Subscribe(runCloneTokenRevokeName, trigger.Matcher{
		Sources: []trigger.Source{trigger.SourceRun},
		Kinds: []string{
			trigger.KindRunFinished,
			trigger.KindRunFailed,
			trigger.KindRunCancelled,
		},
	}, func(ctx context.Context, ev trigger.Event) error {
		err := s.retireRunCloneTokensForRun(ctx, strings.TrimSpace(ev.Subject.ID))
		if err != nil {
			s.warnf("run clone token: %v — the next forge credential sweep retries", err)
		}
		return err
	})
}
