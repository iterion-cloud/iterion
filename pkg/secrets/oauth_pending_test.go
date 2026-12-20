package secrets

import (
	"context"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestMemoryOAuthPendingStore_PutTakeRoundTrip(t *testing.T) {
	sealer, err := NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatalf("sealer: %v", err)
	}
	st := NewMemoryOAuthPendingStore()
	ctx := context.Background()

	sealed, err := SealOAuthVerifier(sealer, "alice", OAuthKindClaudeCode, "verifier-123")
	if err != nil {
		t.Fatalf("SealOAuthVerifier: %v", err)
	}
	if err := st.Put(ctx, OAuthPending{
		OwnerKey:       "alice",
		Kind:           OAuthKindClaudeCode,
		SealedVerifier: sealed,
		State:          "state-1",
		ExpiresAt:      time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	got, err := st.Inspect(ctx, "alice", OAuthKindClaudeCode)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if got.State != "state-1" {
		t.Errorf("state: got %q", got.State)
	}
	v, err := OpenOAuthVerifier(sealer, "alice", OAuthKindClaudeCode, got.SealedVerifier)
	if err != nil {
		t.Fatalf("OpenOAuthVerifier: %v", err)
	}
	if v != "verifier-123" {
		t.Errorf("verifier: got %q", v)
	}

	if err := st.TakeIf(ctx, got); err != nil {
		t.Fatal(err)
	}
	// One-shot: a second Take must miss.
	if err := st.TakeIf(ctx, got); err != ErrOAuthPendingNotFound {
		t.Errorf("second take: got %v want ErrOAuthPendingNotFound", err)
	}
}

func TestMemoryOAuthPendingStore_ExpiredRejected(t *testing.T) {
	st := NewMemoryOAuthPendingStore()
	ctx := context.Background()
	_ = st.Put(ctx, OAuthPending{
		OwnerKey:  "bob",
		Kind:      OAuthKindClaudeCode,
		State:     "old",
		ExpiresAt: time.Now().Add(-time.Second),
	})
	if _, err := st.Inspect(ctx, "bob", OAuthKindClaudeCode); err != ErrOAuthPendingNotFound {
		t.Errorf("expired take: got %v want ErrOAuthPendingNotFound", err)
	}
}

func TestMemoryOAuthPendingStore_IsolatedByOwnerKind(t *testing.T) {
	st := NewMemoryOAuthPendingStore()
	ctx := context.Background()
	_ = st.Put(ctx, OAuthPending{OwnerKey: "alice", Kind: OAuthKindClaudeCode, State: "a", ExpiresAt: time.Now().Add(time.Minute)})
	_ = st.Put(ctx, OAuthPending{OwnerKey: OrgOwnerKey("team1"), Kind: OAuthKindClaudeCode, State: "org", ExpiresAt: time.Now().Add(time.Minute)})

	got, err := st.Inspect(ctx, "alice", OAuthKindClaudeCode)
	if err != nil {
		t.Fatal(err)
	}
	// Taking alice must not consume the org pending.
	if err := st.TakeIf(ctx, got); err != nil {
		t.Fatalf("take alice: %v", err)
	}
	got, err = st.Inspect(ctx, OrgOwnerKey("team1"), OAuthKindClaudeCode)
	if err != nil {
		t.Fatalf("take org: %v", err)
	}
	if got.State != "org" {
		t.Errorf("org state: got %q", got.State)
	}
}

func TestOAuthPendingConformance(t *testing.T) {
	t.Run("memory", func(t *testing.T) { pendingConformance(t, NewMemoryOAuthPendingStore()) })
	t.Run("mongo", func(t *testing.T) {
		oauth, ctx := mongoOAuthStore(t)
		store := NewMongoOAuthPendingStore(oauth.coll.Database())
		if err := store.EnsureSchema(ctx); err != nil {
			t.Fatal(err)
		}
		pendingConformance(t, store)
	})
}

func pendingConformance(t *testing.T, st OAuthPendingStore) {
	ctx := t.Context()
	const kind = OAuthKindClaudeCode
	now := time.Now().UTC().Truncate(time.Millisecond)
	p := OAuthPending{OwnerKey: OrgOwnerKey("team"), Kind: kind, StarterID: "alice", State: "one", SealedVerifier: []byte("verifier"), SealedStarter: []byte("fixture"), ExpiresAt: now.Add(time.Hour)}
	if p.validAt(p.ExpiresAt) || !p.validAt(p.ExpiresAt.Add(-time.Nanosecond)) {
		t.Fatal("expiry equality is not a refusal")
	}
	put := func(rec OAuthPending) {
		t.Helper()
		if err := st.Put(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	put(p)
	p.SealedStarter[0] = 'x'
	p.SealedVerifier[0] = 'x'
	first, err := st.Inspect(ctx, p.OwnerKey, kind)
	if err != nil || string(first.SealedStarter) != "fixture" || string(first.SealedVerifier) != "verifier" {
		t.Fatal("put retained caller slices")
	}
	first.SealedStarter[0] = 'x'
	first.SealedVerifier[0] = 'x'
	first, err = st.Inspect(ctx, p.OwnerKey, kind)
	if err != nil || string(first.SealedStarter) != "fixture" || string(first.SealedVerifier) != "verifier" {
		t.Fatal("inspect returned live slices")
	}
	for name, change := range map[string]func(*OAuthPending){
		"redirect": func(p *OAuthPending) { p.RedirectURI = "new" },
		"verifier": func(p *OAuthPending) { p.SealedVerifier[0] = 'x' },
		"binding":  func(p *OAuthPending) { p.SealedStarter[0] = 'x' },
		"starter":  func(p *OAuthPending) { p.StarterID = "other" },
		"deadline": func(p *OAuthPending) { p.ExpiresAt = p.ExpiresAt.Add(time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			replacement := first.clone()
			change(&replacement)
			put(replacement)
			if err := st.TakeIf(ctx, first); err != ErrOAuthPendingNotFound {
				t.Errorf("%s change ignored", name)
			}
		})
	}
	second := first
	second.State = "two"
	put(second)
	if err := st.TakeIf(ctx, first); err != ErrOAuthPendingNotFound {
		t.Fatal("stale take consumed a replacement")
	}
	taken := make(chan error, 2)
	for range 2 {
		go func() { taken <- st.TakeIf(ctx, second) }()
	}
	a, b := <-taken, <-taken
	oneWinner := a == nil && b == ErrOAuthPendingNotFound || a == ErrOAuthPendingNotFound && b == nil
	if !oneWinner {
		t.Fatal("expected precisely one successful take")
	}
	if _, err := st.Inspect(ctx, second.OwnerKey, kind); err != ErrOAuthPendingNotFound {
		t.Fatal("claimed grant is still redeemable")
	}
	if st.FinishIf(ctx, first) != ErrOAuthPendingNotFound {
		t.Fatal("another state consumed the active claim")
	}
	changed := second
	changed.StarterID = "elsewhere"
	if st.FinishIf(ctx, changed) != ErrOAuthPendingNotFound {
		t.Fatal("another starter consumed the active claim")
	}
	changed = second
	changed.ExpiresAt = changed.ExpiresAt.Add(time.Minute)
	if st.FinishIf(ctx, changed) != ErrOAuthPendingNotFound {
		t.Fatal("altered expiry consumed the active claim")
	}
	if st.FinishIf(ctx, second) != nil || st.FinishIf(ctx, second) != ErrOAuthPendingNotFound {
		t.Fatal("claim was not single use")
	}
	put(first)
	if st.FinishIf(ctx, first) != ErrOAuthPendingNotFound || st.TakeIf(ctx, first) != nil {
		t.Fatal("unclaimed grant allowed publication or could not be claimed")
	}
	if st.DeleteByUser(ctx, first.StarterID) != nil || st.FinishIf(ctx, first) != ErrOAuthPendingNotFound {
		t.Fatal("account erasure missed a shared claim")
	}
	put(first)
	personal := OAuthPending{OwnerKey: "alice", Kind: kind, State: "legacy", ExpiresAt: p.ExpiresAt}
	put(personal)
	other := personal
	other.OwnerKey = "other"
	put(other)
	if err := st.DeleteByUser(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{"alice", first.OwnerKey} {
		if _, err := st.Inspect(ctx, owner, kind); err != ErrOAuthPendingNotFound {
			t.Error("account erasure missed a pending grant")
		}
	}
	if _, err := st.Inspect(ctx, "other", kind); err != nil {
		t.Error("account erasure consumed another user's grant")
	}
}

// A pre-deployment Mongo writer updates only its known columns. A truly
// legacy row lacks both starter columns. Updating a modern row leaves a
// stale binding which can no longer be opened for the new state.
func TestMongoOAuthPendingOlderWriter(t *testing.T) {
	oauth, ctx := mongoOAuthStore(t)
	st := NewMongoOAuthPendingStore(oauth.coll.Database())
	if err := st.EnsureSchema(ctx); err != nil {
		t.Fatal("pending schema")
	}
	sealer, err := NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal("fixture setup")
	}
	const owner = "owner"
	const kind = OAuthKindClaudeCode
	key := mkPendingKey(owner, kind)
	writeOld := func() OAuthPending {
		t.Helper()
		state, err := NewOAuthState()
		if err != nil {
			t.Fatal("state")
		}
		set := bson.M{"owner_key": owner, "kind": kind, "state": state, "redirect_uri": "uri", "sealed_verifier": []byte("fixture"), "expires_at": time.Now().Add(time.Minute)}
		if _, err := st.coll.UpdateOne(ctx, bson.M{"_id": key}, bson.M{"$set": set}); err != nil {
			t.Fatal("older writer")
		}
		row, err := st.Inspect(ctx, owner, kind)
		if err != nil || row.State != state {
			t.Fatal("missing legacy row")
		}
		return row
	}
	if _, err := st.coll.InsertOne(ctx, bson.M{"_id": key}); err != nil {
		t.Fatal("initial row")
	}
	row := writeOld()
	if row.StarterID != "" || row.SealedStarter != nil || st.TakeIf(ctx, row) != nil {
		t.Fatal("legacy take")
	}
	// An old writer sets state without clearing the claim marker. Keep
	// the original deadline so state alone must reject the old claim.
	if _, err := st.coll.UpdateOne(ctx, bson.M{"_id": key}, bson.M{"$set": bson.M{"state": "replacement"}}); err != nil {
		t.Fatal("partial replacement")
	}
	if st.FinishIf(ctx, row) != ErrOAuthPendingNotFound {
		t.Fatal("old claim removed a replacement")
	}
	row.State = "v1." + row.State
	row.StarterID = owner
	row.SealedStarter, err = SealOAuthStarter(sealer, row.State, []byte("actor"))
	if err != nil || st.Put(ctx, row) != nil {
		t.Fatal("modern row")
	}
	old := writeOld()
	if old.StarterID != owner || len(old.SealedStarter) == 0 {
		t.Fatal("did not reproduce stale columns")
	}
	if _, err := OpenOAuthStarter(sealer, old.State, old.SealedStarter); err == nil {
		t.Fatal("new state inherited an old starter")
	}
	if err := st.TakeIf(ctx, row); err != ErrOAuthPendingNotFound {
		t.Fatal("consumed replacement")
	}
}
