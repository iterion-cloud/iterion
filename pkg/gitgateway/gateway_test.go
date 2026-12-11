package gitgateway

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// pushTry pushes through the gateway and returns git's output and error.
func pushTry(dir string, args ...string) (string, error) {
	return gittest.Try(dir, append([]string{"push"}, args...)...)
}

func TestPushCreatesThenFastForwardsABranch(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	dir := h.clone()
	gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
	first := commit(t, dir, "a.txt", "one\n")
	if out, err := pushTry(dir, "origin", "feature"); err != nil {
		t.Fatalf("creating feature through the gateway failed: %v\n%s", err, out)
	}
	if got := h.forge.ref("refs/heads/feature"); got != first {
		t.Fatalf("forge feature = %q after the creation, want %s", got, first)
	}
	second := commit(t, dir, "a.txt", "two\n")
	if out, err := pushTry(dir, "origin", "feature"); err != nil {
		t.Fatalf("fast-forwarding feature through the gateway failed: %v\n%s", err, out)
	}
	if got := h.forge.ref("refs/heads/feature"); got != second {
		t.Fatalf("forge feature = %q after the fast-forward, want %s", got, second)
	}
	pushed := 0
	for _, e := range h.recorded() {
		if e.Kind == EventPushed && e.Ref == "refs/heads/feature" {
			pushed++
		}
	}
	if pushed != 2 {
		t.Fatalf("recorded %d %s events for feature, want 2: %+v", pushed, EventPushed, h.recorded())
	}
}

func TestPushToTheDefaultBranchIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	seeded := h.forge.seed()
	dir := h.clone()
	commit(t, dir, "a.txt", "one\n")
	h.forge.resetLog()
	out, err := pushTry(dir, "origin", "main")
	if err == nil {
		t.Fatalf("a push to the default branch went through:\n%s", out)
	}
	if !strings.Contains(out, "iterion gateway: the default branch is never pushed") {
		t.Fatalf("the refusal does not name the gateway's reason:\n%s", out)
	}
	if got := h.forge.ref("refs/heads/main"); got != seeded {
		t.Fatalf("forge main moved to %q, want %s", got, seeded)
	}
	if n := h.forge.receivePackPOSTs(); n != 0 {
		t.Fatalf("the forge received %d receive-pack POSTs for a refused push: %v", n, h.forge.requests())
	}
}

// TestPushToTheDefaultBranchLearnedFromTheForgeIsRefused proves the forge's
// HEAD is a default branch even when the sealed one names another.
func TestPushToTheDefaultBranchLearnedFromTheForgeIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "trunk", nil)
	seeded := h.forge.seed()
	dir := h.clone()
	commit(t, dir, "a.txt", "one\n")
	out, err := pushTry(dir, "origin", "main")
	if err == nil || !strings.Contains(out, "iterion gateway: the default branch is never pushed") {
		t.Fatalf("a push to the forge's HEAD branch was not refused as the default branch (err=%v):\n%s", err, out)
	}
	if got := h.forge.ref("refs/heads/main"); got != seeded {
		t.Fatalf("forge main moved to %q, want %s", got, seeded)
	}
}

func TestPushDeletingABranchIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	seeded := h.forge.seed("feature")
	dir := h.clone()
	out, err := pushTry(dir, "origin", ":feature")
	if err == nil || !strings.Contains(out, "iterion gateway: deleting a ref is refused") {
		t.Fatalf("deleting feature was not refused by the gateway (err=%v):\n%s", err, out)
	}
	if got := h.forge.ref("refs/heads/feature"); got != seeded {
		t.Fatalf("forge feature = %q after a refused delete, want %s", got, seeded)
	}
}

func TestForcePushOfADivergingHistoryIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	dir := h.clone()
	gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
	onForge := commit(t, dir, "a.txt", "one\n")
	if out, err := pushTry(dir, "origin", "feature"); err != nil {
		t.Fatalf("creating feature: %v\n%s", err, out)
	}
	gittest.Run(t, dir, "reset", "--quiet", "--hard", "HEAD~1")
	commit(t, dir, "b.txt", "diverging\n")
	h.forge.resetLog()
	out, err := pushTry(dir, "--force", "origin", "feature")
	if err == nil || !strings.Contains(out, "iterion gateway: non-fast-forward") {
		t.Fatalf("a diverging force-push was not refused as non-fast-forward (err=%v):\n%s", err, out)
	}
	if got := h.forge.ref("refs/heads/feature"); got != onForge {
		t.Fatalf("forge feature = %q after a refused force-push, want %s", got, onForge)
	}
	if n := h.forge.receivePackPOSTs(); n != 0 {
		t.Fatalf("the forge received %d receive-pack POSTs for a refused push", n)
	}
}

