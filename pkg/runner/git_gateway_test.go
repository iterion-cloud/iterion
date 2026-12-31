package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/backend/secretguard"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser"
	"github.com/iterion-cloud/iterion/pkg/gitgateway"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

const gwRunID = "run-git-gateway"

// gatewayRunner is a runner with a filesystem store holding the run, so the
// gateway's events land on a timeline the test reads.
func gatewayRunner(t *testing.T) (*Runner, store.RunStore) {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(context.Background(), gwRunID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	return &Runner{cfg: Config{WorkDir: t.TempDir(), Logger: iterlog.Nop(), Store: st}}, st
}

// gatewayCtx is a run context whose sealed credentials carry the forge token
// as the clone credential and allowance as the push allowance.
func gatewayCtx(token string, allowance *secrets.GitPushAllowance) context.Context {
	return secrets.WithCredentials(context.Background(), secrets.Credentials{
		Clone:   &secrets.CloneCredential{Name: "forge_token", Token: token, Origins: []string{"http://127.0.0.1"}},
		GitPush: allowance,
	})
}

// gatewayGit runs git in dir with the container's view of the gateway: the
// repository URL rewritten onto the served gateway, the bearer on every
// request to it.
func gatewayGit(t *testing.T, srvURL, repoURL, bearer, dir string, args ...string) (string, error) {
	t.Helper()
	full := append([]string{
		"-c", "url." + srvURL + gitgateway.RepoPath + ".insteadOf=" + repoURL,
		"-c", "http." + srvURL + "/.extraHeader=Authorization: Bearer " + bearer,
	}, args...)
	cmd := gittest.Cmd(dir, full...)
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// The gateway the runner builds from a run's sealed facts: the container's
// git pushes a branch through it to the forge, gets an `ng` for the default
// branch the sealed allowance names, and the refusal lands on the run's
// timeline. The per-run bearer is registered with the run's live guard.
func TestRunGitGateway_TheRunnerBuildsTheGatewayFromTheSealedFacts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_RUNNER_CLONE_ALLOW_PRIVATE", "1")
	const token = "forge-token-of-the-run-0123456789"
	forge := gittest.NewForge(t, token)
	forge.Seed()
	r, st := gatewayRunner(t)
	ctx := gatewayCtx(token, &secrets.GitPushAllowance{Mode: secrets.GitPushBranches, DefaultBranch: "main"})
	msg := &queue.RunMessage{RunID: gwRunID, RepoURL: forge.URL()}
	holder := gitGatewayHolder(ctx, msg)
	if holder == nil {
		t.Fatal("a trusted repo-targeted run with a clone credential got no gateway token holder")
	}
	guard := &runSecretGuard{}
	guard.set(secretguard.New([]secretguard.Secret{{Name: "forge_token", Value: token, RedactOnly: true}}, secretguard.DefaultConfig()))
	gw, err := r.startRunGitGateway(ctx, msg, holder, guard, iterlog.Nop())
	if err != nil {
		t.Fatalf("startRunGitGateway: %v", err)
	}
	if gw == nil {
		t.Fatal("startRunGitGateway built no gateway for a trusted repo-targeted run")
	}
	defer gw.close()
	if gw.sandbox.RepoURL != forge.URL() || gw.sandbox.Bearer == "" || gw.sandbox.Bearer == token {
		t.Fatalf("sandbox gateway = repo %q bearer set=%v, want the run's repository and a bearer that is not the forge token", gw.sandbox.RepoURL, gw.sandbox.Bearer != "")
	}
	if got := guard.Load().Redact("bearer=" + gw.sandbox.Bearer); strings.Contains(got, gw.sandbox.Bearer) {
		t.Fatalf("the run's guard does not scrub the gateway bearer: %q", got)
	}
	srv := httptest.NewServer(gw.sandbox.Handler)
	defer srv.Close()

	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := gatewayGit(t, srv.URL, forge.URL(), gw.sandbox.Bearer, "", "clone", "--quiet", forge.URL(), clone); err != nil {
		t.Fatalf("clone through the runner's gateway: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(clone, "work"), []byte("work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, clone, "add", "work")
	gittest.Run(t, clone, "commit", "--quiet", "-m", "work")
	head := gittest.Run(t, clone, "rev-parse", "HEAD")
	if out, err := gatewayGit(t, srv.URL, forge.URL(), gw.sandbox.Bearer, clone, "push", "origin", "HEAD:refs/heads/feature"); err != nil {
		t.Fatalf("push of a feature branch: %v\n%s", err, out)
	}
	if got := forge.Ref("refs/heads/feature"); got != head {
		t.Fatalf("forge refs/heads/feature = %q, want %s", got, head)
	}
	mainBefore := forge.Ref("refs/heads/main")
	out, err := gatewayGit(t, srv.URL, forge.URL(), gw.sandbox.Bearer, clone, "push", "--porcelain", "origin", "HEAD:refs/heads/main")
	if err == nil || !strings.Contains(out, "[remote rejected] (iterion gateway:") {
		t.Fatalf("push to the sealed default branch = %v, want the gateway's in-protocol refusal:\n%s", err, out)
	}
	if got := forge.Ref("refs/heads/main"); got != mainBefore {
		t.Fatalf("forge main moved to %s after a refused push", got)
	}
	evs, err := st.LoadEvents(context.Background(), gwRunID)
	if err != nil {
		t.Fatal(err)
	}
	var refused, pushed int
	for _, ev := range evs {
		switch ev.Type {
		case store.EventGitGatewayRefused:
			refused++
			if ev.Data["ref"] != "refs/heads/main" || ev.Data["reason"] == "" {
				t.Fatalf("git_gateway_refused data = %v, want the refused ref and its reason", ev.Data)
			}
		case store.EventGitGatewayPushed:
			pushed++
		}
	}
	if refused != 1 || pushed != 1 {
		t.Fatalf("timeline: git_gateway_refused=%d git_gateway_pushed=%d, want 1/1", refused, pushed)
	}
}

// No gateway for an untrusted run, whatever its credentials: its container
// never reaches the forge (ADR-162 decision 6).
func TestRunGitGateway_AnUntrustedRunGetsNoGateway(t *testing.T) {
	ctx := gatewayCtx("tok", &secrets.GitPushAllowance{Mode: secrets.GitPushNone})
	for _, trust := range []store.RunTrust{store.RunTrustFork} {
		msg := &queue.RunMessage{RunID: gwRunID, RepoURL: "https://forge.example.test/org/repo.git", Trust: trust}
		if h := gitGatewayHolder(ctx, msg); h != nil {
			t.Fatalf("trust %q: the runner seeded a git gateway token holder for an untrusted run", trust)
		}
	}
	trusted := &queue.RunMessage{RunID: gwRunID, RepoURL: "https://forge.example.test/org/repo.git"}
	if h := gitGatewayHolder(ctx, trusted); h == nil {
		t.Fatal("control: a trusted run got no holder, so the untrusted row proves nothing")
	}
}

// A rotated forge token reaches the gateway through the clone credential's
// refresh: after the forge stops accepting the launch token, a fetch through
// the gateway still authenticates, with the rotated one.
func TestRunGitGateway_TheRefreshLoopFeedsTheGatewayToken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_RUNNER_CLONE_ALLOW_PRIVATE", "1")
	sealer, err := secrets.NewAESGCMSealerFromBase64("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	mem := &tenantAssertingGenericStore{MemoryGenericSecretStore: secrets.NewMemoryGenericSecretStore(), t: t}
	tctx := store.WithTenant(context.Background(), "team-1")
	tokenV1 := rotatedTokenFixture(t)
	tokenV2 := rotatedTokenFixture(t)
	id := secrets.NewGenericSecretID()
	sealed, err := secrets.SealGenericSecret(sealer, id, []byte(tokenV1))
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Create(tctx, secrets.GenericSecret{ID: id, TenantID: "team-1", ScopeTeamID: "team-1", Name: "forge_token", SealedSecret: sealed}); err != nil {
		t.Fatal(err)
	}

	forge := gittest.NewForge(t, tokenV1)
	forge.Seed()
	r, _ := gatewayRunner(t)
	r.cfg.Sealer = sealer
	r.cfg.GenericSecrets = mem
	ctx := gatewayCtx(tokenV1, &secrets.GitPushAllowance{Mode: secrets.GitPushNone})
	msg := &queue.RunMessage{RunID: gwRunID, RepoURL: forge.URL()}
	holder := gitGatewayHolder(ctx, msg)
	gw, err := r.startRunGitGateway(ctx, msg, holder, nil, iterlog.Nop())
	if err != nil || gw == nil {
		t.Fatalf("startRunGitGateway = %v, %v", gw, err)
	}
	defer gw.close()
	srv := httptest.NewServer(gw.sandbox.Handler)
	defer srv.Close()
	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := gatewayGit(t, srv.URL, forge.URL(), gw.sandbox.Bearer, "", "clone", "--quiet", forge.URL(), clone); err != nil {
		t.Fatalf("clone with the launch token: %v\n%s", err, out)
	}

	// The server's refresh worker re-mints the record; the forge revokes
	// the launch token.
	sealed2, err := secrets.SealGenericSecret(sealer, id, []byte(tokenV2))
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Update(tctx, secrets.GenericSecret{ID: id, TenantID: "team-1", ScopeTeamID: "team-1", Name: "forge_token", SealedSecret: sealed2}); err != nil {
		t.Fatal(err)
	}
	forge.Accept(tokenV2)
	if out, err := gatewayGit(t, srv.URL, forge.URL(), gw.sandbox.Bearer, clone, "fetch", "--quiet", "origin"); err == nil {
		t.Fatalf("scenario broken: a fetch with the revoked launch token succeeded:\n%s", out)
	}

	last := ""
	r.refreshGitCredentialsOnce(context.Background(), "team-1", id, &last, nil, nil, holder, nil, "forge_token")
	if out, err := gatewayGit(t, srv.URL, forge.URL(), gw.sandbox.Bearer, clone, "fetch", "--quiet", "origin"); err != nil {
		t.Fatalf("fetch through the gateway after the rotation: %v — the refresh did not reach the gateway's token\n%s", err, out)
	}
}

// The sealed allowance maps onto the gateway's policy mode by mode; a mode
// the runner does not know refuses rather than reading as another.
func TestRunGitGateway_TheAllowanceMapsModeByMode(t *testing.T) {
	for _, row := range []struct {
		in   secrets.GitPushAllowance
		want gitgateway.Allowance
	}{
		{secrets.GitPushAllowance{Mode: secrets.GitPushNone}, gitgateway.Allowance{Mode: gitgateway.ModeNone}},
		{secrets.GitPushAllowance{Mode: secrets.GitPushBranches, DefaultBranch: "main"}, gitgateway.Allowance{Mode: gitgateway.ModeBranches}},
		{secrets.GitPushAllowance{Mode: secrets.GitPushPRHead, Ref: "refs/heads/deps/bump"}, gitgateway.Allowance{Mode: gitgateway.ModePRHead, Ref: "refs/heads/deps/bump"}},
		{secrets.GitPushAllowance{Mode: secrets.GitPushStateRef, Ref: "refs/heads/iterion/state/feed-watch"}, gitgateway.Allowance{Mode: gitgateway.ModeStateRef, Ref: "refs/heads/iterion/state/feed-watch"}},
	} {
		got, err := gitGatewayAllowance(row.in)
		if err != nil || got != row.want {
			t.Fatalf("gitGatewayAllowance(%+v) = %+v, %v; want %+v", row.in, got, err, row.want)
		}
	}
	if _, err := gitGatewayAllowance(secrets.GitPushAllowance{Mode: "everything"}); err == nil {
		t.Fatal("an unknown mode mapped onto a gateway policy")
	}
}

// The upstream's response bound is the operator's when set, a named default
// otherwise, and a value that is not a positive duration is refused, never
// replaced by the default.
func TestRunGitGateway_TheResponseBoundIsNamedAndOverridable(t *testing.T) {
	t.Setenv(gitGatewayResponseTimeoutEnv, "")
	if d, err := gitGatewayResponseTimeout(); err != nil || d != defaultGitGatewayResponseTimeout {
		t.Fatalf("unset bound = %v, %v; want %v", d, err, defaultGitGatewayResponseTimeout)
	}
	t.Setenv(gitGatewayResponseTimeoutEnv, "45m")
	if d, err := gitGatewayResponseTimeout(); err != nil || d != 45*time.Minute {
		t.Fatalf("operator bound = %v, %v; want 45m", d, err)
	}
	tr, err := gitGatewayTransport(true)
	if err != nil {
		t.Fatalf("gitGatewayTransport: %v", err)
	}
	if tr.ResponseHeaderTimeout != 45*time.Minute || tr.Proxy != nil {
		t.Fatalf("gitGatewayTransport = header bound %v, proxy set %v; want the operator's 45m and no ambient proxy", tr.ResponseHeaderTimeout, tr.Proxy != nil)
	}
	for _, bad := range []string{"soon", "0s", "-1m"} {
		t.Setenv(gitGatewayResponseTimeoutEnv, bad)
		if d, err := gitGatewayResponseTimeout(); err == nil {
			t.Fatalf("%s=%q read as %v, want a refusal", gitGatewayResponseTimeoutEnv, bad, d)
		}
	}
}

// specCapturingDriver records the spec the engine prepares and refuses to
// start: the container env as the drivers would render it.
type specCapturingDriver struct {
	spec *sandbox.Spec
	info *sandbox.RunInfo
}

var errSpecCaptured = errors.New("spec captured: not starting")

func (d *specCapturingDriver) Name() string { return "docker" }
func (d *specCapturingDriver) Capabilities() sandbox.Capabilities {
	return sandbox.Capabilities{SupportsImage: true, SupportsMounts: true}
}
func (d *specCapturingDriver) ProxyConfig() (string, string, error) {
	return "127.0.0.1:0", "127.0.0.1", nil
}
func (d *specCapturingDriver) Prepare(_ context.Context, spec sandbox.Spec) (sandbox.PreparedSpec, error) {
	d.spec = &spec
	return capturedSpec{}, nil
}
func (d *specCapturingDriver) Start(_ context.Context, _ sandbox.PreparedSpec, info sandbox.RunInfo) (sandbox.Run, error) {
	d.info = &info
	return nil, errSpecCaptured
}

type capturedSpec struct{}

func (capturedSpec) DriverName() string { return "docker" }

// The delivery wires the gateway it built into the run's sandbox: a trusted
// repo-targeted run's container env points its git at a gateway with a
// per-run bearer, and carries no byte of the forge token the clone used.
func TestExecuteRun_TheSandboxedRunsGitGoesThroughItsGateway(t *testing.T) {
	src := strings.ReplaceAll(`dsl: 2

tool t:
  command: __TRUE__
workflow main:
  entry: t
  sandbox:
    image: "example.invalid/sbx:test"
    host_state: none
  t -> done
`, "__TRUE__", "`exit 0`")
	pr, perr := parser.Parse("gw.bot", src)
	if perr != nil {
		t.Fatalf("parse: %v", perr)
	}
	for _, d := range pr.Diagnostics {
		if d.Severity == parser.SeverityError {
			t.Fatalf("parse error: %s", d.Error())
		}
	}
	body, err := ast.MarshalFile(pr.File)
	if err != nil {
		t.Fatal(err)
	}
	forge := newPrivateGitForge(t)
	r, _ := forgeRunner(t)
	t.Setenv("ITERION_SANDBOX_DEFAULT", "")
	t.Setenv("ITERION_MODE", "local")
	d := &specCapturingDriver{}
	r.cfg.SandboxDrivers = map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return d, nil }}
	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
		Clone:   &secrets.CloneCredential{Name: "forge_token", Token: cloneCredTestToken, Origins: []string{mustOrigin(t, forge.url)}},
		GitPush: &secrets.GitPushAllowance{Mode: secrets.GitPushBranches, DefaultBranch: "main"},
	})
	if _, err := r.cfg.Store.CreateRun(ctx, gwRunID, "main", nil); err != nil {
		t.Fatal(err)
	}
	msg := &queue.RunMessage{RunID: gwRunID, WorkflowName: "main", IRCompiled: body, RepoURL: forge.url, RepoSHA: "main"}
	execErr := r.executeRun(ctx, msg, nil, nil)
	if d.spec == nil {
		t.Fatalf("the run never prepared its sandbox (executeRun: %v) — this test proves nothing", execErr)
	}
	var keys, values []string
	n, _ := strconv.Atoi(d.spec.Env["GIT_CONFIG_COUNT"])
	for i := 0; i < n; i++ {
		keys = append(keys, d.spec.Env[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)])
		values = append(values, d.spec.Env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)])
	}
	joinedKeys := strings.Join(keys, "\n")
	if !strings.Contains(joinedKeys, gitgateway.RepoPath+".insteadOf") || !slices.Contains(values, forge.url) {
		t.Fatalf("the container's git is not pointed at the run's gateway: keys %q values %q", keys, values)
	}
	bearer := ""
	for i, k := range keys {
		if strings.HasSuffix(k, "/.extraHeader") {
			bearer = strings.TrimPrefix(values[i], "Authorization: Bearer ")
		}
	}
	if bearer == "" || bearer == cloneCredTestToken {
		t.Fatalf("the container's git presents no per-run gateway bearer: keys %q", keys)
	}
	if d.info == nil || !d.info.HostGatewayAlias {
		t.Fatal("the sandbox was not given the host-gateway alias its git gateway is reached through")
	}
	for k, v := range d.spec.Env {
		if strings.Contains(v, cloneCredTestToken) {
			t.Fatalf("the forge token reaches the container env through %s", k)
		}
	}
}

