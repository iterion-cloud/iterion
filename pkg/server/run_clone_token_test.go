package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/eventbus"
	"github.com/iterion-cloud/iterion/pkg/forge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// runCloneMint is one installation-token request the fake GitHub received.
type runCloneMint struct {
	Repositories []string          `json:"repositories"`
	Permissions  map[string]string `json:"permissions"`
}

// runCloneGitHub is a GitHub (Enterprise path layout) serving an App's
// installation-token mint and the token revocation, recording both.
type runCloneGitHub struct {
	mu      sync.Mutex
	mints   []runCloneMint
	revoked []string
	seq     int
	// ttl is the lifetime of each minted token.
	ttl time.Duration
	// extra is a permission GitHub adds to every minted token.
	extra map[string]string
	// revokeCode answers every revocation (0 = 204).
	revokeCode int
}

func (g *runCloneGitHub) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/app/installations/42/access_tokens":
			var m runCloneMint
			if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			g.mints = append(g.mints, m)
			g.seq++
			perms := maps.Clone(m.Permissions)
			maps.Copy(perms, g.extra)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":       fmt.Sprintf("ghs_run_%d", g.seq),
				"expires_at":  time.Now().Add(g.ttl).UTC().Format(time.RFC3339),
				"permissions": perms,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v3/installation/token":
			g.revoked = append(g.revoked, strings.TrimPrefix(r.Header.Get("Authorization"), "token "))
			code := g.revokeCode
			if code == 0 {
				code = http.StatusNoContent
			}
			w.WriteHeader(code)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (g *runCloneGitHub) snapshot() ([]runCloneMint, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.mints), slices.Clone(g.revoked)
}

// runCloneFixture is a server holding one GitHub App connection whose managed
// secret is "sec-app", over the fake GitHub, with a filesystem run store.
type runCloneFixture struct {
	s       *Server
	gh      *runCloneGitHub
	st      store.RunStore
	repoURL string
}