// TestPushWithAStaleOldIsRefused sends a hand-built push whose old value is
// an ancestor of new but not the forge's current value: the ancestry proof
// alone would pass it, the mirror comparison refuses it.
func TestPushWithAStaleOldIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	dir := h.clone()
	gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
	base := commit(t, dir, "a.txt", "one\n")
	onForge := commit(t, dir, "a.txt", "two\n")
	if out, err := pushTry(dir, "origin", "feature"); err != nil {
		t.Fatalf("creating feature: %v\n%s", err, out)
	}
	gittest.Run(t, dir, "reset", "--quiet", "--hard", base)
	pushed := commit(t, dir, "b.txt", "from base\n")

	cmd := gittest.Cmd(dir, "pack-objects", "--stdout", "--revs")
	cmd.Stdin = strings.NewReader(pushed + "\n^" + base + "\n")
	pack, err := cmd.Output()
	if err != nil {
		t.Fatalf("pack-objects: %v", err)
	}
	var body bytes.Buffer
	line, _ := encodePkt([]byte(base + " " + pushed + " refs/heads/feature\x00report-status\n"))
	body.Write(line)
	body.WriteString(pktFlush)
	body.Write(pack)
	resp := h.post(t, "/git-receive-pack", contentTypeReceivePackRequest, &body)
	if !strings.Contains(resp, "ng refs/heads/feature iterion gateway: stale") {
		t.Fatalf("a push from a stale old was not refused as stale:\n%q", resp)
	}
	if got := h.forge.ref("refs/heads/feature"); got != onForge {
		t.Fatalf("forge feature = %q, want %s", got, onForge)
	}
}

// TestForgeCompareAndSwapRefusalIsRelayed moves the forge's ref between the
// gateway's proof and its forwarding: the forge's own compare-and-swap on
// old refuses the update, and the client reads the forge's verdict.
func TestForgeCompareAndSwapRefusalIsRelayed(t *testing.T) {
	// The run created feature on an earlier claim.
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", ranFeature)
	seeded := h.forge.seed("feature")
	dir := h.clone()
	gittest.Run(t, dir, "checkout", "--quiet", "feature")
	commit(t, dir, "a.txt", "one\n")
	side := h.forgeWorkFrom(seeded)
	moved := commit(t, side, "x.txt", "elsewhere\n")
	h.gw.afterProof = func() {
		gittest.Run(t, side, "push", "--quiet", "--force", h.forge.bare, "HEAD:refs/heads/feature")
	}
	out, err := pushTry(dir, "origin", "feature")
	if err == nil {
		t.Fatalf("a push whose old the forge no longer holds went through:\n%s", out)
	}
	if strings.Contains(out, "iterion gateway") {
		t.Fatalf("the forge's refusal was replaced by the gateway's:\n%s", out)
	}
	if !strings.Contains(out, "[remote rejected]") {
		t.Fatalf("the client did not read the forge's rejection:\n%s", out)
	}
	if got := h.forge.ref("refs/heads/feature"); got != moved {
		t.Fatalf("forge feature = %q, want the concurrently moved %s", got, moved)
	}
}

// forgeWorkFrom returns a work tree whose objects are pushed into the forge's
// bare repository, checked out at at.
func (h *harness) forgeWorkFrom(at string) string {
	h.t.Helper()
	work := filepath.Join(h.t.TempDir(), "side")
	gittest.Run(h.t, "", "clone", "--quiet", h.forge.bare, work)
	gittest.Run(h.t, work, "checkout", "--quiet", "--detach", at)
	return work
}

