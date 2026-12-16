package runview

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy/gitproxytest"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// mergeEgressFixture keeps the test's own connects direct, whatever proxy
// its environment names, and stands in GIT_SSL_NO_VERIFY for the publicly
// trusted certificate a real forge carries.
func mergeEgressFixture(t *testing.T) {
	t.Helper()
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "ftp_proxy", "FTP_PROXY", "all_proxy", "ALL_PROXY"} {
		t.Setenv(k, "")
	}
	t.Setenv("GIT_SSL_NO_VERIFY", "1")
	t.Setenv(mergeAllowPrivateEnv, "")
}

// servedForge seeds a forge and serves it over git's smart HTTP protocol,
// adding a packfile-uris section naming uri to its fetch responses when uri
// is not empty. It returns the server, the forge's path on it, the storage
// branch and its tip, and the count of responses that carried the section.
func servedForge(t *testing.T, uri string, useTLS bool) (srvPort, path, storageBranch, storageSHA string, injected func() int32) {
	t.Helper()
	bareURL, storageBranch, storageSHA := seedForge(t)
	bare := strings.TrimPrefix(bareURL, "file://")
	srv, n := gitproxytest.GitOrigin(t, filepath.Dir(bare), uri, useTLS)
	return gitproxytest.Port(t, srv), "/" + filepath.Base(bare), storageBranch, storageSHA, n.Load
}

// A packfile URI the forge adds to its fetch response names another host:
// the merge's clone reaches it only through the merge's proxy, whose
// allowlist holds the forge's host alone, so the other host receives no
// connection. The forge is named localhost, which the system resolver also
// answers, so a clone that skipped the proxy would still reach it; the
// merge's own resolver maps the name to the loopback address the forge
// listens on, since a host may answer localhost with ::1 first.
func TestRepoTargetedMerge_PackfileURIsReachOnlyTheForgeHost(t *testing.T) {
	mergeEgressFixture(t)
	addr, conns := gitproxytest.TCPCanary(t)
	port, path, branch, sha, injected := servedForge(t, "http://"+addr+"/x.pack", false)
	svc, runID := seedRepoTargetedRun(t, t.TempDir(), "http://localhost:"+port+path, branch, sha)
	svc.mergeResolver = gitproxytest.Resolver{"localhost": "127.0.0.1"}

	_, err := svc.PerformMergeCtx(context.Background(), runID, MergeRequest{Strategy: store.MergeStrategyMerge})
	if injected() == 0 {
		t.Fatalf("the forge never served a packfile-uris section (%v): the test proves nothing", err)
	}
	if n := conns.Load(); n != 0 {
		t.Fatalf("the packfile URI's host received %d connection(s)", n)
	}
	if err == nil {
		t.Fatal("the merge succeeded without the clone's packfile")
	}
}

// A cloud merge reaches its forge through the proxy: the forge is named by a
// host no DNS carries, which only the merge's resolver answers, so the clone,
// the fetch and the push succeed only through the proxy. The private-host
// hatch is open, since the forge is on loopback.
func TestRepoTargetedMerge_CloudMergesThroughTheProxy(t *testing.T) {
	mergeEgressFixture(t)
	t.Setenv(mergeAllowPrivateEnv, "1")
	port, path, branch, sha, _ := servedForge(t, "", true)
	svc, runID := seedRepoTargetedRun(t, t.TempDir(), "https://git.forge.test:"+port+path, branch, sha)
	WithStrictMergeEgress()(svc)
	svc.mergeResolver = gitproxytest.Resolver{"git.forge.test": "127.0.0.1"}

	res, err := svc.PerformMergeCtx(context.Background(), runID, MergeRequest{Strategy: store.MergeStrategyMerge})
	if err != nil {
		t.Fatalf("PerformMergeCtx: %v", err)
	}
	if res.MergeStatus != store.MergeStatusMerged {
		t.Fatalf("merge status = %q, want merged", res.MergeStatus)
	}
}

