package secrets

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// countingMarker counts the writes a ledger hands it, and fails while fail
// is set.
type countingMarker struct {
	mu     sync.Mutex
	writes map[string][]time.Time
	fail   bool
}

func (c *countingMarker) mark(_ context.Context, use CredentialUse, at time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail {
		return errors.New("store down")
	}
	if c.writes == nil {
		c.writes = map[string][]time.Time{}
	}
	c.writes[use.ID] = append(c.writes[use.ID], at)
	return nil
}

func (c *countingMarker) count(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.writes[id])
}

func TestUseLedgerWritesACredentialAtMostOncePerThrottle(t *testing.T) {
	m := &countingMarker{}
	l := NewUseLedger(nil, map[CredentialKind]UseMarker{CredentialGenericSecret: m.mark})
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	l.SetClock(func() time.Time { return now })
	a := CredentialUse{Kind: CredentialGenericSecret, ID: "a", TenantID: "t1"}
	b := CredentialUse{Kind: CredentialGenericSecret, ID: "b", TenantID: "t1"}

	l.RecordUse(context.Background(), a)
	now = now.Add(CredentialUseThrottle - time.Second)
	l.RecordUse(context.Background(), a)
	if got := m.count("a"); got != 1 {
		t.Fatalf("two uses within the throttle wrote %d times, want 1", got)
	}
	l.RecordUse(context.Background(), b)
	if got := m.count("b"); got != 1 {
		t.Fatalf("another credential is throttled by the first one: %d writes, want 1", got)
	}
	now = now.Add(time.Second)
	l.RecordUse(context.Background(), a)
	if got := m.count("a"); got != 2 {
		t.Fatalf("a use one throttle after the last write wrote %d times in all, want 2", got)
	}
}

func TestUseLedgerRetriesAfterAFailedWrite(t *testing.T) {
	m := &countingMarker{fail: true}
	l := NewUseLedger(nil, map[CredentialKind]UseMarker{CredentialAPIKey: m.mark})
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	l.SetClock(func() time.Time { return now })
	use := CredentialUse{Kind: CredentialAPIKey, ID: "k"}

	l.RecordUse(context.Background(), use) // fails: logged, the reader goes on
	m.mu.Lock()
	m.fail = false
	m.mu.Unlock()
	now = now.Add(time.Second)
	l.RecordUse(context.Background(), use)
	if got := m.count("k"); got != 1 {
		t.Fatalf("the use after a failed write was throttled away (%d writes), want it written", got)
	}
}

