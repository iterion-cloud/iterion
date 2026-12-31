package github

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
)

// GitHub reports a token's facts in the headers of any authenticated call:
//   - X-OAuth-Scopes: the scopes of a classic PAT or an OAuth token, comma
//     separated (docs: "Scopes for OAuth apps"). A fine-grained PAT carries
//     per-repository permissions instead, and the header is absent.
//   - GitHub-Authentication-Token-Expiration: the token's expiry, present
//     only when the token expires, as "2006-01-02 15:04:05 MST" or with a
//     numeric offset (the two layouts google/go-github parses it with).
const (
	headerOAuthScopes     = "X-OAuth-Scopes"
	headerTokenExpiration = "GitHub-Authentication-Token-Expiration"
)

var tokenExpirationLayouts = []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700"}

// InspectToken reads the token's scopes and expiry from the headers of
// GET /user.
func (c *AdminClient) InspectToken(ctx context.Context) (forge.TokenFacts, error) {
	code, hdr, err := c.http().DoFull(ctx, http.MethodGet, "/user", nil, nil)
	if err != nil {
		return forge.TokenFacts{}, err
	}
	if code != http.StatusOK {
		return forge.TokenFacts{}, statusErr("GET /user", code)
	}
	return tokenFactsFromHeaders(hdr)
}

func tokenFactsFromHeaders(hdr http.Header) (forge.TokenFacts, error) {
	var facts forge.TokenFacts
	if values := hdr.Values(headerOAuthScopes); len(values) > 0 {
		facts.ScopesReported = true
		for _, v := range values {
			for _, s := range strings.Split(v, ",") {
				if s = strings.TrimSpace(s); s != "" {
					facts.Scopes = append(facts.Scopes, s)
				}
			}
		}
	}
	if raw := strings.TrimSpace(hdr.Get(headerTokenExpiration)); raw != "" {
		exp, err := parseTokenExpiration(raw)
		if err != nil {
			return forge.TokenFacts{}, err
		}
		facts.ExpiresAt = &exp
	}
	return facts, nil
}

func parseTokenExpiration(raw string) (time.Time, error) {
	for _, layout := range tokenExpirationLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("github: %s %q is not a date this client reads", headerTokenExpiration, raw)
}

var _ forge.TokenInspector = (*AdminClient)(nil)
