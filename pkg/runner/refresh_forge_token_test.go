package runner

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

const refreshRunID = "run-refresh-judge"

// GitHub tokens of three kinds, long enough for every detection the value
// rule runs (connection.ForgeIssuedTokenKinds).
var (
	refreshInstallationV1 = "ghs_" + strings.Repeat("A1b2", 9)
	refreshInstallationV2 = "ghs_" + strings.Repeat("C3d4", 9)
	refreshPersonalToken  = "ghp_" + strings.Repeat("E5f6", 9)
	refreshOAuthUserToken = "gho_" + strings.Repeat("G7h8", 9)
)

// refreshJudgeFixture is a runner whose generic-secret store holds one
// record (the secret's store record a refresh re-reads) and whose run store
// holds the run, so a refusal lands on a timeline the test reads.
type refreshJudgeFixture struct {
	r      *Runner
	st     store.RunStore
	logBuf *bytes.Buffer
	mem    *tenantAssertingGenericStore
	sealer secrets.Sealer
	id     string
	name   string
}

func newRefreshJudgeFixture(t *testing.T, name, recordValue string) *refreshJudgeFixture {
	t.Helper()
	sealer, err := secrets.NewAESGCMSealerFromBase64("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(context.Background(), refreshRunID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	f := &refreshJudgeFixture{
		st:     st,
		logBuf: &bytes.Buffer{},
		mem:    &tenantAssertingGenericStore{MemoryGenericSecretStore: secrets.NewMemoryGenericSecretStore(), t: t},
		sealer: sealer,
		id:     secrets.NewGenericSecretID(),
		name:   name,
	}
	sealed, err := secrets.SealGenericSecret(sealer, f.id, []byte(recordValue))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.mem.Create(store.WithTenant(context.Background(), "team-1"), secrets.GenericSecret{ID: f.id, TenantID: "team-1", ScopeTeamID: "team-1", Name: name, SealedSecret: sealed}); err != nil {
		t.Fatal(err)
	}
	f.r = &Runner{cfg: Config{
		Logger:         iterlog.New(iterlog.LevelInfo, f.logBuf),
		Sealer:         sealer,
		GenericSecrets: f.mem,
		Store:          st,
	}}
	return f
}

