package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/gitgateway"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// gatewaySpecDriver records the spec the engine prepares and the RunInfo it
// starts with, and advertises its per-run listeners on loopback, where a host
// git can reach them. stop refuses Start once both are recorded.
type gatewaySpecDriver struct {
	*podDriver
	stop bool
	spec *sandbox.Spec
	info *sandbox.RunInfo
}

func (d *gatewaySpecDriver) ProxyConfig() (string, string, error) {
	return "127.0.0.1:0", "127.0.0.1", nil
}

func (d *gatewaySpecDriver) Prepare(_ context.Context, spec sandbox.Spec) (sandbox.PreparedSpec, error) {
	d.spec = &spec
	return stallingPrepared{spec: spec}, nil
}

func (d *gatewaySpecDriver) Start(ctx context.Context, p sandbox.PreparedSpec, info sandbox.RunInfo) (sandbox.Run, error) {
	d.info = &info
	if d.stop {
		return nil, errCanaryStop
	}
	return d.podDriver.Start(ctx, p, info)
}

// gatewayForgeToken stands for the run's forge token: the host holds it, the
// container must never see it.
const gatewayForgeToken = "forge-token-the-container-must-never-see-0123456789"

// gatewayBearer is the per-run bearer the container's git presents.
const gatewayBearer = "gateway-bearer-of-the-run-0123456789abcdef0123456789"

func gatewaySandboxParams(t *testing.T, d *gatewaySpecDriver, trust store.RunTrust, gw *SandboxGitGateway, env map[string]string) SandboxParams {
	t.Helper()
	return SandboxParams{
		Workflow: &ir.Workflow{
			Name:    "wf",
			Nodes:   map[string]ir.Node{"a": &ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}}},
			Sandbox: &ir.SandboxSpec{Mode: "inline", Image: "example.invalid/sbx:test", HostState: "none", Env: env},
		},
		RunID:         "run-git-gateway",
		WorkspacePath: t.TempDir(),
		Trust:         trust,
		GitGateway:    gw,
		Drivers:       map[string]sandbox.DriverConstructor{"docker": func() (sandbox.Driver, error) { return d, nil }},
		Logger:        iterlog.Nop(),
		EmitEvent:     func(store.EventType, map[string]any) error { return nil },
	}
}

// gatewayCredsCtx is a context whose run credentials hold the forge token as
// the bundle's clone credential, the way the runner's run context does.
func gatewayCredsCtx() context.Context {
	return secrets.WithCredentials(context.Background(), secrets.Credentials{
		Clone: &secrets.CloneCredential{Name: "forge_token", Token: gatewayForgeToken, Origins: []string{"https://forge.example.test"}},
	})
}

// gitConfigEntries reads the GIT_CONFIG_COUNT entries of env, in order.
func gitConfigEntries(t *testing.T, env map[string]string) [][2]string {
	t.Helper()
	n, err := strconv.Atoi(env["GIT_CONFIG_COUNT"])
	if err != nil {
		t.Fatalf("GIT_CONFIG_COUNT=%q is not a number: %v", env["GIT_CONFIG_COUNT"], err)
	}
	out := make([][2]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, [2]string{env[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)], env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)]})
	}
	return out
}