func TestOpenersRefuseANilRecorderBeforeOpening(t *testing.T) {
	sealer, err := NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	gs := GenericSecret{ID: "g1"}
	if gs.SealedSecret, err = SealGenericSecret(sealer, gs.ID, []byte("v")); err != nil {
		t.Fatal(err)
	}
	if pt, err := UseGenericSecret(context.Background(), nil, sealer, gs); !errors.Is(err, ErrNoUseRecorder) || pt != nil {
		t.Fatalf("UseGenericSecret without a recorder = (%q, %v), want ErrNoUseRecorder", pt, err)
	}
	k := ApiKey{ID: "k1", Provider: ProviderAnthropic}
	if k.SealedSecret, err = SealAPIKeyFor(sealer, k, []byte("sk")); err != nil {
		t.Fatal(err)
	}
	if pt, err := UseApiKey(context.Background(), nil, sealer, k); !errors.Is(err, ErrNoUseRecorder) || pt != nil {
		t.Fatalf("UseApiKey without a recorder = (%q, %v), want ErrNoUseRecorder", pt, err)
	}
	rec := OAuthRecord{ID: "o1", UserID: "u", Kind: OAuthKindClaudeCode}
	if rec.SealedPayload, err = SealOAuthPayload(sealer, rec.UserID, rec.Kind, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if pt, err := UseOAuthPayload(context.Background(), nil, sealer, rec); !errors.Is(err, ErrNoUseRecorder) || pt != nil {
		t.Fatalf("UseOAuthPayload without a recorder = (%q, %v), want ErrNoUseRecorder", pt, err)
	}
}

// A refused opening records nothing: the PendingUses a caller builds is
// forwarded only on Commit.
func TestPendingUsesForwardOnlyOnCommit(t *testing.T) {
	if _, err := NewPendingUses(nil); !errors.Is(err, ErrNoUseRecorder) {
		t.Fatalf("NewPendingUses(nil) = %v, want ErrNoUseRecorder", err)
	}
	to := &recordingUses{}
	p, err := NewPendingUses(to)
	if err != nil {
		t.Fatal(err)
	}
	p.RecordUse(context.Background(), CredentialUse{Kind: CredentialGenericSecret, ID: "g"})
	if got := to.recorded(); len(got) != 0 {
		t.Fatalf("a pending use reached the recorder before Commit: %+v", got)
	}
	p.Commit(context.Background())
	if got := to.recorded(); len(got) != 1 || got[0].ID != "g" {
		t.Fatalf("Commit forwarded %+v, want the one pending use", got)
	}
}

// The public resolutions record through their recorder and the ledger
// writes the record's last_used_at in its store: one row per store kind
// this package owns.
func TestResolutionsMoveLastUsedAt(t *testing.T) {
	sealer, err := NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	ctx := context.Background()

	t.Run("generic secret", func(t *testing.T) {
		st := NewMemoryGenericSecretStore()
		gs := GenericSecret{ID: NewGenericSecretID(), ScopeTeamID: "team", Name: "deploy_key"}
		if err := SealInto(sealer, &gs, "v"); err != nil {
			t.Fatal(err)
		}
		if err := st.Create(ctx, gs); err != nil {
			t.Fatal(err)
		}
		l := NewSecretStoresUseLedger(nil, st, nil, nil)
		l.SetClock(func() time.Time { return at })
		got, err := ResolveGeneric(ctx, st, "team", "", []string{"deploy_key"}, sealer, l, nil)
		if err != nil || string(got["deploy_key"].Plaintext) != "v" {
			t.Fatalf("resolve = (%v, %v)", got, err)
		}
		rec, err := st.Get(ctx, gs.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rec.LastUsedAt == nil || !rec.LastUsedAt.Equal(at) {
			t.Fatalf("last_used_at = %v, want %v", rec.LastUsedAt, at)
		}
	})

	t.Run("api key", func(t *testing.T) {
		st := NewMemoryApiKeyStore()
		k := ApiKey{ID: "k1", ScopeTeamID: "team", Provider: ProviderOpenAI, Name: "k"}
		if k.SealedSecret, err = SealAPIKeyFor(sealer, k, []byte("sk-x")); err != nil {
			t.Fatal(err)
		}
		if err := st.Create(ctx, k); err != nil {
			t.Fatal(err)
		}
		l := NewSecretStoresUseLedger(nil, nil, st, nil)
		l.SetClock(func() time.Time { return at })
		got, err := Resolve(ctx, st, "team", "", "", []Provider{ProviderOpenAI}, nil, sealer, l, nil, nil)
		if err != nil || string(got[ProviderOpenAI].Plaintext) != "sk-x" {
			t.Fatalf("resolve = (%v, %v)", got, err)
		}
		rec, err := st.Get(ctx, k.ID)
		if err != nil {
			t.Fatal(err)
		}
		if rec.LastUsedAt == nil || !rec.LastUsedAt.Equal(at) {
			t.Fatalf("last_used_at = %v, want %v", rec.LastUsedAt, at)
		}
	})

	t.Run("oauth record", func(t *testing.T) {
		st := NewMemoryOAuthStore()
		rec := OAuthRecord{ID: "o1", UserID: "u1", Kind: OAuthKindClaudeCode}
		if rec.SealedPayload, err = SealOAuthPayload(sealer, rec.UserID, rec.Kind, []byte(`{"claudeAiOauth":{}}`)); err != nil {
			t.Fatal(err)
		}
		if err := st.Upsert(ctx, rec); err != nil {
			t.Fatal(err)
		}
		l := NewSecretStoresUseLedger(nil, nil, nil, st)
		l.SetClock(func() time.Time { return at })
		if _, err := UseOAuthPayload(ctx, l, sealer, rec); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetByID(ctx, rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) {
			t.Fatalf("last_used_at = %v, want %v", got.LastUsedAt, at)
		}
		// A connect written from an older snapshot does not move it back.
		if err := st.Upsert(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if got, _ = st.GetByID(ctx, rec.ID); got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) {
			t.Fatalf("an Upsert from an older snapshot moved last_used_at to %v", got.LastUsedAt)
		}
	})
}

// The OAuth store's MarkUsed contract, held against both twins:
// last_used_at alone, and an Upsert from an older snapshot keeps it.
func TestOAuthStore_MarkUsedContract(t *testing.T) {
	t.Run("memory", func(t *testing.T) { oauthMarkUsedContract(t, context.Background(), NewMemoryOAuthStore()) })
	t.Run("mongo", func(t *testing.T) {
		s, ctx := mongoOAuthStore(t)
		oauthMarkUsedContract(t, ctx, s)
	})
}

func oauthMarkUsedContract(t *testing.T, ctx context.Context, st OAuthStore) {
	t.Helper()
	at := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	rec := OAuthRecord{ID: "o-mark", UserID: "u1", Kind: OAuthKindClaudeCode, SealedPayload: []byte("sealed"), AccountLabel: "before"}
	if err := st.Upsert(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkUsed(ctx, "missing", at); !errors.Is(err, ErrOAuthNotFound) {
		t.Errorf("MarkUsed of a missing record = %v, want ErrOAuthNotFound", err)
	}
	if err := st.MarkUsed(ctx, rec.ID, at); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetByID(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) || got.AccountLabel != "before" {
		t.Fatalf("after MarkUsed: last_used_at=%v label=%q", got.LastUsedAt, got.AccountLabel)
	}
	if err := st.Upsert(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if got, _ = st.GetByID(ctx, rec.ID); got.LastUsedAt == nil || !got.LastUsedAt.Equal(at) {
		t.Fatalf("an Upsert from an older snapshot moved last_used_at to %v", got.LastUsedAt)
	}
}
