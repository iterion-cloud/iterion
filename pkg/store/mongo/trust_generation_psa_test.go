package mongo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// trustPod is an auth service over db whose provider trust records are
// Mongo's: OIDC org rows read from db, act transactions bounded by
// actTimeout. schema ensures the collections first, which a degraded set
// cannot do.
func trustPod(t *testing.T, db *mongo.Database, actTimeout time.Duration, schema bool) *auth.Service {
	t.Helper()
	ring, signer := accessFixtureKeys(t)
	users, sessions := identity.NewMongoStore(db), auth.NewMongoSessionStore(db)
	acts, factors, rows := auth.NewMongoCredentialActs(db, ring, actTimeout, time.Hour), mfa.NewMongoStore(db), orgsso.NewMongoStore(db)
	if schema {
		for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, acts.EnsureSchema, factors.EnsureSchema, rows.EnsureSchema} {
			if err := ensure(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	records, err := auth.NewRecords(factors, ring, acts, auth.Backfill{DB: db, Sessions: sessions, Timeout: actTimeout}, mfa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := auth.NewService(auth.Config{Store: users, Sessions: sessions, Records: records, Signer: signer, SignupMode: auth.SignupOpen, RefreshTTL: time.Hour, OrgSSO: rows, Logger: iterlog.New(iterlog.LevelError, &bytes.Buffer{})})
	if err != nil {
		t.Fatal(err)
	}
	svc.SetTrustAudit(auth.NoTrustAudit)
	return svc
}

// standTrustMongo writes key's record standing on b in a majority act.
func standTrustMongo(t *testing.T, db *mongo.Database, key mfa.ProviderKey, b idpbind.Binding) mfa.ProviderTrust {
	t.Helper()
	store := mfa.NewMongoTrustStore(db, mfa.NewMongoStore(db))
	var written mfa.ProviderTrust
	err := credentialtx.NewMongo(db).Run(t.Context(), func(tx context.Context) error {
		rec, err := store.EnsureOff(tx, key, time.Now().UTC())
		if err != nil {
			return err
		}
		next := rec
		next.Enabled, next.Binding = true, b
		written, err = store.Put(tx, next, rec.Revision, rec.LinkSeq, mfa.TrustCauseFlagOn, time.Now().UTC())
		return err
	})
	if err != nil {
		t.Fatalf("stand trust record %s: %v", key, err)
	}
	return written
}

// bumpTrustAtW1 moves key's revision and epoch with a w:1 write the
// primary alone acknowledges, as a write an election would roll back.
func bumpTrustAtW1(t *testing.T, db *mongo.Database, key mfa.ProviderKey, revision, epoch int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	w1 := db.Collection(mfa.ProviderTrustCollection, options.Collection().SetWriteConcern(writeconcern.W1()))
	if _, err := w1.UpdateOne(ctx, bson.M{"_id": key}, bson.M{"$set": bson.M{"revision": revision, "epoch": epoch}}, options.UpdateOne().SetUpsert(true)); err != nil {
		t.Fatalf("w:1 bump of %s: %v", key, err)
	}
	local := db.Collection(mfa.ProviderTrustCollection, options.Collection().SetReadConcern(readconcern.Local()))
	var rec struct {
		Epoch int64 `bson:"epoch"`
	}
	if err := local.FindOne(ctx, bson.M{"_id": key}).Decode(&rec); err != nil || rec.Epoch != epoch {
		t.Fatalf("scenario broken: the primary does not show the w:1 bump (epoch %d, %v)", rec.Epoch, err)
	}
}

// fenceWithin reads svc's fence of key, failing past bound.
func fenceWithin(t *testing.T, svc *auth.Service, key mfa.ProviderKey, bound time.Duration) (oidc.Fence, error) {
	t.Helper()
	type answer struct {
		f   oidc.Fence
		err error
	}
	done := make(chan answer, 1)
	start := time.Now()
	go func() {
		f, err := svc.TrustFence(context.Background(), key)
		done <- answer{f, err}
	}()
	select {
	case a := <-done:
		if took := time.Since(start); took > bound {
			t.Fatalf("the fence answered after %s, want within %s", took, bound)
		}
		return a.f, a.err
	case <-time.After(3 * bound):
		t.Fatalf("the fence did not answer within %s", 3*bound)
	}
	return oidc.Fence{}, nil
}

// TestW44TrustGenerationOnPSA (the fence half): on a set whose secondary
// stopped replicating, a connector's fence names the generation a majority
// holds, never a bump only the primary holds; once the secondary catches
// up, the fence reads it.
func TestW44TrustGenerationOnPSA(t *testing.T) {
	db, stall, restore := psaWithoutItsSecondary(t)
	svc := trustPod(t, db, 3*time.Second, true)
	key := mfa.DeploymentKey("sso")
	if err := svc.EnsureTrustRecord(t.Context(), key); err != nil {
		t.Fatal(err)
	}
	stall()
	bumpTrustAtW1(t, db, key, 1, 1)
	f, err := fenceWithin(t, svc, key, 3*time.Second)
	if err != nil {
		t.Fatalf("fence on the stalled set: %v", err)
	}
	if f.Epoch != 0 || f.Revision != 0 {
		t.Fatalf("fence returned the primary-only epoch %+v, want what a majority holds {%s 0 0}", f, key)
	}
	restore()
	deadline := time.Now().Add(30 * time.Second)
	for {
		f, err = svc.TrustFence(t.Context(), key)
		if err == nil && f.Epoch == 1 && f.Revision == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fence %+v, %v after the secondary caught up, want the bump", f, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestTrustGenerationOnADegradedPSASet: on a primary restarted without its
// majority, the fence answers within its bound with what a majority holds
// (nothing here), the fixture's w:1 record unread.
func TestTrustGenerationOnADegradedPSASet(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_PSA_DEGRADED_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_PSA_DEGRADED_URI not set; skipping the degraded PSA case")
	}
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	db := client.Database("iterion_trust_degraded_" + bsonNonce(t))
	svc := trustPod(t, db, 3*time.Second, false)
	key := mfa.DeploymentKey("sso")
	bumpTrustAtW1(t, db, key, 4, 2)
	f, err := fenceWithin(t, svc, key, 3*time.Second)
	if err == nil && (f.Epoch != 0 || f.Revision != 0) {
		t.Fatalf("fence returned the primary-only generation %+v", f)
	}
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fence error %v, want the generation a majority holds or the bound's refusal", err)
	}
}

// psaObserver is the org connector's observer the server wires, over svc.
type psaObserver struct {
	svc      *auth.Service
	key      mfa.ProviderKey
	mu       sync.Mutex
	observed []error
}

func (o *psaObserver) Fence(ctx context.Context, _ string) (oidc.Fence, error) {
	return o.svc.TrustFence(ctx, o.key)
}

func (o *psaObserver) Observe(ctx context.Context, f oidc.Fence, obs oidc.Observation) error {
	_, err := o.svc.ObserveDiscovery(ctx, o.key, f, obs)
	o.mu.Lock()
	o.observed = append(o.observed, err)
	o.mu.Unlock()
	return err
}

// TestOIDCSignInOnPSA: an org connector's sign-in start on a set whose
// secondary stopped replicating. An observation that changes nothing opens
// no transaction, so it answers at once and is acknowledged; one that
// voids waits its act's bound and is refused, left for the next discovery.
func TestOIDCSignInOnPSA(t *testing.T) {
	db, stall, restore := psaWithoutItsSecondary(t)
	const actTimeout = 4 * time.Second
	svc := trustPod(t, db, actTimeout, true)
	var issuer string
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token",
			"userinfo_endpoint": issuer + "/userinfo", "jwks_uri": issuer + "/jwks",
		})
	}))
	defer idp.Close()
	issuer = idp.URL
	start := func(t *testing.T, id, jwks string) (*psaObserver, time.Duration) {
		row := orgsso.OrgSSOProvider{ID: id, TenantID: "team-psa", Kind: orgsso.KindOIDC, Enabled: true, IssuerURL: issuer, ClientID: "app"}
		if err := orgsso.NewMongoStore(db).Create(t.Context(), row); err != nil {
			t.Fatal(err)
		}
		b, err := oidc.ConfigBinding(issuer, "app")
		if err != nil {
			t.Fatal(err)
		}
		b.JWKS, b.JWKSObserved = idpbind.Canonical(jwks), true
		key := mfa.OrgKey("org-psa", row.OIDCSlug())
		standTrustMongo(t, db, key, b)
		obs := &psaObserver{svc: svc, key: key}
		conn := oidc.NewGenericConnectorWithSlug(row.OIDCSlug(), issuer, "app", "secret", "PSA", nil, nil, false, obs)
		stall()
		t.Cleanup(restore)
		began := time.Now()
		if _, err := conn.AuthorizeURL(t.Context(), "https://iterion.example.test/cb", "state", "verifier"); err != nil {
			t.Fatalf("sign-in start on the stalled set: %v", err)
		}
		return obs, time.Since(began)
	}
	t.Run("OrgConnector/Unchanged", func(t *testing.T) {
		obs, took := start(t, "unchanged", issuer+"/jwks")
		if len(obs.observed) != 1 || obs.observed[0] != nil {
			t.Fatalf("observations %v, want one acknowledged", obs.observed)
		}
		if took > actTimeout/2 {
			t.Fatalf("an unchanged observation took %s on the stalled set, want no transaction waiting for a majority", took)
		}
	})
	t.Run("OrgConnector/VoidNotDurable", func(t *testing.T) {
		obs, took := start(t, "voided", issuer+"/old-jwks")
		if len(obs.observed) != 1 || obs.observed[0] == nil {
			t.Fatalf("observations %v, want the void refused without a majority", obs.observed)
		}
		if took > actTimeout+5*time.Second {
			t.Fatalf("a void on the stalled set took %s, want its act's bound %s", took, actTimeout)
		}
	})
}