func newRunCloneFixture(t *testing.T) *runCloneFixture {
	t.Helper()
	gh := &runCloneGitHub{ttl: time.Hour}
	srv := gh.server(t)
	s := newForgeTestServer(t)
	s.logger = iterlog.New(iterlog.LevelError, nil)
	s.forgeGitHubApp = ForgeGitHubAppConfig{AppID: 42, PrivateKey: testAppKeyPEM(t), AppSlug: "iterion-forge-x"}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.cfg.Store = st
	sealed, err := connection.SealForgePAT(s.sealer, "c-app", "ghs_install")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.forgeConnections.Create(context.Background(), forge.Connection{
		ID: "c-app", TenantID: "t1", Provider: forge.ProviderGitHub, Kind: forge.KindGitHubApp,
		Status: forge.StatusActive, ForgeBaseURL: srv.URL, Purpose: forge.PurposeRuntime,
		InstallationID: 42, InstallationAccount: "o", AppSlug: "iterion-forge-x", AccountLogin: "iterion[bot]",
		ManagedSecretID: "sec-app", SealedPayload: sealed, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	return &runCloneFixture{s: s, gh: gh, st: st, repoURL: srv.URL + "/o/r.git"}
}

// run creates runID in status.
func (f *runCloneFixture) run(t *testing.T, runID string, status store.RunStatus) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.st.CreateRun(ctx, runID, "review_pr", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	f.setStatus(t, runID, status)
}

// setStatus transitions runID to status through the store's status write,
// which stamps the run's UpdatedAt as every transition does.
func (f *runCloneFixture) setStatus(t *testing.T, runID string, status store.RunStatus) {
	t.Helper()
	if err := f.st.UpdateRunStatus(context.Background(), runID, status, ""); err != nil {
		t.Fatal(err)
	}
}

func (f *runCloneFixture) mint(t *testing.T, runID string, gp *secrets.GitPushAllowance) cloudpublisher.RunCloneTokenGrant {
	t.Helper()
	return f.mintWriting(t, runID, gp, false)
}

// mintWriting mints with the run's stored RepositoryWrite (the manifest's
// repository write, decided at the launch chokepoint).
func (f *runCloneFixture) mintWriting(t *testing.T, runID string, gp *secrets.GitPushAllowance, repositoryWrite bool) cloudpublisher.RunCloneTokenGrant {
	t.Helper()
	grant, minted, err := f.s.mintRunCloneToken(context.Background(), cloudpublisher.RunCloneTokenRequest{
		TenantID: "t1", RunID: runID, SecretName: "forge_token", SecretID: "sec-app", RepoURL: f.repoURL, GitPush: gp,
		RepositoryWrite: repositoryWrite,
	})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if !minted {
		t.Fatal("a GitHub App connection's managed secret minted no per-run token")
	}
	return grant
}

// recordToken reads the per-run record id as the runner does (tenant-scoped
// Get, generic-secret seal) and returns its value; "" when it is gone.
func (f *runCloneFixture) recordToken(t *testing.T, id string) string {
	t.Helper()
	rec, err := f.s.genericSecrets.Get(store.WithTenant(context.Background(), "t1"), id)
	if errors.Is(err, secrets.ErrGenericSecretNotFound) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	raw, err := secrets.OpenGenericSecret(f.s.sealer, rec.ID, rec.SealedSecret)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The mint asks GitHub for exactly the run's repository and exactly the
// permissions its push allowance needs — read for a run that pushes nothing,
// contents write for one that pushes — and nothing else.
func TestRunCloneToken_MintIsNarrowedToTheRunsRepositoryAndAllowance(t *testing.T) {
	read := map[string]string{"contents": "read", "metadata": "read"}
	write := map[string]string{"contents": "write", "metadata": "read"}
	for _, c := range []struct {
		name string
		gp   *secrets.GitPushAllowance
		want map[string]string
	}{
		{"no allowance", nil, read},
		{"none", &secrets.GitPushAllowance{Mode: secrets.GitPushNone}, read},
		{"branches", &secrets.GitPushAllowance{Mode: secrets.GitPushBranches}, write},
		{"pr_head", &secrets.GitPushAllowance{Mode: secrets.GitPushPRHead, Ref: "refs/heads/feat"}, write},
		{"state_ref", &secrets.GitPushAllowance{Mode: secrets.GitPushStateRef, Ref: "refs/heads/iterion/state/bot"}, write},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newRunCloneFixture(t)
			grant := f.mint(t, "run-1", c.gp)
			mints, _ := f.gh.snapshot()
			if len(mints) != 1 {
				t.Fatalf("mints = %d, want 1", len(mints))
			}
			if !slices.Equal(mints[0].Repositories, []string{"r"}) {
				t.Errorf("mint repositories = %v, want exactly [r]", mints[0].Repositories)
			}
			if !maps.Equal(mints[0].Permissions, c.want) {
				t.Errorf("mint permissions = %v, want exactly %v", mints[0].Permissions, c.want)
			}
			if grant.Token != "ghs_run_1" || grant.Ref == "" || grant.ExpiresAt.IsZero() {
				t.Errorf("grant = ref %q expires %v (minted token %v)", grant.Ref, grant.ExpiresAt, grant.Token == "ghs_run_1")
			}
			if got := f.recordToken(t, grant.Ref); got != grant.Token {
				t.Errorf("the per-run record does not hold the minted token")
			}
		})
	}
}

// A run whose bot writes its repository (the manifest declares repository
// write: its runner banks the run's commits host-side) gets contents write
// even when it pushes nothing through the gateway; a pure reader such as
// review-pr gets read; a pusher gets write whatever the manifest flag says.
func TestRunCloneToken_TheBankingRuleSetsContentsWrite(t *testing.T) {
	read := map[string]string{"contents": "read", "metadata": "read"}
	write := map[string]string{"contents": "write", "metadata": "read"}
	for _, c := range []struct {
		name            string
		gp              *secrets.GitPushAllowance
		repositoryWrite bool
		want            map[string]string
	}{
		{"banking bot, pushes nothing", &secrets.GitPushAllowance{Mode: secrets.GitPushNone}, true, write},
		{"banking bot, no allowance", nil, true, write},
		{"pure reader", &secrets.GitPushAllowance{Mode: secrets.GitPushNone}, false, read},
		{"pusher without the manifest flag", &secrets.GitPushAllowance{Mode: secrets.GitPushBranches}, false, write},
		{"pusher with the manifest flag", &secrets.GitPushAllowance{Mode: secrets.GitPushStateRef, Ref: "refs/heads/iterion/state/bot"}, true, write},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newRunCloneFixture(t)
			f.mintWriting(t, "run-1", c.gp, c.repositoryWrite)
			mints, _ := f.gh.snapshot()
			if len(mints) != 1 {
				t.Fatalf("mints = %d, want 1", len(mints))
			}
			if !maps.Equal(mints[0].Permissions, c.want) {
				t.Errorf("mint permissions = %v, want exactly %v", mints[0].Permissions, c.want)
			}
		})
	}
}

