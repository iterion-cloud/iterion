package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/iterion-cloud/iterion/pkg/gitgateway"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// gitGatewayResponseTimeoutEnv is the operator's bound on how long the run's
// git gateway waits for the forge's response headers to one upstream request
// (a Go duration).
const gitGatewayResponseTimeoutEnv = "ITERION_GIT_GATEWAY_RESPONSE_TIMEOUT"

// defaultGitGatewayResponseTimeout is that bound when the operator sets none.
// A forge answers a large push only once it has received and processed the
// whole pack, which takes far longer than the 15 s the SSRF-safe transport
// allows a header by default.
const defaultGitGatewayResponseTimeout = 10 * time.Minute

// gitGatewayResponseTimeout reads gitGatewayResponseTimeoutEnv. A value that
// is not a positive duration is an error: an operator's bound silently
// replaced by the default never took.
func gitGatewayResponseTimeout() (time.Duration, error) {
	raw, ok := os.LookupEnv(gitGatewayResponseTimeoutEnv)
	if !ok || raw == "" {
		return defaultGitGatewayResponseTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("runner: %s=%q is not a positive Go duration", gitGatewayResponseTimeoutEnv, raw)
	}
	return d, nil
}

// gitGatewayTransport is the gateway's upstream: the SSRF-safe transport the
// clone guard dials with (public unicast when strict, no ambient proxy, no
// redirect — the gateway's client follows none), with its response-header
// bound raised to gitGatewayResponseTimeout for a push the forge is still
// processing.
func gitGatewayTransport(strict bool) (*http.Transport, error) {
	timeout, err := gitGatewayResponseTimeout()
	if err != nil {
		return nil, err
	}
	transport := httpdial.SafeTransport(strict)
	transport.ResponseHeaderTimeout = timeout
	return transport, nil
}

// gitTokenHolder is the run's current forge token as its git gateway reads it
// on every upstream request: seeded from the bundle's clone credential at
// claim, replaced by the clone credential's mid-run refresh
// (refreshGitCredentialsOnce). Nil-receiver safe for the refresh of a run
// that has no gateway.
type gitTokenHolder struct {
	v atomic.Pointer[string]
}

func newGitTokenHolder(token string) *gitTokenHolder {
	h := &gitTokenHolder{}
	h.set(token)
	return h
}

func (h *gitTokenHolder) set(token string) {
	if h != nil {
		h.v.Store(&token)
	}
}

// token is the gitgateway.TokenFunc: an empty holder answers an error, which
// the gateway turns into a 503 for the agent.
func (h *gitTokenHolder) token() (string, error) {
	if h == nil {
		return "", errors.New("the run holds no forge token for its git gateway")
	}
	p := h.v.Load()
	if p == nil || *p == "" {
		return "", errors.New("the run's forge token is empty")
	}
	return *p, nil
}

// gitGatewayHolder returns the token holder of a run's git gateway, seeded
// from the bundle's clone credential, or nil when the run will get no
// gateway: an untrusted run (ADR-162 decision 6), no repository, a repository
// git does not reach over http(s), or no clone credential in the bundle.
// Created before the clone credential's refresh loop starts, so every
// rotation the loop picks up reaches the gateway.
func gitGatewayHolder(ctx context.Context, msg *queue.RunMessage) *gitTokenHolder {
	if !msg.Trust.Trusted() {
		return nil
	}
	lower := strings.ToLower(strings.TrimSpace(msg.RepoURL))
	if !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") {
		return nil
	}
	creds, ok := secrets.CredentialsFromContext(ctx)
	if !ok || creds.Clone == nil || strings.TrimSpace(creds.Clone.Token) == "" {
		return nil
	}
	return newGitTokenHolder(creds.Clone.Token)
}

// gitGatewayAllowance maps the run's sealed push allowance onto the gateway's
// policy, mode by mode: one this runner does not know refuses the run rather
// than reading as some other mode.
func gitGatewayAllowance(a secrets.GitPushAllowance) (gitgateway.Allowance, error) {
	var mode gitgateway.Mode
	switch a.Mode {
	case secrets.GitPushNone:
		mode = gitgateway.ModeNone
	case secrets.GitPushBranches:
		mode = gitgateway.ModeBranches
	case secrets.GitPushPRHead:
		mode = gitgateway.ModePRHead
	case secrets.GitPushStateRef:
		mode = gitgateway.ModeStateRef
	default:
		return gitgateway.Allowance{}, fmt.Errorf("%w: mode %q has no git gateway policy", secrets.ErrGitPushMalformed, a.Mode)
	}
	return gitgateway.Allowance{Mode: mode, Ref: a.Ref}, nil
}

// runGitGateway is one run's git gateway with the host resources it owns.
type runGitGateway struct {
	gw      *gitgateway.Gateway
	sandbox *runtime.SandboxGitGateway
	close   func()
}

