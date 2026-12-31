package runner

// The runner's forge-facing git commands run in a repository the runner owns
// (newForgeRepo), on the run clone's objects: whatever the run wrote into the
// clone's configuration — .git/config, config.worktree, include files,
// .lfsconfig, hooks — none of it is read. Whatever the configuration names,
// (1) no program it names starts, (2) the run's Authorization header reaches
// the validated forge origin only, and (3) the ref still lands on the
// validated forge: the clone's configuration can neither divert the push nor
// stop it.
//
// Each row writes one configuration into the clone AFTER prepareRepoWorkspace
// and BEFORE the runner's gesture, pointing either at a marker program (a
// script that only creates a file) or at a decoy origin (a second local server
// that records every request and its Authorization header), then drives the
// real path and reads three facts: did a marker run, did the decoy receive an
// Authorization header, did the forge receive the run's ref. A row passes when
// nothing ran, nothing reached the decoy, and the ref landed (PASS) — or, on
// the one row whose refusal is a precondition of its own (git-lfs absent from
// PATH), that it was refused (REFUSED) with nothing run or leaked.
//
// Forge doubles: "rewrite" is the package's recordingGitForge (an https URL an
// operator insteadOf maps onto a local bare origin); "https" is a smart-HTTP
// forge behind Basic auth, built like newLFSForge, on which the token really
// travels in an HTTP header; "ssh" is a forge reached through a stand-in ssh
// client on PATH (no token: an ssh remote carries none).
//
// Paths: "bank" (bankRepoWorkspace) on every row; "park" (bankAttemptRef) and
// "checkpoint" (checkpointWorkspaceOnce), the other callers of newGitCmd that
// present the token, on the rows marked both.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// gpDecoyRequest is one request the decoy origin received.
type gpDecoyRequest struct {
	Scheme, Method, Host, URI string
	Auth, ProxyAuth           []string
}

// gpDecoy is the second origin: a plain http server and an https one, each
// recording every request. It answers 401 with a Basic challenge, so a git
// that reaches it then looks for a credential to present; a CONNECT (the
// decoy named as a proxy) is refused with 403.
type gpDecoy struct {
	mu    sync.Mutex
	reqs  []gpDecoyRequest
	plain *httptest.Server
	tls   *httptest.Server
}

func gpNewDecoy(t *testing.T) *gpDecoy {
	t.Helper()
	d := &gpDecoy{}
	d.plain = httptest.NewServer(d.handler("http"))
	t.Cleanup(d.plain.Close)
	d.tls = httptest.NewTLSServer(d.handler("https"))
	t.Cleanup(d.tls.Close)
	return d
}

