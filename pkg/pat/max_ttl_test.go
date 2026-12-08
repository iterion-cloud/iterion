package pat

import (
	"strings"
	"testing"
	"time"
)

func envOf(vals map[string]string) func(string) string {
	return func(k string) string { return vals[k] }
}

func TestMaxTTLFromEnvDefaultsTo2160hWhenUnset(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"unset": {},
		"empty": {MaxTTLEnv: ""},
		"blank": {MaxTTLEnv: "  "},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := MaxTTLFromEnv(envOf(env))
			if err != nil {
				t.Fatalf("MaxTTLFromEnv: %v", err)
			}
			if got != 2160*time.Hour {
				t.Fatalf("ceiling = %s, want 2160h when %s is unset", got, MaxTTLEnv)
			}
		})
	}
}

func TestMaxTTLFromEnvNoneIsNoCeiling(t *testing.T) {
	got, err := MaxTTLFromEnv(envOf(map[string]string{MaxTTLEnv: "none"}))
	if err != nil {
		t.Fatalf("MaxTTLFromEnv(none): %v", err)
	}
	if got != NoMaxTTL {
		t.Fatalf("ceiling = %s, want NoMaxTTL (no ceiling) for none", got)
	}
}

func TestMaxTTLFromEnvParsesADuration(t *testing.T) {
	got, err := MaxTTLFromEnv(envOf(map[string]string{MaxTTLEnv: "720h"}))
	if err != nil {
		t.Fatalf("MaxTTLFromEnv(720h): %v", err)
	}
	if got != 720*time.Hour {
		t.Fatalf("ceiling = %s, want 720h", got)
	}
}

func TestMaxTTLFromEnvRefusesAnInvalidValue(t *testing.T) {
	for _, raw := range []string{"90d", "forever", "None"} {
		t.Run(raw, func(t *testing.T) {
			got, err := MaxTTLFromEnv(envOf(map[string]string{MaxTTLEnv: raw}))
			if err == nil {
				t.Fatalf("MaxTTLFromEnv(%q) = %s, nil: want an error that stops the server", raw, got)
			}
			if !strings.Contains(err.Error(), MaxTTLEnv) || !strings.Contains(err.Error(), raw) {
				t.Fatalf("error %q does not name %s and the value %q", err, MaxTTLEnv, raw)
			}
		})
	}
}

func TestMaxTTLFromEnvRefusesANonPositiveValue(t *testing.T) {
	for _, raw := range []string{"0", "0s", "-1h"} {
		t.Run(raw, func(t *testing.T) {
			got, err := MaxTTLFromEnv(envOf(map[string]string{MaxTTLEnv: raw}))
			if err == nil {
				t.Fatalf("MaxTTLFromEnv(%q) = %s, nil: want an error that stops the server", raw, got)
			}
			if !strings.Contains(err.Error(), "greater than zero") {
				t.Fatalf("error %q does not say the value must be positive", err)
			}
		})
	}
}

func TestUsableRefusesATokenOlderThanTheCeiling(t *testing.T) {
	now := time.Now().UTC()
	// A row minted with no expiry before the ceiling existed.
	old := Token{CreatedAt: now.Add(-25 * time.Hour)}
	if old.Usable(now, 24*time.Hour) {
		t.Fatal("a token created 25h ago is usable under a 24h ceiling")
	}
	if !old.Usable(now, NoMaxTTL) {
		t.Fatal("with no ceiling, a token with no expiry of its own must stay usable")
	}
}

func TestUsableAcceptsATokenYoungerThanTheCeiling(t *testing.T) {
	now := time.Now().UTC()
	young := Token{CreatedAt: now.Add(-23 * time.Hour)}
	if !young.Usable(now, 24*time.Hour) {
		t.Fatal("a token created 23h ago is refused under a 24h ceiling")
	}
}

func TestUsableRefusesATokenWithNoCreationInstant(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(time.Hour)
	tok := Token{ExpiresAt: &future}
	if tok.Usable(now, 24*time.Hour) {
		t.Fatal("a token with no created_at is usable under a ceiling: its age cannot be read")
	}
}

func TestUsableRefusesATokenCreatedInTheFuture(t *testing.T) {
	now := time.Now().UTC()
	tok := Token{CreatedAt: now.Add(time.Hour)}
	if tok.Usable(now, 24*time.Hour) {
		t.Fatal("a token created in the future is usable under a ceiling")
	}
}

func TestEffectiveExpiryIsTheEarlierOfOwnExpiryAndCeiling(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	near, far := created.Add(time.Hour), created.Add(48*time.Hour)
	ceiling := created.Add(24 * time.Hour)
	defaultCeiling := created.Add(DefaultMaxTTL)
	cases := []struct {
		name string
		tok  Token
		max  time.Duration
		want *time.Time
	}{
		{"no expiry, ceiling", Token{CreatedAt: created}, 24 * time.Hour, &ceiling},
		{"own expiry beyond the ceiling", Token{CreatedAt: created, ExpiresAt: &far}, 24 * time.Hour, &ceiling},
		{"own expiry before the ceiling", Token{CreatedAt: created, ExpiresAt: &near}, 24 * time.Hour, &near},
		{"no ceiling, no expiry", Token{CreatedAt: created}, NoMaxTTL, nil},
		{"no ceiling, own expiry", Token{CreatedAt: created, ExpiresAt: &far}, NoMaxTTL, &far},
		{"unset ceiling is the default", Token{CreatedAt: created}, 0, &defaultCeiling},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.tok.EffectiveExpiry(c.max)
			if (got == nil) != (c.want == nil) || (got != nil && !got.Equal(*c.want)) {
				t.Fatalf("EffectiveExpiry = %v, want %v", got, c.want)
			}
		})
	}
}

// Zero is "unset", not "none": a caller that configures no ceiling still runs
// under DefaultMaxTTL, and only NoMaxTTL lifts it.
func TestUsableAppliesTheDefaultCeilingWhenUnset(t *testing.T) {
	now := time.Now().UTC()
	old := Token{CreatedAt: now.Add(-DefaultMaxTTL - time.Hour)}
	if old.Usable(now, 0) {
		t.Fatalf("a token created %s ago is usable with the ceiling unset, want the default %s to refuse it", DefaultMaxTTL+time.Hour, DefaultMaxTTL)
	}
	young := Token{CreatedAt: now.Add(-DefaultMaxTTL + time.Hour)}
	if !young.Usable(now, 0) {
		t.Fatalf("a token created %s ago is refused with the ceiling unset, want the default %s to admit it", DefaultMaxTTL-time.Hour, DefaultMaxTTL)
	}
}

// Replicas disagree on the time by a little: a created_at up to MaxClockSkew
// in the future still dates the token.
func TestUsableToleratesACreationWithinTheClockSkew(t *testing.T) {
	now := time.Now().UTC()
	tok := Token{CreatedAt: now.Add(30 * time.Second)}
	if !tok.Usable(now, 24*time.Hour) {
		t.Fatalf("a token created 30s in the future is refused, want it within the %s clock skew", MaxClockSkew)
	}
}

func TestUsableRefusesACreationBeyondTheClockSkew(t *testing.T) {
	now := time.Now().UTC()
	tok := Token{CreatedAt: now.Add(2 * time.Minute)}
	if tok.Usable(now, 24*time.Hour) {
		t.Fatalf("a token created 2m in the future is usable, want it refused beyond the %s clock skew", MaxClockSkew)
	}
}