// TestPushOfAThinnableHistoryIndexes pushes a small change to a large file:
// git would send it as a thin pack (a delta against a base it omits), and the
// gateway's no-thin advertisement is what makes the pack index on its own.
func TestPushOfAThinnableHistoryIndexes(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	dir := h.clone()
	gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
	var big strings.Builder
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 4000 {
		fmt.Fprintf(&big, "line %d %x\n", i, rng.Uint64())
	}
	commit(t, dir, "big.txt", big.String())
	if out, err := pushTry(dir, "origin", "feature"); err != nil {
		t.Fatalf("creating feature: %v\n%s", err, out)
	}
	changed := commit(t, dir, "big.txt", big.String()+"one more line\n")
	if out, err := pushTry(dir, "origin", "feature"); err != nil {
		t.Fatalf("a delta-able fast-forward was refused: %v\n%s", err, out)
	}
	if got := h.forge.ref("refs/heads/feature"); got != changed {
		t.Fatalf("forge feature = %q, want %s", got, changed)
	}
}

// post sends a request to the gateway with its bearer and returns the body.
func (h *harness) post(t *testing.T, path, contentType string, body io.Reader) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.gatewayURL()+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+h.gw.Bearer())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// get sends a GET to the gateway at rawPath (verbatim) with auth, if not
// empty, as the Authorization header, and returns the status.
func (h *harness) get(t *testing.T, rawPath string, auth ...string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.URL.Opaque = rawPath
	for _, a := range auth {
		req.Header.Add("Authorization", a)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestOnlyTheBoundRepositoryIsServed(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	bearer := "Bearer " + h.gw.Bearer()
	for _, path := range []string{
		"/r/1.git/info/refs?service=git-upload-pack",
		"/r/0-other.git/info/refs?service=git-upload-pack",
		"/r/0.git/../1.git/info/refs?service=git-upload-pack",
		"/r/0.git/%2e%2e/1.git/info/refs?service=git-upload-pack",
		"/r/0.git%2finfo/refs?service=git-upload-pack",
		"/r/0.git/info/refs?service=git-upload-pack&x=1",
		"/r/0.git/info/refs?service=git-upload-archive",
		"/r/0.git/info/refs",
		"/r/0.git/HEAD",
		"/r/0.git/objects/info/packs",
		"/repo.git/info/refs?service=git-upload-pack",
		"/",
	} {
		if got := h.get(t, path, bearer); got != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, got)
		}
	}
	if got := h.get(t, "/r/0.git/info/lfs/objects/batch", bearer); got != http.StatusNotImplemented {
		t.Errorf("GET of the LFS API = %d, want 501", got)
	}
	if reqs := h.forge.requests(); len(reqs) != 0 {
		t.Fatalf("the forge received requests for paths the gateway does not serve: %v", reqs)
	}
	if got := h.get(t, "/r/0.git/info/refs?service=git-upload-pack", bearer); got != http.StatusOK {
		t.Fatalf("the bound repository's advertisement = %d, want 200", got)
	}
}

func TestARequestWithoutTheGatewayBearerIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	path := "/r/0.git/info/refs?service=git-upload-pack"
	for name, auth := range map[string][]string{
		"none":         nil,
		"wrong bearer": {"Bearer " + strings.Repeat("0", 64)},
		"basic":        {"Basic b2F1dGgyOmZvcmdlLXRva2VuLW9uZQ=="},
		"two headers":  {"Bearer " + h.gw.Bearer(), "Bearer " + h.gw.Bearer()},
		"bearer case":  {"bearer " + h.gw.Bearer()},
		"bearer extra": {"Bearer " + h.gw.Bearer() + "x"},
	} {
		if got := h.get(t, path, auth...); got != http.StatusUnauthorized {
			t.Errorf("%s: GET = %d, want 401", name, got)
		}
	}
	if reqs := h.forge.requests(); len(reqs) != 0 {
		t.Fatalf("the forge received requests the gateway should have refused: %v", reqs)
	}
}

