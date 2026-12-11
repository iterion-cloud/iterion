package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const (
	cloneBundleTenant = "team-clone"
	cloneBundleRunID  = "run-clone-bundle"
)

// privateGitForge is a private https forge (git smart-HTTP behind Basic
// oauth2:<cloneCredTestToken>) with one branch, main. Unlike lfsForge it
// needs git alone, so the witnesses below never skip where git-lfs is
// missing.
type privateGitForge struct {
	url string
	mu  sync.Mutex
	log []string
}

func (f *privateGitForge) logs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func newPrivateGitForge(t *testing.T) *privateGitForge {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	tmp := t.TempDir()
	root := filepath.Join(tmp, "srv")
	origin := filepath.Join(root, "o", "r.git")
	if err := os.MkdirAll(filepath.Dir(origin), 0o755); err != nil {
		t.Fatalf("mkdir the forge root: %v", err)
	}
	gitOut(t, tmp, "init", "--quiet", "--bare", "--initial-branch=main", origin)
	seed := filepath.Join(tmp, "seed")
	gitOut(t, tmp, "clone", "--quiet", origin, seed)
	gitOut(t, seed, "config", "user.email", "t@test.invalid")
	gitOut(t, seed, "config", "user.name", "t")
	writeTestFile(t, filepath.Join(seed, "README"), "baseline\n")
	gitOut(t, seed, "add", "README")
	gitOut(t, seed, "commit", "--quiet", "-m", "baseline")
	gitOut(t, seed, "push", "--quiet", "origin", "HEAD:main")

	f := &privateGitForge{}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+cloneCredTestToken))
	backend := &cgi.Handler{Path: realGit, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ok := req.Header.Get("Authorization") == wantAuth
		f.mu.Lock()
		f.log = append(f.log, fmt.Sprintf("%s %s authed=%v", req.Method, req.URL.Path, ok))
		f.mu.Unlock()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
			http.Error(w, "auth required", http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL + "/o/r.git"

	ca := filepath.Join(tmp, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatalf("write the stand-in's CA: %v", err)
	}
	home := filepath.Join(tmp, "home")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatalf("mkdir the scratch HOME: %v", err)
	}
	writeTestFile(t, filepath.Join(home, ".gitconfig"), "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_SSL_CAINFO", ca)
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	t.Setenv("GIT_CONFIG_PARAMETERS", "")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	return f
}

