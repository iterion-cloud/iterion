// Package gitgateway is the per-run git smart-HTTP gateway: the one door
// through which a run's agent reaches its bound forge repository over git.
//
// The agent's clone talks to the gateway with a per-run bearer, never the
// forge token. The gateway serves exactly one repository at RepoPath and
// forwards to the bound upstream URL with the run's forge token, which it
// asks of a TokenFunc on every request so a refreshed token takes effect at
// once. Fetches pass through verbatim. Pushes are judged before any byte
// reaches the forge: the sealed Allowance decides which refs a run may
// write, the default branch and iterion's own namespaces are refused,
// deletions are refused, and an update must be a fast-forward proven against
// a runner-private mirror of the forge. A refused push gets an in-protocol
// `ng <ref> iterion gateway: <reason>` per command and an event; the forge
// sees nothing of it.
//
// The gateway owns no listener: its caller (the runner) binds one, serves
// the Gateway on it, and points the sandbox's git at it.
package gitgateway

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	gitlib "github.com/iterion-cloud/iterion/pkg/git"
)

// RepoPath is the path of the one repository a gateway serves. The sandbox's
// git reaches it through `url.<gateway>/r/0.git.insteadOf=<repo URL>`.
const RepoPath = "/r/0.git"

// MaxPackEnv is the operator's override of the largest push (command list and
// pack, decoded) a gateway accepts, in bytes.
const MaxPackEnv = "ITERION_GIT_GATEWAY_MAX_PACK"

// DefaultMaxPack is the push bound when neither Config.MaxPack nor MaxPackEnv
// sets one.
const DefaultMaxPack int64 = 2 << 30

const (
	contentTypeReceivePackRequest = "application/x-git-receive-pack-request"
	contentTypeReceivePackResult  = "application/x-git-receive-pack-result"
)

// EventKind names a gateway event on the run's timeline.
type EventKind string

const (
	// EventRefused records a push (or a push service) the gateway refused.
	EventRefused EventKind = "git_gateway_refused"
	// EventPushed records a ref the gateway forwarded to the forge and the
	// forge confirmed (`ok <ref>` in a report whose pack it unpacked).
	EventPushed EventKind = "git_gateway_pushed"
	// EventNotPushed records a ref the gateway forwarded to the forge that
	// the forge did not confirm: it refused it (`ng`, with the forge's
	// reason), failed to unpack the push, answered another HTTP status, or
	// answered a report the gateway could not read (the reason says which).
	EventNotPushed EventKind = "git_gateway_not_pushed"
)

// Event is one gateway decision. Ref, Old and New are empty when the refusal
// concerns the whole service rather than a command; Status is the forge's
// HTTP status of a forwarded push; Reason says why a ref was refused or not
// pushed.
type Event struct {
	Kind   EventKind
	Ref    string
	Old    string
	New    string
	Reason string
	Status int
}

// TokenFunc returns the run's current forge token. It is called on every
// upstream request; an error or an empty token answers the agent 503.
type TokenFunc func() (string, error)

