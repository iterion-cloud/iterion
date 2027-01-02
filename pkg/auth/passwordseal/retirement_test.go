package passwordseal

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
)

func testVerifier(t *testing.T, ring secrets.KeyedSealer, id, value string) string {
	t.Helper()
	v, err := auth.SealPasswordHash(ring, auth.BootstrapVerifierID(id), mustUnsealed(t, value))
	if err != nil {
		t.Fatal("seal verifier")
	}
	return v
}

func retirementUser(t *testing.T, db *mongo.Database, id string) identity.User {
	t.Helper()
	var u identity.User
	if err := db.Collection(usersCollection).FindOne(t.Context(), bson.M{"_id": id}).Decode(&u); err != nil {
		t.Fatal(err)
	}
	return u
}

func TestW199_W214_BindingSurvivesOnlyAMatchedRewrite(t *testing.T) {
	for _, migration := range []bool{false, true} {
		t.Run(fmt.Sprintf("migration=%v", migration), func(t *testing.T) {
			db := mongoDB(t)
			ctx := t.Context()
			old, current := twoKeyRing(t)
			serversHold(t, db, "fleet", current)
			at := time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour)
			for _, id := range []string{"valid", "substitution", "mismatch", "missing", "concurrent"} {
				hash := mustUnsealed(t, "pw")
				if !migration {
					var err error
					hash, err = auth.SealPasswordHash(old, id, hash)
					if err != nil {
						t.Fatal(err)
					}
				}
				doc := bson.M{"_id": id, "password_hash": hash}
				if id != "missing" {
					p := &identity.AccountProvenance{Marked: true}
					bound := hash
					if id == "mismatch" {
						bound = "formerly-bound"
					}
					p.SetPassword(bound, mfa.Credential{ID: "pw", Method: mfa.KindPassword, Version: 3, Designated: true, Anchors: mfa.Anchors{mfa.Mail}}, at)
					if id == "substitution" {
						p.PasswordStamp.Steps = []string{mfa.RecordsStep, mfa.EnforcementStep, "another-step"}
					} else {
						p.PasswordStamp.Steps = append(p.PasswordStamp.Steps, "another-step")
					}
					doc["provenance"] = p
				}
				if _, err := db.Collection(usersCollection).InsertOne(ctx, doc); err != nil {
					t.Fatal(err)
				}
			}
			before := retirementUser(t, db, "concurrent")
			hook := func(ctx context.Context, id string) {
				if id == "concurrent" {
					_, err := db.Collection(usersCollection).UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"provenance.marked": false}})
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			if migration {
				step := New()
				step.beforeSeal = hook
				changed, err := step.Apply(ctx, migrate.Target{Backend: migrate.BackendMongo, Mongo: db, Sealer: current}, 5)
				if err != nil || changed != 4 {
					t.Fatalf("migration changed %d: %v", changed, err)
				}
			} else {
				resealBeforeWrite = hook
				defer func() { resealBeforeWrite = nil }()
				rep, err := Reseal(ctx, db, current, ResealOptions{Apply: true})
				if err != nil || rep.Moved != 1 || rep.Resealed != 4 {
					t.Fatalf("rewrite count wrong: %v", err)
				}
			}
			u := retirementUser(t, db, "valid")
			p := u.Provenance
			// Resealing only rebinds the hash. Preserve every step of the
			// original writer, including one this binary does not know.
			wantSteps := append(mfa.WriterSteps(), "another-step")
			if p == nil || !p.PasswordStamp.Matches("password", u.PasswordHash) ||
				!p.PasswordStamp.At.Equal(at) || !slices.Equal(p.PasswordStamp.Steps, wantSteps) ||
				!p.Password.Designated || !p.Marked || !p.Password.Anchors.Equal(mfa.Anchors{mfa.Mail}) {
				t.Error("valid password lost binding, original writer, anchors or designation")
			}
			sub := retirementUser(t, db, "substitution")
			if !sub.Provenance.PasswordStamp.Matches("password", sub.PasswordHash) || !sub.Provenance.PasswordStamp.At.Equal(at) ||
				!slices.Equal(sub.Provenance.PasswordStamp.Steps, []string{mfa.RecordsStep, mfa.EnforcementStep, "another-step"}) {
				t.Error("same-length previous writer was silently upgraded")
			}
			stale := retirementUser(t, db, "mismatch")
			if !stale.Provenance.PasswordStamp.Matches("password", "formerly-bound") || stale.Provenance.PasswordStamp.Matches("password", stale.PasswordHash) {
				t.Error("mismatch promoted to valid")
			}
			if retirementUser(t, db, "missing").Provenance != nil {
				t.Error("missing provenance fabricated")
			}
			moved := retirementUser(t, db, "concurrent")
			if moved.PasswordHash != before.PasswordHash || moved.Provenance.Marked {
				t.Error("concurrent annotation was ignored")
			}
		})
	}
}

