package migrate_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// unacknowledgedLedger refuses every swap once down is set, as a replica set
// missing its majority does (migrate.ErrLedgerUnacknowledged).
type unacknowledgedLedger struct {
	*migrate.FSLedger
	down atomic.Bool
}

func (l *unacknowledgedLedger) Swap(ctx context.Context, prev, next migrate.Entry) (migrate.Entry, error) {
	if l.down.Load() {
		return migrate.Entry{}, errors.Join(migrate.ErrLedgerUnacknowledged, errors.New("did not answer within 30s"))
	}
	return l.FSLedger.Swap(ctx, prev, next)
}

// On a ledger that takes no write: a verify answers its count — verified at
// zero, exit 0 — and says its record was not written; a census refuses,
// naming the majority it needs.
func TestAVerifyAnswersItsCountOnALedgerThatTakesNoWrite(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	h, err := migrate.OpenFS(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	reg, err := migrate.NewRegistry(&fixedCensus{c: migrate.Census{Fingerprint: "sha256:x", Count: 0}})
	if err != nil {
		t.Fatal(err)
	}
	l := &unacknowledgedLedger{FSLedger: migrate.NewFSLedger(root)}
	r := &migrate.Runner{Registry: reg, Ledger: l, Handles: h, Actor: "a"}
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Apply(ctx, nil, migrate.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	l.down.Store(true)
	reps, err := r.Verify(ctx, nil)
	if err != nil || len(reps) != 1 || reps[0].Outcome != migrate.OutcomeVerified {
		t.Fatalf("verify on a ledger that takes no write = %+v (%v), want verified at zero", reps, err)
	}
	if !strings.Contains(strings.Join(reps[0].Notes, "\n"), "this verify is not recorded in the ledger") {
		t.Fatalf("verify notes %q, want the unwritten record said", reps[0].Notes)
	}
	_, err = r.Census(ctx, nil)
	if !errors.Is(err, migrate.ErrLedgerUnacknowledged) || !strings.Contains(err.Error(), "a census is recorded in the ledger, which needs a majority of the replica set") {
		t.Fatalf("census on a ledger that takes no write: %v, want a refusal naming the majority it needs", err)
	}
}