func TestCloneFetchAndLsRemoteGoThrough(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeNone}, "main", nil)
	seeded := h.forge.seed("feature")
	dir := h.clone()
	if got := gittest.Run(t, dir, "rev-parse", "origin/feature"); got != seeded {
		t.Fatalf("the clone's origin/feature = %q, want %s", got, seeded)
	}
	side := h.forgeWorkFrom(seeded)
	moved := commit(t, side, "x.txt", "new\n")
	gittest.Run(t, side, "push", "--quiet", h.forge.bare, "HEAD:refs/heads/feature")
	gittest.Run(t, dir, "fetch", "--quiet", "origin")
	if got := gittest.Run(t, dir, "rev-parse", "origin/feature"); got != moved {
		t.Fatalf("after fetch origin/feature = %q, want %s", got, moved)
	}
	ls := gittest.Run(t, dir, "ls-remote", "origin", "refs/heads/feature")
	if !strings.HasPrefix(ls, moved) {
		t.Fatalf("ls-remote = %q, want %s first", ls, moved)
	}
}

// TestTheTokenIsReadOnEveryRequest rotates the forge token between two
// fetches: the gateway must present the new one.
func TestTheTokenIsReadOnEveryRequest(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeNone}, "main", nil)
	h.forge.seed()
	dir := h.clone()
	h.forge.accept("forge-token-two")
	h.setToken("forge-token-two")
	if out, err := gittest.Try(dir, "fetch", "--quiet", "origin"); err != nil {
		t.Fatalf("a fetch after the token rotated failed: %v\n%s", err, out)
	}
}

// TestAnExpiredTokenAnswers503 proves a holder with no usable token never
// reaches the forge.
func TestAnExpiredTokenAnswers503(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeNone}, "main", nil)
	h.forge.seed()
	h.setToken("")
	if got := h.get(t, "/r/0.git/info/refs?service=git-upload-pack", "Bearer "+h.gw.Bearer()); got != http.StatusServiceUnavailable {
		t.Fatalf("GET with no token = %d, want 503", got)
	}
	if reqs := h.forge.requests(); len(reqs) != 0 {
		t.Fatalf("the forge was reached without a token: %v", reqs)
	}
}

func TestAForgeRedirectIsNotFollowed(t *testing.T) {
	var mu sync.Mutex
	var elsewhere []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		elsewhere = append(elsewhere, r.URL.String())
	}))
	t.Cleanup(other.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(redirector.Close)
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", func(c *Config) {
		c.RepoURL = redirector.URL + "/repo.git"
	})
	if got := h.get(t, "/r/0.git/info/refs?service=git-upload-pack", "Bearer "+h.gw.Bearer()); got != http.StatusBadGateway {
		t.Fatalf("GET through a redirecting forge = %d, want 502", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(elsewhere) != 0 {
		t.Fatalf("the redirect target was reached: %v", elsewhere)
	}
}

func TestAnOversizePushIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", func(c *Config) { c.MaxPack = 64 << 10 })
	h.forge.seed()
	dir := h.clone()
	gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
	noise := make([]byte, 256<<10)
	rng := rand.New(rand.NewPCG(3, 4))
	for i := range noise {
		noise[i] = byte(rng.Uint32())
	}
	writeFile(t, filepath.Join(dir, "noise.bin"), string(noise))
	gittest.Run(t, dir, "add", "noise.bin")
	gittest.Run(t, dir, "commit", "--quiet", "-m", "noise")
	h.forge.resetLog()
	if out, err := pushTry(dir, "origin", "feature"); err == nil {
		t.Fatalf("a push over the bound went through:\n%s", out)
	}
	if got := h.forge.ref("refs/heads/feature"); got != "" {
		t.Fatalf("forge feature = %q after an oversize push, want none", got)
	}
	if n := h.forge.receivePackPOSTs(); n != 0 {
		t.Fatalf("the forge received %d receive-pack POSTs for an oversize push", n)
	}
}

func TestARunWithoutPushAllowanceCannotPush(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeNone}, "main", nil)
	h.forge.seed()
	dir := h.clone()
	gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
	commit(t, dir, "a.txt", "one\n")
	h.forge.resetLog()
	if out, err := pushTry(dir, "origin", "feature"); err == nil {
		t.Fatalf("a run with allowance none pushed:\n%s", out)
	}
	for _, r := range h.forge.requests() {
		if strings.Contains(r, "receive-pack") {
			t.Fatalf("the forge was asked for receive-pack by a run that may not push: %v", h.forge.requests())
		}
	}
	refused := false
	for _, e := range h.recorded() {
		refused = refused || (e.Kind == EventRefused && e.Reason == "this run may not push")
	}
	if !refused {
		t.Fatalf("no %s event for the refused push service: %+v", EventRefused, h.recorded())
	}
}

func TestPushOptionsAreRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	dir := h.clone()
	gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
	commit(t, dir, "a.txt", "one\n")
	h.forge.resetLog()
	out, err := pushTry(dir, "-o", "merge_request.create", "origin", "feature")
	// The gateway's advertisement offers no push-options: git refuses the
	// option itself, before sending anything.
	if err == nil || !strings.Contains(out, "does not support push options") {
		t.Fatalf("a push with a push option was not refused (err=%v):\n%s", err, out)
	}
	if n := h.forge.receivePackPOSTs(); n != 0 {
		t.Fatalf("the forge received %d receive-pack POSTs for a push with a push option", n)
	}
	if got := h.forge.ref("refs/heads/feature"); got != "" {
		t.Fatalf("forge feature = %q after a refused push, want none", got)
	}
}

func TestPushFromAShallowCloneIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	work := h.forgeWorkFrom(h.forge.ref("refs/heads/main"))
	gittest.Run(t, work, "checkout", "--quiet", "-B", "main")
	commit(t, work, "b.txt", "two\n")
	gittest.Run(t, work, "push", "--quiet", h.forge.bare, "main")
	dir := filepath.Join(t.TempDir(), "shallow")
	gittest.Run(t, "", "clone", "--quiet", "--depth", "1", "-c", "http.extraHeader=Authorization: Bearer "+h.gw.Bearer(), h.gatewayURL(), dir)
	gittest.Run(t, dir, "checkout", "--quiet", "-b", "feature")
	commit(t, dir, "a.txt", "one\n")
	out, err := pushTry(dir, "origin", "feature")
	if err == nil || !strings.Contains(out, "iterion gateway: pushes from a shallow history are refused") {
		t.Fatalf("a push from a shallow clone was not refused (err=%v):\n%s", err, out)
	}
	if got := h.forge.ref("refs/heads/feature"); got != "" {
		t.Fatalf("forge feature = %q after a refused push, want none", got)
	}
}

// TestAnEmptyRepositoryMayBeBootstrapped is the operator's rule: the default
// branch may be created only while the forge holds no ref at all.
func TestAnEmptyRepositoryMayBeBootstrapped(t *testing.T) {
	t.Run("empty forge", func(t *testing.T) {
		h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
		dir := h.clone()
		created := commit(t, dir, "a.txt", "one\n")
		if out, err := pushTry(dir, "origin", "HEAD:refs/heads/main"); err != nil {
			t.Fatalf("bootstrapping the default branch of an empty repository was refused: %v\n%s", err, out)
		}
		if got := h.forge.ref("refs/heads/main"); got != created {
			t.Fatalf("forge main = %q, want %s", got, created)
		}
	})
	t.Run("forge with any ref", func(t *testing.T) {
		h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
		dir := h.clone()
		commit(t, dir, "a.txt", "one\n")
		h.forge.pushOrphan("other")
		out, err := pushTry(dir, "origin", "HEAD:refs/heads/main")
		if err == nil || !strings.Contains(out, "iterion gateway: the default branch is never pushed") {
			t.Fatalf("creating the default branch of a non-empty repository was not refused (err=%v):\n%s", err, out)
		}
		if got := h.forge.ref("refs/heads/main"); got != "" {
			t.Fatalf("forge main = %q, want none", got)
		}
	})
}

// leaseHarness is a state_ref gateway whose state branch the client created
// through it; it returns the client clone and the branch's first commit.
func leaseHarness(t *testing.T) (*harness, string, string) {
	t.Helper()
	h := newHarness(t, Allowance{Mode: ModeStateRef, Ref: "refs/heads/" + stateBranch}, "main", nil)
	h.forge.seed()
	dir := h.clone()
	gittest.Run(t, dir, "checkout", "--quiet", "-b", stateBranch)
	first := commit(t, dir, "state.json", "{\"lease\":1}\n")
	if out, err := pushTry(dir, "origin", "HEAD:refs/heads/"+stateBranch); err != nil {
		t.Fatalf("creating the state branch: %v\n%s", err, out)
	}
	return h, dir, first
}

const stateBranch = "iterion/state/security-posture"