func TestW293_W702_CurrentAndEveryReplacedVerifier(t *testing.T) {
	ctx := t.Context()
	db := mongoDB(t)
	old, current := twoKeyRing(t)
	serversHold(t, db, "fleet", current)
	p := identity.AccountProvenance{BootstrapVerifier: testVerifier(t, old, "u", "current"), ReplacedVerifiers: []string{testVerifier(t, old, "u", "old"), testVerifier(t, old, "u", "older")}}
	if _, err := db.Collection(usersCollection).InsertOne(ctx, bson.M{"_id": "u", "provenance": p}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection(ledgerCollection).InsertOne(ctx, bson.M{"_id": identity.RecordsStep, "state": "applied"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Reseal(ctx, db, current, ResealOptions{}); !errors.Is(err, ErrStoreMovedPast) {
		t.Fatal("old report accepted MFA step")
	}
	opts := ResealOptions{Compat: Compat{Steps: []string{StepID, identity.RecordsStep}}}
	before, err := Reseal(ctx, db, current, opts)
	if err != nil || before.CurrentVerifiers.ByKey["k1"] != 1 || before.ReplacedVerifiers.ByKey["k1"] != 2 || !reflect.DeepEqual(retirementUser(t, db, "u").Provenance.ReplacedVerifiers, p.ReplacedVerifiers) {
		t.Fatalf("verifier-only report changed or missed history: %v", err)
	}
	opts.Apply = true
	report, err := Reseal(ctx, db, current, opts)
	if err != nil || report.CurrentVerifiers.Resealed != 1 || report.ReplacedVerifiers.Resealed != 2 || report.After == nil || report.After.CurrentVerifiers.ByKey["k2"] != 1 || report.After.ReplacedVerifiers.ByKey["k2"] != 2 {
		t.Fatalf("did not move all declaration verifiers: %v", err)
	}
	updated := retirementUser(t, db, "u").Provenance
	hasher, err := auth.NewPasswordHasher(auth.PasswordHasherOptions{Config: cheapHash, Sealer: current})
	if err != nil {
		t.Fatal(err)
	}
	for i, value := range append([]string{updated.BootstrapVerifier}, updated.ReplacedVerifiers...) {
		if match, _, err := hasher.Verify(ctx, auth.BootstrapVerifierID("u"), []string{"current", "old", "older"}[i], value); err != nil || !match {
			t.Error("declaration changed while rotating")
		}
	}
}

func TestW703_RefuseUnknownCensusOrFleetCapability(t *testing.T) {
	for _, source := range []string{"census", "fleet"} {
		t.Run(source, func(t *testing.T) {
			db := mongoDB(t)
			ctx := t.Context()
			ring := testRing(t)
			if source == "census" {
				v := testVerifier(t, ring, "declared", "fixture")
				if _, err := db.Collection(usersCollection).InsertOne(ctx, bson.M{"_id": "declared", "provenance": identity.AccountProvenance{BootstrapVerifier: v}}); err != nil {
					t.Fatal("set up verifier before census")
				}
				_, err := db.Collection(ledgerCollection).InsertOne(ctx, bson.M{"_id": identity.RecordsStep, "state": "censused"})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				err := keyagreement.NewMongoStore(db).Put(ctx, keyagreement.Record{ID: "live", Host: "test", Current: ring.CurrentKeyID(), Checks: ring.(keyagreement.Ring).KeyChecks(), Capabilities: []string{"mfa-records-v1"}})
				if err != nil {
					t.Fatal(err)
				}
			}
			for _, apply := range []bool{false, true} {
				rep, err := Reseal(ctx, db, ring, ResealOptions{Apply: apply})
				if !errors.Is(err, ErrStoreMovedPast) || rep.Measured {
					t.Error("retirement ignored unknown census or live capability")
				}
			}
		})
	}
}

// Confirm only the test service's freshly generated enrollment. The material
// and generated code stay local and never enter a test diagnostic.
func fixtureCode(t *testing.T, uri string, now time.Time) string {
	t.Helper()
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatal("missing enrollment")
	}
	seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(u.Query().Get("secret"))
	if err != nil {
		t.Fatal("invalid fixture")
	}
	defer clear(seed)
	h := hmac.New(sha512.New, seed)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(now.Unix()/30)))
	digest := h.Sum(nil)
	offset := digest[len(digest)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(digest[offset:])&0x7fffffff)%1000000)
}

