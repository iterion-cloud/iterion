package mfa

import (
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

func TestPolicyWriterStamp(t *testing.T) {
	t.Run("W305/FactorAndBatch", func(t *testing.T) {
		store := NewMemoryStore()
		c := &ceremony{runner: credentialtx.SharedMemory(), now: time.Now().UTC().Truncate(time.Second)}
		c.service = c.instance(t, store, mfaRing(t, "k1"), true)
		c.other = c.instance(t, store, mfaRing(t, "k1"), true)
		c.b = Binding{UserID: "user", Generation: 4, Root: "root", Use: Open, Scope: AccountScope(), Primary: Proof{FactorID: "pw", FactorVersion: 1, Method: KindPassword, Level: AAL1, At: c.now, Anchors: Anchors{}, Opening: true, Challenge: 1}}
		c.enroll(t, SHA512)
		rows, err := store.Factors(t.Context(), c.b.UserID)
		if err != nil || len(rows) != 1 {
			t.Fatal("missing seed")
		}
		f := rows[0]
		batch, err := store.Recovery(t.Context(), c.b.UserID)
		if err != nil {
			t.Fatal("missing batch")
		}
		if !slices.Equal(f.Stamp.Steps, WriterSteps()) || !slices.Equal(batch.Stamp.Steps, WriterSteps()) || !slices.Contains(WriterSteps(), EnforcementStep) {
			t.Fatal("wrong activation capabilities")
		}
		claim := c.now.Add(time.Hour)
		view := c.service.WithWriterCheck(func(at time.Time, steps []string) bool {
			return WriterKnown(at, steps, map[string]time.Time{EnforcementStep: claim}, 5*time.Minute)
		})
		for _, delta := range []time.Duration{-time.Millisecond, 0, time.Millisecond, 10 * time.Minute} {
			at := claim.Add(-5*time.Minute + delta)
			for _, stamp := range []*FactorStamp{&f.Stamp, &batch.Stamp} {
				stamp.WrittenAt = at
				stamp.Steps = []string{RecordsStep}
			}
			f.rebind()
			batch.rebind()
			if !c.service.SeedReadable(f) || !c.service.RecoveryReadable(batch) {
				t.Fatal("fixture binding invalid")
			}
			if view.SeedReadable(f) != (delta < 0) || view.RecoveryReadable(batch) != (delta < 0) {
				t.Fatal("older seed or batch crossed the skew boundary")
			}
		}
	})
}
