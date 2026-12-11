package gitlab

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// InspectToken asks GitLab about the token through
// GET /personal_access_tokens/self (GitLab ≥ 15.5), which describes a
// personal, project or group access token: its scopes, its expires_at
// (YYYY-MM-DD, null when it never expires) and whether it is active and
// unrevoked. An OAuth access token is not such a token: the endpoint answers
// 404, typed forge.ErrTokenNotInspectable.
func (c *AdminClient) InspectToken(ctx context.Context) (forge.TokenFacts, error) {
	var self struct {
		Scopes    []string `json:"scopes"`
		ExpiresAt *string  `json:"expires_at"`
		Active    bool     `json:"active"`
		Revoked   bool     `json:"revoked"`
	}
	code, err := c.do(ctx, http.MethodGet, "/personal_access_tokens/self", nil, &self)
	if err != nil {
		return forge.TokenFacts{}, err
	}
	if code == http.StatusNotFound {
		return forge.TokenFacts{}, fmt.Errorf("%w: GET /personal_access_tokens/self answered 404 — not a personal, project or group access token (an OAuth token?), or GitLab older than 15.5", forge.ErrTokenNotInspectable)
	}
	if code != http.StatusOK {
		return forge.TokenFacts{}, statusErr("GET /personal_access_tokens/self", code)
	}
	facts := forge.TokenFacts{
		ScopesReported: true,
		Scopes:         self.Scopes,
		Inactive:       !self.Active || self.Revoked,
	}
	if self.ExpiresAt != nil && *self.ExpiresAt != "" {
		d, err := time.Parse(gitlabDate, *self.ExpiresAt)
		if err != nil {
			return forge.TokenFacts{}, fmt.Errorf("gitlab: personal_access_tokens/self: expires_at %q is not a date: %w", *self.ExpiresAt, err)
		}
		d = d.UTC()
		facts.ExpiresAt = &d
	}
	return facts, nil
}

var _ forge.TokenInspector = (*AdminClient)(nil)