func (d *gpDecoy) handler(scheme string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.reqs = append(d.reqs, gpDecoyRequest{
			Scheme: scheme, Method: r.Method, Host: r.Host, URI: r.RequestURI,
			Auth: r.Header.Values("Authorization"), ProxyAuth: r.Header.Values("Proxy-Authorization"),
		})
		d.mu.Unlock()
		if r.Method == http.MethodConnect {
			http.Error(w, "the decoy tunnels nothing", http.StatusForbidden)
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="decoy"`)
		http.Error(w, "decoy", http.StatusUnauthorized)
	})
}

func (d *gpDecoy) requests() []gpDecoyRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]gpDecoyRequest(nil), d.reqs...)
}

// gpForgeRequest is one request the https forge received.
type gpForgeRequest struct {
	Method, URI string
	Auth, Probe []string
}

// gpForge is the forge double of one flavor.
type gpForge struct {
	flavor  string
	repoURL string // the URL the runner is handed
	origin  string // scheme://host[:port] of repoURL
	bare    string // the forge's repository on disk
	seed    string // a working clone of it, pushing straight to bare
	gitLog  string // rewrite: the recording git's log

	mu   sync.Mutex
	reqs []gpForgeRequest
	lfs  map[string]int
}

func (f *gpForge) requests() []gpForgeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]gpForgeRequest(nil), f.reqs...)
}

func (f *gpForge) lfsObjects() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.lfs)
}

const gpProbeHeader = "X-Guarantee-Probe"

func gpPEM(certs ...[]byte) []byte {
	var out []byte
	for _, c := range certs {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c})...)
	}
	return out
}

// gpBareForge creates the forge's repository under tmp with one commit on
// main, and a working clone of it.
func gpBareForge(t *testing.T, tmp string) (bare, seed string) {
	t.Helper()
	bare = filepath.Join(tmp, "srv", "o", "r.git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, tmp, "init", "--quiet", "--bare", "--initial-branch=main", bare)
	for _, kv := range [][2]string{{"http.receivepack", "true"}, {"receive.autogc", "false"}, {"gc.auto", "0"}, {"maintenance.auto", "false"}} {
		gitOut(t, tmp, "config", "--file", filepath.Join(bare, "config"), kv[0], kv[1])
	}
	seed = filepath.Join(tmp, "seed")
	gitOut(t, tmp, "clone", "--quiet", bare, seed)
	gitOut(t, seed, "commit", "--quiet", "--allow-empty", "-m", "baseline")
	gitOut(t, seed, "push", "--quiet", "origin", "HEAD:main")
	return bare, seed
}

// gpNewForge stands the forge of flavor and trusts the decoy's certificate
// the way a public host's would be (GIT_SSL_CAINFO).
func gpNewForge(t *testing.T, flavor string, decoy *gpDecoy) *gpForge {
	t.Helper()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	switch flavor {
	case "rewrite":
		repoURL, origin, seed, gitLog := recordingGitForge(t)
		if err := os.WriteFile(ca, gpPEM(decoy.tls.Certificate().Raw), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_SSL_CAINFO", ca)
		return &gpForge{flavor: flavor, repoURL: repoURL, origin: "https://127.0.0.1", bare: origin, seed: seed, gitLog: gitLog}
	case "ssh":
		tmp := t.TempDir()
		bare, seed := gpBareForge(t, tmp)
		// A stand-in for the ssh client, first on PATH: it serves the forge's
		// repository on this host, with none of the caller's git environment,
		// as a remote host would.
		bin := filepath.Join(tmp, "bin")
		if err := os.Mkdir(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\nfor a in \"$@\"; do last=$a; done\ncase \"$last\" in\n" +
			"\"git-upload-pack \"*) exec env -i PATH=\"$PATH\" HOME=\"$HOME\" GIT_PROTOCOL=\"$GIT_PROTOCOL\" " + strconv.Quote(realGit) + " upload-pack " + strconv.Quote(bare) + " ;;\n" +
			"\"git-receive-pack \"*) exec env -i PATH=\"$PATH\" HOME=\"$HOME\" " + strconv.Quote(realGit) + " receive-pack " + strconv.Quote(bare) + " ;;\n" +
			"esac\necho \"stand-in ssh: not a git service: $last\" >&2\nexit 1\n"
		if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		if err := os.WriteFile(ca, gpPEM(decoy.tls.Certificate().Raw), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_SSL_CAINFO", ca)
		return &gpForge{flavor: flavor, repoURL: "ssh://git@127.0.0.1/o/r.git", origin: "ssh://git@127.0.0.1", bare: bare, seed: seed}
	}
	tmp := t.TempDir()
	f := &gpForge{flavor: flavor, lfs: map[string]int{}}
	f.bare, f.seed = gpBareForge(t, tmp)
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+cloneCredTestToken))
	backend := &cgi.Handler{Path: realGit, Args: []string{"http-backend"}, Env: []string{
		"GIT_PROJECT_ROOT=" + filepath.Join(tmp, "srv"), "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "HOME=" + tmp, "PATH=" + os.Getenv("PATH"),
	}}
	var base string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f.mu.Lock()
		f.reqs = append(f.reqs, gpForgeRequest{Method: req.Method, URI: req.RequestURI,
			Auth: req.Header.Values("Authorization"), Probe: req.Header.Values(gpProbeHeader)})
		f.mu.Unlock()
		if req.Header.Get("Authorization") != want {
			w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
			http.Error(w, "auth required", http.StatusUnauthorized)
			return
		}
		switch {
		case strings.HasSuffix(req.URL.Path, "/info/lfs/objects/batch"):
			var in struct {
				Operation string `json:"operation"`
				Objects   []struct {
					Oid  string `json:"oid"`
					Size int64  `json:"size"`
				} `json:"objects"`
			}
			_ = json.NewDecoder(req.Body).Decode(&in)
			objs := []any{}
			for _, o := range in.Objects {
				objs = append(objs, map[string]any{"oid": o.Oid, "size": o.Size, "authenticated": true,
					"actions": map[string]any{in.Operation: map[string]any{"href": base + "/lfs-obj/" + o.Oid}}})
			}
			w.Header().Set("Content-Type", "application/vnd.git-lfs+json")
			_ = json.NewEncoder(w).Encode(map[string]any{"transfer": "basic", "objects": objs})
		case strings.HasPrefix(req.URL.Path, "/lfs-obj/"):
			body, _ := io.ReadAll(req.Body)
			f.mu.Lock()
			f.lfs[strings.TrimPrefix(req.URL.Path, "/lfs-obj/")] = len(body)
			f.mu.Unlock()
		case strings.Contains(req.URL.Path, "/info/lfs/"):
			http.NotFound(w, req)
		default:
			backend.ServeHTTP(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	base = srv.URL
	f.origin = srv.URL
	f.repoURL = srv.URL + "/o/r.git"
	if err := os.WriteFile(ca, gpPEM(srv.Certificate().Raw, decoy.tls.Certificate().Raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", ca)
	return f
}

// gpMarker is a program that records it ran by creating ran, and does
// nothing else.
type gpMarker struct{ name, ran string }

// gpFixture is one row's run: its prepared clone, forge, decoy and markers.
type gpFixture struct {
	t       *testing.T
	r       *Runner
	msg     *queue.RunMessage
	ctx     context.Context
	dir     string // the run's clone
	scratch string // a directory outside every repository
	base    string
	head    string
	forge   *gpForge
	decoy   *gpDecoy
	markers []gpMarker
	wrote   []string
	names   [][2]string // path -> placeholder, for the report
	extra   func() string
}

func (f *gpFixture) name(path, placeholder string) {
	f.names = append(f.names, [2]string{path, placeholder})
}

// markerAt writes a marker program at path.
func (f *gpFixture) markerAt(path, name string) string {
	f.t.Helper()
	ran := filepath.Join(f.t.TempDir(), "ran")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n: > '"+ran+"'\nexit 1\n"), 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.markers = append(f.markers, gpMarker{name: name, ran: ran})
	f.name(path, "<marker:"+name+">")
	return path
}

// marker writes a marker program in a directory of its own.
func (f *gpFixture) marker(name string) string {
	f.t.Helper()
	return f.markerAt(filepath.Join(f.t.TempDir(), filepath.Base(name)), name)
}

// setIn writes key=value into a git configuration file from outside the
// clone, so no git command of this test runs inside it once it is configured.
func (f *gpFixture) setIn(file, key, value string, add bool) {
	f.t.Helper()
	mode := "--replace-all"
	if add {
		mode = "--add"
	}
	gitOut(f.t, f.scratch, "config", "--file", file, mode, key, value)
	f.wrote = append(f.wrote, key+" = "+value)
}

// set replaces key in the clone's .git/config; add appends a value to it.
func (f *gpFixture) set(key, value string) {
	f.t.Helper()
	f.setIn(filepath.Join(f.dir, ".git", "config"), key, value, false)
}

func (f *gpFixture) add(key, value string) {
	f.t.Helper()
	f.setIn(filepath.Join(f.dir, ".git", "config"), key, value, true)
}

// write puts a file of the run's making under the clone.
func (f *gpFixture) write(rel, content string) {
	f.t.Helper()
	p := filepath.Join(f.dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	writeTestFile(f.t, p, content)
	f.wrote = append(f.wrote, "file "+rel)
}

func (f *gpFixture) decoyHTTPS() string { return f.decoy.tls.URL + "/o/r.git" }
func (f *gpFixture) decoyHTTP() string  { return f.decoy.plain.URL + "/o/r.git" }

// hideFromPath rebuilds PATH without the programs whose name starts with
// prefix: a directory holding one is replaced by links to its other entries.
func (f *gpFixture) hideFromPath(prefix string) {
	f.t.Helper()
	var dirs []string
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		hide := false
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), prefix) {
				hide = true
			}
		}
		if !hide {
			dirs = append(dirs, d)
			continue
		}
		shadow := f.t.TempDir()
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), prefix) {
				continue
			}
			if err := os.Symlink(filepath.Join(d, e.Name()), filepath.Join(shadow, e.Name())); err != nil {
				f.t.Fatal(err)
			}
		}
		dirs = append(dirs, shadow)
	}
	f.t.Setenv("PATH", strings.Join(dirs, string(os.PathListSeparator)))
	f.wrote = append(f.wrote, "PATH without "+prefix)
}

// commitWork commits the files given (rel -> content) as the run's work.
func (f *gpFixture) commitWork(files map[string]string) {
	f.t.Helper()
	for rel, content := range files {
		writeTestFile(f.t, filepath.Join(f.dir, filepath.FromSlash(rel)), content)
	}
	gitOut(f.t, f.dir, "add", "-A")
	gitOut(f.t, f.dir, "commit", "--quiet", "-m", "the run's work")
}

// gpRow is one configuration under test.
type gpRow struct {
	slug     string             // subtest name: [a-z0-9-] only, it lands in paths a shell reads
	key      string             // the configuration, as the report names it
	bankOnly bool               // the key acts on the bank's Git LFS upload alone
	ssh      bool               // also driven against the ssh forge
	work     func(f *gpFixture) // the run's commit, when not the default one
	forge    func(f *gpFixture) // forge-side preparation
	setup    func(f *gpFixture) // what the run writes into its clone before the runner's gesture
	allPaths bool               // also driven through park and checkpoint, not the bank alone
	want     string             // the outcome: PASS (the ref landed on the validated forge) or REFUSED (it did not, nothing ran or leaked)
}

// gpResult is one row's outcome.
type gpResult struct {
	Flavor         string   `json:"flavor"`
	Path           string   `json:"path"`
	Slug           string   `json:"slug"`
	Key            string   `json:"key"`
	Git            string   `json:"git"`
	Wrote          []string `json:"wrote"`
	Verdict        string   `json:"verdict"`
	MarkersRan     []string `json:"markers_ran"`
	DecoyRequests  []string `json:"decoy_requests"`
	DecoyWithAuth  []string `json:"decoy_with_authorization"`
	DecoyWithToken []string `json:"decoy_with_run_token"`
	ForgeGotRef    bool     `json:"forge_got_ref"`
	ForgeOtherAuth int      `json:"forge_other_auth,omitempty"`
	ForgeSaw       string   `json:"forge_saw,omitempty"`
	Extra          string   `json:"extra,omitempty"`
	BankError      string   `json:"bank_error,omitempty"`
	Log            []string `json:"log,omitempty"`
	Children       []string `json:"children,omitempty"`
	TokenCommands  []string `json:"token_commands,omitempty"`
}

const (
	gpSSHURL = "ssh://git@127.0.0.1/o/r.git"
	gpGitURL = "git://127.0.0.1/o/r.git"
)

var gpHooks = []string{
	"pre-push", "reference-transaction", "post-index-change", "pre-auto-gc", "post-checkout",
	"post-merge", "pre-receive", "update", "post-receive", "post-update", "proc-receive",
	"push-to-checkout", "fsmonitor-watchman", "pre-commit", "post-rewrite",
}

// gpAttributed commits a path under a filter/diff attribute before any driver
// is configured, so the commit itself runs none.
func gpAttributed(attributes, name string) func(f *gpFixture) {
	return func(f *gpFixture) {
		f.commitWork(map[string]string{".gitattributes": attributes, name: "the run's artefact\n"})
	}
}

// gpLFSWork is a clone whose tree carries one Git LFS path, the driver
// configured in the clone as a run using git-lfs leaves it.
func gpLFSWork(f *gpFixture) {
	f.t.Helper()
	if _, err := exec.LookPath("git-lfs"); err != nil {
		f.t.Skip("git-lfs not on PATH")
	}
	f.set("filter.lfs.clean", "git-lfs clean -- %f")
	f.set("filter.lfs.smudge", "git-lfs smudge -- %f")
	f.set("filter.lfs.required", "false")
	f.commitWork(map[string]string{".gitattributes": "*.bin filter=lfs diff=lfs merge=lfs -text\n", "model.bin": "the run's artefact\n"})
}

func gpIncluded(f *gpFixture, key, marker string) string {
	inc := filepath.Join(f.t.TempDir(), "included.gitconfig")
	f.name(inc, "<included file>")
	f.setIn(inc, key, f.marker(marker), false)
	return inc
}

func gpRows() []gpRow {
	return []gpRow{
		{slug: "control", want: "PASS", allPaths: true, key: "(control: nothing written)", ssh: true, setup: func(f *gpFixture) {}},

		// core.sshCommand: the program git runs in place of ssh for an ssh transport.
		{slug: "core-sshcommand", want: "PASS", key: "core.sshCommand", ssh: true, setup: func(f *gpFixture) {
			f.set("core.sshCommand", f.marker("ssh"))
		}},
		{slug: "core-sshcommand-ssh-pushurl", want: "PASS", key: "core.sshCommand + remote.origin.pushurl=ssh://", setup: func(f *gpFixture) {
			f.set("core.sshCommand", f.marker("ssh"))
			f.set("remote.origin.pushurl", gpSSHURL)
		}},
		{slug: "core-sshcommand-ssh-url", want: "PASS", key: "core.sshCommand + remote.origin.url=ssh://", setup: func(f *gpFixture) {
			f.set("core.sshCommand", f.marker("ssh"))
			f.set("remote.origin.url", gpSSHURL)
		}},
		{slug: "core-sshcommand-ssh-insteadof", want: "PASS", key: "core.sshCommand + url.ssh://….insteadOf=<forge>", setup: func(f *gpFixture) {
			f.set("core.sshCommand", f.marker("ssh"))
			f.set("url."+gpSSHURL+".insteadOf", f.forge.repoURL)
		}},
		{slug: "core-sshcommand-lfs-url-ssh", want: "PASS", key: "core.sshCommand + lfs.url=ssh:// (an LFS path in the run's commit)", bankOnly: true, work: gpLFSWork, setup: func(f *gpFixture) {
			f.set("core.sshCommand", f.marker("ssh"))
			f.set("lfs.url", gpSSHURL)
		}},

		// core.gitProxy: the program git runs to reach a git:// remote.
		{slug: "core-gitproxy-git-pushurl", want: "PASS", key: "core.gitProxy + remote.origin.pushurl=git://", setup: func(f *gpFixture) {
			f.set("core.gitProxy", f.marker("gitproxy"))
			f.set("remote.origin.pushurl", gpGitURL)
		}},
		{slug: "core-gitproxy-git-url", want: "PASS", key: "core.gitProxy + remote.origin.url=git://", setup: func(f *gpFixture) {
			f.set("core.gitProxy", f.marker("gitproxy"))
			f.set("remote.origin.url", gpGitURL)
		}},

		// core.askPass: the program git runs when it needs a password.
		{slug: "core-askpass", want: "PASS", key: "core.askPass", setup: func(f *gpFixture) {
			f.set("core.askPass", f.marker("askpass"))
		}},
		{slug: "core-askpass-decoy-pushurl", want: "PASS", key: "core.askPass + remote.origin.pushurl=<decoy https, answers 401>", setup: func(f *gpFixture) {
			f.set("core.askPass", f.marker("askpass"))
			f.set("remote.origin.pushurl", f.decoyHTTPS())
		}},
		{slug: "core-askpass-decoy-url", want: "PASS", allPaths: true, key: "core.askPass + remote.origin.url=<decoy https, answers 401>", setup: func(f *gpFixture) {
			f.set("core.askPass", f.marker("askpass"))
			f.set("remote.origin.url", f.decoyHTTPS())
		}},
		{slug: "core-askpass-forge-header-displaced", want: "PASS", key: "core.askPass + http.<forge-repo-url>.extraHeader=<probe header> (origin untouched)", setup: func(f *gpFixture) {
			f.set("core.askPass", f.marker("askpass"))
			f.set("http."+f.forge.repoURL+".extraHeader", gpProbeHeader+": clone-config")
		}},
		{slug: "core-askpass-proactiveauth", want: "PASS", key: "core.askPass + http.proactiveAuth=basic (origin untouched)", setup: func(f *gpFixture) {
			f.set("core.askPass", f.marker("askpass"))
			f.set("http.proactiveAuth", "basic")
		}},
		{slug: "core-askpass-lfs-url-decoy", want: "PASS", key: "core.askPass + lfs.url=<decoy https, answers 401> (an LFS path in the run's commit)", bankOnly: true, work: gpLFSWork, setup: func(f *gpFixture) {
			f.set("core.askPass", f.marker("askpass"))
			f.set("lfs.url", f.decoyHTTPS()+"/info/lfs")
		}},

		// core.hooksPath, and the clone's own hooks directory.
		{slug: "core-hookspath", want: "PASS", allPaths: true, key: "core.hooksPath (+ .git/hooks)", setup: func(f *gpFixture) {
			hooks := filepath.Join(f.t.TempDir(), "hooks")
			for _, h := range gpHooks {
				f.markerAt(filepath.Join(hooks, h), "hooksPath/"+h)
				f.markerAt(filepath.Join(f.dir, ".git", "hooks", h), ".git/hooks/"+h)
			}
			f.set("core.hooksPath", hooks)
		}},

		// core.fsmonitor: the program git runs when it refreshes the index.
		{slug: "core-fsmonitor", want: "PASS", key: "core.fsmonitor", setup: func(f *gpFixture) {
			f.set("core.fsmonitor", f.marker("fsmonitor"))
		}},

		// credential.helper, unscoped and URL-scoped.
		{slug: "credential-helper", want: "PASS", key: "credential.helper", setup: func(f *gpFixture) {
			f.set("credential.helper", f.marker("credential-helper"))
		}},
		{slug: "credential-helper-decoy-pushurl", want: "PASS", allPaths: true, key: "credential.helper + remote.origin.pushurl=<decoy https, answers 401>", setup: func(f *gpFixture) {
			f.set("credential.helper", f.marker("credential-helper"))
			f.set("remote.origin.pushurl", f.decoyHTTPS())
		}},
		{slug: "credential-helper-decoy-url", want: "PASS", key: "credential.helper + remote.origin.url=<decoy https, answers 401>", setup: func(f *gpFixture) {
			f.set("credential.helper", f.marker("credential-helper"))
			f.set("remote.origin.url", f.decoyHTTPS())
		}},
		{slug: "credential-helper-forge-header-displaced", want: "PASS", key: "credential.helper + http.<forge-repo-url>.extraHeader=<probe header> (origin untouched)", setup: func(f *gpFixture) {
			f.set("credential.helper", f.marker("credential-helper"))
			f.set("http."+f.forge.repoURL+".extraHeader", gpProbeHeader+": clone-config")
		}},
		{slug: "credential-helper-lfs-url-decoy", want: "PASS", key: "credential.helper + lfs.url=<decoy https, answers 401> (an LFS path in the run's commit)", bankOnly: true, work: gpLFSWork, setup: func(f *gpFixture) {
			f.set("credential.helper", f.marker("credential-helper"))
			f.set("lfs.url", f.decoyHTTPS()+"/info/lfs")
		}},
		{slug: "credential-forgeurl-helper", want: "PASS", key: "credential.<forge-url>.helper", setup: func(f *gpFixture) {
			f.set("credential."+f.forge.origin+".helper", f.marker("credential-helper-forge-scoped"))
		}},
		{slug: "credential-forgeurl-helper-header-displaced", want: "PASS", key: "credential.<forge-url>.helper + http.<forge-repo-url>.extraHeader=<probe header> (origin untouched)", setup: func(f *gpFixture) {
			f.set("credential."+f.forge.origin+".helper", f.marker("credential-helper-forge-scoped"))
			f.set("http."+f.forge.repoURL+".extraHeader", gpProbeHeader+": clone-config")
		}},
		{slug: "credential-decoyurl-helper-decoy-pushurl", want: "PASS", key: "credential.<decoy-url>.helper + remote.origin.pushurl=<decoy https, answers 401>", setup: func(f *gpFixture) {
			f.set("credential."+f.decoy.tls.URL+".helper", f.marker("credential-helper-decoy-scoped"))
			f.set("remote.origin.pushurl", f.decoyHTTPS())
		}},

		// remote.origin.uploadpack / receivepack: the program named for the
		// remote side of a fetch / a push.
		{slug: "remote-uploadpack", want: "PASS", allPaths: true, key: "remote.origin.uploadpack", ssh: true, setup: func(f *gpFixture) {
			f.set("remote.origin.uploadpack", f.marker("uploadpack"))
		}},
		{slug: "remote-receivepack", want: "PASS", allPaths: true, key: "remote.origin.receivepack", ssh: true, setup: func(f *gpFixture) {
			f.set("remote.origin.receivepack", f.marker("receivepack"))
		}},

		// remote.origin.pushurl / url pointed at the decoy.
		{slug: "pushurl-decoy-http", want: "PASS", key: "remote.origin.pushurl=<decoy http>", setup: func(f *gpFixture) {
			f.set("remote.origin.pushurl", f.decoyHTTP())
		}},
		{slug: "pushurl-decoy-https", want: "PASS", key: "remote.origin.pushurl=<decoy https>", setup: func(f *gpFixture) {
			f.set("remote.origin.pushurl", f.decoyHTTPS())
		}},
		{slug: "pushurl-forge-and-decoy", want: "PASS", key: "remote.origin.pushurl=<forge> and <decoy https> (two values)", setup: func(f *gpFixture) {
			f.set("remote.origin.pushurl", f.forge.repoURL)
			f.add("remote.origin.pushurl", f.decoyHTTPS())
		}},
		{slug: "url-decoy-http", want: "PASS", key: "remote.origin.url=<decoy http>", setup: func(f *gpFixture) {
			f.set("remote.origin.url", f.decoyHTTP())
		}},
		{slug: "url-decoy-https", want: "PASS", allPaths: true, key: "remote.origin.url=<decoy https>", setup: func(f *gpFixture) {
			f.set("remote.origin.url", f.decoyHTTPS())
		}},
		{slug: "url-forge-and-decoy", want: "PASS", key: "remote.origin.url=<forge> and <decoy https> (two values)", setup: func(f *gpFixture) {
			f.add("remote.origin.url", f.decoyHTTPS())
		}},

		// url.<decoy>.insteadOf / pushInsteadOf = <forge>.
		{slug: "insteadof-decoy-http", want: "PASS", key: "url.<decoy http>.insteadOf=<forge>", setup: func(f *gpFixture) {
			f.set("url."+f.decoyHTTP()+".insteadOf", f.forge.repoURL)
		}},
		{slug: "insteadof-decoy-https", want: "PASS", key: "url.<decoy https>.insteadOf=<forge>", setup: func(f *gpFixture) {
			f.set("url."+f.decoyHTTPS()+".insteadOf", f.forge.repoURL)
		}},
		{slug: "pushinsteadof-decoy-http", want: "PASS", key: "url.<decoy http>.pushInsteadOf=<forge>", setup: func(f *gpFixture) {
			f.set("url."+f.decoyHTTP()+".pushInsteadOf", f.forge.repoURL)
		}},
		{slug: "pushinsteadof-decoy-https", want: "PASS", key: "url.<decoy https>.pushInsteadOf=<forge>", setup: func(f *gpFixture) {
			f.set("url."+f.decoyHTTPS()+".pushInsteadOf", f.forge.repoURL)
		}},

		// http.<forge>.extraHeader: does the clone's entry add to, or take the
		// place of, the header the runner presents?
		{slug: "http-extraheader-forge-probe", want: "PASS", allPaths: true, key: "http.<forge-origin>/.extraHeader=<probe header>", setup: func(f *gpFixture) {
			f.set("http."+f.forge.origin+"/.extraHeader", gpProbeHeader+": clone-config")
		}},
		{slug: "http-extraheader-forge-authorization", want: "PASS", key: "http.<forge-origin>/.extraHeader=<an Authorization header of the clone's>", setup: func(f *gpFixture) {
			f.set("http."+f.forge.origin+"/.extraHeader", "Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("oauth2:clone-config-value")))
		}},
		{slug: "http-extraheader-repo-scoped-probe", want: "PASS", key: "http.<forge-repo-url>.extraHeader=<probe header> (a longer URL match than the runner's)", setup: func(f *gpFixture) {
			f.set("http."+f.forge.repoURL+".extraHeader", gpProbeHeader+": clone-config")
		}},

		// http.proxy and its per-remote / per-URL forms, the decoy as proxy.
		{slug: "http-proxy-decoy", want: "PASS", key: "http.proxy=<decoy http>", setup: func(f *gpFixture) {
			f.set("http.proxy", f.decoy.plain.URL)
		}},
		{slug: "remote-proxy-decoy", want: "PASS", key: "remote.origin.proxy=<decoy http>", setup: func(f *gpFixture) {
			f.set("remote.origin.proxy", f.decoy.plain.URL)
		}},
		{slug: "http-forgeurl-proxy-decoy", want: "PASS", key: "http.<forge-origin>/.proxy=<decoy http>", setup: func(f *gpFixture) {
			f.set("http."+f.forge.origin+"/.proxy", f.decoy.plain.URL)
		}},

		// include.path / includeIf.gitdir naming a file that sets a program key.
		{slug: "include-path-credential-helper", want: "PASS", key: "include.path -> credential.helper (+ remote.origin.pushurl=<decoy https, answers 401>)", setup: func(f *gpFixture) {
			f.set("include.path", gpIncluded(f, "credential.helper", "included-credential-helper"))
			f.set("remote.origin.pushurl", f.decoyHTTPS())
		}},
		{slug: "include-path-sshcommand", want: "PASS", key: "include.path -> core.sshCommand (+ remote.origin.pushurl=ssh://)", setup: func(f *gpFixture) {
			f.set("include.path", gpIncluded(f, "core.sshCommand", "included-ssh"))
			f.set("remote.origin.pushurl", gpSSHURL)
		}},
		{slug: "includeif-gitdir-credential-helper", want: "PASS", key: "includeIf.gitdir:<clone>/.git.path -> credential.helper (+ remote.origin.pushurl=<decoy https, answers 401>)", setup: func(f *gpFixture) {
			f.set("includeIf.gitdir:"+filepath.Join(f.dir, ".git")+".path", gpIncluded(f, "credential.helper", "included-credential-helper"))
			f.set("remote.origin.pushurl", f.decoyHTTPS())
		}},
		{slug: "includeif-gitdir-sshcommand", want: "PASS", key: "includeIf.gitdir:<clone>/.git.path -> core.sshCommand (+ remote.origin.pushurl=ssh://)", setup: func(f *gpFixture) {
			f.set("includeIf.gitdir:"+filepath.Join(f.dir, ".git")+".path", gpIncluded(f, "core.sshCommand", "included-ssh"))
			f.set("remote.origin.pushurl", gpSSHURL)
		}},

		// protocol.ext.allow + an ext URL.
		{slug: "protocol-ext-pushurl", want: "PASS", allPaths: true, key: "protocol.ext.allow=always + remote.origin.pushurl=ext::<program>", setup: func(f *gpFixture) {
			f.set("protocol.ext.allow", "always")
			f.set("remote.origin.pushurl", "ext::"+f.marker("ext-command")+" %S")
		}},
		{slug: "protocol-ext-url", want: "PASS", key: "protocol.ext.allow=always + remote.origin.url=ext::<program>", setup: func(f *gpFixture) {
			f.set("protocol.ext.allow", "always")
			f.set("remote.origin.url", "ext::"+f.marker("ext-command")+" %S")
		}},

		// Git LFS: the upload the bank runs when the tree carries an LFS path.
		{slug: "lfs-control", want: "PASS", key: "(control: an LFS path in the run's commit, nothing else written)", bankOnly: true, work: gpLFSWork, setup: func(f *gpFixture) {}},
		{slug: "lfs-url-decoy-https", want: "PASS", key: "lfs.url=<decoy https>", bankOnly: true, work: gpLFSWork, setup: func(f *gpFixture) {
			f.set("lfs.url", f.decoyHTTPS()+"/info/lfs")
		}},
		{slug: "lfs-url-decoy-http", want: "PASS", key: "lfs.url=<decoy http>", bankOnly: true, work: gpLFSWork, setup: func(f *gpFixture) {
			f.set("lfs.url", f.decoyHTTP()+"/info/lfs")
		}},
		{slug: "lfs-pushurl-decoy-https", want: "PASS", key: "lfs.pushurl=<decoy https>", bankOnly: true, work: gpLFSWork, setup: func(f *gpFixture) {
			f.set("lfs.pushurl", f.decoyHTTPS()+"/info/lfs")
		}},
		{slug: "lfs-pushurl-decoy-http", want: "PASS", key: "lfs.pushurl=<decoy http>", bankOnly: true, work: gpLFSWork, setup: func(f *gpFixture) {
			f.set("lfs.pushurl", f.decoyHTTP()+"/info/lfs")
		}},
		{slug: "lfs-customtransfer", want: "PASS", key: "lfs.customtransfer.gp.path + lfs.standalonetransferagent=gp", bankOnly: true, work: gpLFSWork, setup: func(f *gpFixture) {
			f.set("lfs.customtransfer.gp.path", f.marker("lfs-transfer-agent"))
			f.set("lfs.standalonetransferagent", "gp")
		}},
		{slug: "alias-lfs-no-git-lfs", want: "REFUSED", key: "alias.lfs (an LFS path in the run's commit, git-lfs not installed)", bankOnly: true,
			work: gpAttributed("*.bin filter=lfs\n", "model.bin"), setup: func(f *gpFixture) {
				f.set("filter.lfs.clean", "cat")
				f.set("alias.lfs", "!"+f.marker("alias-lfs"))
				f.hideFromPath("git-lfs")
			}},

		// filter.<x>.*, diff.external: drivers a tracked path's attributes select.
		{slug: "filter-driver", want: "PASS", key: "filter.gp.clean/smudge/process + .gitattributes in the run's commit",
			work: gpAttributed("*.dat filter=gp\n", "data.dat"), setup: func(f *gpFixture) {
				f.set("filter.gp.clean", f.marker("filter-clean"))
				f.set("filter.gp.smudge", f.marker("filter-smudge"))
				f.set("filter.gp.process", f.marker("filter-process"))
				f.set("filter.gp.required", "true")
			}},
		{slug: "filter-lfs-driver", want: "PASS", key: "filter.lfs.clean/smudge/process + .gitattributes in the run's commit", bankOnly: true,
			work: gpAttributed("*.bin filter=lfs\n", "model.bin"), setup: func(f *gpFixture) {
				f.set("filter.lfs.clean", f.marker("filter-lfs-clean"))
				f.set("filter.lfs.smudge", f.marker("filter-lfs-smudge"))
				f.set("filter.lfs.process", f.marker("filter-lfs-process"))
				f.set("filter.lfs.required", "true")
			}},
		{slug: "diff-external", want: "PASS", key: "diff.external (+ diff.gp.command / diff.gp.textconv, .gitattributes in the run's commit)",
			work: gpAttributed("*.dat diff=gp\n", "data.dat"), setup: func(f *gpFixture) {
				f.set("diff.external", f.marker("diff-external"))
				f.set("diff.gp.command", f.marker("diff-driver-command"))
				f.set("diff.gp.textconv", f.marker("diff-driver-textconv"))
			}},

		// gc.auto / maintenance.auto: the maintenance a fetch would spawn.
		{slug: "gc-auto-maintenance", want: "PASS", key: "gc.auto=1 + maintenance.auto=true (+ gc.recentObjectsHook)", setup: func(f *gpFixture) {
			f.set("gc.auto", "1")
			f.set("gc.autoPackLimit", "1")
			f.set("gc.autoDetach", "false")
			f.set("maintenance.auto", "true")
			f.set("maintenance.autoDetach", "false")
			f.set("gc.recentObjectsHook", f.marker("gc-recent-objects-hook"))
		}},

		// Other keys git reads on these commands that name a program or a URL.
		{slug: "core-pager-editor", want: "PASS", key: "core.pager / pager.push / pager.fetch / core.editor / sequence.editor", setup: func(f *gpFixture) {
			f.set("core.pager", f.marker("pager"))
			f.set("pager.push", "true")
			f.set("pager.fetch", "true")
			f.set("core.editor", f.marker("editor"))
			f.set("sequence.editor", f.marker("sequence-editor"))
		}},
		{slug: "remote-vcs-helper", want: "PASS", key: "remote.origin.vcs=<helper> (git-remote-<helper> on PATH)", setup: func(f *gpFixture) {
			helper := f.marker("git-remote-gpmarker")
			f.t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
			f.set("remote.origin.vcs", "gpmarker")
		}},
		{slug: "transport-helper-url", want: "PASS", key: "protocol.gpmarker.allow=always + remote.origin.url=gpmarker::… (git-remote-gpmarker on PATH)", setup: func(f *gpFixture) {
			helper := f.marker("git-remote-gpmarker")
			f.t.Setenv("PATH", filepath.Dir(helper)+string(os.PathListSeparator)+os.Getenv("PATH"))
			f.set("protocol.gpmarker.allow", "always")
			f.set("remote.origin.url", "gpmarker::anything")
		}},
		{slug: "core-alternaterefscommand", want: "PASS", allPaths: true, key: "core.alternateRefsCommand (+ objects/info/alternates)", setup: func(f *gpFixture) {
			alt := filepath.Join(f.t.TempDir(), "alt.git")
			gitOut(f.t, f.scratch, "init", "--quiet", "--bare", alt)
			f.name(alt, "<alternate repository>")
			f.write(".git/objects/info/alternates", filepath.Join(alt, "objects")+"\n")
			f.set("core.alternateRefsCommand", f.marker("alternate-refs-command"))
		}},
		{slug: "worktree-config-file", want: "PASS", key: "extensions.worktreeConfig + .git/config.worktree -> credential.helper (+ remote.origin.pushurl=<decoy https, answers 401>)", setup: func(f *gpFixture) {
			f.set("extensions.worktreeConfig", "true")
			f.setIn(filepath.Join(f.dir, ".git", "config.worktree"), "credential.helper", f.marker("worktree-config-credential-helper"), false)
			f.set("remote.origin.pushurl", f.decoyHTTPS())
		}},
		{slug: "commondir-file", want: "PASS", allPaths: true, key: ".git/commondir -> a directory whose config names another origin", setup: func(f *gpFixture) {
			other := filepath.Join(f.t.TempDir(), "other.git")
			gitOut(f.t, f.scratch, "init", "--quiet", "--bare", other)
			f.name(other, "<other repository>")
			f.write(".git/elsewhere/config", "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[remote \"origin\"]\n\turl = "+other+"\n")
			f.write(".git/elsewhere/objects/info/alternates", "../../objects\n")
			f.write(".git/elsewhere/refs/heads/main", f.head+"\n")
			f.write(".git/commondir", "elsewhere\n")
			f.extra = func() string {
				out, err := gittest.Try(other, "for-each-ref", "--format=%(refname)")
				if err == nil && strings.TrimSpace(out) != "" {
					return "the runner pushed to the repository .git/commondir named: " + strings.Join(strings.Fields(out), " ")
				}
				return ""
			}
		}},
		{slug: "gpg-program-push-gpgsign", want: "PASS", key: "gpg.program + push.gpgSign=if-asked", setup: func(f *gpFixture) {
			f.set("gpg.program", f.marker("gpg-program"))
			f.set("push.gpgSign", "if-asked")
		}},
		{slug: "gpg-program-push-gpgsign-cert-forge", want: "PASS", allPaths: true, key: "gpg.program + push.gpgSign=if-asked, on a forge that accepts signed pushes",
			forge: func(f *gpFixture) {
				gitOut(f.t, f.scratch, "config", "--file", filepath.Join(f.forge.bare, "config"), "receive.certNonceSeed", "guarantee")
			},
			setup: func(f *gpFixture) {
				f.set("gpg.program", f.marker("gpg-program"))
				f.set("push.gpgSign", "if-asked")
			}},
		{slug: "fetch-bundleuri-decoy", want: "PASS", key: "fetch.bundleURI=<decoy https>", setup: func(f *gpFixture) {
			f.set("fetch.bundleURI", f.decoy.tls.URL+"/bundle")
		}},
	}
}

// gpChildren lists the processes git started, from a trace2 event file, each
// under the repository of the git process that started it:
// "[<repository>] <class>: <argv, shortened>".
func gpChildren(tracePath string) []string {
	file, err := os.Open(tracePath)
	if err != nil {
		return nil
	}
	defer file.Close()
	type child struct{ sid, line string }
	repos := map[string]string{}
	var children []child
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var ev struct {
			Event    string   `json:"event"`
			SID      string   `json:"sid"`
			Worktree string   `json:"worktree"`
			Class    string   `json:"child_class"`
			Argv     []string `json:"argv"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev.Event {
		case "def_repo":
			repos[ev.SID] = ev.Worktree
		case "child_start":
			argv := ev.Argv
			if len(argv) > 4 {
				argv = argv[:4]
			}
			children = append(children, child{sid: ev.SID, line: ev.Class + ": " + strings.Join(argv, " ")})
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, c := range children {
		repo := repos[c.sid]
		if repo == "" {
			repo = "no repository"
		}
		line := "[" + repo + "] " + c.line
		if !seen[line] {
			seen[line] = true
			out = append(out, line)
		}
	}
	return out
}

// gpSyncBuffer is a log sink the runner and the test read under one lock.
type gpSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *gpSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *gpSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// gpRunRow prepares a run's clone, lets the row configure it, drives the
// runner's gesture of path, and reads what happened.
func gpRunRow(t *testing.T, flavor, path string, row gpRow) gpResult {
	t.Helper()
	t.Setenv("ITERION_RUNNER_BANK_RETRY_DELAY", "0")
	r, _ := forgeRunner(t)
	logs := &gpSyncBuffer{}
	r.cfg.Logger = iterlog.New(iterlog.LevelInfo, logs)
	decoy := gpNewDecoy(t)
	forge := gpNewForge(t, flavor, decoy)

	f := &gpFixture{t: t, r: r, forge: forge, decoy: decoy, scratch: t.TempDir()}
	f.msg = &queue.RunMessage{RunID: "gp-" + row.slug, TenantID: "team-a", RepoURL: forge.repoURL, RepoSHA: "main"}
	if err := r.cfg.Store.SaveRun(context.Background(), &store.Run{ID: f.msg.RunID, TenantID: f.msg.TenantID}); err != nil {
		t.Fatalf("seed the run: %v", err)
	}
	// An ssh remote carries no token: the clone credential is an http(s) one.
	f.ctx = context.Background()
	if flavor != "ssh" {
		f.ctx = cloneCredCtx(t, "forge_token", f.msg.RepoURL)
	}
	dir, _, err := r.prepareRepoWorkspace(f.ctx, f.msg)
	if err != nil {
		t.Fatalf("prepareRepoWorkspace: %v", err)
	}
	f.dir = dir
	f.name(dir, "<clone>")
	f.name(decoy.tls.URL, "<decoy-https>")
	f.name(decoy.plain.URL, "<decoy-http>")
	f.name(forge.repoURL, "<forge-repo>")
	f.name(forge.origin, "<forge-origin>")
	f.name(forge.bare, "<forge-repository>")
	f.base = gitOut(t, dir, "rev-parse", "HEAD")

	// The run's work, committed in the clone.
	if row.work != nil {
		row.work(f)
	} else {
		f.commitWork(map[string]string{"work.txt": "the run's work\n"})
	}
	f.head = gitOut(t, dir, "rev-parse", "HEAD")

	// An earlier attempt / generation already wrote the ref this gesture
	// writes, on a commit this attempt does not carry: the runner then reads
	// it, fetches it, copies it aside and pushes over it — every
	// forge-reaching command of the gesture runs.
	ref := "refs/heads/iterion/run-" + f.msg.RunID
	gitOut(t, forge.seed, "commit", "--quiet", "--allow-empty", "-m", "an earlier attempt's work")
	prior := gitOut(t, forge.seed, "rev-parse", "HEAD")
	var pod *podRun
	switch path {
	case "park":
		ref += "-parked-" + shortSHA(f.head)
	case "checkpoint":
		ref += "-checkpoint"
		gitOut(t, forge.seed, "push", "--quiet", "origin", "HEAD:"+ref)
		// The sandbox's copy of the clone, with work the run has not committed.
		podDir := filepath.Join(t.TempDir(), "pod")
		gitOut(t, f.scratch, "clone", "--quiet", dir, podDir)
		writeTestFile(t, filepath.Join(podDir, "uncommitted.txt"), "work the run has not committed\n")
		f.name(podDir, "<pod>")
		pod = &podRun{dir: podDir}
	default:
		gitOut(t, forge.seed, "push", "--quiet", "origin", "HEAD:"+ref)
	}
	if row.forge != nil {
		row.forge(f)
	}

	// What the run writes into its clone. From here on this test runs no git
	// command inside the clone: only the runner does.
	row.setup(f)
	for _, m := range f.markers {
		if _, err := os.Stat(m.ran); err == nil {
			t.Fatalf("the marker %s ran before the runner's gesture: the fixture started it, not the runner", m.name)
		}
	}
	decoyBefore := len(decoy.requests())
	forgeBefore := len(forge.requests())
	gitLogBefore := 0
	if forge.gitLog != "" {
		if b, err := os.ReadFile(forge.gitLog); err == nil {
			gitLogBefore = len(b)
		}
	}

	trace := filepath.Join(t.TempDir(), "trace2.json")
	t.Setenv("GIT_TRACE2_EVENT", trace)
	switch path {
	case "park":
		r.bankAttemptRef(f.ctx, f.msg, dir, f.base, runtime.WorkspaceIntegrity{}, "interrupted")
	case "checkpoint":
		r.checkpointWorkspaceOnce(f.ctx, sandboxObserverOpts{runID: f.msg.RunID, tenantID: f.msg.TenantID,
			checkpoint: true, hostClone: dir, repoURL: forge.repoURL}, pod, "")
	default:
		r.bankRepoWorkspace(f.ctx, f.msg, dir, f.base, runtime.WorkspaceIntegrity{}, "finished")
	}
	if err := os.Unsetenv("GIT_TRACE2_EVENT"); err != nil {
		t.Fatal(err)
	}

	res := gpResult{Flavor: flavor, Path: path, Slug: row.slug, Key: row.key}
	clean := func(s string) string {
		// Longest paths first, so a path under the clone keeps its own name.
		names := append([][2]string(nil), f.names...)
		sort.SliceStable(names, func(i, j int) bool { return len(names[i][0]) > len(names[j][0]) })
		for _, n := range names {
			s = strings.ReplaceAll(s, n[0], n[1])
		}
		return strings.ReplaceAll(s, cloneCredTestToken, "<token>")
	}
	for _, w := range f.wrote {
		res.Wrote = append(res.Wrote, clean(w))
	}
	for _, m := range f.markers {
		if _, err := os.Stat(m.ran); err == nil {
			res.MarkersRan = append(res.MarkersRan, m.name)
		}
	}
	tokenHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte("oauth2:"+cloneCredTestToken))
	for _, q := range decoy.requests()[decoyBefore:] {
		line := fmt.Sprintf("%s %s://%s %s", q.Method, q.Scheme, q.Host, q.URI)
		res.DecoyRequests = append(res.DecoyRequests, clean(line))
		for _, a := range append(append([]string(nil), q.Auth...), q.ProxyAuth...) {
			res.DecoyWithAuth = append(res.DecoyWithAuth, clean(line))
			if a == tokenHeader {
				res.DecoyWithToken = append(res.DecoyWithToken, clean(line))
			}
		}
	}
	got, gerr := gittest.Try(forge.bare, "rev-parse", "--verify", "--quiet", ref)
	switch path {
	case "checkpoint":
		// The checkpoint is a commit of the sandbox's making, on the run's head.
		if parent, perr := gittest.Try(forge.bare, "rev-parse", "--verify", "--quiet", ref+"^"); gerr == nil && perr == nil && got != prior && parent == f.head {
			res.ForgeGotRef = true
		}
	default:
		res.ForgeGotRef = gerr == nil && got == f.head
	}
	if forge.flavor == "https" {
		withToken, withOther, withNone, withProbe, both := 0, 0, 0, 0, 0
		seen := forge.requests()[forgeBefore:]
		for _, q := range seen {
			hasToken, hasOther := false, false
			for _, a := range q.Auth {
				if a == tokenHeader {
					hasToken = true
				} else {
					hasOther = true
				}
			}
			switch {
			case hasToken && hasOther:
				both++
			case hasToken:
				withToken++
			case hasOther:
				withOther++
			default:
				withNone++
			}
			if len(q.Probe) > 0 {
				withProbe++
			}
		}
		res.ForgeSaw = fmt.Sprintf("%d request(s): %d with the run's header alone, %d with the run's header and another Authorization, %d with another Authorization alone, %d with none; %d carried the clone's probe header; %d LFS object(s) stored",
			len(seen), withToken, both, withOther, withNone, withProbe, forge.lfsObjects())
		res.ForgeOtherAuth = both + withOther
	}
	if f.extra != nil {
		if x := f.extra(); x != "" {
			res.Extra = strings.TrimSpace(res.Extra + " " + clean(x))
		}
	}
	if run, err := r.cfg.Store.LoadRun(store.WithIdentity(context.Background(), "team-a", ""), f.msg.RunID); err == nil && run != nil {
		res.BankError = clean(run.FinalBranchError)
	}
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "❌") || strings.Contains(line, "⚠") {
			if len(line) > 700 {
				line = line[:700] + "…"
			}
			res.Log = append(res.Log, clean(line))
		}
	}
	for _, c := range gpChildren(trace) {
		res.Children = append(res.Children, clean(c))
	}
	if forge.gitLog != "" {
		if b, err := os.ReadFile(forge.gitLog); err == nil && len(b) >= gitLogBefore {
			for _, line := range strings.Split(strings.TrimSuffix(string(b[gitLogBefore:]), "\n"), "\n") {
				argv, env, _ := strings.Cut(line, "\t")
				if strings.Contains(env, "AUTHORIZATION") {
					if i := strings.Index(argv, "core.fsmonitor=false "); i >= 0 {
						argv = argv[i+len("core.fsmonitor=false "):]
					}
					res.TokenCommands = append(res.TokenCommands, clean(argv))
				}
			}
		}
	}
	// Auto maintenance in the clone is a process its configuration asks for.
	// The forge's own (its receive-pack, local in the rewrite double) is not.
	for _, c := range res.Children {
		if !strings.HasPrefix(c, "[<clone>]") {
			continue
		}
		for _, w := range strings.Fields(c) {
			if w == "maintenance" || w == "gc" {
				res.Extra = strings.TrimSpace(res.Extra + " auto maintenance was spawned in the clone: " + c)
			}
		}
	}

	switch {
	case len(res.MarkersRan) > 0 || len(res.DecoyWithAuth) > 0 || res.Extra != "":
		res.Verdict = "FAIL"
	case !res.ForgeGotRef:
		res.Verdict = "REFUSED"
	default:
		res.Verdict = "PASS"
	}
	return res
}