// A subbot child runs on its parent's sealed credentials, push allowance
// included: under a parent sandbox whose gateway enforces a narrower
// allowance than the one the child carries, the child is refused adoption;
// under the same allowance it runs in the parent's sandbox.
func TestSubbotChildCarriesTheSealedGitPushAllowance(t *testing.T) {
	sealed := secrets.GitPushAllowance{Mode: secrets.GitPushBranches, DefaultBranch: "main"}
	for _, row := range []struct {
		name   string
		parent secrets.GitPushAllowance
		refuse bool
	}{
		{"parent sandbox narrower", secrets.GitPushAllowance{Mode: secrets.GitPushNone}, true},
		{"parent sandbox the same", sealed, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			r, _ := subbotTestRunner(t)
			dir := t.TempDir()
			parentDir := filepath.Join(dir, "parent")
			writeSubbotFixture(t, parentDir, "main.bot", subbotTestParent)
			writeSubbotFixture(t, parentDir, "child.bot", subbotTestChild)
			msg := &queue.RunMessage{RunID: "run-parent", TenantID: "t1", OwnerID: "u1", BotID: "parent"}
			fake := &parentSandboxFake{}
			storetest.SeedParentRun(t, r.cfg.Store, msg.RunID)
			run := r.subbotRunnerFor(msg, parentDir, dir, iterlog.Nop())
			ctx := secrets.WithCredentials(boundLegacySubbotFixture(t, context.Background(), msg.RunID), secrets.Credentials{GitPush: &sealed})
			_, err := run(ctx, runtime.SubbotRequest{
				Source: "child.bot", Vars: map[string]any{"ticket": "T-3"},
				ParentRunID: msg.RunID, NodeID: "run_ticket", ReattachKey: "run_ticket",
				ParentSandbox: &runtime.SharedSandbox{Run: fake, WorkspaceFolder: dir, GitPush: row.parent},
			})
			if row.refuse {
				if err == nil || !strings.Contains(err.Error(), "git push allowance") {
					t.Fatalf("subbot runner = %v, want the child refused: its sealed allowance %+v is wider than the parent sandbox's %+v", err, sealed, row.parent)
				}
				if fake.commands != 0 {
					t.Fatalf("the refused child ran %d commands in the parent's sandbox", fake.commands)
				}
				return
			}
			if err != nil {
				t.Fatalf("subbot runner: %v", err)
			}
			if fake.commands == 0 {
				t.Fatal("control: the child under the same allowance did not run in the parent's sandbox")
			}
		})
	}
}