// TestALeaseCompareAndSwapFastForwards is security-posture's write: a
// force-with-lease push naming the sha the commit builds on.
func TestALeaseCompareAndSwapFastForwards(t *testing.T) {
	h, dir, first := leaseHarness(t)
	next := commit(t, dir, "state.json", "{\"lease\":2}\n")
	out, err := pushTry(dir, "--force-with-lease=refs/heads/"+stateBranch+":"+first, "origin", "HEAD:refs/heads/"+stateBranch)
	if err != nil {
		t.Fatalf("a lease push with the right expected sha was refused: %v\n%s", err, out)
	}
	if got := h.forge.ref("refs/heads/" + stateBranch); got != next {
		t.Fatalf("forge state branch = %q, want %s", got, next)
	}
}

// TestAStaleLeaseIsRefused moves the forge's state branch from a second
// clone. Moved before the push, git itself refuses the lease against the
// advertisement; moved between the advertisement and the push, the gateway's
// comparison against its mirror refuses it — the forge's own compare-and-swap
// is disabled here, so the gateway's check is the one under test.
func TestAStaleLeaseIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window bool
		want   string
	}{
		{name: "moved before the push", want: "stale info"},
		{name: "moved after the advertisement", window: true, want: "iterion gateway: stale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, dir, first := leaseHarness(t)
			side := h.forgeWorkFrom(first)
			moved := commit(t, side, "state.json", "{\"lease\":\"other holder\"}\n")
			move := func() {
				gittest.Run(t, side, "push", "--quiet", h.forge.bare, "HEAD:refs/heads/"+stateBranch)
			}
			h.forge.mu.Lock()
			h.forge.skipCAS = true
			if tc.window {
				h.forge.onReceiveAdvert = move
			}
			h.forge.mu.Unlock()
			if !tc.window {
				move()
			}
			commit(t, dir, "state.json", "{\"lease\":2}\n")
			out, err := pushTry(dir, "--force-with-lease=refs/heads/"+stateBranch+":"+first, "origin", "HEAD:refs/heads/"+stateBranch)
			if err == nil || !strings.Contains(out, tc.want) {
				t.Fatalf("a stale lease was not refused with %q (err=%v):\n%s", tc.want, err, out)
			}
			if got := h.forge.ref("refs/heads/" + stateBranch); got != moved {
				t.Fatalf("forge state branch = %q, want the other holder's %s", got, moved)
			}
		})
	}
}

// TestARunWithoutPushAllowanceCannotPostAPush sends the push request a
// client would send after the advertisement: refused before the forge is
// asked anything.
func TestARunWithoutPushAllowanceCannotPostAPush(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeNone}, "main", nil)
	h.forge.seed()
	h.forge.resetLog()
	var body bytes.Buffer
	line, _ := encodePkt([]byte(zero + " " + oidA + " refs/heads/feature\x00report-status\n"))
	body.Write(line)
	body.WriteString(pktFlush)
	resp := h.post(t, "/git-receive-pack", contentTypeReceivePackRequest, &body)
	if !strings.Contains(resp, "iterion gateway: this run may not push") {
		t.Fatalf("a push request under allowance none was not refused:\n%q", resp)
	}
	if reqs := h.forge.requests(); len(reqs) != 0 {
		t.Fatalf("the forge was asked %v for a run that may not push", reqs)
	}
}