// Config is what a gateway is built from.
type Config struct {
	// RepoURL is the bound upstream repository (http or https, no userinfo,
	// no query). Every upstream request goes to RepoURL plus a smart-HTTP
	// suffix, nowhere else.
	RepoURL string
	// DefaultBranch is the sealed default branch (`main` or
	// `refs/heads/main`); empty when the server did not know it. The forge's
	// own HEAD is added to it on every push.
	DefaultBranch string
	// Allowance is the run's sealed push allowance.
	Allowance Allowance
	// Token returns the run's current forge token.
	Token TokenFunc
	// Transport carries every upstream request. It must be SSRF-safe (the
	// clone guard's dialer: httpdial.SafeTransport) and must not follow a
	// proxy the guard did not vet; the gateway never follows a redirect.
	Transport http.RoundTripper
	// GitEnv is added to the environment of the gateway's host-side git
	// commands (the mirror's fetch): the clone guard's proxy variables.
	GitEnv []string
	// ScratchDir is a runner-private directory the gateway owns: it holds
	// the mirror, the push spool and the quarantines. Never mounted into the
	// sandbox.
	ScratchDir string
	// Events receives every gateway decision, synchronously.
	Events func(Event)
	// Bearer is the per-run gateway token the sandbox's git presents. Empty
	// means the gateway generates one (Gateway.Bearer).
	Bearer string
	// MaxPack bounds one push in bytes; 0 reads MaxPackEnv, then
	// DefaultMaxPack.
	MaxPack int64
	// CreatedRefs are the branches this run already created through an
	// earlier gateway (an earlier claim of the same run), read from the
	// run's durable record of forge-confirmed creations — never from the
	// forge. In ModeBranches they, and the branches this gateway sees the
	// forge confirm as created, are the only existing branches the run may
	// update.
	CreatedRefs []string
}

// Gateway is one run's git gateway. It is an http.Handler.
type Gateway struct {
	repoURL   string
	allowance Allowance
	token     TokenFunc
	client    *http.Client
	gitEnv    []string
	scratch   string
	events    func(Event)
	bearer    string
	maxPack   int64

	defaultsMu sync.Mutex
	defaults   []string

	createdMu sync.Mutex
	created   map[string]bool

	mirrorMu sync.Mutex

	// afterProof runs between a push's proof and its forwarding. Tests move
	// the forge's ref there to exercise the forge's own compare-and-swap.
	afterProof func()
}

// New validates cfg and builds a gateway. Nothing is dialled here.
func New(cfg Config) (*Gateway, error) {
	repoURL, err := checkRepoURL(cfg.RepoURL)
	if err != nil {
		return nil, err
	}
	if err := cfg.Allowance.validate(); err != nil {
		return nil, err
	}
	var defaults []string
	if cfg.DefaultBranch != "" {
		ref := cfg.DefaultBranch
		if !strings.HasPrefix(ref, branchPrefix) {
			ref = branchPrefix + ref
		}
		if err := checkBranchRef(ref); err != nil {
			return nil, fmt.Errorf("gitgateway: default branch: %w", err)
		}
		defaults = []string{ref}
	}
	if cfg.Token == nil {
		return nil, errors.New("gitgateway: Config.Token is required")
	}
	if cfg.Transport == nil {
		return nil, errors.New("gitgateway: Config.Transport is required (an SSRF-safe transport)")
	}
	if cfg.Events == nil {
		return nil, errors.New("gitgateway: Config.Events is required")
	}
	if !filepath.IsAbs(cfg.ScratchDir) {
		return nil, fmt.Errorf("gitgateway: Config.ScratchDir %q is not an absolute path", cfg.ScratchDir)
	}
	if st, err := os.Stat(cfg.ScratchDir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("gitgateway: Config.ScratchDir %q is not a directory: %v", cfg.ScratchDir, err)
	}
	bearer := cfg.Bearer
	if bearer == "" {
		var raw [32]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, fmt.Errorf("gitgateway: generate the gateway bearer: %w", err)
		}
		bearer = hex.EncodeToString(raw[:])
	} else if len(bearer) < 32 || strings.ContainsAny(bearer, " \t\r\n") {
		return nil, errors.New("gitgateway: Config.Bearer must be at least 32 characters without whitespace")
	}
	maxPack, err := resolveMaxPack(cfg.MaxPack)
	if err != nil {
		return nil, err
	}
	created := make(map[string]bool, len(cfg.CreatedRefs))
	for _, ref := range cfg.CreatedRefs {
		if err := checkBranchRef(ref); err != nil {
			return nil, fmt.Errorf("gitgateway: created ref: %w", err)
		}
		created[ref] = true
	}
	return &Gateway{
		repoURL:   repoURL,
		allowance: cfg.Allowance,
		token:     cfg.Token,
		client: &http.Client{
			Transport: cfg.Transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		gitEnv:   slices.Clone(cfg.GitEnv),
		scratch:  cfg.ScratchDir,
		events:   cfg.Events,
		bearer:   bearer,
		maxPack:  maxPack,
		defaults: defaults,
		created:  created,
	}, nil
}