func TestW302_RetirementKeepsLastRecoveryVerifier(t *testing.T) {
	ctx := t.Context()
	db := mongoDB(t)
	old, current := twoKeyRing(t)
	serversHold(t, db, "fleet", current)
	now := time.Now().UTC().Truncate(time.Minute).Add(time.Hour)
	store := mfa.NewMongoStore(db)
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	opts := mfa.Options{RecordsArmed: func() bool { return true }, Now: func() time.Time { return now }}
	service, err := mfa.NewService(store, old.(mfa.KeyRing), opts)
	if err != nil {
		t.Fatal(err)
	}
	tx := credentialtx.NewMongo(db)
	pw := mfa.Credential{ID: "pw", Method: mfa.KindPassword, Level: mfa.AAL1, Version: 1, Anchors: mfa.Anchors{}}
	b := mfa.Binding{UserID: "u", Root: "root", Generation: 1, Scope: mfa.AccountScope(), Use: mfa.Enroll, Category: mfa.AccountSecurity, Primary: mfa.Proof{FactorID: "pw", FactorVersion: 1, Method: mfa.KindPassword, Level: mfa.AAL1, At: now, Opening: true, Challenge: 1, Anchors: mfa.Anchors{}}}
	req := mfa.Request{AccountID: b.UserID, Root: b.Root, Generation: b.Generation, Scope: b.Scope, Use: b.Use, Category: b.Category, Account: mfa.Account{Credentials: []mfa.Credential{pw}}, Carried: mfa.Assurance{Version: 1, Proofs: []mfa.Proof{b.Primary}}, RecordsArmed: true, Now: now}
	verdict := mfa.Evaluate(req).Verdict
	var e mfa.Enrollment
	err = tx.Run(ctx, func(ctx context.Context) error {
		var err error
		e, err = service.BeginEnroll(ctx, b, mfa.TransportClassical, verdict)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	var prepared *mfa.PreparedEnrollment
	for range 4 {
		prepared, err = service.PrepareEnroll(ctx, e.Ticket, fixtureCode(t, e.URI, now), mfa.Anchors{}, mfa.TransportClassical, true)
		if !errors.Is(err, mfa.ErrAmbiguousCode) {
			break
		}
		now = now.Add(90 * time.Second)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Run(ctx, func(ctx context.Context) error { return prepared.Commit(ctx, b, verdict) }); err != nil {
		t.Fatal(err)
	}
	rep, err := Reseal(ctx, db, current, ResealOptions{Apply: true})
	if err != nil || rep.Seeds.ByKey["k1"] != 1 || rep.Seeds.Resealed != 1 || rep.After == nil || rep.After.Seeds.ByKey["k2"] != 1 || rep.After.BatchesByKey["k1"] != 1 || len(rep.After.Batches) != 1 {
		t.Fatalf("rotation lost seed or outstanding batch: %v", err)
	}
	data, err := json.Marshal(rep)
	if err != nil || strings.Contains(string(data), prepared.Codes()[0]) || strings.Contains(string(data), e.URI) {
		t.Fatal("private material in report")
	}
	service, err = mfa.NewService(store, current.(mfa.KeyRing), opts)
	if err != nil {
		t.Fatal(err)
	}
	b.Use = mfa.StepUp
	req.Use = mfa.StepUp
	req.Now = now
	for i, code := range prepared.Codes() {
		creds, err := service.Credentials(ctx, b.UserID)
		if err != nil || len(creds) != 2 || creds[0].Unusable || creds[1].Unusable {
			t.Fatal("rotated factor unusable")
		}
		req.Account.Credentials = append(creds, pw)
		var prompt mfa.Prompt
		err = tx.Run(ctx, func(ctx context.Context) error {
			var err error
			prompt, err = service.Challenge(ctx, b, creds, nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		answer, err := service.PrepareVerify(ctx, prompt.Ticket, mfa.KindRecovery, "", code)
		if err != nil {
			t.Fatal(err)
		}
		req.Verified = []mfa.Proof{answer.Proof()}
		v := mfa.Evaluate(req).Verdict
		if err := tx.Run(ctx, func(ctx context.Context) error { return answer.Commit(ctx, b, v) }); err != nil {
			t.Fatal(err)
		}
		if i == 8 {
			rep, err := Reseal(ctx, db, current, ResealOptions{})
			if err != nil || rep.BatchesByKey["k1"] != 1 || len(rep.Batches) != 1 || rep.Batches[0].Remaining != 1 {
				t.Fatal("last outstanding verifier released its key")
			}
		}
	}
	rep, err = Reseal(ctx, db, current, ResealOptions{})
	if err != nil || len(rep.Batches) != 0 || rep.BatchesByKey["k1"] != 0 {
		t.Fatal("exhausted batch still counted")
	}
}

// Drive the actual password and factor writers, retirement inventory and
// both sign-in paths across independent service instances.
func TestW302_RetirementAfterOwnerReplacement(t *testing.T) {
	retirementAfterReplacement(t, false)
}

// The same rotation has to preserve a declared administrator's proof of
// the last declaration, even across a mailbox reset after retirement.
func TestW282_RetirementUnderEnforcement(t *testing.T) {
	retirementAfterReplacement(t, true)
}

func retirementAfterReplacement(t *testing.T, declared bool) {
	ctx, db := t.Context(), mongoDB(t)
	key := func() []byte {
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			t.Fatal("fixture randomness")
		}
		return k
	}
	first, second := key(), key()
	signer, err := auth.NewJWTSigner(base64.RawStdEncoding.EncodeToString(key()), 15*time.Minute)
	if err != nil {
		t.Fatal("fixture signer")
	}
	claim := time.Now()
	const email, password = "rotation@example.test", "only-a-synthetic-fixture"
	resets := auth.NewMongoPasswordResetStore(db)
	users, sessions, factors := identity.NewMongoStore(db), auth.NewMongoSessionStore(db), mfa.NewMongoStore(db)
	// Keep only the test authenticator's clock under manual control. Its
	// first confirmation cannot be reused as the later sign-in proof.
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	pod := func(current string, material map[string][]byte, bootstrapPassword string) (*auth.Service, secrets.KeyedSealer) {
		ring, err := secrets.NewKeyRingSealer(material, current)
		if err != nil {
			t.Fatal("fixture ring")
		}
		// Longer than a loaded machine takes: the test judges what the acts
		// decide, never how long they took.
		const budget = time.Minute
		acts := auth.NewMongoCredentialActs(db, ring, budget, time.Hour)
		for _, ensure := range []func(context.Context) error{users.EnsureSchema, sessions.EnsureSchema, factors.EnsureSchema, acts.EnsureSchema} {
			if err := ensure(ctx); err != nil {
				t.Fatal("fixture schema")
			}
		}
		rec, err := auth.NewRecords(factors, ring, acts, auth.Backfill{DB: db, Sessions: sessions, Timeout: budget}, mfa.Options{Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal("fixture records")
		}
		cfg := auth.Config{Records: rec, Store: users, Sessions: sessions, Signer: signer, SignupMode: auth.SignupOpen, RefreshTTL: time.Hour, PasswordHash: cheapHash, PasswordSealer: ring}
		if declared {
			cfg.BootstrapAdminEmail = email
			cfg.BootstrapAdminPassword = bootstrapPassword
			cfg.Resets = resets
		}
		s, err := auth.NewService(cfg)
		if err != nil || s.ArmPasswordSealing() != nil || s.ArmRecords(ctx, claim, map[string]bool{}) != nil {
			t.Fatal("fixture service")
		}
		if declared {
			s.SetEnforcementObserver(func() (time.Time, time.Time, bool) { return claim, claim, true })
		}
		return s, ring
	}
	before, _ := pod("k1", map[string][]byte{"k1": first}, password)
	var opened auth.LoginResult
	if declared {
		if _, err = before.ReconcileBootstrap(ctx); err != nil {
			t.Fatalf("bootstrap: %T", err)
		}
		opened, err = before.Login(ctx, email, password, "ua", "ip")
	} else {
		opened, err = before.Register(ctx, email, password, "Fixture", "", "ua", "ip")
	}
	if err != nil {
		t.Fatalf("register: %T", err)
	}
	member, err := signer.Verify(opened.AccessToken)
	if err != nil {
		t.Fatal("initial user session")
	}
	e, err := before.BeginTOTP(ctx, member, mfa.TransportClassical)
	if err != nil {
		t.Fatalf("begin enrollment: %T", err)
	}
	var initial auth.FactorResult
	for range 4 {
		initial, err = before.FinishTOTP(ctx, member, e.ID, e.Ticket, fixtureCode(t, e.URI, now), mfa.TransportClassical, "ua", "ip")
		if !errors.Is(err, mfa.ErrAmbiguousCode) {
			break
		}
		now = now.Add(90 * time.Second)
	}
	if err != nil || initial.Session == nil || len(initial.Codes) != 10 {
		t.Fatalf("first batch: %T", err)
	}
	member, err = signer.Verify(initial.Session.AccessToken)
	if err != nil {
		t.Fatal("replacement session")
	}
	rotating, both := pod("k2", map[string][]byte{"k1": first, "k2": second}, password)
	serversHold(t, db, "fleet", both)
	report, err := Reseal(ctx, db, both, ResealOptions{Apply: true})
	if err != nil || report.After == nil || report.After.ByKey["k2"] != 1 || report.After.Seeds.ByKey["k2"] != 1 || report.After.BatchesByKey["k1"] != 1 {
		t.Fatalf("old batch no longer protects the key: %T", err)
	}
	if declared && (report.After.CurrentVerifiers.ByKey["k2"] != 1 || report.After.CurrentVerifiers.ByKey["k1"] != 0) {
		t.Fatal("declaration not resealed")
	}
	fresh, err := rotating.RegenerateRecovery(ctx, member, mfa.TransportClassical)
	if err != nil || len(fresh.Codes) != 10 {
		t.Fatalf("owner replacement: %T", err)
	}
	report, err = Reseal(ctx, db, both, ResealOptions{})
	if err != nil || !report.Measured || len(report.Unreadable) != 0 || report.ByKey["k1"] != 0 || report.Seeds.ByKey["k1"] != 0 || report.BatchesByKey["k1"] != 0 || report.BatchesByKey["k2"] != 1 {
		t.Fatalf("key remained in use after replacement: %T", err)
	}
	after, _ := pod("k2", map[string][]byte{"k2": second}, password)
	if declared {
		if err := resets.Create(ctx, auth.PasswordReset{ID: "recovery", UserID: member.UserID, Email: email, TokenHash: auth.HashRefreshToken("fixture"), CreatedAt: claim, ExpiresAt: claim.Add(time.Hour)}); err != nil {
			t.Fatal("creating reset fixture")
		}
		// A managed password cannot drift through recovery. Keep the email
		// declared but withdraw the password for the mailbox replacement,
		// then reconcile the original declaration against that drift.
		reset := func(s *auth.Service) (auth.LoginResult, error) {
			return s.ConfirmPasswordReset(ctx, "fixture", "replacement-fixture", "ua", "ip")
		}
		if result, err := reset(after); !errors.Is(err, auth.ErrPasswordManaged) || result.AccessToken != "" || result.RefreshToken != "" {
			t.Fatalf("expected managed password refusal: %T", err)
		}
		unmanaged, _ := pod("k2", map[string][]byte{"k2": second}, "")
		if result, err := reset(unmanaged); !errors.Is(err, auth.ErrSecondFactor) || result.AccessToken != "" || result.RefreshToken != "" {
			t.Fatalf("expected challenge after mailbox replacement: %T", err)
		}
		if !retirementUser(t, db, member.UserID).Provenance.Password.Anchors.Contains(mfa.Mail) {
			t.Fatal("mailbox replacement lost its anchor")
		}
		reconciled, err := after.ReconcileBootstrap(ctx)
		if err != nil || !reconciled.Installed || reconciled.Rotated {
			t.Fatalf("declaration drift treated as a rotation: %T", err)
		}
		rows, err := factors.Factors(ctx, member.UserID)
		if err != nil || len(rows) != 1 {
			t.Fatal("resealed seed lost on drift")
		}
	}
	signIn := func(kind mfa.Kind, code string) {
		t.Helper()
		session, err := after.Login(ctx, email, password, "ua", "ip")
		var ask *auth.ChallengeError
		if !errors.As(err, &ask) || session.AccessToken != "" || session.RefreshToken != "" {
			t.Fatalf("no sign-in challenge: %T", err)
		}
		r, err := after.VerifySecondFactor(ctx, ask.Prompt.Ticket, kind, "", code, "ua", "ip")
		if err != nil || r.Restricted || r.AccessToken == "" || r.User.ID != member.UserID {
			t.Fatalf("incomplete sign-in via %s after retirement: %T invalid=%v expired=%v restricted=%v", kind, err, errors.Is(err, mfa.ErrBadCode), errors.Is(err, mfa.ErrExpiredChallenge), r.Restricted)
		}
	}
	now = time.Now().UTC().Truncate(time.Millisecond)
	signIn(mfa.KindTOTP, fixtureCode(t, e.URI, now))
	signIn(mfa.KindRecovery, fresh.Codes[0])
}