// A token GitHub answered with a permission beyond the request is refused
// and revoked: the run never clones with more than it asked for.
func TestRunCloneToken_AWidenedTokenIsRefusedAndRevoked(t *testing.T) {
	f := newRunCloneFixture(t)
	f.gh.extra = map[string]string{"pull_requests": "write"}
	_, _, err := f.s.mintRunCloneToken(context.Background(), cloudpublisher.RunCloneTokenRequest{
		TenantID: "t1", RunID: "run-1", SecretName: "forge_token", SecretID: "sec-app", RepoURL: f.repoURL,
	})
	if !errors.Is(err, errRunCloneTokenUnavailable) {
		t.Fatalf("mint = %v, want the refusal of a widened token", err)
	}
	if _, revoked := f.gh.snapshot(); !slices.Equal(revoked, []string{"ghs_run_1"}) {
		t.Fatalf("revoked = %v, want the widened token revoked", revoked)
	}
}

// A clone URL whose owner is not the installation's account mints nothing.
func TestRunCloneToken_ARepositoryOutsideTheInstallationAccountIsRefused(t *testing.T) {
	f := newRunCloneFixture(t)
	_, _, err := f.s.mintRunCloneToken(context.Background(), cloudpublisher.RunCloneTokenRequest{
		TenantID: "t1", RunID: "run-1", SecretName: "forge_token", SecretID: "sec-app",
		RepoURL: strings.Replace(f.repoURL, "/o/r.git", "/other/r.git", 1),
	})
	if !errors.Is(err, errRunCloneTokenUnavailable) {
		t.Fatalf("mint = %v, want a refusal", err)
	}
	if mints, _ := f.gh.snapshot(); len(mints) != 0 {
		t.Fatalf("a token was minted (%d) for a namesake repository of another account", len(mints))
	}
}