// Bearer returns the per-run token the sandbox's git must present as
// `Authorization: Bearer <token>`. It is a secret of the run.
func (g *Gateway) Bearer() string { return g.bearer }

// checkRepoURL accepts an http(s) URL with a host, no userinfo, no query and
// no fragment, and returns it without a trailing slash.
func checkRepoURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("gitgateway: the repository URL does not parse")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", fmt.Errorf("gitgateway: the repository URL scheme %q is not http(s)", u.Scheme)
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", errors.New("gitgateway: the repository URL must name a host and carry no userinfo, query or fragment")
	}
	return strings.TrimSuffix(raw, "/"), nil
}

// resolveMaxPack returns the configured bound, else MaxPackEnv, else
// DefaultMaxPack. A MaxPackEnv that is not a positive integer is an error:
// an operator's bound silently replaced by the default never took.
func resolveMaxPack(configured int64) (int64, error) {
	if configured > 0 {
		return configured, nil
	}
	raw, ok := os.LookupEnv(MaxPackEnv)
	if !ok || raw == "" {
		return DefaultMaxPack, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("gitgateway: %s=%q is not a positive number of bytes", MaxPackEnv, raw)
	}
	return n, nil
}

// errNoToken answers 503: the run holds no usable forge token right now.
var errNoToken = errors.New("the run holds no usable forge token")

// errRedirect answers 502: the forge answered with a redirect, which the
// gateway never follows.
var errRedirect = errors.New("the forge answered with a redirect, which the gateway does not follow")

// errForgeAuth answers 502: the forge refused the run's token.
var errForgeAuth = errors.New("the forge refused the run's credential")

func (g *Gateway) currentToken() (string, error) {
	tok, err := g.token()
	if err != nil {
		return "", fmt.Errorf("%w: %v", errNoToken, err)
	}
	if tok == "" {
		return "", errNoToken
	}
	return tok, nil
}

// ServeHTTP serves the smart-HTTP routes of RepoPath; every other path is 404.
// A request without the gateway's bearer is 401 and reaches nothing.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !g.authorized(r) {
		http.Error(w, reasonPrefix+"missing or wrong gateway bearer", http.StatusUnauthorized)
		return
	}
	if r.URL.RawPath != "" {
		http.NotFound(w, r)
		return
	}
	switch path := r.URL.Path; {
	case path == RepoPath+"/info/refs" && r.Method == http.MethodGet:
		g.serveInfoRefs(w, r)
	case path == RepoPath+"/git-upload-pack" && r.Method == http.MethodPost && r.URL.RawQuery == "":
		g.serveUploadPack(w, r)
	case path == RepoPath+"/git-receive-pack" && r.Method == http.MethodPost && r.URL.RawQuery == "":
		g.serveReceivePack(w, r)
	case strings.HasPrefix(path, RepoPath+"/info/lfs/"):
		http.Error(w, reasonPrefix+"git LFS is not served by this gateway", http.StatusNotImplemented)
	default:
		http.NotFound(w, r)
	}
}

// authorized reports whether r carries exactly one Authorization header,
// `Bearer <the gateway's bearer>`.
func (g *Gateway) authorized(r *http.Request) bool {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	got, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(g.bearer)) == 1
}

func (g *Gateway) serveInfoRefs(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) != 1 || len(q["service"]) != 1 {
		http.NotFound(w, r)
		return
	}
	switch q.Get("service") {
	case "git-upload-pack":
		resp, err := g.upstream(r.Context(), http.MethodGet, "/info/refs?service=git-upload-pack", nil, -1,
			forwardHeaders(r.Header, true))
		if err != nil {
			g.upstreamError(w, err)
			return
		}
		relay(w, resp)
	case "git-receive-pack":
		g.serveReceivePackAdvertisement(w, r)
	default:
		http.NotFound(w, r)
	}
}