// A trusted sandboxed run's container git reaches its repository through the
// gateway: the gateway's entries come AFTER the gpgsign suppression and the
// workflow's own entries, rewrite the repository URL with and without its
// `.git`, carry the per-run bearer, and the gateway's host lands in NO_PROXY
// (HostGatewayAlias). Not one byte of the forge token is in the spec, its
// secret files, its mounts or the RunInfo.
func TestSandboxGitGateway_TheTrustedContainerReachesTheRepoThroughTheGateway(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_MODE", "local")
	const repoURL = "https://forge.example.test/org/repo.git"
	for _, row := range []struct {
		name string
		env  map[string]string
		// first is the index the gateway's entries start at; before lists
		// the entries that must stay in place ahead of them.
		first  int
		before [][2]string
	}{
		{"gpgsign only", nil, 1, [][2]string{{"commit.gpgsign", "false"}}},
		{"the workflow's own entries", map[string]string{
			"GIT_CONFIG_COUNT": "2",
			"GIT_CONFIG_KEY_0": "core.autocrlf", "GIT_CONFIG_VALUE_0": "false",
			"GIT_CONFIG_KEY_1": "pull.rebase", "GIT_CONFIG_VALUE_1": "true",
		}, 2, [][2]string{{"core.autocrlf", "false"}, {"pull.rebase", "true"}}},
	} {
		t.Run(row.name, func(t *testing.T) {
			d := &gatewaySpecDriver{podDriver: &podDriver{root: t.TempDir()}, stop: true}
			gw := &SandboxGitGateway{Handler: http.NotFoundHandler(), Bearer: gatewayBearer, RepoURL: repoURL}
			_, err := resolveAndStartSandbox(gatewayCredsCtx(), gatewaySandboxParams(t, d, store.RunTrustDefault, gw, row.env))
			if !errors.Is(err, errCanaryStop) || d.spec == nil || d.info == nil {
				t.Fatalf("resolveAndStartSandbox = %v, want the canary driver's refusal at Start — the wiring did not reach Start, so this row proves nothing", err)
			}
			entries := gitConfigEntries(t, d.spec.Env)
			if len(entries) != row.first+3 {
				t.Fatalf("GIT_CONFIG entries = %q, want %d ahead of the gateway's 3", entries, row.first)
			}
			for i, want := range row.before {
				if entries[i] != want {
					t.Fatalf("GIT_CONFIG entry %d = %q, want %q kept ahead of the gateway's", i, entries[i], want)
				}
			}
			gwEntries := entries[row.first:]
			base := strings.TrimSuffix(gwEntries[2][0], "/.extraHeader")
			base = strings.TrimPrefix(base, "http.")
			if !strings.HasPrefix(base, "http://127.0.0.1:") {
				t.Fatalf("gateway entries %q do not name the advertised listener http://127.0.0.1:<port>", gwEntries)
			}
			want := [][2]string{
				{"url." + base + "/r/0.git.insteadOf", repoURL},
				{"url." + base + "/r/0.git.insteadOf", strings.TrimSuffix(repoURL, ".git")},
				{"http." + base + "/.extraHeader", "Authorization: Bearer " + gatewayBearer},
			}
			for i := range want {
				if gwEntries[i] != want[i] {
					t.Fatalf("gateway GIT_CONFIG entry %d = %q, want %q", row.first+i, gwEntries[i], want[i])
				}
			}
			if !d.info.HostGatewayAlias {
				t.Fatal("RunInfo.HostGatewayAlias = false: the gateway's host is not in the container's NO_PROXY, so a proxied run sends its git to the egress proxy")
			}
			assertNoForgeToken(t, d.spec, d.info)
		})
	}
}

// assertNoForgeToken fails when any byte sequence of the forge token reaches
// what the driver renders into the container.
func assertNoForgeToken(t *testing.T, spec *sandbox.Spec, info *sandbox.RunInfo) {
	t.Helper()
	var where []string
	for k, v := range spec.Env {
		if strings.Contains(k+"="+v, gatewayForgeToken) {
			where = append(where, "env "+k)
		}
	}
	for _, m := range spec.Mounts {
		if strings.Contains(m, gatewayForgeToken) {
			where = append(where, "mount "+m)
		}
	}
	if strings.Contains(fmt.Sprintf("%+v", spec.SecretFiles), gatewayForgeToken) {
		where = append(where, "secret files")
	}
	if strings.Contains(fmt.Sprintf("%+v", *info), gatewayForgeToken) {
		where = append(where, "RunInfo")
	}
	if len(where) > 0 {
		t.Fatalf("the forge token reaches the container through %v", where)
	}
}

