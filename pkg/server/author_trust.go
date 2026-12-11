package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
	"github.com/iterion-cloud/iterion/pkg/webhooks/prforge"
)

// authorTrust classifies whether an issue author holds real rights on a repo
// — the gate that decides if an inbound issue may spend LLM budget (auto
// triage / auto implement) or must be parked for operator approval.
//
// Unlike the org quota gates (operator policy, fail-open), this is a
// SECURITY boundary against budget-drain by drive-by issue authors: any
// unknown (API error, no client, unknown vocab) classifies as UNTRUSTED.
//
// Order: static allowlist → payload author_association fast path (no API
// call) → TTL-cached CollaboratorPermission rank >= min role. Dependency
// bots are never trusted (their issues must not spend triage runs either).
type authorTrust struct {
	ttl time.Duration
	mu  sync.Mutex
	// cache key: tenant|forge origin|provider|repo|login → cached permission
	// rank. A rank is the answer of ONE forge client (one team's connection or
	// bot token, to one forge instance): another team, or another forge
	// answering for the same repo slug and login, never reads it.
	cache map[string]authorTrustEntry
}

// authorTrustScope names whose forge answered a cached rank: the team and
// the canonical origin of the forge instance its client reaches.
type authorTrustScope struct {
	tenant   string
	origin   string
	provider string
}

// newAuthorTrustScope builds the cache scope of a forge client reaching
// baseURL for tenantID. A base without a usable origin is an error: the
// caller then has no client to rank with.
func newAuthorTrustScope(tenantID, provider, baseURL string) (authorTrustScope, error) {
	if tenantID == "" {
		return authorTrustScope{}, errors.New("author-trust scope needs the team")
	}
	o, err := canonicalForgeBase(baseURL)
	if err != nil {
		return authorTrustScope{}, fmt.Errorf("author-trust scope: %w", err)
	}
	return authorTrustScope{tenant: tenantID, origin: o.String(), provider: provider}, nil
}

type authorTrustEntry struct {
	rank    int
	expires time.Time
}

const authorTrustDefaultTTL = 10 * time.Minute

func newAuthorTrust() *authorTrust {
	return &authorTrust{ttl: authorTrustDefaultTTL, cache: map[string]authorTrustEntry{}}
}

// authorTrustGate returns the server's shared author-trust cache, built on
// first use (Server has several construction paths; lazy init covers all).
func (s *Server) authorTrustGate() *authorTrust {
	s.authorTrustOnce.Do(func() { s.authorTrustG = newAuthorTrust() })
	return s.authorTrustG
}

// issueAuthorTrusted classifies the author of an inbound forge issue for the
// AutoImplementOnOpen zero-touch lane. Allowlist and the GitHub
// author_association fast path need no credentials; the live
// CollaboratorPermission fallback reads through the same forge client the
// command gate resolves (the covering connection, else the bot's
// forge_token) — without one it logs a warning once per delivery and the
// fallback is unavailable, so unknown authors park (fail-closed) instead of
// silently launching.
func (s *Server) issueAuthorTrusted(ctx context.Context, cfg webhooks.Config, provider webhooks.Provider, botID string, p prforge.ParsedIssue) bool {
	login := p.IssueAuthorLogin
	if login == "" {
		login = p.SenderLogin // opened: the sender IS the author
	}
	var pc forge.PermissionClient
	var scope authorTrustScope
	if baseURL, refusal := prforgeIssueBaseURL(cfg, p); refusal != "" {
		if s.logger != nil {
			s.logger.Warn("webhook %s: author-trust gate has no forge client (%s); only allowlist/author_association can trust", cfg.ID, refusal)
		}
	} else if sc, scErr := newAuthorTrustScope(cfg.TenantID, string(provider), baseURL); scErr != nil {
		if s.logger != nil {
			s.logger.Warn("webhook %s: author-trust gate has no forge client (%v); only allowlist/author_association can trust", cfg.ID, scErr)
		}
	} else if api, apiRefusal := s.prforgeReplierAPIFor(ctx, cfg, provider, baseURL, p.ProjectPath, botID); apiRefusal != "" {
		if s.logger != nil {
			s.logger.Warn("webhook %s: author-trust gate has no forge client (%s); only allowlist/author_association can trust", cfg.ID, apiRefusal)
		}
	} else {
		pc, scope = api, sc
	}
	return s.authorTrustGate().trusted(ctx, pc, scope, p.ProjectPath, login, p.AuthorAssociation, cfg.MinAuthorRole, cfg.AuthorAllowlist)
}

