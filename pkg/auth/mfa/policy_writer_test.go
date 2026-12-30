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
		want := []string{RecordsStep, EnforcementStep, StepUpStep, IdPTrustStep}
		if !slices.Equal(f.Stamp.Steps, want) || !slices.Equal(batch.Stamp.Steps, want) {
			t.Fatal("wrong activation capabilities")
		}
		claim := c.now.Add(time.Hour)
		for _, tc := range []struct {
			step  string
			steps []string
		}{
			{EnforcementStep, []string{RecordsStep}},
			{StepUpStep, []string{RecordsStep, EnforcementStep}},
			{StepUpStep, []string{RecordsStep, EnforcementStep, "another-step"}},
			{IdPTrustStep, []string{RecordsStep, EnforcementStep, StepUpStep}},
		} {
			view := c.service.WithWriterCheck(func(at time.Time, steps []string) bool {
				return WriterKnown(at, steps, map[string]time.Time{tc.step: claim}, 5*time.Minute)
			})
			for _, delta := range []time.Duration{-time.Millisecond, 0, time.Millisecond, 10 * time.Minute} {
				at := claim.Add(-5*time.Minute + delta)
				prev := f.clone()
				for _, stamp := range []*FactorStamp{&f.Stamp, &batch.Stamp} {
					stamp.WrittenAt = at
					stamp.Steps = slices.Clone(tc.steps)
				}
				f.rebind()
				batch.rebind()
				if !c.service.SeedReadable(f) || !c.service.RecoveryReadable(batch) {
					t.Fatal("fixture binding invalid")
				}
				if view.SeedReadable(f) != (delta < 0) || view.RecoveryReadable(batch) != (delta < 0) {
					t.Fatal("older seed or batch crossed the skew boundary")
				}
				if err := store.putFactor(t.Context(), &prev, f); err != nil {
					t.Fatal(err)
				}
				if err := store.putRecovery(t.Context(), batch.ID, batch); err != nil {
					t.Fatal(err)
				}
				creds, err := view.Credentials(t.Context(), c.b.UserID)
				if err != nil || len(creds) != 2 {
					t.Fatal("old credentials disappeared")
				}
				e := evaluation{gate: compiled, Request: Request{Account: Account{Credentials: creds}, Now: c.now}}
				for _, cred := range creds {
					if !e.Account.Enrolled() || e.heldProof(cred.Proof(c.now)) != (delta < 0) {
						t.Fatal("a stale writer changed enrollment or held status")
					}
				}
			}
		}
		rewrite := c.instance(t, store, mfaRing(t, "k2"), true)
		if err := rewrite.Reseal(t.Context(), f); err != nil {
			t.Fatal("reseal failed")
		}
		rows, err = store.Factors(t.Context(), c.b.UserID)
		if err != nil || len(rows) != 1 || rows[0].KeyID == f.KeyID || !rewrite.SeedReadable(rows[0]) || !slices.Equal(rows[0].Stamp.Steps, f.Stamp.Steps) || !rows[0].Stamp.WrittenAt.Equal(f.Stamp.WrittenAt) {
			t.Fatal("seed rewrite changed the original writer")
		}
	})
}
