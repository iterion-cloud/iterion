package runtime

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// SandboxGitGatewayRepoPath is the path of the one repository a run's git
// gateway serves (gitgateway.RepoPath). The runtime rewrites the run's
// repository URL onto it; it never imports the gateway itself.
const SandboxGitGatewayRepoPath = "/r/0.git"

// SandboxGitGateway is a run's per-run git gateway as the sandbox wires it:
// the host owns the gateway (its forge token, its refresh, its ref policy);
// the runtime binds a gateway-reachable listener for Handler before the
// container starts and points the container's git at it.
type SandboxGitGateway struct {
	// Handler serves SandboxGitGatewayRepoPath (a *gitgateway.Gateway).
	Handler http.Handler
	// Bearer is the per-run token the container's git presents to the
	// gateway. It is a secret of the run: the host registers it with the
	// run's secret guard, and it is never the forge token.
	Bearer string
	// RepoURL is the run's repository URL, as the workspace's `origin`
	// names it; the container's git reaches it through the gateway.
	RepoURL string
}

// WithSandboxGitGateway hands the engine the run's git gateway. A sandboxed
// TRUSTED run binds a listener for it and points the container's git at it;
// an untrusted run, a run on the host and a noop driver get none of it. Nil
// wires nothing.
func WithSandboxGitGateway(g *SandboxGitGateway) EngineOption {
	return func(e *Engine) { e.sandboxGitGateway = g }
}

// WithGitPushAllowance hands the engine the run's sealed push allowance
// (secrets.Credentials.PushAllowance). The engine's sandbox carries it to the
// subbot children that adopt the sandbox, and a child whose own allowance is
// not within it is refused adoption: the child would push through a gateway
// enforcing an allowance it was not given. The zero value reads as none.
func WithGitPushAllowance(a secrets.GitPushAllowance) EngineOption {
	return func(e *Engine) { e.gitPushAllowance = a }
}

// refuseWiderChildGitPush refuses a child whose push allowance is not within
// the allowance of the sandbox it would adopt.
func refuseWiderChildGitPush(child, parent secrets.GitPushAllowance) error {
	if child.Within(parent) {
		return nil
	}
	return fmt.Errorf("subbot child's git push allowance (mode %q, ref %q) is wider than the allowance of the parent sandbox it would adopt (mode %q, ref %q): the child pushes through the parent's git gateway, which enforces the parent's allowance — refusing rather than running the child on an allowance nothing enforces", child.Mode, child.Ref, parent.Mode, parent.Ref)
}

// gitGatewayHost returns the "http://host:port" base of a listener endpoint
// startSandboxMCPListener advertised, refusing anything else.
func gitGatewayHost(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("runtime: sandbox: git gateway endpoint %q is not an http://host:port listener URL", endpoint)
	}
	return "http://" + u.Host, nil
}

// appendGitGatewayEnv points the container's git at the run's gateway through
// the GIT_CONFIG_COUNT channel, after every entry spec.Env already numbers
// (the gpgsign suppression, the workflow's own): the run's repository URL,
// with and without its `.git` suffix, is rewritten onto the gateway's one
// repository (`url.<gateway>/r/0.git.insteadOf`), and every request to the
// gateway carries the per-run bearer (`http.<gateway>/.extraHeader`). The
// forge token is not in any of it. A malformed GIT_CONFIG_COUNT is an error:
// renumbering over it would clobber the entries it numbers.
func appendGitGatewayEnv(spec *sandbox.Spec, endpoint, repoURL, bearer string) error {
	base, err := gitGatewayHost(endpoint)
	if err != nil {
		return err
	}
	repo := strings.TrimSuffix(strings.TrimSpace(repoURL), "/")
	if repo == "" {
		return fmt.Errorf("runtime: sandbox: the git gateway has no repository URL to rewrite")
	}
	if bearer == "" || strings.ContainsAny(bearer, " \t\r\n") {
		return fmt.Errorf("runtime: sandbox: the git gateway bearer is empty or carries whitespace")
	}
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	next := 0
	if raw, set := spec.Env["GIT_CONFIG_COUNT"]; set && raw != "" {
		n, perr := strconv.Atoi(strings.TrimLeft(raw, " \t\n\v\f\r"))
		if perr != nil || n < 0 {
			return fmt.Errorf("runtime: sandbox: GIT_CONFIG_COUNT=%q is not a non-negative integer; the git gateway entries cannot be appended to the git config it numbers", raw)
		}
		next = n
	}
	withGit, withoutGit := repo, repo
	if strings.HasSuffix(repo, ".git") {
		withoutGit = strings.TrimSuffix(repo, ".git")
	} else {
		withGit = repo + ".git"
	}
	rewrite := "url." + base + SandboxGitGatewayRepoPath + ".insteadOf"
	entries := [][2]string{
		{rewrite, withGit},
		{rewrite, withoutGit},
		{"http." + base + "/.extraHeader", "Authorization: Bearer " + bearer},
	}
	for _, kv := range entries {
		spec.Env[fmt.Sprintf("GIT_CONFIG_KEY_%d", next)] = kv[0]
		spec.Env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", next)] = kv[1]
		next++
	}
	spec.Env["GIT_CONFIG_COUNT"] = strconv.Itoa(next)
	return nil
}

// startSandboxGitGateway binds the run's git gateway listener on the driver's
// gateway-reachable address and appends its git config to spec.Env. It
// starts nothing — and returns nil — for a run handed no gateway and for an
// untrusted run, whatever it was handed. Called past the noop driver's
// return: a run on the host has no container to point anywhere.
func startSandboxGitGateway(spec *sandbox.Spec, driver sandbox.Driver, p SandboxParams) (*http.Server, error) {
	gw := p.GitGateway
	if gw == nil {
		return nil, nil
	}
	if !p.Trust.Trusted() {
		if p.Logger != nil {
			p.Logger.Warn("runtime: sandbox: untrusted run — no git gateway is bound and its container's git is not pointed at one (ADR-162 decision 6)")
		}
		return nil, nil
	}
	if gw.Handler == nil {
		return nil, fmt.Errorf("runtime: sandbox: the run's git gateway has no handler to serve")
	}
	endpoint, srv, err := startSandboxMCPListener(driver, gw.Handler, "")
	if err != nil {
		return nil, fmt.Errorf("runtime: sandbox: git gateway listener: %w", err)
	}
	if err := appendGitGatewayEnv(spec, endpoint, gw.RepoURL, gw.Bearer); err != nil {
		_ = srv.Close()
		return nil, err
	}
	if p.Logger != nil {
		p.Logger.Info("sandbox: git gateway on %s (the container's git reaches %s through it)", endpoint, gw.RepoURL)
	}
	return srv, nil
}