// prforgeIssueBaseURL is prforgeBaseURL for the issues path: the issue's own
// URL is the payload host the pin must match, or the host derived and gated
// when nothing is pinned (prforgeBaseURLForRef).
func prforgeIssueBaseURL(cfg webhooks.Config, p prforge.ParsedIssue) (baseURL, refusal string) {
	if _, err := canonicalForgeBase(p.IssueURL); err != nil {
		return "", "issue URL has no usable forge host"
	}
	return prforgeBaseURLForRef(cfg, p.IssueURL)
}

// trustedAssociations are the GitHub author_association values that prove
// write-side rights without an API round trip. CONTRIBUTOR ("has previously
// committed") and NONE/FIRST_TIME_* are deliberately excluded — a merged
// typo fix must not grant auto-triage. COLLABORATOR can, on some repos,
// include read-only collaborators; the API fallback is the precise check,
// this fast path trades that edge for zero latency (threshold stays
// operator-configurable via minRole, which the API path honours exactly).
var trustedAssociations = map[string]bool{
	"OWNER":        true,
	"MEMBER":       true,
	"COLLABORATOR": true,
}

// trusted classifies login for repo. assoc is the webhook payload's
// author_association ("" when the provider doesn't send one). pc is the
// provider admin client's optional permission capability (nil = no API
// fallback available → only the allowlist and assoc fast path can trust);
// scope names whose forge pc reaches, and keys the rank it answers.
// minRole uses the gitlab vocabulary (empty → developer ≡ write), ranked by
// replierMinRoleRank — the same cross-forge scale as the command gate.
func (t *authorTrust) trusted(ctx context.Context, pc forge.PermissionClient, scope authorTrustScope, repo, login, assoc, minRole string, allowlist []string) bool {
	login = strings.TrimSpace(login)
	if login == "" {
		return false
	}
	if isDependencyBotAuthor(login) {
		return false
	}
	if prforgeInAllowlist(allowlist, login) {
		return true
	}
	if trustedAssociations[strings.ToUpper(strings.TrimSpace(assoc))] {
		return true
	}
	if pc == nil || scope.tenant == "" || scope.origin == "" {
		return false
	}
	rank, ok := t.cachedRank(scope, repo, login)
	if !ok {
		perm, err := pc.CollaboratorPermission(ctx, repo, login)
		if err != nil {
			return false // unknown ⇒ untrusted (fail-closed)
		}
		rank = prforgePermRank(perm)
		t.storeRank(scope, repo, login, rank)
	}
	return rank >= replierMinRoleRank(minRole)
}

func (t *authorTrust) key(scope authorTrustScope, repo, login string) string {
	return scope.tenant + "|" + scope.origin + "|" + strings.ToLower(scope.provider+"|"+repo+"|"+login)
}

func (t *authorTrust) cachedRank(scope authorTrustScope, repo, login string) (int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.cache[t.key(scope, repo, login)]
	if !ok || time.Now().After(e.expires) {
		return 0, false
	}
	return e.rank, true
}

func (t *authorTrust) storeRank(scope authorTrustScope, repo, login string, rank int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cache[t.key(scope, repo, login)] = authorTrustEntry{rank: rank, expires: time.Now().Add(t.ttl)}
}
