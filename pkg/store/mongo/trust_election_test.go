package mongo

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// trustElection shares the removal election. A sees J2 on the losing primary;
// B sees J1 before the move. Only a fresh verification may use the reused epoch.
func trustElection(t *testing.T, group *mongo.Database) (stalled, rolledBack, restored func()) {
	db := group.Client().Database(group.Name() + "_trust")
	svc := trustPod(t, db, 3*time.Second, true)
	store := mfa.NewMongoTrustStore(db, mfa.NewMongoStore(db))
	ctx := t.Context()
	config, err := oidc.ConfigBinding("https://idp.example", "app")
	if err != nil {
		t.Fatal(err)
	}
	svc.SetDeploymentBindings(map[string]idpbind.Binding{"off": config, "stood": config})
	j1 := config
	j1.JWKS, j1.JWKSObserved = config.Issuer+"/j1", true
	j2 := j1
	j2.JWKS = config.Issuer + "/j2"
	type scenario struct {
		slug          string
		key           mfa.ProviderKey
		stood         bool
		before, after oidc.Fence
		proof         mfa.Proof
	}
	cases := []scenario{{slug: "off"}, {slug: "stood", stood: true}}
	flag := func(c *scenario, b idpbind.Binding, on bool) {
		t.Helper()
		err := credentialtx.NewMongo(db).Run(ctx, func(tx context.Context) error {
			rec, err := store.EnsureOff(tx, c.key, time.Now().UTC())
			if err != nil {
				return err
			}
			rec.Binding, rec.Enabled = b, on
			cause := mfa.TrustCauseRebind
			if on {
				cause = mfa.TrustCauseFlagOn
				rec.Family = mfa.FamilyEntra
				rec.RequiredAMR = [][]string{{"fido"}}
			}
			_, err = store.Put(tx, rec, rec.Revision, rec.LinkSeq, cause, time.Now().UTC())
			return err
		})
		if err != nil {
			t.Fatalf("W44/I7 %s flag: %v", c.key, err)
		}
	}
	fence := func(c *scenario) oidc.Fence {
		t.Helper()
		f, err := fenceWithin(t, svc, c.key, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	mint := func(c *scenario, b idpbind.Binding, f oidc.Fence) mfa.Proof {
		t.Helper()
		ext := oidc.ExternalUser{Provider: c.slug, Subject: "subject", Email: c.slug + "@example.org", Name: "Fixture", Proof: &oidc.IDProof{Subject: "subject", Issuer: b.Issuer, Binding: b, AMR: []string{"fido"}, ExchangeHTTPS: true, Key: oidc.VerifiedKey{Alg: "PS384", Use: "sig", RSABits: 3072, JWKSURL: b.JWKS}, Generation: oidc.TrustGeneration{Key: f.Key, Epoch: f.Epoch}}}
		login, err := svc.LoginWithExternal(ctx, ext, "ua", "ip")
		if err != nil {
			t.Fatalf("W44/I7 %s login: %v", c.key, err)
		}
		sess, err := auth.NewMongoSessionStore(db).GetSessionByTokenHash(ctx, auth.HashRefreshToken(login.RefreshToken))
		if err != nil || sess.Assurance == nil || len(sess.Assurance.Proofs) != 1 || sess.Assurance.Proofs[0].IdP == nil {
			t.Fatalf("W44/I7 %s missing session evidence: %v", c.key, err)
		}
		return sess.Assurance.Proofs[0]
	}
	for i := range cases {
		c := &cases[i]
		c.key = mfa.DeploymentKey(c.slug)
		flag(c, j1, c.stood)
		c.before = fence(c)
		c.proof = mint(c, j1, c.before)
	}
	check := func(c scenario, rc *readconcern.ReadConcern, epoch int64, want int64) {
		t.Helper()
		coll := db.Collection(mfa.ProviderTrustCollection, options.Collection().SetReadConcern(rc))
		query := bson.M{"_id": c.key, "epoch": epoch}
		if epoch == 0 {
			query["epoch"] = bson.M{"$in": bson.A{nil, 0}}
		}
		n, err := coll.CountDocuments(ctx, query)
		if err != nil || n != want {
			t.Fatalf("W44/I7 %s epoch %d: %d rows, want %d: %v", c.key, epoch, n, want, err)
		}
	}
	observe := func(c scenario) error {
		_, err := svc.ObserveDiscovery(ctx, c.key, c.before, oidc.Observation{Binding: j2, EndpointsHTTPS: true})
		return err
	}
	stalled = func() {
		for i := range cases {
			c := &cases[i]
			if err := observe(*c); !errors.Is(err, credentialtx.ErrNotDurable) {
				t.Fatalf("W44/I7 %s stalled observation: %v", c.key, err)
			}
			check(*c, readconcern.Local(), c.before.Epoch+1, 1)
			check(*c, readconcern.Majority(), c.before.Epoch+1, 0)
			c.after = fence(c)
		}
	}
	rolledBack = func() {
		for _, c := range cases {
			check(c, readconcern.Local(), c.before.Epoch, 1)
			check(c, readconcern.Local(), c.before.Epoch+1, 0)
			// The rolled-back void leaves the old proof standing until the move is observed again.
			rec, err := store.Get(ctx, c.key)
			if err != nil {
				t.Fatal(err)
			}
			electionOpening(t, rec, c.proof, c.stood)
		}
	}
	restored = func() {
		for _, c := range cases {
			if err := observe(c); err != nil {
				t.Fatalf("W44/I7 %s restored observation: %v", c.key, err)
			}
			check(c, readconcern.Majority(), c.before.Epoch+1, 1)
			rec, err := store.Get(ctx, c.key)
			if err != nil || rec.Binding != j2 || rec.Enabled || (rec.Voids == 1) != c.stood {
				t.Fatalf("W44/I7 %s unexpected rebind or void: %v", c.key, err)
			}
			flag(&c, j2, true)
			rec, err = store.Get(ctx, c.key)
			if err != nil || rec.Epoch != c.before.Epoch+1 {
				t.Fatalf("W44/I7 %s flag moved epoch: %v", c.key, err)
			}
			electionOpening(t, rec, mint(&c, j2, c.after), false)
			electionOpening(t, rec, c.proof, false)
			electionOpening(t, rec, mint(&c, j2, fence(&c)), true)
			if c.after != c.before {
				t.Fatalf("W44/I7 %s fenced the losing generation", c.key)
			}
			t.Logf("W44/I7 %s: stale A and B challenged, fresh proof accepted", c.key)
		}
	}
	return stalled, rolledBack, restored
}

// Evaluate the persisted proof against the elected record with a held factor:
// an ordinary link must answer the challenge; a multi-factor link opens alone.
func electionOpening(t *testing.T, rec mfa.ProviderTrust, p mfa.Proof, counts bool) {
	t.Helper()
	link := mfa.Credential{ID: p.FactorID, Version: p.FactorVersion, Method: p.Method, Provider: p.Provider, ProviderAnchor: p.ProviderAnchor, Level: p.Level, Anchors: p.Anchors}
	held := mfa.Credential{ID: "held", Version: 1, Method: mfa.KindTOTP, Level: mfa.AAL2, Class: mfa.Symmetric, Algorithm: mfa.SHA512, Transport: mfa.TransportPQ}
	trust := mfa.IdPTrust{Key: rec.Key, Issuer: rec.Binding.Issuer, Binding: rec.Binding.Digest(), Epoch: rec.Epoch, Flagged: rec.Stood(), Family: rec.Family, RequiredAMR: rec.RequiredAMR, TransportOK: mfa.BindingHTTPS(rec.Binding)}
	account := mfa.Account{Credentials: []mfa.Credential{link, held}, IdPTrust: map[string]mfa.IdPTrust{link.ID: trust}}
	d := mfa.Evaluate(mfa.Request{AccountID: "user", Root: "opening", Use: mfa.Open, Scope: mfa.AccountScope(), Now: time.Now().UTC(), RecordsArmed: true, StepUpArmed: true, Account: account, Verified: []mfa.Proof{p}})
	want := mfa.ChallengeRequired
	if counts {
		want = mfa.Full
	}
	if d.Outcome != want {
		t.Fatalf("W44/I7 %s proof epoch %d record epoch %d: got %s want %s", rec.Key, p.IdP.Epoch, rec.Epoch, d.Outcome, want)
	}
}
