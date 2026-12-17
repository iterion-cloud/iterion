package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"

	iterauth "github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/passwordseal"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secrets/keyagreement"
	mongostore "github.com/iterion-cloud/iterion/pkg/store/mongo"
)

// The documented sealing apply on a primary-secondary-arbiter set whose
// secondary no longer replicates (the stopReplProducer failpoint on the
// secondary): `iterion migrate epoch --apply` is refused within the
// ledger's write bound, naming the missing majority, and seals nothing;
// the claim the primary holds arms no server, at boot or at a poll, since
// a failover to the secondary would roll it back. Once the secondary
// replicates again the claim is committed, the servers arm, and --resume
// applies. Gated on ITERION_TEST_MONGO_PSA_URI and
// ITERION_TEST_MONGO_PSA_SECONDARY_URI, the members started with
// enableTestCommands=1.
func TestASealingApplyWithoutAMajorityArmsNoServer(t *testing.T) {
	uri, secondaryURI := os.Getenv("ITERION_TEST_MONGO_PSA_URI"), os.Getenv("ITERION_TEST_MONGO_PSA_SECONDARY_URI")
	if uri == "" || secondaryURI == "" {
		t.Skip("ITERION_TEST_MONGO_PSA_URI / ITERION_TEST_MONGO_PSA_SECONDARY_URI not set; skipping the PSA replica set case")
	}
	ctx := context.Background()
	cli, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := cli.Database("iterion_ledger_psa_" + bson.NewObjectID().Hex())
	secondary, err := mongo.Connect(options.Client().ApplyURI(secondaryURI))
	if err != nil {
		t.Fatal(err)
	}
	failpoint := func(mode string) error {
		fctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return secondary.Database("admin").RunCommand(fctx, bson.D{{Key: "configureFailPoint", Value: "stopReplProducer"}, {Key: "mode", Value: mode}}).Err()
	}
	t.Cleanup(func() {
		_ = failpoint("off")
		drop, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_ = db.Drop(drop)
		_ = cli.Disconnect(drop)
		_ = secondary.Disconnect(drop)
	})

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"default": key}, "default")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := iterauth.NewPasswordHasher(iterauth.PasswordHasherOptions{Config: iterauth.PasswordHashConfig{MemoryKiB: 256, Time: 1, Threads: 1}})
	if err != nil {
		t.Fatal(err)
	}
	bare, err := plain.Hash(ctx, "u1", "password-of-u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Collection("users").InsertOne(ctx, bson.D{{Key: "_id", Value: "u1"}, {Key: "email", Value: "u1@example.org"}, {Key: "password_hash", Value: bare}}); err != nil {
		t.Fatal(err)
	}
	keys := keyagreement.NewMongoStore(db)
	if err := keyagreement.CheckPins(ctx, keys, ring, true); err != nil {
		t.Fatalf("pin the ring on the healthy set: %v", err)
	}
	if err := keys.Put(ctx, keyagreement.Record{ID: "server-a", Host: "server-a", Current: ring.CurrentKeyID(), Checks: ring.KeyChecks()}); err != nil {
		t.Fatal(err)
	}
	reg, err := epoch.Registry()
	if err != nil {
		t.Fatal(err)
	}
	h, err := migrate.ForMongo(db)
	if err != nil {
		t.Fatal(err)
	}
	h.WithSealer(ring)
	ledger := mongostore.NewSchemaMigrations(db)
	runner := &migrate.Runner{Registry: reg, Ledger: ledger, Handles: h, Capabilities: epoch.Capabilities(), Actor: "ledger-majority-test"}
	step := []string{passwordseal.StepID}
	if _, err := runner.Census(ctx, step); err != nil {
		t.Fatalf("the census on the healthy set: %v", err)
	}

	if err := failpoint("alwaysOn"); err != nil {
		t.Fatalf("stopReplProducer on the secondary: %v", err)
	}
	saved := mongostore.LedgerWriteTimeout
	mongostore.LedgerWriteTimeout = 3 * time.Second
	t.Cleanup(func() { mongostore.LedgerWriteTimeout = saved })
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := runner.Apply(ctx, step, migrate.ApplyOptions{})
		done <- err
	}()
	select {
	case err = <-done:
	case <-time.After(3*time.Second + 15*time.Second):
		t.Fatalf("--apply without the secondary: no answer after %s, want a refusal within the ledger's write bound (3s)", time.Since(start))
	}
	if err == nil || !strings.Contains(err.Error(), "a majority of the replica set must acknowledge") {
		t.Fatalf("--apply without the secondary: %v after %s, want a refusal naming the missing majority", err, time.Since(start))
	}
	if claim, ok, err := ledger.Entry(ctx, passwordseal.StepID); err != nil || !ok || claim.Apply == nil {
		t.Fatalf("the primary's ledger = %+v %v (%v), want the apply claim it holds alone", claim, ok, err)
	}
	if got := storedPasswordHash(t, db, "u1"); got != bare {
		t.Fatalf("u1 holds %.24q after the refused apply, want its bare hash", got)
	}
	if started, err := passwordSealingStarted(ctx, ledger, func(string, ...any) {}); err != nil || started {
		t.Fatalf("the arming read on the claim the primary holds alone = %v (%v), want not started", started, err)
	}
	booted := &armRecorder{}
	bootCtx, stopBoot := context.WithCancel(ctx)
	defer stopBoot()
	if _, err := startPasswordSealingArming(bootCtx, ledger, booted, 50*time.Millisecond, iterlog.Nop(), nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if n := booted.armed.Load(); n != 0 {
		t.Fatalf("a server booted on the uncommitted claim armed %d times, want none", n)
	}

	if err := failpoint("off"); err != nil {
		t.Fatalf("stopReplProducer off: %v", err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for booted.armed.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the server never armed once the claim was committed")
		}
		time.Sleep(50 * time.Millisecond)
	}
	reps, err := runner.Apply(ctx, step, migrate.ApplyOptions{Resume: true})
	if err != nil || len(reps) != 1 || reps[0].Outcome != migrate.OutcomeApplied {
		t.Fatalf("--resume on the healthy set = %+v (%v), want applied", reps, err)
	}
	if got := storedPasswordHash(t, db, "u1"); !strings.HasPrefix(got, "$iterion-sealed$v=1$default$") {
		t.Fatalf("u1 holds %.24q after --resume, want it sealed", got)
	}

	// Without the secondary again: --verify answers its count (0) and says
	// its record was not written; --census refuses, naming the majority it
	// needs.
	if err := failpoint("alwaysOn"); err != nil {
		t.Fatalf("stopReplProducer on the secondary: %v", err)
	}
	vreps, err := runner.Verify(ctx, step)
	if err != nil || len(vreps) != 1 || vreps[0].Outcome != migrate.OutcomeVerified || !strings.Contains(strings.Join(vreps[0].Notes, " "), "this verify is not recorded") {
		t.Fatalf("--verify without the secondary = %+v (%v), want verified at zero, its record not written", vreps, err)
	}
	if _, err := runner.Census(ctx, step); err == nil || !strings.Contains(err.Error(), "which needs a majority of the replica set") {
		t.Fatalf("--census without the secondary: %v, want a refusal naming the majority it needs", err)
	}
}