// An untrusted run is handed a gateway and binds none of it: no listener, no
// GIT_CONFIG entry, no host-gateway alias. Its container never reaches the
// forge (ADR-162 decision 6).
func TestSandboxGitGateway_AnUntrustedRunGetsNoGateway(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_MODE", "local")
	var served atomic.Int32
	d := &gatewaySpecDriver{podDriver: &podDriver{root: t.TempDir()}, stop: true}
	gw := &SandboxGitGateway{
		Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served.Add(1) }),
		Bearer:  gatewayBearer, RepoURL: "https://forge.example.test/org/repo.git",
	}
	_, err := resolveAndStartSandbox(gatewayCredsCtx(), gatewaySandboxParams(t, d, store.RunTrustFork, gw, nil))
	if !errors.Is(err, errCanaryStop) || d.spec == nil || d.info == nil {
		t.Fatalf("resolveAndStartSandbox = %v, want the canary driver's refusal at Start — the wiring did not reach Start, so this row proves nothing", err)
	}
	for k, v := range d.spec.Env {
		if strings.Contains(v, "/r/0.git") || strings.Contains(v, gatewayBearer) || strings.Contains(k, "insteadOf") {
			t.Fatalf("untrusted run's container env carries a git gateway entry: %s=%s", k, v)
		}
		if strings.HasPrefix(k, "GIT_CONFIG_KEY_") && (strings.Contains(v, ".insteadOf") || strings.Contains(v, ".extraHeader")) {
			t.Fatalf("untrusted run's container env carries a git gateway entry: %s=%s", k, v)
		}
	}
	if d.info.HostGatewayAlias {
		t.Fatal("untrusted run handed the host-gateway alias for a gateway it must not have")
	}
	assertNoForgeToken(t, d.spec, d.info)
}