// startRunGitGateway builds the run's git gateway from its sealed facts: the
// bound repository msg.RepoURL, the push allowance and default branch of the
// bundle, the forge token holder, an SSRF-safe upstream with a response bound
// sized for a push, the clone guard's proxy for the gateway's own mirror
// fetches, and a scratch directory under the runner's WorkDir that nothing
// mounts. Its bearer is registered with the run's live secret guard (built
// before this call). Its decisions land on the run's timeline. It returns nil for a run
// whose holder is nil (no gateway for it) and on a runner that starts no
// sandbox. The listener is the runtime's:
// it binds one for a sandboxed trusted run (runtime.WithSandboxGitGateway).
func (r *Runner) startRunGitGateway(ctx context.Context, msg *queue.RunMessage, holder *gitTokenHolder, guard *runSecretGuard, logger *iterlog.Logger) (*runGitGateway, error) {
	// A runner that runs every run on itself (ITERION_SANDBOX_OVERRIDE=none)
	// starts no container to point at a gateway.
	if holder == nil || r.cfg.SandboxOverride == "none" {
		return nil, nil
	}
	creds, _ := secrets.CredentialsFromContext(ctx)
	sealed := creds.PushAllowance()
	allowance, err := gitGatewayAllowance(sealed)
	if err != nil {
		return nil, err
	}
	strict := !cloneAllowPrivate()
	transport, err := gitGatewayTransport(strict)
	if err != nil {
		return nil, err
	}

	var closers []func()
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	var gitEnv []string
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(msg.RepoURL)), "https://") {
		host, herr := extractRepoHost(msg.RepoURL)
		if herr != nil {
			return nil, fmt.Errorf("runner: git gateway: %w", herr)
		}
		endpoint, stop, perr := gitproxy.Start(host, gitproxy.Options{Strict: strict})
		if perr != nil {
			return nil, fmt.Errorf("runner: git gateway: %w", perr)
		}
		closers = append(closers, stop)
		gitEnv = gitproxy.Env(endpoint)
	}

	parent := filepath.Join(r.cfg.WorkDir, "gitgw")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		closeAll()
		return nil, fmt.Errorf("runner: git gateway: scratch parent: %w", err)
	}
	scratch, err := os.MkdirTemp(parent, msg.RunID+"-")
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("runner: git gateway: scratch dir: %w", err)
	}
	closers = append(closers, func() {
		if err := os.RemoveAll(scratch); err != nil {
			logger.Warn("runner: run %s: remove the git gateway's scratch dir: %v", msg.RunID, err)
		}
	})

	created, err := r.gitGatewayCreatedRefs(ctx, msg.RunID)
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("runner: git gateway: %w", err)
	}
	gw, err := gitgateway.New(gitgateway.Config{
		RepoURL:       msg.RepoURL,
		DefaultBranch: sealed.DefaultBranch,
		Allowance:     allowance,
		Token:         holder.token,
		Transport:     transport,
		GitEnv:        gitEnv,
		ScratchDir:    scratch,
		Events:        r.gitGatewayEvents(ctx, msg.RunID, logger),
		CreatedRefs:   created,
	})
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("runner: git gateway: %w", err)
	}
	// The bearer is a secret of the run: the container's env carries it, so
	// an agent can print it, and every sink scrubs it from here on.
	guard.registerRotated("git_gateway_bearer", gw.Bearer())
	return &runGitGateway{
		gw:      gw,
		sandbox: &runtime.SandboxGitGateway{Handler: gw, Bearer: gw.Bearer(), RepoURL: msg.RepoURL},
		close:   closeAll,
	}, nil
}

// gitGatewayCreatedRefs returns the branches the run created through its git
// gateway on an earlier claim: the refs of its own git_gateway_pushed events
// whose old value is the zero object id. Those events are the gateway's
// record of creations the forge confirmed (`ok <ref>`), on the run's
// append-only timeline, which survives a redelivery or a resume; the forge's
// own word is never asked. A timeline that cannot be read is an error: the
// set it would leave empty refuses updates, and the run's agent would read a
// refusal with no cause.
func (r *Runner) gitGatewayCreatedRefs(ctx context.Context, runID string) ([]string, error) {
	var refs []string
	seen := map[string]bool{}
	err := r.cfg.Store.ScanEvents(ctx, runID, func(e *store.Event) bool {
		if e.Type != store.EventGitGatewayPushed {
			return true
		}
		ref, _ := e.Data["ref"].(string)
		old, _ := e.Data["old"].(string)
		if ref != "" && old != "" && strings.Trim(old, "0") == "" && !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
		return true
	})
	if err != nil {
		return nil, fmt.Errorf("read the branches the run created from its timeline: %w", err)
	}
	return refs, nil
}

// gitGatewayEvents records every gateway decision on the run's timeline and
// in its log. The append runs on the run's context detached from its
// cancellation: a refusal answered while the run winds down is still a fact.
func (r *Runner) gitGatewayEvents(ctx context.Context, runID string, logger *iterlog.Logger) func(gitgateway.Event) {
	evCtx := context.WithoutCancel(ctx)
	return func(e gitgateway.Event) {
		var typ store.EventType
		switch e.Kind {
		case gitgateway.EventRefused:
			typ = store.EventGitGatewayRefused
			logger.Warn("runner: run %s: git gateway refused %s (%s..%s): %s", runID, e.Ref, e.Old, e.New, e.Reason)
		case gitgateway.EventPushed:
			typ = store.EventGitGatewayPushed
			logger.Info("runner: run %s: git gateway forwarded a push of %s (%s..%s), forge status %d", runID, e.Ref, e.Old, e.New, e.Status)
		case gitgateway.EventNotPushed:
			typ = store.EventGitGatewayNotPushed
			logger.Warn("runner: run %s: git gateway forwarded a push of %s (%s..%s) the forge did not confirm, forge status %d: %s", runID, e.Ref, e.Old, e.New, e.Status, e.Reason)
		default:
			logger.Warn("runner: run %s: git gateway event of unknown kind %q not recorded", runID, e.Kind)
			return
		}
		data := map[string]any{"ref": e.Ref, "old": e.Old, "new": e.New}
		if e.Reason != "" {
			data["reason"] = e.Reason
		}
		if e.Status != 0 {
			data["status"] = e.Status
		}
		if _, err := r.cfg.Store.AppendEvent(evCtx, runID, store.Event{Type: typ, Data: data}); err != nil {
			logger.Warn("runner: run %s: could not record %s: %v", runID, typ, err)
		}
	}
}