func storedPasswordHash(t *testing.T, db *mongo.Database, id string) string {
	t.Helper()
	var doc struct {
		PasswordHash string `bson:"password_hash"`
	}
	if err := db.Collection("users").FindOne(context.Background(), bson.D{{Key: "_id", Value: id}}).Decode(&doc); err != nil {
		t.Fatalf("read user %s: %v", id, err)
	}
	return doc.PasswordHash
}

// splitLedger answers the arming's two reads separately: the majority read
// (an error when committed is nil — a majority that does not answer) and
// the primary's own entry.
type splitLedger struct {
	committed, local *migrate.Entry
	localErr         error
}

func (l splitLedger) CommittedEntry(context.Context, string) (migrate.Entry, bool, error) {
	if l.committed == nil {
		return migrate.Entry{}, false, errors.New("(MaxTimeMSExpired) operation exceeded time limit")
	}
	return *l.committed, l.committed.StepID != "", nil
}

func (l splitLedger) Entry(context.Context, string) (migrate.Entry, bool, error) {
	if l.localErr != nil {
		return migrate.Entry{}, false, l.localErr
	}
	if l.local == nil {
		return migrate.Entry{}, false, nil
	}
	return *l.local, true, nil
}

// sealingEntries are the step's entry as a bare claim (an apply running,
// or refused) and as a finished apply.
func sealingEntries() (claim, finished migrate.Entry) {
	census := &migrate.CensusRecord{Fingerprint: "fp"}
	claim = migrate.Entry{StepID: passwordseal.StepID, State: migrate.StateApplying, Revision: 2, Census: census,
		Apply: &migrate.ApplyRecord{Fingerprint: "fp", Capabilities: []string{passwordseal.Capability}, StartedAt: time.Now().UTC()}}
	finished = claim.Clone()
	finished.State = migrate.StateApplied
	finished.Revision = 3
	finished.Apply.FinishedAt = time.Now().UTC()
	return claim, finished
}