// A cloud merge reaches a forge at a public address only: a forge on
// loopback receives no connection, and the refusal names the operator's
// hatch.
func TestRepoTargetedMerge_CloudRefusesAPrivateForge(t *testing.T) {
	mergeEgressFixture(t)
	for _, host := range []string{"localhost", "127.0.0.1", "git.loop.test"} {
		t.Run(host, func(t *testing.T) {
			addr, conns := gitproxytest.TCPCanary(t)
			_, port, _ := net.SplitHostPort(addr)
			svc, runID := seedRepoTargetedRun(t, t.TempDir(), "https://"+host+":"+port+"/o/r.git", "iterion/run-test", strings.Repeat("a", 40))
			WithStrictMergeEgress()(svc)
			svc.mergeResolver = gitproxytest.Resolver{"git.loop.test": "127.0.0.1", "localhost": "127.0.0.1"}
			_, err := svc.PerformMergeCtx(context.Background(), runID, MergeRequest{Strategy: store.MergeStrategyMerge})
			if err == nil {
				t.Fatal("a cloud merge reached a forge on loopback")
			}
			if n := conns.Load(); n != 0 {
				t.Fatalf("the loopback forge received %d connection(s)", n)
			}
			if !strings.Contains(err.Error(), mergeAllowPrivateEnv) {
				t.Fatalf("err = %v, want the refusal to name %s", err, mergeAllowPrivateEnv)
			}
		})
	}
}

// A cloud merge reaches its forge over https only: a file URL is refused
// before git runs, so the forge it names is never merged into.
func TestRepoTargetedMerge_CloudRefusesANonHTTPSForge(t *testing.T) {
	mergeEgressFixture(t)
	bareURL, branch, sha := seedForge(t)
	svc, runID := seedRepoTargetedRun(t, t.TempDir(), bareURL, branch, sha)
	WithStrictMergeEgress()(svc)
	_, err := svc.PerformMergeCtx(context.Background(), runID, MergeRequest{Strategy: store.MergeStrategyMerge})
	if err == nil {
		t.Fatal("a cloud merge reached a forge named by a file URL")
	}
	if !strings.Contains(err.Error(), "https") {
		t.Fatalf("err = %v, want the refusal to name the https rule", err)
	}
	bare := strings.TrimPrefix(bareURL, "file://")
	if out := tgit(t, bare, "rev-parse", "trunk"); out == sha {
		t.Fatal("the forge's trunk advanced to the storage commit")
	}
}

// The merge offers the forge none of this host's credentials: a .netrc in
// the server's HOME granting the forge's host a login is not read, an
// askpass program the server's environment names never runs, and neither
// does a credential helper or extra header the environment hands git as
// config. The forge asks for credentials, so any of them would be used if
// it were reachable. The forge is named by a host no DNS carries, which only
// the merge's resolver answers.
func TestRepoTargetedMerge_OffersNoHostCredential(t *testing.T) {
	const forgeHost = "git.merge.test"
	mergeEgressFixture(t)
	cases := []struct {
		name  string
		setup func(t *testing.T) (ran string)
	}{
		{"netrc", func(t *testing.T) string {
			t.Setenv("HOME", gitproxytest.NetrcHome(t, forgeHost))
			return ""
		}},
		{"GIT_ASKPASS", func(t *testing.T) string {
			program, ran := gitproxytest.AskpassCanary(t)
			t.Setenv("GIT_ASKPASS", program)
			return ran
		}},
	}
	// A credential the server's environment hands git as config.
	for _, c := range gitproxytest.AmbientConfigCredentials() {
		cases = append(cases, struct {
			name  string
			setup func(t *testing.T) (ran string)
		}{c.Name, c.Set})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ran := tc.setup(t)
			srv, requests, authorized := gitproxytest.ChallengeOrigin(t, false)
			svc, runID := seedRepoTargetedRun(t, t.TempDir(), "http://"+forgeHost+":"+gitproxytest.Port(t, srv)+"/o/r.git", "iterion/run-test", strings.Repeat("a", 40))
			svc.mergeResolver = gitproxytest.Resolver{forgeHost: "127.0.0.1"}
			_, err := svc.PerformMergeCtx(context.Background(), runID, MergeRequest{Strategy: store.MergeStrategyMerge})
			if requests.Load() == 0 {
				t.Fatalf("the forge was never reached (%v): the test proves nothing", err)
			}
			if n := authorized.Load(); n != 0 {
				t.Fatalf("the forge received %d request(s) carrying a credential of this host", n)
			}
			if ran != "" {
				if _, serr := os.Stat(ran); serr == nil {
					t.Fatal("the credential program of the server's environment ran")
				}
			}
		})
	}
}