// A clone credential no GitHub App connection manages mints nothing: the
// stored value is kept (today's behaviour for PAT, OAuth, GitLab, Forgejo).
func TestRunCloneToken_ACredentialNoAppManagesMintsNothing(t *testing.T) {
	f := newRunCloneFixture(t)
	sealed, err := connection.SealForgePAT(f.s.sealer, "c-pat", "ghp_pat")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.forgeConnections.Create(context.Background(), forge.Connection{
		ID: "c-pat", TenantID: "t1", Provider: forge.ProviderGitHub, Kind: forge.KindPAT,
		Status: forge.StatusActive, ForgeBaseURL: "https://github.com", Purpose: forge.PurposeRuntime,
		ManagedSecretID: "sec-pat", SealedPayload: sealed, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	for _, secretID := range []string{"sec-pat", "sec-hand-entered"} {
		_, minted, err := f.s.mintRunCloneToken(context.Background(), cloudpublisher.RunCloneTokenRequest{
			TenantID: "t1", RunID: "run-1", SecretName: "forge_token", SecretID: secretID, RepoURL: "https://github.com/o/r.git",
		})
		if err != nil || minted {
			t.Fatalf("secret %s: minted=%v err=%v, want the stored value kept", secretID, minted, err)
		}
	}
	if mints, _ := f.gh.snapshot(); len(mints) != 0 {
		t.Fatalf("mints = %d for credentials no App manages", len(mints))
	}
}

// A live run's token is re-minted before it expires, into the record the
// runner re-reads; the replaced token is not revoked (the runner may still
// hold it for a few minutes).
func TestRunCloneToken_ALiveRunsTokenIsReMintedBeforeExpiry(t *testing.T) {
	f := newRunCloneFixture(t)
	f.run(t, "run-1", store.RunStatusRunning)
	grant := f.mint(t, "run-1", nil)

	// Not yet due: nothing minted.
	if _, err := f.s.sweepRunCloneTokens(context.Background(), time.Now().UTC().Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if mints, _ := f.gh.snapshot(); len(mints) != 1 {
		t.Fatalf("mints = %d at 10 min: re-minted a token with 50 min left", len(mints))
	}
	n, err := f.s.sweepRunCloneTokens(context.Background(), time.Now().UTC().Add(45*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	mints, revoked := f.gh.snapshot()
	if n != 1 || len(mints) != 2 {
		t.Fatalf("renewed=%d mints=%d at 45 min, want the live run's token re-minted", n, len(mints))
	}
	if !slices.Equal(mints[1].Repositories, []string{"r"}) || !maps.Equal(mints[1].Permissions, mints[0].Permissions) {
		t.Errorf("re-mint asked %+v, want the record's own repository and permissions %+v", mints[1], mints[0])
	}
	if got := f.recordToken(t, grant.Ref); got != "ghs_run_2" {
		t.Errorf("the record still holds the first token after the re-mint")
	}
	if len(revoked) != 0 {
		t.Errorf("revoked %v on a refresh: the runner may still hold the replaced token", revoked)
	}
}

// A run that is no longer live is never re-minted, even when its token is
// about to expire; inside the post-run grace its record is kept as is.
func TestRunCloneToken_ATerminalRunsTokenIsNeverReMinted(t *testing.T) {
	f := newRunCloneFixture(t)
	f.run(t, "run-1", store.RunStatusRunning)
	grant := f.mint(t, "run-1", nil)
	f.setStatus(t, "run-1", store.RunStatusFinished)
	f.gh.ttl = time.Hour

	// 50 minutes in: due by expiry, inside a grace stretched past it.
	f.s.runCloneGrace = 2 * time.Hour
	if _, err := f.s.sweepRunCloneTokens(context.Background(), time.Now().UTC().Add(50*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if mints, _ := f.gh.snapshot(); len(mints) != 1 {
		t.Fatalf("mints = %d: a finished run's token was re-minted", len(mints))
	}
	if got := f.recordToken(t, grant.Ref); got != grant.Token {
		t.Fatalf("the finished run's record changed inside its grace")
	}
}

// Past the post-run grace the sweep revokes the token — and the one a
// refresh replaced — and deletes the record.
func TestRunCloneToken_TheSweepRevokesAFinishedRunsTokens(t *testing.T) {
	f := newRunCloneFixture(t)
	f.run(t, "run-1", store.RunStatusRunning)
	grant := f.mint(t, "run-1", nil)
	if _, err := f.s.sweepRunCloneTokens(context.Background(), time.Now().UTC().Add(45*time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.setStatus(t, "run-1", store.RunStatusFinished)
	f.s.runCloneGrace = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	if _, err := f.s.sweepRunCloneTokens(context.Background(), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	_, revoked := f.gh.snapshot()
	slices.Sort(revoked)
	if !slices.Equal(revoked, []string{"ghs_run_1", "ghs_run_2"}) {
		t.Fatalf("revoked = %v, want the current and the replaced token", revoked)
	}
	if got := f.recordToken(t, grant.Ref); got != "" {
		t.Fatal("the finished run's record survived its revocation")
	}
}

// A revocation the forge refuses keeps the record and reports the failure:
// the next pass revokes again, nothing is dropped in silence.
func TestRunCloneToken_AFailedRevocationKeepsTheRecordForTheNextPass(t *testing.T) {
	f := newRunCloneFixture(t)
	f.run(t, "run-1", store.RunStatusRunning)
	grant := f.mint(t, "run-1", nil)
	f.setStatus(t, "run-1", store.RunStatusCancelled)
	f.s.runCloneGrace = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	f.gh.revokeCode = http.StatusBadGateway
	if _, err := f.s.sweepRunCloneTokens(context.Background(), time.Now().UTC()); err == nil {
		t.Fatal("a sweep whose revocation failed reported no error")
	}
	if got := f.recordToken(t, grant.Ref); got != grant.Token {
		t.Fatal("a record whose token the forge did not revoke was deleted: nothing would retry")
	}
	f.gh.revokeCode = 0
	if _, err := f.s.sweepRunCloneTokens(context.Background(), time.Now().UTC()); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if got := f.recordToken(t, grant.Ref); got != "" {
		t.Fatal("the retry did not retire the record")
	}
}

// A record no run claims (a launch that failed after its mint) is kept for
// the orphan grace, then revoked.
func TestRunCloneToken_AnOrphanRecordIsRevokedAfterItsGrace(t *testing.T) {
	f := newRunCloneFixture(t)
	grant := f.mint(t, "run-never", nil)
	if _, err := f.s.sweepRunCloneTokens(context.Background(), time.Now().UTC().Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := f.recordToken(t, grant.Ref); got == "" {
		t.Fatal("a fresh record was revoked before its run could appear")
	}
	if _, err := f.s.sweepRunCloneTokens(context.Background(), time.Now().UTC().Add(runCloneTokenOrphanGrace+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, revoked := f.gh.snapshot(); !slices.Equal(revoked, []string{grant.Token}) {
		t.Fatalf("revoked = %v, want the orphan's token", revoked)
	}
}

// A second mint for the same run (a resume) retires the first record and its
// token at once.
func TestRunCloneToken_AResumeMintRetiresTheEarlierToken(t *testing.T) {
	f := newRunCloneFixture(t)
	first := f.mint(t, "run-1", nil)
	second := f.mint(t, "run-1", nil)
	if _, revoked := f.gh.snapshot(); !slices.Equal(revoked, []string{first.Token}) {
		t.Fatalf("revoked = %v, want the first attempt's token", revoked)
	}
	if f.recordToken(t, first.Ref) != "" || f.recordToken(t, second.Ref) != second.Token {
		t.Fatal("after the resume mint, the first record must be gone and the second hold its token")
	}
}

// The run-terminal event revokes the run's token and deletes its record.
func TestRunCloneToken_TheRunTerminalEventRevokesTheToken(t *testing.T) {
	f := newRunCloneFixture(t)
	f.run(t, "run-1", store.RunStatusRunning)
	grant := f.mint(t, "run-1", nil)
	f.setStatus(t, "run-1", store.RunStatusFinished)
	f.s.runCloneGrace = time.Millisecond
	time.Sleep(5 * time.Millisecond)

	bus := eventbus.NewInProcBus(iterlog.New(iterlog.LevelError, nil))
	cancel, err := f.s.attachRunCloneTokenRevocation(bus)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel(context.Background())
	if err := bus.Publish(context.Background(), trigger.Event{
		Source: trigger.SourceRun, Kind: trigger.KindRunFinished, Subject: trigger.Subject{ID: "run-1"},
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, revoked := f.gh.snapshot()
		if slices.Equal(revoked, []string{grant.Token}) && f.recordToken(t, grant.Ref) == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run-terminal event did not revoke the run's token (revoked=%v)", revoked)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The liveness rule: queued, running, a live warm hold and a queued
// redelivery keep the token; every other status ends it.
func TestRunCloneToken_Liveness(t *testing.T) {
	now := time.Now().UTC()
	for _, c := range []struct {
		name string
		run  store.Run
		live bool
	}{
		{"queued", store.Run{Status: store.RunStatusQueued}, true},
		{"running", store.Run{Status: store.RunStatusRunning}, true},
		{"warm hold", store.Run{Status: store.RunStatusPausedWaitingHuman, WarmHold: &store.WarmHold{Until: now.Add(time.Minute)}}, true},
		{"cold pause", store.Run{Status: store.RunStatusPausedWaitingHuman}, false},
		{"expired warm hold", store.Run{Status: store.RunStatusPausedWaitingHuman, WarmHold: &store.WarmHold{Until: now.Add(-time.Minute)}}, false},
		{"operator pause", store.Run{Status: store.RunStatusPausedOperator}, false},
		{"redelivery pending", store.Run{Status: store.RunStatusFailedResumable, ContinuationState: store.ContinuationRedeliveryPending}, true},
		{"retry armed", store.Run{Status: store.RunStatusFailedResumable, ContinuationState: store.ContinuationRetryArmed}, false},
		{"finished", store.Run{Status: store.RunStatusFinished}, false},
		{"failed", store.Run{Status: store.RunStatusFailed}, false},
		{"cancelled", store.Run{Status: store.RunStatusCancelled}, false},
	} {
		if got := runCloneTokenLive(&c.run, now); got != c.live {
			t.Errorf("%s: live=%v, want %v", c.name, got, c.live)
		}
	}
}