// The arming reads at majority first; a majority that does not answer (a
// primary elected while its majority is down) sends it to the primary's own
// entry, which arms on a finished apply only — never on a bare claim — and
// a read that answers neither way is an error.
func TestTheArmingFallsBackToAFinishedApplyOnThePrimary(t *testing.T) {
	ctx := context.Background()
	claim, finished := sealingEntries()
	// The claim's swap returned, then the apply was interrupted.
	acked := claim.Clone()
	acked.Apply.ClaimAcknowledgedAt = time.Now().UTC()
	// An apply finished long ago; a re-census found records again, and the
	// re-claim's swap was refused: a new apply record, unacknowledged, and
	// the history the entry keeps.
	reclaimed := claim.Clone()
	reclaimed.History = []migrate.Event{{Kind: migrate.EventApplyStart}, {Kind: migrate.EventApplyDone}, {Kind: migrate.EventCensus}, {Kind: migrate.EventApplyStart}}
	for _, tc := range []struct {
		name    string
		ledger  splitLedger
		want    bool
		wantErr bool
	}{
		{"a claim a majority holds", splitLedger{committed: &claim}, true, false},
		{"no entry a majority holds", splitLedger{committed: &migrate.Entry{}}, false, false},
		{"no majority, a finished apply on the primary", splitLedger{local: &finished}, true, false},
		{"no majority, a bare claim on the primary", splitLedger{local: &claim}, false, false},
		{"no majority, a claim acknowledged then interrupted", splitLedger{local: &acked}, true, false},
		{"no majority, a finished apply then a re-claim refused", splitLedger{local: &reclaimed}, true, false},
		{"no majority, no entry on the primary", splitLedger{}, false, false},
		{"neither read answers", splitLedger{localErr: errors.New("primary unreachable")}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var warned []string
			got, err := passwordSealingStarted(ctx, tc.ledger, func(format string, args ...any) { warned = append(warned, fmt.Sprintf(format, args...)) })
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("passwordSealingStarted = %v (err %v), want %v (error %v)", got, err, tc.want, tc.wantErr)
			}
			// A majority read that did not answer and fell back says so,
			// with its cause; one that answered says nothing.
			fellBack := tc.ledger.committed == nil
			if fellBack != (len(warned) == 1 && strings.Contains(warned[0], "MaxTimeMSExpired")) || len(warned) > 1 {
				t.Fatalf("warnings %q, want one naming the cause exactly when the majority read fell back", warned)
			}
		})
	}
}