// rawPush builds a receive-pack request body: the commands, a flush and pack.
func rawPush(t *testing.T, caps string, pack []byte, commands ...Command) []byte {
	t.Helper()
	var body bytes.Buffer
	for i, c := range commands {
		line := c.Old + " " + c.New + " " + c.Ref
		if i == 0 {
			line += "\x00" + caps
		}
		p, err := encodePkt([]byte(line + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		body.Write(p)
	}
	body.WriteString(pktFlush)
	body.Write(pack)
	return body.Bytes()
}

// packOf returns a pack of the objects of revs (rev-list syntax) in dir.
func packOf(t *testing.T, dir string, revs ...string) []byte {
	t.Helper()
	cmd := gittest.Cmd(dir, "pack-objects", "--stdout", "--revs")
	cmd.Stdin = strings.NewReader(strings.Join(revs, "\n") + "\n")
	pack, err := cmd.Output()
	if err != nil {
		t.Fatalf("pack-objects: %v", err)
	}
	return pack
}

// postRaw sends body to the gateway's receive-pack with extra headers and
// returns the status and body.
func (h *harness) postRaw(t *testing.T, body []byte, header map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.gatewayURL()+"/git-receive-pack", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentTypeReceivePackRequest)
	req.Header.Set("Authorization", "Bearer "+h.gw.Bearer())
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestABranchMovedOntoANonCommitIsRefused(t *testing.T) {
	// The run created feature on an earlier claim.
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", ranFeature)
	seeded := h.forge.seed("feature")
	dir := h.clone()
	tree := gittest.Run(t, dir, "rev-parse", seeded+"^{tree}")
	body := rawPush(t, "report-status", packOf(t, dir, tree, "^"+seeded),
		Command{Old: seeded, New: tree, Ref: "refs/heads/feature"})
	_, resp := h.postRaw(t, body, nil)
	if !strings.Contains(resp, "ng refs/heads/feature iterion gateway: "+tree+" is not a commit") {
		t.Fatalf("a branch moved onto a tree was not refused as a non-commit:\n%q", resp)
	}
	if got := h.forge.ref("refs/heads/feature"); got != seeded {
		t.Fatalf("forge feature = %q, want %s", got, seeded)
	}
}

func TestAGzipEncodedPushIsDecoded(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	seeded := h.forge.seed()
	dir := h.clone()
	created := commit(t, dir, "a.txt", "one\n")
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(rawPush(t, "report-status", packOf(t, dir, created, "^"+seeded),
		Command{Old: zero, New: created, Ref: "refs/heads/feature"}))
	_ = zw.Close()
	status, resp := h.postRaw(t, gz.Bytes(), map[string]string{"Content-Encoding": "gzip"})
	if status != http.StatusOK || !strings.Contains(resp, "ok refs/heads/feature") {
		t.Fatalf("a gzip-encoded push answered %d:\n%q", status, resp)
	}
	if got := h.forge.ref("refs/heads/feature"); got != created {
		t.Fatalf("forge feature = %q, want %s", got, created)
	}
}

func TestAPushWithoutAStatusReportIsRefusedWith403(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	seeded := h.forge.seed()
	dir := h.clone()
	next := commit(t, dir, "a.txt", "one\n")
	status, resp := h.postRaw(t, rawPush(t, "side-band-64k", packOf(t, dir, next, "^"+seeded),
		Command{Old: seeded, New: next, Ref: "refs/heads/main"}), nil)
	if status != http.StatusForbidden || !strings.Contains(resp, "default branch") {
		t.Fatalf("a refused push without report-status answered %d %q, want 403 naming the reason", status, resp)
	}
}

func TestASignedPushIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	h.forge.resetLog()
	var body bytes.Buffer
	for _, l := range []string{"push-cert\x00report-status\n", "certificate version 0.1\n", "push-cert-end\n"} {
		p, _ := encodePkt([]byte(l))
		body.Write(p)
	}
	body.WriteString(pktFlush)
	status, resp := h.postRaw(t, body.Bytes(), nil)
	if status != http.StatusForbidden || !strings.Contains(resp, "push-cert") {
		t.Fatalf("a signed push answered %d %q, want 403 naming push-cert", status, resp)
	}
	if n := h.forge.receivePackPOSTs(); n != 0 {
		t.Fatalf("the forge received %d receive-pack POSTs for a signed push", n)
	}
}

func TestAPushWithAnotherContentTypeIsRefused(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	h.forge.resetLog()
	status, _ := h.postRaw(t, rawPush(t, "report-status", nil, Command{Old: zero, New: oidA, Ref: "refs/heads/feature"}),
		map[string]string{"Content-Type": "application/octet-stream"})
	if status != http.StatusUnsupportedMediaType {
		t.Fatalf("a push of another Content-Type answered %d, want 415", status)
	}
	if reqs := h.forge.requests(); len(reqs) != 0 {
		t.Fatalf("the forge was asked %v", reqs)
	}
}

// TestAForgeRefusingTheTokenAnswers502 keeps a forge 401 from reaching the
// agent's git as a 401, which would make it ask for credentials.
func TestAForgeRefusingTheTokenAnswers502(t *testing.T) {
	h := newHarness(t, Allowance{Mode: ModeBranches}, "main", nil)
	h.forge.seed()
	h.forge.accept("another-token")
	if got := h.get(t, "/r/0.git/info/refs?service=git-upload-pack", "Bearer "+h.gw.Bearer()); got != http.StatusBadGateway {
		t.Fatalf("GET through a forge refusing the token = %d, want 502", got)
	}
}

func TestNewRefusesAnInvalidConfig(t *testing.T) {
	scratch := t.TempDir()
	valid := func() Config {
		return Config{
			RepoURL:    "https://forge.example/group/repo.git",
			Allowance:  Allowance{Mode: ModeBranches},
			Token:      func() (string, error) { return "t", nil },
			Transport:  &http.Transport{},
			ScratchDir: scratch,
			Events:     func(Event) {},
		}
	}
	if _, err := New(valid()); err != nil {
		t.Fatalf("the valid config was refused: %v", err)
	}
	for name, mutate := range map[string]func(*Config){
		"userinfo":          func(c *Config) { c.RepoURL = "https://user:pass@forge.example/repo.git" },
		"ssh":               func(c *Config) { c.RepoURL = "ssh://forge.example/repo.git" },
		"query":             func(c *Config) { c.RepoURL = "https://forge.example/repo.git?x=1" },
		"fragment":          func(c *Config) { c.RepoURL = "https://forge.example/repo.git#x" },
		"no host":           func(c *Config) { c.RepoURL = "https:///repo.git" },
		"bad allowance":     func(c *Config) { c.Allowance = Allowance{Mode: "all"} },
		"bad default":       func(c *Config) { c.DefaultBranch = "a..b" },
		"no token":          func(c *Config) { c.Token = nil },
		"no transport":      func(c *Config) { c.Transport = nil },
		"no events":         func(c *Config) { c.Events = nil },
		"relative scratch":  func(c *Config) { c.ScratchDir = "scratch" },
		"missing scratch":   func(c *Config) { c.ScratchDir = filepath.Join(scratch, "absent") },
		"short bearer":      func(c *Config) { c.Bearer = "short" },
		"bearer whitespace": func(c *Config) { c.Bearer = strings.Repeat("a", 40) + " b" },
	} {
		c := valid()
		mutate(&c)
		if _, err := New(c); err == nil {
			t.Errorf("%s: New accepted the config", name)
		}
	}
}

func TestTheGeneratedBearerIsPerGateway(t *testing.T) {
	scratch := t.TempDir()
	cfg := Config{
		RepoURL:    "https://forge.example/repo.git",
		Allowance:  Allowance{Mode: ModeNone},
		Token:      func() (string, error) { return "t", nil },
		Transport:  &http.Transport{},
		ScratchDir: scratch,
		Events:     func(Event) {},
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Bearer()) < 32 || a.Bearer() == b.Bearer() {
		t.Fatalf("generated bearers %q and %q: want two distinct values of at least 32 characters", a.Bearer(), b.Bearer())
	}
}

func TestTheMaxPackBound(t *testing.T) {
	t.Setenv(MaxPackEnv, "")
	if got, err := resolveMaxPack(0); err != nil || got != DefaultMaxPack {
		t.Fatalf("no bound set: %d, %v; want the default %d", got, err, DefaultMaxPack)
	}
	t.Setenv(MaxPackEnv, "1048576")
	if got, err := resolveMaxPack(0); err != nil || got != 1<<20 {
		t.Fatalf("%s=1048576: %d, %v", MaxPackEnv, got, err)
	}
	if got, err := resolveMaxPack(5); err != nil || got != 5 {
		t.Fatalf("a configured bound: %d, %v; want 5", got, err)
	}
	for _, bad := range []string{"2G", "-1", "0", "1.5"} {
		t.Setenv(MaxPackEnv, bad)
		if got, err := resolveMaxPack(0); err == nil {
			t.Errorf("%s=%q resolved to %d, want an error", MaxPackEnv, bad, got)
		}
	}
}

// ranFeature configures a gateway whose run created refs/heads/feature on an
// earlier claim.
func ranFeature(cfg *Config) { cfg.CreatedRefs = []string{"refs/heads/feature"} }
