package pricefeed

import (
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
)

// SourceID identifies the tariff source independently of the feed name,
// cadence and credentials. A change to any other parameter starts a new
// history, including a change to an adapter-specific selector. Persist only
// the digest, since parameters can contain private URLs or commands.
func (f FeedConfig) SourceID() string {
	params := make(map[string]string, len(f.Params))
	for key, value := range f.Params {
		if credentialParam(key) {
			continue
		}
		if key == "url" {
			value = sourceURL(value)
		}
		params[key] = value
	}
	// JSON sorts map keys and quotes each string unambiguously. A nil
	// parameter map and an empty one both encode as {} here.
	raw, _ := json.Marshal(struct {
		Type   string
		Params map[string]string
	}{f.Type, params})
	sum := sha512.Sum384(raw)
	return "sha384:" + hex.EncodeToString(sum[:])
}

// Match credential names exactly so a selector such as "keyspace" or
// "token_limit" still distinguishes two sources.
func credentialParam(key string) bool {
	switch strings.ReplaceAll(strings.ToLower(key), "-", "_") {
	case "token", "api_token", "access_token", "bearer_token", "authorization",
		"api_key", "apikey", "bearer_key", "secret", "client_secret", "password":
		return true
	}
	return false
}

// The URL can carry both credentials and tariff selectors. Keep the
// latter in their original order and encoding, including repeated keys.
func sourceURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return raw
	}
	u.User = nil
	u.Fragment, u.RawFragment = "", ""
	fields := strings.Split(u.RawQuery, "&")
	fields = slices.DeleteFunc(fields, func(field string) bool {
		key, _, _ := strings.Cut(field, "=")
		name, err := url.QueryUnescape(key)
		return err == nil && credentialParam(name)
	})
	u.RawQuery = strings.Join(fields, "&")
	return u.String()
}

// For returns the state that belongs to this source at the given
// (scope, feed name). A legacy record without either stamp has no proven
// source. Only a successful fetch can supply its replacement entries.
func (s *StateRecord) For(feed FeedConfig) *StateRecord {
	if s == nil || s.Type == "" || s.Type != feed.Type || s.SourceID == "" || s.SourceID != feed.SourceID() {
		return nil
	}
	return s
}