// The container's git as the runtime configures it, end to end: a host git
// carrying the spec's env clones the run's repository URL through the bound
// gateway listener, pushes a feature branch to the forge, and gets an `ng`
// for the default branch, which the forge never receives. The listener dies
// with the sandbox.
func TestSandboxGitGateway_ARealPushGoesThroughTheBoundGateway(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_MODE", "local")
	forge := gittest.NewForge(t, gatewayForgeToken)
	forge.Seed()
	var refused atomic.Int32
	gw, err := gitgateway.New(gitgateway.Config{
		RepoURL:       forge.URL(),
		DefaultBranch: "main",
		Allowance:     gitgateway.Allowance{Mode: gitgateway.ModeBranches},
		Token:         func() (string, error) { return gatewayForgeToken, nil },
		Transport:     &http.Transport{},
		ScratchDir:    t.TempDir(),
		Bearer:        gatewayBearer,
		Events: func(e gitgateway.Event) {
			if e.Kind == gitgateway.EventRefused {
				refused.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := &gatewaySpecDriver{podDriver: &podDriver{root: t.TempDir()}}
	active, err := resolveAndStartSandbox(gatewayCredsCtx(), gatewaySandboxParams(t, d, store.RunTrustDefault,
		&SandboxGitGateway{Handler: gw, Bearer: gw.Bearer(), RepoURL: forge.URL()}, nil))
	if err != nil {
		t.Fatalf("resolveAndStartSandbox: %v", err)
	}
	shut := false
	defer func() {
		if !shut {
			active.shutdown(context.Background(), nil)
		}
	}()
	if active.gitGatewayListener == nil {
		t.Fatal("the active sandbox owns no git gateway listener")
	}

	git := func(dir string, args ...string) (string, error) {
		cmd := gittest.Cmd(dir, args...)
		for k, v := range d.spec.Env {
			if strings.HasPrefix(k, "GIT_CONFIG_") {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		cmd.Env = append(cmd.Env, "HOME="+home, "GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := git("", "clone", "--quiet", forge.URL(), clone); err != nil {
		t.Fatalf("clone %s through the rendered env: %v\n%s", forge.URL(), err, out)
	}
	if err := os.WriteFile(filepath.Join(clone, "work"), []byte("work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := git(clone, "add", "work"); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if out, err := git(clone, "commit", "--quiet", "-m", "work"); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	head, err := git(clone, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	head = strings.TrimSpace(head)
	if out, err := git(clone, "push", "origin", "HEAD:refs/heads/feature"); err != nil {
		t.Fatalf("push of a feature branch through the gateway: %v\n%s", err, out)
	}
	if got := forge.Ref("refs/heads/feature"); got != head {
		t.Fatalf("forge refs/heads/feature = %q after the push, want %s", got, head)
	}
	mainBefore := forge.Ref("refs/heads/main")
	out, err := git(clone, "push", "--porcelain", "origin", "HEAD:refs/heads/main")
	if err == nil {
		t.Fatalf("push to the default branch succeeded through the gateway:\n%s", out)
	}
	if !strings.Contains(out, "!\tHEAD:refs/heads/main\t[remote rejected] (iterion gateway:") {
		t.Fatalf("push to the default branch was not refused in-protocol by the gateway (want an `ng` relayed as [remote rejected] (iterion gateway: …)):\n%s", out)
	}
	if got := forge.Ref("refs/heads/main"); got != mainBefore {
		t.Fatalf("forge main moved to %s after a refused push", got)
	}
	if refused.Load() == 0 {
		t.Fatal("the gateway recorded no refusal event for the default-branch push")
	}
	for _, line := range forge.Requests() {
		if strings.Contains(line, gatewayBearer) {
			t.Fatalf("the per-run bearer reached the forge: %s", line)
		}
	}

	active.shutdown(context.Background(), nil)
	shut = true
	if out, err := git(clone, "fetch", "--quiet", "origin"); err == nil {
		t.Fatalf("fetch through the gateway succeeded after the sandbox shut down — the listener outlived it:\n%s", out)
	}
}

// A subbot child pushes through its parent's gateway, which enforces the
// parent's allowance: a child sealed a wider allowance is refused adoption
// before it touches the sandbox; the same allowance, and none, adopt.
func TestSandboxGitGateway_AChildWiderThanItsParentIsRefusedAdoption(t *testing.T) {
	parent := secrets.GitPushAllowance{Mode: secrets.GitPushStateRef, Ref: "refs/heads/iterion/state/feed-watch", DefaultBranch: "main"}
	for _, row := range []struct {
		name   string
		child  secrets.GitPushAllowance
		refuse bool
	}{
		{"wider mode", secrets.GitPushAllowance{Mode: secrets.GitPushBranches, DefaultBranch: "main"}, true},
		{"another ref", secrets.GitPushAllowance{Mode: secrets.GitPushStateRef, Ref: "refs/heads/iterion/state/other", DefaultBranch: "main"}, true},
		{"the same allowance", parent, false},
		{"none", secrets.GitPushAllowance{Mode: secrets.GitPushNone}, false},
		{"unset", secrets.GitPushAllowance{}, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			st := tmpStore(t)
			workDir := t.TempDir()
			fake := &sharedFakeRun{}
			exec := &sandboxCapturingExecutor{stubExecutor: newStubExecutor()}
			e := New(&ir.Workflow{Name: "child", Nodes: map[string]ir.Node{}}, st, exec,
				WithWorkDir(workDir),
				WithParentRunID("run-parent"),
				WithGitPushAllowance(row.child),
				WithSharedSandbox(&SharedSandbox{Run: fake, WorkspaceFolder: t.TempDir(), GitPush: parent}),
			)
			e.resourceScope = &runResourceScope{path: workDir, borrowed: true, owned: map[string]string{}}
			ctx := context.Background()
			if _, err := st.CreateRun(ctx, "run-child", "child", nil); err != nil {
				t.Fatal(err)
			}
			cleanup, err := e.startSandbox(ctx, "run-child", workDir, "", nil)
			if cleanup != nil {
				defer cleanup()
			}
			if row.refuse {
				if err == nil || !strings.Contains(err.Error(), "git push allowance") {
					t.Fatalf("startSandbox = %v, want the child refused for a push allowance wider than its parent's", err)
				}
				if exec.sandbox != nil {
					t.Fatal("the refused child was handed the parent's sandbox")
				}
				return
			}
			if err != nil {
				t.Fatalf("startSandbox: %v", err)
			}
			if exec.sandbox != fake {
				t.Fatal("the child within its parent's allowance did not adopt the parent's sandbox")
			}
			if e.activeShare == nil || e.activeShare.GitPush != parent {
				t.Fatalf("activeShare.GitPush = %+v, want the parent's %+v carried on to grandchildren", e.activeShare, parent)
			}
		})
	}
}

// The sandbox a run starts carries the run's own allowance to the children
// that adopt it.
func TestSandboxGitGateway_TheSandboxCarriesTheRunsAllowanceToItsChildren(t *testing.T) {
	a := secrets.GitPushAllowance{Mode: secrets.GitPushBranches, DefaultBranch: "main"}
	e := New(&ir.Workflow{Name: "parent", Nodes: map[string]ir.Node{}}, tmpStore(t), newStubExecutor(), WithGitPushAllowance(a))
	e.pinSandbox(&activeSandbox{run: &sharedFakeRun{}}, false)
	if e.activeShare == nil || e.activeShare.GitPush != a {
		t.Fatalf("activeShare = %+v, want GitPush %+v", e.activeShare, a)
	}
}
