package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/migrate/epoch"
)

// recordsLocalMiss answers the records step only from the primary, while
// the sibling arms keep reading a majority.
type recordsLocalMiss struct {
	resetFixture
}

func (l recordsLocalMiss) CommittedEntry(ctx context.Context, id string) (migrate.Entry, bool, error) {
	if id == epoch.RecordsStepID {
		return migrate.Entry{}, false, errors.New("majority unavailable for records")
	}
	return l.resetFixture.CommittedEntry(ctx, id)
}

// A local fallback arms records without a committed read, and a local
// fallback makes no pod known: authenticated service stays closed until the
// records arm's own majority read answers (ADR-191 §9; W168).
func TestRecordsFallbackMakesNoPodKnown(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	ledger := recordsLocalMiss{resetFixture: stepUpClaims(now)}
	pod, _ := offlineEditor(t, resetPolicy{}, mfa.PolicySpec{})
	arms := stepUpObservers(pod)
	for _, arm := range arms {
		arm.state.now = func() time.Time { return now }
	}
	for _, arm := range arms {
		if err := arm.poll(ctx, ledger, iterlog.Nop(), true); err != nil {
			t.Fatal(err)
		}
	}
	if !pod.RecordsArmed() {
		t.Fatal("the acknowledged claim did not arm records from the local entry")
	}
	if pod.MFAAvailable() {
		t.Fatal("a local fallback made the pod known")
	}
}

// Each arm carries its own observation and freshness even when a sibling
// poll succeeds: three missed majority reads of the records arm close
// authenticated service while it stays armed; its next committed read
// restores it (plan §7; ADR-191 §9).
func TestRecordsArmFreshnessAfterArmed(t *testing.T) {
	ctx := t.Context()
	const period = time.Minute
	now := time.Now().UTC().Truncate(time.Millisecond)
	ledger := stepUpClaims(now)
	pod, _ := offlineEditor(t, resetPolicy{}, mfa.PolicySpec{})
	arms := stepUpObservers(pod)
	for _, arm := range arms {
		arm.state.now = func() time.Time { return now }
	}
	l := &isolatedMiss{resetFixture: ledger, missing: epoch.RecordsStepID}
	for _, arm := range arms {
		if err := arm.poll(ctx, l, iterlog.Nop(), true); err != nil {
			t.Fatal(err)
		}
	}
	if !pod.MFAAvailable() || !pod.StepUpArmed() {
		t.Fatal("boot not ready")
	}
	l.downAtMajority.Store(true)
	for i := 1; i <= 3; i++ {
		now = now.Add(period)
		if err := arms[0].poll(ctx, l, iterlog.Nop(), false); err != nil {
			t.Fatal(err)
		}
		for _, arm := range arms[1:] {
			if err := arm.poll(ctx, ledger, iterlog.Nop(), false); err != nil {
				t.Fatal(err)
			}
		}
		if pod.MFAAvailable() != (i < 3) {
			t.Fatalf("period %d: service available=%t, want %t", i, pod.MFAAvailable(), i < 3)
		}
	}
	if !pod.RecordsArmed() || !pod.StepUpArmed() {
		t.Fatal("a missed lease lowered an armed latch")
	}
	now = now.Add(period)
	if err := arms[0].poll(ctx, ledger, iterlog.Nop(), false); err != nil {
		t.Fatal(err)
	}
	if !pod.MFAAvailable() {
		t.Fatal("the records arm's committed read did not restore service")
	}
}