// serveReceivePackAdvertisement forwards the forge's receive-pack
// advertisement with no-thin added to its capabilities. A run whose
// allowance is ModeNone is refused here already, before the forge is asked.
// Protocol v0 is forced (no Git-Protocol header): the first ref line must be
// the one the capabilities ride on.
func (g *Gateway) serveReceivePackAdvertisement(w http.ResponseWriter, r *http.Request) {
	if g.allowance.Mode == ModeNone {
		g.refuseService(w, "this run may not push")
		return
	}
	hdr := forwardHeaders(r.Header, false)
	hdr.Set("Accept-Encoding", "identity")
	resp, err := g.upstream(r.Context(), http.MethodGet, "/info/refs?service=git-receive-pack", nil, -1, hdr)
	if err != nil {
		g.upstreamError(w, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		relay(w, resp)
		return
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "" && ce != "identity" {
		http.Error(w, reasonPrefix+"the forge encoded its advertisement ("+ce+") although identity was asked", http.StatusBadGateway)
		return
	}
	prefix, err := noThinPrefix(resp.Body)
	if err != nil {
		http.Error(w, reasonPrefix+"the forge's receive-pack advertisement is unreadable: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(prefix)
	_, _ = copyFlushing(w, resp.Body)
}

func (g *Gateway) serveUploadPack(w http.ResponseWriter, r *http.Request) {
	resp, err := g.upstream(r.Context(), http.MethodPost, "/git-upload-pack", r.Body, r.ContentLength,
		forwardHeaders(r.Header, true))
	if err != nil {
		g.upstreamError(w, err)
		return
	}
	relay(w, resp)
}

// refuseService refuses a whole push service (no command to answer for).
func (g *Gateway) refuseService(w http.ResponseWriter, reason string) {
	g.events(Event{Kind: EventRefused, Reason: reason})
	http.Error(w, reasonPrefix+reason, http.StatusForbidden)
}

// serveReceivePack judges a push and forwards it only when every command
// passes: the allowance and ref policy first, then, for updates, the
// fast-forward proof against the mirror. The decoded request is spooled to
// disk under the bound, and the spooled bytes are what the forge receives.
func (g *Gateway) serveReceivePack(w http.ResponseWriter, r *http.Request) {
	if g.allowance.Mode == ModeNone {
		g.refuseService(w, "this run may not push")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != contentTypeReceivePackRequest {
		http.Error(w, reasonPrefix+"unexpected Content-Type "+strconv.Quote(ct), http.StatusUnsupportedMediaType)
		return
	}
	body, err := decodedBody(r)
	if err != nil {
		http.Error(w, reasonPrefix+err.Error(), http.StatusUnsupportedMediaType)
		return
	}
	spool, err := os.CreateTemp(g.scratch, "push-*.spool")
	if err != nil {
		http.Error(w, reasonPrefix+"cannot spool the push", http.StatusInternalServerError)
		return
	}
	spoolPath := spool.Name()
	defer func() {
		_ = spool.Close()
		_ = os.Remove(spoolPath)
	}()
	limited := &limitReader{r: body, n: g.maxPack}
	req, err := parsePushRequest(io.TeeReader(limited, spool))
	// Read before the switch: looking for the end of the body may pass the
	// bound, which the first case answers.
	probe := isProbe(err, limited)
	switch {
	case limited.exceeded:
		g.refuseOversize(w)
		return
	case errors.Is(err, errPushCert):
		g.refuseService(w, errPushCert.Error())
		return
	case probe:
		// The probe asks whether the push that follows will be let in. The
		// bearer is already checked; a run left without a usable forge token
		// hears it here rather than after the whole pack. The probe names no
		// ref, so there is nothing else to judge nor to forward: git's own
		// receive-pack answers it with an empty result.
		if _, err := g.currentToken(); err != nil {
			g.upstreamError(w, err)
			return
		}
		w.Header().Set("Content-Type", contentTypeReceivePackResult)
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		return
	case err != nil:
		http.Error(w, reasonPrefix+"unreadable push: "+err.Error(), http.StatusBadRequest)
		return
	}

	view, err := g.forgeView(r.Context())
	if err != nil {
		g.upstreamError(w, err)
		return
	}
	created := g.createdRefs()
	reasons := make([]string, len(req.commands))
	refused := false
	for i, c := range req.commands {
		switch {
		case req.shallow:
			reasons[i] = "pushes from a shallow history are refused"
		case req.capRefusal != nil:
			reasons[i] = req.capRefusal.Error()
		default:
			reasons[i] = judge(g.allowance, view, created, c)
			if reasons[i] == "" && !req.reportStatus() {
				reasons[i] = "a push that asks no status report (report-status) is refused: the gateway reads the forge's verdict on it"
			}
		}
		refused = refused || reasons[i] != ""
	}
	if refused {
		g.refusePush(w, req, reasons, limited)
		return
	}

	packOffset, err := spool.Seek(0, io.SeekCurrent)
	if err != nil {
		http.Error(w, reasonPrefix+"cannot spool the push", http.StatusInternalServerError)
		return
	}
	if _, err := io.Copy(spool, limited); err != nil {
		if limited.exceeded {
			g.refuseOversize(w)
			return
		}
		http.Error(w, reasonPrefix+"reading the push failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := spool.Sync(); err != nil {
		http.Error(w, reasonPrefix+"cannot spool the push", http.StatusInternalServerError)
		return
	}

	updates := map[int]Command{}
	for i, c := range req.commands {
		if !c.IsCreate() {
			updates[i] = c
		}
	}
	if len(updates) > 0 {
		proofReasons, err := g.proveFastForward(r.Context(), req, updates, spoolPath, packOffset)
		if err != nil {
			g.upstreamError(w, fmt.Errorf("the fast-forward proof could not run: %w", err))
			return
		}
		if len(proofReasons) > 0 {
			for i, reason := range proofReasons {
				reasons[i] = reason
			}
			g.refusePush(w, req, reasons, limited)
			return
		}
	}
	if g.afterProof != nil {
		g.afterProof()
	}

	size, err := spool.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = spool.Seek(0, io.SeekStart)
	}
	if err != nil {
		http.Error(w, reasonPrefix+"cannot replay the spooled push", http.StatusInternalServerError)
		return
	}
	hdr := forwardHeaders(r.Header, false)
	hdr.Set("Content-Type", contentTypeReceivePackRequest)
	// The spool holds the decoded request: the forge reads it as identity.
	hdr.Del("Content-Encoding")
	// The gateway reads the forge's status report as it relays it.
	hdr.Set("Accept-Encoding", "identity")
	resp, err := g.upstream(r.Context(), http.MethodPost, "/git-receive-pack", spool, size, hdr)
	if err != nil {
		g.upstreamError(w, err)
		return
	}
	status := resp.StatusCode
	encoding := resp.Header.Get("Content-Encoding")
	report := newForgeReport(req.sideBand())
	relayTee(w, resp, report)
	for _, c := range req.commands {
		ev := Event{Kind: EventPushed, Ref: c.Ref, Old: c.Old, New: c.New, Status: status}
		switch {
		case status != http.StatusOK:
			ev.Reason = fmt.Sprintf("the forge answered HTTP %d", status)
		case encoding != "" && encoding != "identity":
			ev.Reason = "the forge encoded its status report (" + encoding + ") although identity was asked; whether it applied the push is unknown"
		default:
			ev.Reason = report.verdict(c.Ref)
		}
		if ev.Reason != "" {
			ev.Kind = EventNotPushed
		} else if c.IsCreate() {
			g.markCreated(c.Ref)
		}
		g.events(ev)
	}
}

// createdRefs returns a snapshot of the branches this run created.
func (g *Gateway) createdRefs() map[string]bool {
	g.createdMu.Lock()
	defer g.createdMu.Unlock()
	return maps.Clone(g.created)
}

// markCreated records a creation the forge confirmed.
func (g *Gateway) markCreated(ref string) {
	g.createdMu.Lock()
	defer g.createdMu.Unlock()
	g.created[ref] = true
}

// refusePush drains what is left of the request (bounded), records one event
// per command and answers the in-protocol refusal. A client that asked for
// no status report cannot receive an `ng` line; it gets a 403 instead.
func (g *Gateway) refusePush(w http.ResponseWriter, req *pushRequest, reasons []string, rest io.Reader) {
	_, _ = io.Copy(io.Discard, rest)
	for i, c := range req.commands {
		reason := reasons[i]
		if reason == "" {
			reason = siblingRefused
		}
		g.events(Event{Kind: EventRefused, Ref: c.Ref, Old: c.Old, New: c.New, Reason: reason})
	}
	if !req.reportStatus() {
		http.Error(w, reasonPrefix+"push refused: "+firstNonEmpty(reasons), http.StatusForbidden)
		return
	}
	report, err := refusalReport(req, reasons)
	if err != nil {
		http.Error(w, reasonPrefix+"push refused: "+firstNonEmpty(reasons), http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", contentTypeReceivePackResult)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(report)
}

func (g *Gateway) refuseOversize(w http.ResponseWriter) {
	reason := fmt.Sprintf("the push exceeds the gateway's bound of %d bytes (%s)", g.maxPack, MaxPackEnv)
	g.events(Event{Kind: EventRefused, Reason: reason})
	http.Error(w, reasonPrefix+reason, http.StatusRequestEntityTooLarge)
}

func firstNonEmpty(ss []string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// forgeView asks the forge's upload-pack advertisement (protocol v0) for its
// refs and its HEAD, and returns the default branches known so far — the
// sealed one and every HEAD target seen — with whether the forge is empty.
func (g *Gateway) forgeView(ctx context.Context) (forgeView, error) {
	hdr := http.Header{}
	hdr.Set("Accept-Encoding", "identity")
	resp, err := g.upstream(ctx, http.MethodGet, "/info/refs?service=git-upload-pack", nil, -1, hdr)
	if err != nil {
		return forgeView{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return forgeView{}, fmt.Errorf("the forge answered %d to the ref advertisement", resp.StatusCode)
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "" && ce != "identity" {
		return forgeView{}, fmt.Errorf("the forge encoded its ref advertisement (%s) although identity was asked", ce)
	}
	adv, err := readAdvertisement(resp.Body, "git-upload-pack")
	if err != nil {
		return forgeView{}, fmt.Errorf("the forge's ref advertisement is unreadable: %w", err)
	}
	g.defaultsMu.Lock()
	defer g.defaultsMu.Unlock()
	if head := adv.headTarget(); strings.HasPrefix(head, branchPrefix) && !slices.Contains(g.defaults, head) {
		g.defaults = append(g.defaults, head)
	}
	return forgeView{defaults: slices.Clone(g.defaults), empty: len(adv.refs) == 0}, nil
}

// upstream sends one request to the bound repository: RepoURL plus suffix,
// with the run's current token as Basic auth. A redirect is never followed
// and answers errRedirect; a 401 answers errForgeAuth.
func (g *Gateway) upstream(ctx context.Context, method, suffix string, body io.Reader, contentLength int64, hdr http.Header) (*http.Response, error) {
	tok, err := g.currentToken()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, g.repoURL+suffix, body)
	if err != nil {
		return nil, fmt.Errorf("build the forge request: %w", err)
	}
	if body != nil {
		req.ContentLength = contentLength
	}
	req.Header = hdr
	req.Header.Set("Authorization", gitlib.BasicAuthorization(tok))
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach the forge: %w", err)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, errRedirect
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusProxyAuthRequired {
		_ = resp.Body.Close()
		return nil, errForgeAuth
	}
	return resp, nil
}

// upstreamError answers the agent for a request the gateway could not carry.
func (g *Gateway) upstreamError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	if errors.Is(err, errNoToken) {
		status = http.StatusServiceUnavailable
	}
	http.Error(w, reasonPrefix+err.Error(), status)
}

// forwardHeaders copies the request headers git's smart HTTP needs upstream.
// Authorization never crosses: the gateway sets the forge's own. Git-Protocol
// crosses for upload-pack only (protocol v2 fetches); receive-pack stays on
// v0, the protocol the gateway reads.
func forwardHeaders(in http.Header, withProtocol bool) http.Header {
	out := http.Header{}
	names := []string{"Accept", "Accept-Encoding", "Content-Encoding", "Content-Type", "User-Agent"}
	if withProtocol {
		names = append(names, "Git-Protocol")
	}
	for _, name := range names {
		if v := in.Values(name); len(v) > 0 {
			out[http.CanonicalHeaderKey(name)] = slices.Clone(v)
		}
	}
	if out.Get("Accept-Encoding") == "" {
		// Set, so net/http neither asks for gzip nor decodes it behind the
		// relay's back.
		out.Set("Accept-Encoding", "identity")
	}
	return out
}

// relay writes the forge's response to the agent: status, the headers a git
// client reads, and the body streamed with a flush per chunk (progress
// messages on side-band arrive as they are sent).
func relay(w http.ResponseWriter, resp *http.Response) {
	relayTee(w, resp, nil)
}

// relayTee relays resp like relay and feeds every byte of its body to tee
// when tee is set. A client gone mid-relay does not cut tee short: the rest
// of the forge's answer is read for it.
func relayTee(w http.ResponseWriter, resp *http.Response, tee io.Writer) {
	defer func() { _ = resp.Body.Close() }()
	for _, name := range []string{"Content-Type", "Content-Encoding", "Cache-Control", "Expires", "Pragma"} {
		if v := resp.Header.Values(name); len(v) > 0 {
			w.Header()[name] = slices.Clone(v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	src := io.Reader(resp.Body)
	if tee != nil {
		src = io.TeeReader(resp.Body, tee)
	}
	if _, err := copyFlushing(w, src); err != nil && tee != nil {
		_, _ = io.Copy(io.Discard, src)
	}
}

// copyFlushing copies src to w, flushing after every write.
func copyFlushing(w http.ResponseWriter, src io.Reader) (int64, error) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 32*1024)
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return total, werr
			}
			total += int64(n)
			_ = rc.Flush()
		}
		if err == io.EOF {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

// decodedBody returns the request body with its Content-Encoding undone:
// identity or gzip, as git's remote-curl writes them.
func decodedBody(r *http.Request) (io.Reader, error) {
	switch ce := r.Header.Get("Content-Encoding"); ce {
	case "", "identity":
		return r.Body, nil
	case "gzip", "x-gzip":
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, fmt.Errorf("the gzip-encoded push does not decode: %w", err)
		}
		return zr, nil
	default:
		return nil, fmt.Errorf("unsupported Content-Encoding %q", ce)
	}
}

// errTooLarge is returned by limitReader past its bound.
var errTooLarge = errors.New("the push exceeds the gateway's bound")

// limitReader reads at most n bytes of r; one byte more is errTooLarge, and
// exceeded records it.
type limitReader struct {
	r        io.Reader
	n        int64
	exceeded bool
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.exceeded {
		return 0, errTooLarge
	}
	if l.n <= 0 {
		var probe [1]byte
		k, err := l.r.Read(probe[:])
		if k > 0 {
			l.exceeded = true
			return 0, errTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	k, err := l.r.Read(p)
	l.n -= int64(k)
	return k, err
}
