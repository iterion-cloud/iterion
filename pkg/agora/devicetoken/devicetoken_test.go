package devicetoken

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func newDevice(t *testing.T, user, org string, at time.Time) (Device, string) {
	t.Helper()
	token, hash, err := MintToken()
	if err != nil {
		t.Fatal(err)
	}
	id := must[string](t)(NewID())
	proof := mfa.MissingAssurance()
	return Device{
		Proof: Proof{Assurance: &proof, ProofStamp: identity.StampProvenance(at, ProofKind, user, id), Membership: "m1", TokenFloor: 1, TokenRevocationFloor: 2},
		ID:    id, UserID: user, OrgID: org, Label: "laptop", TokenHash: hash, CreatedAt: at, IssuedAt: at,
	}, token
}

func newGrant(t *testing.T, user, org string, at time.Time) Grant {
	t.Helper()
	_, hash, err := MintCode()
	if err != nil {
		t.Fatal(err)
	}
	return Grant{CodeHash: hash, DeviceID: must[string](t)(NewID()), UserID: user, OrgID: org, Label: "laptop",
		Challenge: "c", SessionLineage: "l", SessionGeneration: 3, CreatedAt: at, ExpiresAt: at.Add(GrantTTL)}
}

// runStoreSuite holds both stores to the same semantics.
func runStoreSuite(t *testing.T, s Store) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	create := func(t *testing.T, user, org string) (Device, string) {
		t.Helper()
		d, token := newDevice(t, user, org, now)
		if err := s.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
		return d, token
	}
	revoked := func(t *testing.T, id string) bool {
		t.Helper()
		return must[Device](t)(s.Get(ctx, id)).RevokedAt != nil
	}

	t.Run("a row reads back as written", func(t *testing.T) {
		want, token := create(t, "read", "o1")
		got := must[Device](t)(s.GetByTokenHash(ctx, Hash(token)))
		if got.ID != want.ID || got.UserID != want.UserID || got.OrgID != want.OrgID || got.Label != want.Label ||
			!got.CreatedAt.Equal(now) || !got.IssuedAt.Equal(now) || got.Membership != "m1" || got.TokenFloor != 1 || got.TokenRevocationFloor != 2 ||
			got.Assurance == nil || !got.ProofStamp.Matches(ProofKind, want.UserID, want.ID) {
			t.Fatalf("read back %+v", got)
		}
		if _, err := s.GetByTokenHash(ctx, Hash(token+"x")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("another token: %v", err)
		}
	})

	t.Run("an identifier and a hash are taken once", func(t *testing.T) {
		d, _ := create(t, "dup", "o1")
		sameID, _ := newDevice(t, "dup", "o1", now)
		sameID.ID = d.ID
		if err := s.Create(ctx, sameID); !errors.Is(err, ErrDuplicate) {
			t.Fatalf("same id: %v", err)
		}
		sameHash, _ := newDevice(t, "dup", "o1", now)
		sameHash.TokenHash = d.TokenHash
		if err := s.Create(ctx, sameHash); !errors.Is(err, ErrDuplicate) {
			t.Fatalf("same hash: %v", err)
		}
	})

	t.Run("a renewal keeps the device and replaces the token", func(t *testing.T) {
		d, old := create(t, "renew", "o1")
		token, hash, err := MintToken()
		if err != nil {
			t.Fatal(err)
		}
		r := Renewal{ID: d.ID, UserID: d.UserID, OrgID: d.OrgID, Replaces: d.TokenHash, TokenHash: hash, IssuedAt: now.Add(time.Hour), Proof: Proof{Membership: "m2", TokenFloor: 4}}
		if err := s.Renew(ctx, r); err != nil {
			t.Fatal(err)
		}
		got := must[Device](t)(s.Get(ctx, d.ID))
		if got.ID != d.ID || got.Label != d.Label || !got.CreatedAt.Equal(now) || !got.IssuedAt.Equal(r.IssuedAt) ||
			got.Membership != "m2" || got.TokenFloor != 4 || got.TokenRevocationFloor != 0 || got.Assurance != nil || got.ProofStamp != nil {
			t.Fatalf("renewed %+v", got)
		}
		if _, err := s.GetByTokenHash(ctx, Hash(old)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the replaced token still finds its row: %v", err)
		}
		if got := must[Device](t)(s.GetByTokenHash(ctx, Hash(token))); got.ID != d.ID {
			t.Fatalf("the new token finds %s", got.ID)
		}
		for name, other := range map[string]Renewal{
			"another account":        {ID: d.ID, UserID: "x", OrgID: d.OrgID, Replaces: hash, TokenHash: "h"},
			"another organisation":   {ID: d.ID, UserID: d.UserID, OrgID: "x", Replaces: hash, TokenHash: "h"},
			"no such device":         {ID: "x", UserID: d.UserID, OrgID: d.OrgID, Replaces: hash, TokenHash: "h"},
			"a token replaced since": {ID: d.ID, UserID: d.UserID, OrgID: d.OrgID, Replaces: d.TokenHash, TokenHash: "h"},
		} {
			if err := s.Renew(ctx, other); !errors.Is(err, ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
		}
		held, _ := create(t, "renew", "o1")
		if err := s.Renew(ctx, Renewal{ID: d.ID, UserID: d.UserID, OrgID: d.OrgID, Replaces: hash, TokenHash: held.TokenHash, IssuedAt: now}); !errors.Is(err, ErrDuplicate) {
			t.Errorf("a hash another device holds: %v", err)
		}
		if got := must[Device](t)(s.Get(ctx, d.ID)); got.TokenHash != hash {
			t.Error("the refused renewal wrote the row")
		}
	})

	t.Run("a revoked device is never renewed", func(t *testing.T) {
		d, _ := create(t, "gone", "o1")
		if !must[bool](t)(s.Revoke(ctx, d.ID, d.UserID, now)) {
			t.Fatal("the first revoke did nothing")
		}
		if err := s.Renew(ctx, Renewal{ID: d.ID, UserID: d.UserID, OrgID: d.OrgID, Replaces: d.TokenHash, TokenHash: "other", IssuedAt: now}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("renew: %v", err)
		}
		if got := must[Device](t)(s.Get(ctx, d.ID)); got.TokenHash != d.TokenHash {
			t.Fatal("the refused renewal wrote the row")
		}
		if must[bool](t)(s.Revoke(ctx, d.ID, d.UserID, now.Add(time.Hour))) {
			t.Fatal("the second revoke reports a change")
		}
		if got := must[Device](t)(s.Get(ctx, d.ID)); !got.RevokedAt.Equal(now) {
			t.Fatalf("the first instant moved to %s", got.RevokedAt)
		}
	})

	t.Run("a device is revoked by its account only", func(t *testing.T) {
		d, _ := create(t, "owner", "o1")
		if _, err := s.Revoke(ctx, d.ID, "someone", now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("another account: %v", err)
		}
		if revoked(t, d.ID) {
			t.Fatal("another account revoked it")
		}
	})

	t.Run("ending an account ends its devices and approvals", func(t *testing.T) {
		a, _ := create(t, "end", "o1")
		b, _ := create(t, "end", "o2")
		other, _ := create(t, "stays", "o1")
		g, og := newGrant(t, "end", "o1", now), newGrant(t, "stays", "o1", now)
		for _, g := range []Grant{g, og} {
			if err := s.PutGrant(ctx, g); err != nil {
				t.Fatal(err)
			}
		}
		if n := must[int64](t)(s.RevokeAllByUser(ctx, "end", now)); n != 2 {
			t.Fatalf("revoked %d, want 2", n)
		}
		if !revoked(t, a.ID) || !revoked(t, b.ID) || revoked(t, other.ID) {
			t.Fatal("wrong devices revoked")
		}
		if _, err := s.TakeGrant(ctx, g.CodeHash, now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the pending approval stands: %v", err)
		}
		must[Grant](t)(s.TakeGrant(ctx, og.CodeHash, now))
		if n := must[int64](t)(s.RevokeAllByUser(ctx, "end", now)); n != 0 {
			t.Fatalf("revoked %d again", n)
		}
	})

	t.Run("leaving an organisation ends what is held there", func(t *testing.T) {
		left, _ := create(t, "leave", "o1")
		kept, _ := create(t, "leave", "o2")
		other, _ := create(t, "remain", "o1")
		g, kg := newGrant(t, "leave", "o1", now), newGrant(t, "leave", "o2", now)
		for _, g := range []Grant{g, kg} {
			if err := s.PutGrant(ctx, g); err != nil {
				t.Fatal(err)
			}
		}
		if n := must[int64](t)(s.RevokeByUserInOrg(ctx, "leave", "o1", now)); n != 1 {
			t.Fatalf("revoked %d, want 1", n)
		}
		if !revoked(t, left.ID) || revoked(t, kept.ID) || revoked(t, other.ID) {
			t.Fatal("wrong devices revoked")
		}
		if _, err := s.TakeGrant(ctx, g.CodeHash, now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the pending approval stands: %v", err)
		}
		must[Grant](t)(s.TakeGrant(ctx, kg.CodeHash, now))
	})

	t.Run("erasing an account leaves no row", func(t *testing.T) {
		a, _ := create(t, "erase", "o1")
		b, _ := create(t, "erase", "o1")
		must[bool](t)(s.Revoke(ctx, b.ID, "erase", now))
		g := newGrant(t, "erase", "o1", now)
		if err := s.PutGrant(ctx, g); err != nil {
			t.Fatal(err)
		}
		if n := must[int64](t)(s.DeleteByUser(ctx, "erase")); n != 2 {
			t.Fatalf("deleted %d, want 2", n)
		}
		if rows := must[[]Device](t)(s.ListByUser(ctx, "erase")); len(rows) != 0 {
			t.Fatalf("%d rows left", len(rows))
		}
		if _, err := s.Get(ctx, a.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		if _, err := s.TakeGrant(ctx, g.CodeHash, now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("the pending approval stands: %v", err)
		}
	})

	t.Run("discard removes the row that holds the token", func(t *testing.T) {
		d, _ := create(t, "discard", "o1")
		if err := s.Discard(ctx, "another"); err != nil {
			t.Fatal(err)
		}
		must[Device](t)(s.Get(ctx, d.ID))
		for range 2 {
			if err := s.Discard(ctx, d.TokenHash); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.Get(ctx, d.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	})

	t.Run("a use is dated", func(t *testing.T) {
		d, _ := create(t, "use", "o1")
		if err := s.MarkUsed(ctx, d.ID, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if got := must[Device](t)(s.Get(ctx, d.ID)); got.LastUsedAt == nil || !got.LastUsedAt.Equal(now.Add(time.Minute)) {
			t.Fatalf("last use %v", got.LastUsedAt)
		}
		if err := s.MarkUsed(ctx, "gone", now); err != nil {
			t.Fatalf("a device that is gone: %v", err)
		}
	})

	t.Run("a code is taken once", func(t *testing.T) {
		g := newGrant(t, "code", "o1", now)
		if err := s.PutGrant(ctx, g); err != nil {
			t.Fatal(err)
		}
		if err := s.PutGrant(ctx, g); !errors.Is(err, ErrDuplicate) {
			t.Fatalf("the same code again: %v", err)
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		var taken []Grant
		for range 16 {
			wg.Go(func() {
				got, err := s.TakeGrant(ctx, g.CodeHash, now)
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					taken = append(taken, got)
				} else if !errors.Is(err, ErrNotFound) {
					t.Errorf("take: %v", err)
				}
			})
		}
		wg.Wait()
		if len(taken) != 1 {
			t.Fatalf("%d exchanges got the code, want 1", len(taken))
		}
		if got := taken[0]; got.DeviceID != g.DeviceID || got.SessionLineage != "l" || got.SessionGeneration != 3 || got.Challenge != "c" {
			t.Fatalf("read back %+v", got)
		}
	})

	t.Run("an expired code is refused and gone", func(t *testing.T) {
		g := newGrant(t, "late", "o1", now)
		if err := s.PutGrant(ctx, g); err != nil {
			t.Fatal(err)
		}
		if _, err := s.TakeGrant(ctx, g.CodeHash, g.ExpiresAt); !errors.Is(err, ErrNotFound) {
			t.Fatalf("at its expiry: %v", err)
		}
		if _, err := s.TakeGrant(ctx, g.CodeHash, now); !errors.Is(err, ErrNotFound) {
			t.Fatalf("after a refused take: %v", err)
		}
	})
}

func TestMemoryStore(t *testing.T) { runStoreSuite(t, NewMemoryStore()) }

func TestIdentifierAndPrefixes(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		id := must[string](t)(NewID())
		if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) || seen[id] {
			t.Fatalf("identifier %q", id)
		}
		seen[id] = true
	}
	token, hash, err := MintToken()
	if err != nil || !strings.HasPrefix(token, "iag_") || strings.Contains(hash, token) || !VerifyToken(token, hash) || VerifyToken(token+"x", hash) || VerifyToken("", "") {
		t.Fatal("token")
	}
	code, _, err := MintCode()
	if err != nil || !strings.HasPrefix(code, "iagc_") || strings.HasPrefix(code, TokenPrefix) {
		t.Fatal("a code must not read as a token")
	}
}

func TestChallenge(t *testing.T) {
	// RFC 7636, appendix B.
	const verifier, challenge = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk", "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if !VerifyChallenge(verifier, challenge) {
		t.Fatal("the RFC's own pair is refused")
	}
	short := strings.Repeat("a", 42)
	odd := strings.Repeat("a", 43) + "é"
	sum := func(v string) string {
		h := sha256.Sum256([]byte(v))
		return base64.RawURLEncoding.EncodeToString(h[:])
	}
	for name, pair := range map[string][2]string{
		"another verifier": {strings.Repeat("a", 43), challenge},
		"the plain method": {challenge, challenge},
		"too short":        {short, sum(short)},
		"too long":         {strings.Repeat("a", 129), sum(strings.Repeat("a", 129))},
		"a character out":  {odd, sum(odd)},
		"nothing":          {"", ""},
	} {
		if VerifyChallenge(pair[0], pair[1]) {
			t.Errorf("%s is accepted", name)
		}
	}
	for _, bad := range []string{"", "abc", challenge + "=", challenge[:42] + "N", strings.ReplaceAll(challenge, "-", "+")} {
		if ValidChallenge(bad) {
			t.Errorf("challenge %q is accepted", bad)
		}
	}
}

func TestLifetime(t *testing.T) {
	now := time.Now().UTC()
	d := Device{CreatedAt: now.Add(-1000 * 24 * time.Hour), IssuedAt: now.Add(-89 * 24 * time.Hour)}
	if !d.Usable(now, 0) {
		t.Fatal("a renewed token is refused for the age of its device")
	}
	d.IssuedAt = now.Add(-91 * 24 * time.Hour)
	if d.Usable(now, 0) {
		t.Fatal("a token of 91 days stands under the default")
	}
	if !d.Usable(now, pat.NoMaxTTL) || d.ExpiresAt(pat.NoMaxTTL) != nil {
		t.Fatal("a lifted limit still binds")
	}
	if d.Usable(now, time.Hour) {
		t.Fatal("a lowered limit does not bind a token given before")
	}
	d.RevokedAt = &now
	if d.Usable(now, pat.NoMaxTTL) {
		t.Fatal("a revoked device stands")
	}
	for raw, want := range map[string]time.Duration{"": pat.DefaultMaxTTL, "none": pat.NoMaxTTL, "24h": 24 * time.Hour} {
		if got, err := MaxTTLFromEnv(func(string) string { return raw }); err != nil || got != want {
			t.Errorf("%q reads as %s, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"90", "-1h", "0s", "never"} {
		if _, err := MaxTTLFromEnv(func(string) string { return raw }); err == nil || !strings.Contains(err.Error(), MaxTTLEnv) {
			t.Errorf("%q: %v", raw, err)
		}
	}
}
