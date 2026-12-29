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
	svc, _ := signingTrustPod(t, db, actTimeout, schema)
	return svc
}

// signingTrustPod is trustPod with the signer its sessions' tokens open under.
func signingTrustPod(t *testing.T, db *mongo.Database, actTimeout time.Duration, schema bool) (*auth.Service, *auth.JWTSigner) {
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
	return svc, signer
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

// TestW44TrustGenerationOnPSA: on a set whose secondary
// stopped replicating, a connector's fence names the generation a majority
// holds, never a bump only the primary holds; once the secondary catches
// up, the fence reads it but the earlier proof keeps its original epoch.
func TestW44TrustGenerationOnPSA(t *testing.T) {
	db, stall, restore := psaWithoutItsSecondary(t)
	svc := trustPod(t, db, 3*time.Second, true)
	key := mfa.DeploymentKey("sso")
	ext := psaLinkIdentity(t, db, svc)
	initial, err := svc.LoginWithExternalDesktop(t.Context(), ext, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	before, err := svc.TrustFence(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	stall()
	bumpTrustAtW1(t, db, key, before.Revision+1, before.Epoch+1)
	f, err := fenceWithin(t, svc, key, 3*time.Second)
	if err != nil {
		t.Fatalf("fence on the stalled set: %v", err)
	}
	if f != before {
		t.Fatalf("fence returned the primary-only generation %+v, want %+v", f, before)
	}
	ext.Proof.Generation = oidc.TrustGeneration{Key: f.Key, Epoch: f.Epoch}
	restore()
	deadline := time.Now().Add(30 * time.Second)
	for {
		f, err = svc.TrustFence(t.Context(), key)
		if err == nil && f.Epoch == before.Epoch+1 && f.Revision == before.Revision+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("fence %+v, %v after the secondary caught up, want the bump", f, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	// Complete a verification begun before the new generation reached a majority.
	ext.Proof.AMR = []string{"pwd"}
	late, err := svc.LoginWithExternalDesktop(t.Context(), ext, "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	if late.Primary == nil || late.Primary.IdP == nil || late.Primary.IdP.Epoch != before.Epoch {
		t.Fatal("callback relabelled the earlier verification")
	}
	rows, err := mfa.NewMongoStore(db).LinkEvidence(t.Context(), initial.UserID)
	if err != nil {
		t.Fatal(err)
	}
	row, ok := rows[late.Primary.FactorID]
	if !ok || initial.Primary == nil || initial.Primary.IdP == nil || !mfa.SameEvidenceContent(row.Evidence, *initial.Primary.IdP) || !row.Evidence.VerifiedAt.Equal(initial.Primary.IdP.VerifiedAt) {
		t.Fatal("late proof changed the hint across generations")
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
	t.Run("LinkWatermark", linkWatermarkOnPSA)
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

// A returning callback with unchanged content only advances a watermark, and
// answers at once: a transaction would wait its act's bound for a majority,
// then be forgiven as a watermark that may be lost. Compare the local and
// majority views to prove the secondary is stalled.
func linkWatermarkOnPSA(t *testing.T) {
	db, stall, restore := psaWithoutItsSecondary(t)
	const actTimeout = 4 * time.Second
	svc := trustPod(t, db, actTimeout, true)
	ext := psaLinkIdentity(t, db, svc)
	first, err := svc.LoginWithExternalDesktop(t.Context(), ext, "ua", "ip")
	if err != nil {
		t.Fatalf("initial callback: %v", err)
	}
	if first.Primary == nil || first.Primary.IdP == nil {
		t.Fatal("initial callback lacks evidence")
	}
	store := mfa.NewMongoStore(db)
	read := func() mfa.LinkEvidence {
		t.Helper()
		rows, err := store.LinkEvidence(t.Context(), first.UserID)
		if err != nil {
			t.Fatal(err)
		}
		row, ok := rows[first.Primary.FactorID]
		if !ok {
			t.Fatal("callback wrote no hint")
		}
		return row
	}
	prior := read()
	if !prior.FirstSeen.Equal(first.Primary.IdP.VerifiedAt) || !mfa.SameEvidenceContent(prior.Evidence, *first.Primary.IdP) {
		t.Fatal("first hint differs from the verified proof")
	}
	stall()
	defer restore()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	timer := time.AfterFunc(actTimeout+2*time.Second, cancel)
	defer timer.Stop()
	began := time.Now()
	second, err := svc.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
	if err != nil {
		t.Fatalf("unchanged callback while stalled: %v", err)
	}
	if took := time.Since(began); took > actTimeout/2 {
		t.Fatalf("an unchanged callback took %s on the stalled set, want no transaction waiting for a majority", took)
	}
	got := read()
	if second.Primary == nil || second.Primary.IdP == nil || !got.Evidence.VerifiedAt.Equal(second.Primary.IdP.VerifiedAt) || !got.Evidence.VerifiedAt.After(prior.Evidence.VerifiedAt) || !got.FirstSeen.Equal(prior.FirstSeen) || !mfa.SameEvidenceContent(got.Evidence, prior.Evidence) {
		t.Fatal("unchanged callback did not advance only the watermark")
	}
	majority := db.Collection(mfa.LinkEvidenceCollection, options.Collection().SetReadConcern(readconcern.Majority()))
	var old struct {
		Evidence mfa.IdPEvidence `bson:"evidence"`
	}
	if err := majority.FindOne(ctx, bson.M{"user_id": first.UserID}).Decode(&old); err != nil {
		t.Fatal(err)
	}
	if !old.Evidence.VerifiedAt.Equal(prior.Evidence.VerifiedAt) {
		t.Fatal("secondary did not stall before the watermark update")
	}
}

// TestVoidKeepsProtectionOnPSA: on a set whose secondary stopped
// replicating, a sign-in on an account whose provider's flag just lost its
// binding answers like any other and writes nothing for it. A writer's
// transaction, once a majority acknowledges again, commits the void and the
// account's loss state together.
func TestVoidKeepsProtectionOnPSA(t *testing.T) {
	t.Run("DegradedPSASignIn", func(t *testing.T) {
		db, stall, restore := psaWithoutItsSecondary(t)
		const actTimeout = 4 * time.Second
		svc, signer := signingTrustPod(t, db, actTimeout, true)
		ext := psaLinkIdentity(t, db, svc)
		first, err := svc.LoginWithExternal(t.Context(), ext, "ua", "ip")
		if err != nil {
			t.Fatalf("the first sign-in: %v", err)
		}
		trust, key := mfa.NewMongoTrustStore(db, mfa.NewMongoStore(db)), mfa.DeploymentKey("sso")
		state := func() (rec mfa.ProviderTrust, provenance bson.Raw) {
			t.Helper()
			rec, err := trust.Get(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := db.Collection("users").FindOne(t.Context(), bson.M{"_id": first.User.ID}).Raw()
			if err != nil {
				t.Fatal(err)
			}
			return rec, doc.Lookup("provenance").Document()
		}
		stood, before := state()
		if !stood.Enabled {
			t.Fatalf("premise: the flag does not stand: %+v", stood)
		}
		signsIn := func(when string) auth.LoginResult {
			t.Helper()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			timer := time.AfterFunc(actTimeout+2*time.Second, cancel)
			defer timer.Stop()
			ext.Proof = nil
			began := time.Now()
			res, err := svc.LoginWithExternal(ctx, ext, "ua", "ip")
			if err != nil {
				t.Fatalf("a sign-in %s: %v", when, err)
			}
			if took := time.Since(began); took > actTimeout/2 {
				t.Fatalf("a sign-in %s took %s, want none of it waiting for a majority", when, took)
			}
			return res
		}
		stall()
		stalled := true
		defer func() {
			if stalled {
				restore()
			}
		}()
		signsIn("on the stalled set")
		moved, err := oidc.ConfigBinding("https://idp.example", "rotated")
		if err != nil {
			t.Fatal(err)
		}
		svc.SetDeploymentBindings(map[string]idpbind.Binding{"sso": moved})
		last := signsIn("once the binding moved")
		if rec, after := state(); rec.Voids != 0 || !rec.Enabled || !bytes.Equal(before, after) {
			t.Fatalf("the sign-in wrote the void or its judgement: %+v,\n%v\nover\n%v", rec, after, before)
		}
		restore()
		stalled = false
		id, err := signer.Verify(last.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = svc.EndSessionsAndWhatTheyMinted(auth.WithIdentity(t.Context(), id), id.UserID, nil); err != nil {
			t.Fatalf("an act once the set replicates again: %v", err)
		}
		rec, after := state()
		var p identity.AccountProvenance
		if err = bson.Unmarshal(after, &p); err != nil {
			t.Fatal(err)
		}
		if rec.Voids != 1 || len(p.TrustSeen) != 1 || p.TrustSeen[0] != (mfa.TrustMark{Key: key, Voids: 1}) || !p.Sticky || p.FlagKept == nil || p.FlagKept.Cause != mfa.ProtectionVoid {
			t.Fatalf("the act left the record %+v and the loss state sticky %v, kept %+v, marks %+v", rec, p.Sticky, p.FlagKept, p.TrustSeen)
		}
	})
}

func psaLinkIdentity(t *testing.T, db *mongo.Database, svc *auth.Service) oidc.ExternalUser {
	t.Helper()
	const issuer = "https://idp.example"
	b, err := oidc.ConfigBinding(issuer, "app")
	if err != nil {
		t.Fatal(err)
	}
	svc.SetDeploymentBindings(map[string]idpbind.Binding{"sso": b})
	b.JWKS, b.JWKSObserved = issuer+"/jwks", true
	key := mfa.DeploymentKey("sso")
	rec := standTrustMongo(t, db, key, b)
	ext := oidc.ExternalUser{Provider: "sso", Subject: "subject", Email: "psa@example.org", Name: "Fixture", Proof: &oidc.IDProof{
		Subject: "subject", Issuer: issuer, Binding: b, AMR: []string{"fido"}, ExchangeHTTPS: true,
		Key: oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, JWKSURL: b.JWKS}, Generation: oidc.TrustGeneration{Key: string(key), Epoch: rec.Epoch},
	}}
	return ext
}