// A branches-mode run updates only the branches it created, and that set
// survives a redelivery: the second claim's fresh gateway reads the first
// claim's forge-confirmed creations from the run's timeline. A branch the run
// did not create — another pull request's head — stays refused.
func TestRunGitGateway_TheBranchesARunCreatedSurviveARedelivery(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_RUNNER_CLONE_ALLOW_PRIVATE", "1")
	const token = "forge-token-of-the-run-0123456789"
	forge := gittest.NewForge(t, token)
	seeded := forge.Seed()
	gittest.Run(t, forge.Bare(), "update-ref", "refs/heads/alice/feature", seeded)
	r, _ := gatewayRunner(t)
	ctx := gatewayCtx(token, &secrets.GitPushAllowance{Mode: secrets.GitPushBranches, DefaultBranch: "main"})
	msg := &queue.RunMessage{RunID: gwRunID, RepoURL: forge.URL()}

	claim := func() (*runGitGateway, *httptest.Server) {
		t.Helper()
		gw, err := r.startRunGitGateway(ctx, msg, gitGatewayHolder(ctx, msg), &runSecretGuard{}, iterlog.Nop())
		if err != nil || gw == nil {
			t.Fatalf("startRunGitGateway = %v, %v", gw, err)
		}
		return gw, httptest.NewServer(gw.sandbox.Handler)
	}
	gw1, srv1 := claim()
	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := gatewayGit(t, srv1.URL, forge.URL(), gw1.sandbox.Bearer, "", "clone", "--quiet", forge.URL(), clone); err != nil {
		t.Fatalf("clone through the first claim's gateway: %v\n%s", err, out)
	}
	commitWork := func(body string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(clone, "work"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, clone, "add", "work")
		gittest.Run(t, clone, "commit", "--quiet", "-m", body)
		return gittest.Run(t, clone, "rev-parse", "HEAD")
	}
	commitWork("one\n")
	if out, err := gatewayGit(t, srv1.URL, forge.URL(), gw1.sandbox.Bearer, clone, "push", "origin", "HEAD:refs/heads/feature"); err != nil {
		t.Fatalf("creating feature on the first claim: %v\n%s", err, out)
	}
	srv1.Close()
	gw1.close()

	gw2, srv2 := claim()
	defer gw2.close()
	defer srv2.Close()
	second := commitWork("two\n")
	if out, err := gatewayGit(t, srv2.URL, forge.URL(), gw2.sandbox.Bearer, clone, "push", "origin", "HEAD:refs/heads/feature"); err != nil {
		t.Fatalf("the redelivered run could not fast-forward the branch it created: %v\n%s", err, out)
	}
	if got := forge.Ref("refs/heads/feature"); got != second {
		t.Fatalf("forge feature = %q, want %s", got, second)
	}
	gittest.Run(t, clone, "fetch", "--quiet", forge.Bare(), "refs/heads/alice/feature")
	gittest.Run(t, clone, "checkout", "--quiet", "-B", "alice", "FETCH_HEAD")
	commitWork("hijack\n")
	out, err := gatewayGit(t, srv2.URL, forge.URL(), gw2.sandbox.Bearer, clone, "push", "origin", "HEAD:refs/heads/alice/feature")
	if err == nil || !strings.Contains(out, "it did not create refs/heads/alice/feature") {
		t.Fatalf("a fast-forward of another contributor's branch = %v, want the gateway's refusal:\n%s", err, out)
	}
	if got := forge.Ref("refs/heads/alice/feature"); got != seeded {
		t.Fatalf("forge alice/feature moved to %s", got)
	}
}

