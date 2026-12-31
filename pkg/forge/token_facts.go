package forge

import (
	"context"
	"errors"
	"time"
)

// TokenFacts is what a forge reports about the credential that authenticates
// a request: the facts a pasted token is vetted on before iterion stores it.
type TokenFacts struct {
	// ScopesReported is true when the forge's answer carried the token's
	// scopes (GitHub's X-OAuth-Scopes header on a classic token, GitLab's
	// introspection body). False for a GitHub fine-grained token, whose
	// grants are per-repository permissions no response header lists.
	ScopesReported bool
	Scopes         []string
	// ExpiresAt is the token's expiry; nil when the forge reports none,
	// which on GitHub and GitLab means the token never expires.
	ExpiresAt *time.Time
	// Inactive is true when the forge reports the token revoked or
	// inactive while still answering for it.
	Inactive bool
}

// TokenInspector is a client that can ask its forge about its own token.
// GitHub answers in the headers of an authenticated call; GitLab through
// GET /personal_access_tokens/self.
type TokenInspector interface {
	InspectToken(ctx context.Context) (TokenFacts, error)
}

// ErrTokenNotInspectable is the forge answering that the credential is not a
// token it can describe — on GitLab an OAuth access token (the
// introspection endpoint serves personal, project and group access tokens
// only) or an instance older than 15.5.
var ErrTokenNotInspectable = errors.New("forge: the forge cannot describe this token")