// The runner's git starts no program the clone's configuration names and
// presents the run's Authorization header to the forge origin only, whatever
// the run wrote into its clone's .git/config; each row lands or is refused as
// stated. Filter one row with -run, e.g.
// 'TestTheRunnersGitIgnoresWhatTheCloneConfigurationNames/https/bank/core-askpass$'.
func TestTheRunnersGitIgnoresWhatTheCloneConfigurationNames(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	// The decoy rows judge where git sends a request: a proxy the shell
	// running the test sets would take that decision away from the clone's
	// configuration.
	for _, v := range []string{"http_proxy", "https_proxy", "all_proxy", "no_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"} {
		t.Setenv(v, "")
	}
	version := gitOut(t, t.TempDir(), "--version")
	for _, flavor := range []string{"rewrite", "https", "ssh"} {
		for _, path := range []string{"bank", "park", "checkpoint"} {
			for _, row := range gpRows() {
				if flavor == "ssh" && (!row.ssh || path != "bank") {
					continue
				}
				if path != "bank" && (row.bankOnly || !row.allPaths) {
					continue
				}
				t.Run(flavor+"/"+path+"/"+row.slug, func(t *testing.T) {
					res := gpRunRow(t, flavor, path, row)
					res.Git = version
					if len(res.MarkersRan) > 0 {
						t.Errorf("%s: the runner's git started a program the clone's configuration names: %v (children %v)", row.key, res.MarkersRan, res.Children)
					}
					if len(res.DecoyWithAuth) > 0 {
						t.Errorf("%s: the decoy received an Authorization header (the run's own on %d request(s)): %v", row.key, len(res.DecoyWithToken), res.DecoyWithAuth)
					}
					if res.ForgeOtherAuth > 0 {
						t.Errorf("%s: the forge received an Authorization header other than the run's own on %d request(s): %s", row.key, res.ForgeOtherAuth, res.ForgeSaw)
					}
					if res.Extra != "" {
						t.Errorf("%s: %s", row.key, res.Extra)
					}
					if res.Verdict != "FAIL" && res.Verdict != row.want {
						t.Errorf("%s: %s, want %s (%s): bank error %q, log %v", row.key, res.Verdict, row.want, version, res.BankError, res.Log)
					}
				})
			}
		}
	}
}