// rotate rewrites the store record, as a person editing the secret (or the
// server's refresh worker) does mid-run.
func (f *refreshJudgeFixture) rotate(t *testing.T, value string) {
	t.Helper()
	sealed, err := secrets.SealGenericSecret(f.sealer, f.id, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.mem.Update(store.WithTenant(context.Background(), "team-1"), secrets.GenericSecret{ID: f.id, TenantID: "team-1", ScopeTeamID: "team-1", Name: f.name, SealedSecret: sealed}); err != nil {
		t.Fatal(err)
	}
}

// launchCtx is the run's context as the claim leaves it: the launch values
// the run vetter judged, as generic secrets.
func launchCtx(values map[string]string) context.Context {
	return secrets.WithCredentials(context.Background(), secrets.Credentials{Generic: values})
}

// refusals are the run's secret_refresh_refused events.
func (f *refreshJudgeFixture) refusals(t *testing.T) []store.Event {
	t.Helper()
	evs, err := f.st.LoadEvents(context.Background(), refreshRunID)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Event
	for _, ev := range evs {
		if ev.Type == store.EventSecretRefreshRefused {
			out = append(out, *ev)
		}
	}
	return out
}

// assertOneRefusal checks the run recorded exactly one refusal for secret
// at stage, naming the token's prefix and never the token, and that the
// log does not carry the token either.
func (f *refreshJudgeFixture) assertOneRefusal(t *testing.T, secret, stage, token, prefix string) {
	t.Helper()
	evs := f.refusals(t)
	if len(evs) != 1 {
		t.Fatalf("recorded %d secret_refresh_refused events, want 1: %+v", len(evs), evs)
	}
	if evs[0].Data["secret"] != secret || evs[0].Data["stage"] != stage {
		t.Fatalf("refusal event data = %+v, want secret=%s stage=%s", evs[0].Data, secret, stage)
	}
	reason, _ := evs[0].Data["reason"].(string)
	if !strings.Contains(reason, prefix) {
		t.Fatalf("refusal reason %q does not name the token's prefix %q", reason, prefix)
	}
	if strings.Contains(reason, token) || strings.Contains(f.logBuf.String(), token) {
		t.Fatal("the refusal echoes the refused token")
	}
}

// A file secret the launch vetter admitted carrying no forge token, rewritten
// in the store mid-run to a GitHub token: the file keeps the value the run
// holds, and the refusal is recorded once, not on every tick.
func TestRefreshFileSecretsOnce_RefusesAForgeTokenTheLaunchValueDidNotCarry(t *testing.T) {
	const launch = "plain-launch-value"
	f := newRefreshJudgeFixture(t, "notes", launch)
	path := filepath.Join(t.TempDir(), "notes")
	if err := os.WriteFile(path, []byte(launch), 0o600); err != nil {
		t.Fatal(err)
	}
	judge := runRefreshJudge(launchCtx(map[string]string{"notes": launch}), refreshRunID, "team-1", "owner-1")
	refs, files, last := map[string]string{"notes": f.id}, map[string]string{"notes": path}, map[string]string{"notes": launch}

	f.rotate(t, refreshPersonalToken)
	f.r.refreshFileSecretsOnce(context.Background(), "team-1", refs, files, last, nil, judge)

	if got, _ := os.ReadFile(path); string(got) != launch {
		t.Fatalf("the refused refresh reached the file: %d bytes, want the launch value kept", len(got))
	}
	f.assertOneRefusal(t, "notes", refreshStageFile, refreshPersonalToken, "ghp_")

	f.r.refreshFileSecretsOnce(context.Background(), "team-1", refs, files, last, nil, judge)
	if n := len(f.refusals(t)); n != 1 {
		t.Fatalf("the same refused value was recorded %d times, want once", n)
	}
}

// The forge credential iterion provides keeps its kind when the server
// re-mints it: an installation token rotated to another installation token
// reaches the file.
func TestRefreshFileSecretsOnce_AdmitsAnInstallationTokenRotation(t *testing.T) {
	f := newRefreshJudgeFixture(t, "forge_token", refreshInstallationV1)
	path := filepath.Join(t.TempDir(), "forge_token")
	if err := os.WriteFile(path, []byte(refreshInstallationV1), 0o600); err != nil {
		t.Fatal(err)
	}
	judge := runRefreshJudge(launchCtx(map[string]string{"forge_token": refreshInstallationV1}), refreshRunID, "team-1", "owner-1")
	refs, files, last := map[string]string{"forge_token": f.id}, map[string]string{"forge_token": path}, map[string]string{"forge_token": refreshInstallationV1}

	f.rotate(t, refreshInstallationV2)
	f.r.refreshFileSecretsOnce(context.Background(), "team-1", refs, files, last, nil, judge)

	if got, _ := os.ReadFile(path); string(got) != refreshInstallationV2 {
		t.Fatal("an installation token rotation did not reach the file")
	}
	if evs := f.refusals(t); len(evs) != 0 {
		t.Fatalf("an admitted rotation recorded a refusal: %+v", evs)
	}
}

// The managed copy of a connection's token, replaced mid-run by a token of
// a kind no run receives (an OAuth user token where the launch held an
// installation token), is refused in the sandbox too: the driver receives
// nothing.
func TestRefreshSandboxFileSecretsOnce_RefusesAKindTheLaunchValueDidNotCarry(t *testing.T) {
	f := newRefreshJudgeFixture(t, "forge_token", refreshInstallationV1)
	judge := runRefreshJudge(launchCtx(map[string]string{"forge_token": refreshInstallationV1}), refreshRunID, "team-1", "owner-1")
	refs, last := map[string]string{"forge_token": f.id}, map[string]string{"forge_token": refreshInstallationV1}
	fake := &fakeRefresher{}

	f.rotate(t, refreshOAuthUserToken)
	f.r.refreshSandboxFileSecretsOnce(context.Background(), "team-1", refs, fake, last, nil, judge)

	if got := fake.got["forge_token"]; len(got) != 0 {
		t.Fatalf("the refused refresh reached the sandbox: %d push(es)", len(got))
	}
	f.assertOneRefusal(t, "forge_token", refreshStageSandboxFile, refreshOAuthUserToken, "gho_")
}

// The clone's credential, rewritten mid-run to a personal token, reaches
// neither the credential file nor the run's git gateway.
func TestRefreshGitCredentialsOnce_RefusesAKindTheLaunchTokenDidNotCarry(t *testing.T) {
	f := newRefreshJudgeFixture(t, "forge_token", refreshInstallationV1)
	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
		Clone: &secrets.CloneCredential{Name: "forge_token", Token: refreshInstallationV1, Ref: f.id},
	})
	judge, name := cloneRefreshJudge(ctx, refreshRunID, "team-1", "owner-1")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".git", gitCredentialFile)
	const repoURL = "https://github.com/org/repo.git"
	if err := writeGitCredentials(path, repoURL, refreshInstallationV1); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	holder := newGitTokenHolder(refreshInstallationV1)
	last := refreshInstallationV1

	f.rotate(t, refreshPersonalToken)
	f.r.refreshGitCredentialsOnce(context.Background(), "team-1", f.id, refreshRunID, path, repoURL, &last, nil, holder, judge, name)

	if got, _ := os.ReadFile(path); !bytes.Equal(got, before) {
		t.Fatal("the refused token reached the clone's credential file")
	}
	if tok, _ := holder.token(); tok != refreshInstallationV1 {
		t.Fatal("the refused token reached the run's git gateway")
	}
	f.assertOneRefusal(t, "forge_token", refreshStageGitCredential, refreshPersonalToken, "ghp_")
}