// An armed fleet on a PSA set whose primary was elected while its majority
// is down (ITERION_TEST_MONGO_PSA_DEGRADED_URI: the secondary stopped, the
// primary restarted into a new term, so no majority read answers): a server
// booting then arms at boot on the finished apply its primary holds and
// seals a new hash, the password-hashes report answers, and a bare claim
// on the same set arms nothing.
func TestAnArmedFleetArmsOnAPrimaryWithoutItsMajority(t *testing.T) {
	uri := os.Getenv("ITERION_TEST_MONGO_PSA_DEGRADED_URI")
	if uri == "" {
		t.Skip("ITERION_TEST_MONGO_PSA_DEGRADED_URI not set; skipping the degraded PSA case")
	}
	ctx := context.Background()
	cli, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Disconnect(context.Background()) })
	w1 := options.Collection().SetWriteConcern(writeconcern.W1())
	claim, finished := sealingEntries()
	acked := claim.Clone()
	acked.Apply.ClaimAcknowledgedAt = time.Now().UTC()
	reclaimed := claim.Clone()
	reclaimed.History = []migrate.Event{{Kind: migrate.EventApplyStart}, {Kind: migrate.EventApplyDone}, {Kind: migrate.EventCensus}, {Kind: migrate.EventApplyStart}}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	ring, err := secrets.NewKeyRingSealer(map[string][]byte{"default": key}, "default")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		entry migrate.Entry
		armed bool
	}{{"a finished apply", finished, true}, {"a bare claim", claim, false}, {"an acknowledged claim, interrupted", acked, true}, {"a re-claim refused after a finished apply", reclaimed, true}} {
		t.Run(tc.name, func(t *testing.T) {
			db := cli.Database("iterion_arm_degraded_" + bson.NewObjectID().Hex())
			if _, err := db.Collection("schema_migrations", w1).InsertOne(ctx, tc.entry); err != nil {
				t.Fatal(err)
			}
			svc, err := iterauth.NewService(iterauth.Config{Store: identity.NewMemoryStore(), Sessions: iterauth.NewMemorySessionStore(), Signer: testJWTSigner(t), RefreshTTL: time.Hour, PasswordHash: cheapPasswordHash, PasswordSealer: ring})
			if err != nil {
				t.Fatal(err)
			}
			ledger := mongostore.NewSchemaMigrations(db)
			bootCtx, stop := context.WithCancel(ctx)
			defer stop()
			start := time.Now()
			if _, err := startPasswordSealingArming(bootCtx, ledger, svc, 100*time.Millisecond, iterlog.Nop(), nil); err != nil {
				t.Fatal(err)
			}
			took := time.Since(start)
			if !tc.armed {
				time.Sleep(500 * time.Millisecond)
			}
			if got := svc.PasswordSealingArmed(); got != tc.armed {
				t.Fatalf("a server booting on %s without a majority: armed %v after %s, want %v", tc.name, got, took, tc.armed)
			}
			if took > 10*time.Second {
				t.Fatalf("the boot's arming took %s, want it within seconds", took)
			}
			if !tc.armed {
				return
			}
			if hash, err := svc.HashPassword(ctx, "u-new", "a-new-password-1"); err != nil || !strings.HasPrefix(hash, "$iterion-sealed$") {
				t.Fatalf("a new hash on the armed server: %.24q (%v), want it sealed", hash, err)
			}
			if _, err := db.Collection("secrets_key_pins", w1).InsertOne(ctx, bson.D{{Key: "_id", Value: "default"}, {Key: "check", Value: ring.KeyChecks()["default"]}}); err != nil {
				t.Fatal(err)
			}
			started, err := passwordSealingStarted(ctx, ledger, func(string, ...any) {})
			if err != nil || !started {
				t.Fatalf("the report's read of the step: %v (%v), want started", started, err)
			}
			if _, err := passwordseal.Reseal(ctx, db, ring, passwordseal.ResealOptions{SealUnsealed: started}); err != nil {
				t.Fatalf("the password-hashes report without a majority: %v", err)
			}
		})
	}
}

// The operator's bounds of the majority writes reach what they bound: the
// ledger's writes, the key agreement's operations and a new key id's pin.
func TestTheLedgerWriteTimeoutOverrideReachesTheLedger(t *testing.T) {
	saved := mongostore.LedgerWriteTimeout
	t.Cleanup(func() { mongostore.LedgerWriteTimeout = saved; _ = applyMajorityTimeouts(iterconfig.Defaults()) })
	cfg := iterconfig.Defaults()
	cfg.Auth.PasswordHash.LedgerWriteTimeout = 2 * time.Minute
	cfg.Auth.PasswordHash.KeyAgreementTimeout = 3 * time.Minute
	cfg.Auth.PasswordHash.KeyPinWriteTimeout = 4 * time.Minute
	if err := applyMajorityTimeouts(cfg); err != nil {
		t.Fatal(err)
	}
	if mongostore.LedgerWriteTimeout != 2*time.Minute {
		t.Fatalf("LedgerWriteTimeout = %s after an override of 2m", mongostore.LedgerWriteTimeout)
	}
	if op, pin := keyagreement.Timeouts(); op != 3*time.Minute || pin != 4*time.Minute {
		t.Fatalf("key agreement bounds = %s / %s after overrides of 3m / 4m", op, pin)
	}
	cfg.Auth.PasswordHash.KeyPinWriteTimeout = 0
	if err := applyMajorityTimeouts(cfg); err == nil {
		t.Fatal("a pin write bound of 0 was accepted")
	}
}