// sealCloneBundle seals b for the run as the publisher does (per-run DEK)
// and answers a runner reading it from its own record store.
func sealCloneBundle(t *testing.T, b secrets.RunBundle, gen *secrets.MemoryGenericSecretStore) (*Runner, *queue.RunMessage) {
	t.Helper()
	dek, err := secrets.NewRunBundleDEK()
	if err != nil {
		t.Fatal(err)
	}
	dekSealer, err := secrets.NewAESGCMSealer(dek)
	if err != nil {
		t.Fatal(err)
	}
	sealed, keyID, err := secrets.SealRunBundle(dekSealer, cloneBundleTenant, "", cloneBundleRunID, b)
	if err != nil {
		t.Fatalf("seal the run bundle: %v", err)
	}
	runs := secrets.NewMemoryRunSecretsStore()
	if err := runs.Put(store.WithTenant(context.Background(), cloneBundleTenant), secrets.RunSecretsRecord{
		ID: "ref-clone", TenantID: cloneBundleTenant, RunID: cloneBundleRunID, KeyID: keyID, SealedBundle: sealed,
		CreatedAt: time.Now().Add(-90 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	r, _ := forgeRunner(t)
	r.cfg.Logger = iterlog.Nop()
	r.cfg.RunSecrets = runs
	if gen != nil {
		sealer, err := secrets.NewAESGCMSealerFromBase64("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
		if err != nil {
			t.Fatal(err)
		}
		r.cfg.Sealer, r.cfg.GenericSecrets = sealer, gen
	}
	return r, &queue.RunMessage{RunID: cloneBundleRunID, TenantID: cloneBundleTenant, SecretsRef: "ref-clone", BundleDEK: dek}
}

// injectClone opens the bundle the way executeRun does.
func injectClone(t *testing.T, r *Runner, msg *queue.RunMessage) context.Context {
	t.Helper()
	ctx, cleanup, err := r.injectCredentials(context.Background(), msg)
	if cleanup != nil {
		t.Cleanup(cleanup)
	}
	if err != nil {
		t.Fatalf("injectCredentials: %v", err)
	}
	return ctx
}

func mustOrigin(t *testing.T, raw string) string {
	t.Helper()
	o, err := secrets.CanonicalOrigin(raw)
	if err != nil {
		t.Fatalf("origin of %s: %v", raw, err)
	}
	return o
}

// A bundle's CloneCredential is the token git clones with: the clone through
// prepareRepoWorkspace on the private forge succeeds with it.
func TestTheRunnerClonesWithTheBundleCloneCredential(t *testing.T) {
	forge := newPrivateGitForge(t)
	r, msg := sealCloneBundle(t, secrets.RunBundle{
		CloneCredential: &secrets.CloneCredential{
			Name: "forge_token", Token: cloneCredTestToken, Origins: []string{mustOrigin(t, forge.url)},
		},
	}, nil)
	ctx := injectClone(t, r, msg)
	msg.RepoURL, msg.RepoSHA = forge.url, "main"
	if _, _, err := r.prepareRepoWorkspace(ctx, msg); err != nil {
		log := forge.logs()
		t.Fatalf("prepareRepoWorkspace with a bound clone credential: %v\nthe forge saw:\n%s", err, strings.Join(log, "\n"))
	}
}

// A redelivered run re-reads its clone credential from the record it names
// before the clone: the launch snapshot is an expired token the forge
// refuses, the record holds the live one.
func TestARedeliveryRefreshesTheCloneCredentialFromItsRecord(t *testing.T) {
	forge := newPrivateGitForge(t)
	gen := secrets.NewMemoryGenericSecretStore()
	sealer, err := secrets.NewAESGCMSealerFromBase64("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	if err != nil {
		t.Fatal(err)
	}
	id := secrets.NewGenericSecretID()
	sealedRec, err := secrets.SealGenericSecret(sealer, id, []byte(cloneCredTestToken))
	if err != nil {
		t.Fatal(err)
	}
	if err := gen.Create(store.WithTenant(context.Background(), cloneBundleTenant), secrets.GenericSecret{
		ID: id, TenantID: cloneBundleTenant, ScopeTeamID: cloneBundleTenant, Name: "forge_token", SealedSecret: sealedRec,
	}); err != nil {
		t.Fatal(err)
	}
	r, msg := sealCloneBundle(t, secrets.RunBundle{
		CloneCredential: &secrets.CloneCredential{
			Name: "forge_token", Token: redeliveryExpiredTok, Ref: id, Origins: []string{mustOrigin(t, forge.url)},
		},
	}, gen)
	ctx := injectClone(t, r, msg)
	msg.RepoURL, msg.RepoSHA = forge.url, "main"
	if _, _, err := r.prepareRepoWorkspace(ctx, msg); err != nil {
		log := forge.logs()
		t.Fatalf("prepareRepoWorkspace on a redelivery whose clone credential record is live: %v\nthe forge saw:\n%s", err, strings.Join(log, "\n"))
	}
}

// A repository URL whose origin is not one the clone credential is bound to
// is refused before git runs: the stand-in forge sees no request, though the
// bundle carries no generic host lock at all. The control on the same
// forge, bound to its origin, reaches it.
func TestACloneOutsideTheCloneCredentialOriginsIsRefusedBeforeTheClone(t *testing.T) {
	t.Run("outside the origins: refused", func(t *testing.T) {
		forge := newStandInForge(t)
		r, msg := sealCloneBundle(t, secrets.RunBundle{
			CloneCredential: &secrets.CloneCredential{
				Name: "forge_token", Token: cloneCredTestToken, Origins: []string{"https://gitlab.real.example"},
			},
		}, nil)
		ctx := injectClone(t, r, msg)
		msg.RepoURL, msg.RepoSHA = forge.url("https"), "main"
		_, _, err := r.prepareRepoWorkspace(ctx, msg)
		if !errors.Is(err, ErrCloneHostOutsideCredentialLock) {
			t.Fatalf("prepareRepoWorkspace = %v, want ErrCloneHostOutsideCredentialLock", err)
		}
		if n := forge.attempts(t); n != 0 {
			t.Fatalf("the refused clone reached the forge %d time(s)", n)
		}
	})
	t.Run("on its origin: reaches the forge", func(t *testing.T) {
		forge := newStandInForge(t)
		r, msg := sealCloneBundle(t, secrets.RunBundle{
			CloneCredential: &secrets.CloneCredential{
				Name: "forge_token", Token: cloneCredTestToken, Origins: []string{"https://gitlab.real.example", mustOrigin(t, forge.url("https"))},
			},
		}, nil)
		ctx := injectClone(t, r, msg)
		msg.RepoURL, msg.RepoSHA = forge.url("https"), "main"
		_, _, err := r.prepareRepoWorkspace(ctx, msg)
		if errors.Is(err, ErrCloneHostOutsideCredentialLock) {
			t.Fatalf("a clone on the credential's own origin was refused: %v", err)
		}
		if n := forge.attempts(t); n == 0 {
			t.Fatalf("the clone on the credential's origin never reached the stand-in forge (err = %v)", err)
		}
	})
}

// A bundle carrying a clone credential name among its generic secrets — what
// a publisher that still mounted the forge token sealed — is refused at
// claim, before any consumer reads it: the token would otherwise be mounted
// into the run. Each generic map is refused on its own; a bundle carrying
// only an unrelated generic secret beside its clone credential opens.
func TestTheRunnerRefusesABundleCarryingTheCloneCredentialAsAGenericSecret(t *testing.T) {
	clone := &secrets.CloneCredential{Name: "forge_token", Token: cloneCredTestToken, Origins: []string{"https://gitlab.example"}}
	for _, tc := range []struct {
		name    string
		b       secrets.RunBundle
		refused bool
	}{
		{"forge_token value", secrets.RunBundle{GenericSecrets: map[string]string{"forge_token": "mounted"}, CloneCredential: clone}, true},
		{"gitlab_token ref", secrets.RunBundle{GenericSecretRefs: map[string]string{"gitlab_token": "id"}}, true},
		{"github_token hosts", secrets.RunBundle{GenericSecretHosts: map[string][]string{"github_token": {"github.com"}}}, true},
		{"an unrelated secret", secrets.RunBundle{GenericSecrets: map[string]string{"api_token": "v"}, CloneCredential: clone}, false},
	} {
		r, msg := sealRawCloneBundle(t, tc.b)
		_, cleanup, err := r.injectCredentials(context.Background(), msg)
		if cleanup != nil {
			cleanup()
		}
		if got := errors.Is(err, secrets.ErrCloneCredentialAsGenericSecret); got != tc.refused {
			t.Fatalf("%s: injectCredentials = %v, want refused=%v", tc.name, err, tc.refused)
		}
		if !tc.refused && err != nil {
			t.Fatalf("%s: injectCredentials = %v", tc.name, err)
		}
	}
}

// sealRawCloneBundle seals b under the run's DEK the way an older publisher
// did — without SealRunBundle's own checks — and answers a runner reading it.
func sealRawCloneBundle(t *testing.T, b secrets.RunBundle) (*Runner, *queue.RunMessage) {
	t.Helper()
	dek, err := secrets.NewRunBundleDEK()
	if err != nil {
		t.Fatal(err)
	}
	dekSealer, err := secrets.NewAESGCMSealer(dek)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := dekSealer.Seal(body, secrets.RunBundleAAD(cloneBundleTenant, "", cloneBundleRunID))
	if err != nil {
		t.Fatal(err)
	}
	runs := secrets.NewMemoryRunSecretsStore()
	if err := runs.Put(store.WithTenant(context.Background(), cloneBundleTenant), secrets.RunSecretsRecord{
		ID: "ref-raw", TenantID: cloneBundleTenant, RunID: cloneBundleRunID, KeyID: secrets.DEKKeyID, SealedBundle: sealed,
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{Logger: iterlog.Nop(), RunSecrets: runs}}
	return r, &queue.RunMessage{RunID: cloneBundleRunID, TenantID: cloneBundleTenant, SecretsRef: "ref-raw", BundleDEK: dek}
}