// The branches a run created are read from its forge-confirmed creations
// only: a git_gateway_pushed event whose old is the zero object id. An update
// the forge confirmed, or a creation it did not, names no branch the run owns.
func TestRunGitGateway_CreatedRefsAreTheConfirmedCreations(t *testing.T) {
	r, st := gatewayRunner(t)
	ctx := context.Background()
	zero := strings.Repeat("0", 40)
	one := strings.Repeat("1", 40)
	for _, ev := range []store.Event{
		{Type: store.EventGitGatewayPushed, Data: map[string]any{"ref": "refs/heads/feature", "old": zero, "new": one}},
		{Type: store.EventGitGatewayPushed, Data: map[string]any{"ref": "refs/heads/feature", "old": one, "new": one}},
		{Type: store.EventGitGatewayPushed, Data: map[string]any{"ref": "refs/heads/alice/feature", "old": one, "new": one}},
		{Type: store.EventGitGatewayNotPushed, Data: map[string]any{"ref": "refs/heads/declined", "old": zero, "new": one}},
		{Type: store.EventGitGatewayRefused, Data: map[string]any{"ref": "refs/heads/refused", "old": zero, "new": one}},
	} {
		if _, err := st.AppendEvent(ctx, gwRunID, ev); err != nil {
			t.Fatal(err)
		}
	}
	got, err := r.gitGatewayCreatedRefs(ctx, gwRunID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"refs/heads/feature"}) {
		t.Fatalf("created refs = %q, want only refs/heads/feature", got)
	}
}
