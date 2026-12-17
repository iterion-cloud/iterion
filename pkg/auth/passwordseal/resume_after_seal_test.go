package passwordseal

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/migratetest"
)

// swapHook is the ledger of a runner, with a hook run before each swap.
type swapHook struct {
	migrate.Ledger
	before func(prev, next migrate.Entry)
}

func (l *swapHook) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if l.before != nil {
		l.before(prev, next)
	}
	return l.Ledger.Swap(ctx, prev, next)
}

// interruptedApply censuses the seeded store and leaves its apply
// interrupted after the claim and its acknowledgement: the entry applying.
func interruptedApply(t *testing.T, env migratetest.Env, step *Step) *migrate.Runner {
	t.Helper()
	ctx := context.Background()
	r := newRunner(t, env, step)
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	step.failApply = func() error { return errors.New("the apply was interrupted") }
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err == nil {
		t.Fatal("the interrupted apply succeeded")
	}
	step.failApply = nil
	e, _, err := env.Ledger.Entry(ctx, StepID)
	if err != nil || e.State != migrate.StateApplying || e.Apply.ClaimAcknowledgedAt.IsZero() {
		t.Fatalf("entry after the interrupted apply = %+v (%v), want applying, acknowledged", e, err)
	}
	return r
}

// beforeResumeApply runs once, as the resume swaps its new token in: after
// its census, before the apply's recount.
func beforeResumeApply(r *migrate.Runner, env migratetest.Env, do func()) *bool {
	ran := false
	r.Ledger = &swapHook{Ledger: env.Ledger, before: func(prev, next migrate.Entry) {
		if ran || prev.State != migrate.StateApplying || next.Apply == nil || prev.Apply == nil || next.Apply.Token == prev.Apply.Token {
			return
		}
		ran = true
		do()
	}}
	return &ran
}

// Once the claim is acknowledged every server arms, and an armed server's
// sign-in seals the account's bare hash — the very change the step makes.
// A sign-in landing between a --resume's census and its apply's recount
// leaves fewer bare hashes than authorised: the resume applies, it does
// not refuse.
func TestAResumeAppliesAfterAnArmedSignInSealedAnAccount(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	ring := testRing(t)
	seed(t, db, ring) // a, b bare (no created_at: old), c sealed, sso
	env := mongoEnv(t, db, ring)
	r := interruptedApply(t, env, New())
	ran := beforeResumeApply(r, env, func() {
		bare := storedHash(t, db, "a")
		s, err := auth.SealPasswordHash(ring, "a", bare)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Collection(usersCollection).UpdateOne(ctx, bson.D{{Key: "_id", Value: "a"}, {Key: "password_hash", Value: bare}}, bson.D{{Key: "$set", Value: bson.D{{Key: "password_hash", Value: s}}}}); err != nil {
			t.Fatal(err)
		}
	})
	reps, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	if !*ran {
		t.Fatal("the hook never ran")
	}
	if err != nil {
		t.Fatalf("--resume while an armed server sealed one account it was going to seal: %v (reports %+v); want it applied", err, reps)
	}
}

// More bare hashes than the resume authorised — a record its census did not
// count, here one restored without a creation time — is refused, and the
// refusal names the way out the runner accepts on an applying entry:
// --resume, which counts again, never the census it refuses there.
func TestAResumesCountRefusalNamesTheResume(t *testing.T) {
	ctx := context.Background()
	db := mongoDB(t)
	ring := testRing(t)
	seed(t, db, ring)
	env := mongoEnv(t, db, ring)
	r := interruptedApply(t, env, New())
	beforeResumeApply(r, env, func() {
		if _, err := db.Collection(usersCollection).InsertOne(ctx, bson.D{{Key: "_id", Value: "restored"}, {Key: "email", Value: "restored@example.org"}, {Key: "password_hash", Value: storedHash(t, db, "b")}}); err != nil {
			t.Fatal(err)
		}
	})
	_, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true})
	var mismatch *migrate.CountMismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("a resume meeting a record its census did not count: %v, want a count refusal", err)
	}
	if !strings.Contains(err.Error(), "run --resume") || strings.Contains(err.Error(), "--census") {
		t.Fatalf("the refusal on an applying entry: %q, want it to name --resume and not --census", err)
	}
	if _, cerr := r.Census(ctx, nil); cerr == nil {
		t.Fatal("a census on the applying entry was accepted: the refusal's way out is the resume")
	}
	r.Ledger = env.Ledger
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{Resume: true}); err != nil {
		t.Fatalf("following the refusal (--resume): %v", err)
	}
}