// The clone's credential re-minted by the server (an installation token
// rotated) reaches the credential file and the gateway: the judge built
// from the run's clone credential admits its own kind.
func TestRefreshGitCredentialsOnce_AdmitsAnInstallationTokenRotation(t *testing.T) {
	f := newRefreshJudgeFixture(t, "forge_token", refreshInstallationV1)
	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
		Clone: &secrets.CloneCredential{Name: "forge_token", Token: refreshInstallationV1, Ref: f.id},
	})
	judge, name := cloneRefreshJudge(ctx, refreshRunID, "team-1", "owner-1")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".git", gitCredentialFile)
	const repoURL = "https://github.com/org/repo.git"
	holder := newGitTokenHolder(refreshInstallationV1)
	last := refreshInstallationV1

	f.rotate(t, refreshInstallationV2)
	f.r.refreshGitCredentialsOnce(context.Background(), "team-1", f.id, refreshRunID, path, repoURL, &last, nil, holder, judge, name)

	if tok, _ := holder.token(); tok != refreshInstallationV2 {
		t.Fatal("an installation token rotation did not reach the run's git gateway")
	}
	if got, _ := os.ReadFile(path); !strings.Contains(string(got), refreshInstallationV2) {
		t.Fatal("an installation token rotation did not reach the clone's credential file")
	}
	if evs := f.refusals(t); len(evs) != 0 {
		t.Fatalf("an admitted rotation recorded a refusal: %+v", evs)
	}
}

// A redelivered run re-reads its secrets' store records at claim. A record
// rewritten since the launch to a token of a kind the sealed value did not
// carry keeps the sealed value — the one the run vetter judged — and the
// refusal is recorded on the run's timeline.
func TestRefreshRefdSecretsAtClaim_RefusesAKindTheSealedValueDidNotCarry(t *testing.T) {
	f := newRedeliveryFixture(t, refreshOAuthUserToken)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(context.Background(), redeliveryRunID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	r := &Runner{cfg: Config{Logger: iterlog.New(iterlog.LevelInfo, &logBuf), RunSecrets: f.run, Sealer: f.sealer, GenericSecrets: f.gen, Store: st}}

	ctx, cleanup, err := r.injectCredentials(context.Background(), f.msg)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		t.Fatalf("injectCredentials: %v", err)
	}
	if _, tok := cloneCredentialToken(ctx); tok != redeliveryExpiredTok {
		t.Fatal("the refused record value replaced the sealed one")
	}
	evs, err := st.LoadEvents(context.Background(), redeliveryRunID)
	if err != nil {
		t.Fatal(err)
	}
	var refusals []*store.Event
	for _, ev := range evs {
		if ev.Type == store.EventSecretRefreshRefused {
			refusals = append(refusals, ev)
		}
	}
	if len(refusals) != 1 || refusals[0].Data["secret"] != "forge_token" || refusals[0].Data["stage"] != refreshStageClaim {
		t.Fatalf("claim refusals = %+v, want one for forge_token at stage claim", refusals)
	}
	if reason, _ := refusals[0].Data["reason"].(string); strings.Contains(reason, refreshOAuthUserToken) || strings.Contains(logBuf.String(), refreshOAuthUserToken) {
		t.Fatal("the claim refusal echoes the refused token")
	}
}
