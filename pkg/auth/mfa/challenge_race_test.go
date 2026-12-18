package mfa

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Both callers prepare against the same snapshot. A channel at transaction
// admission constructs both commit orders without ever blocking a lock owner.
func orderedCommits(first, second func() error) (error, error) {
	ch := make(chan error, 1)
	ready := make(chan struct{})
	go func() { <-ready; ch <- second() }()
	firstErr := first()
	close(ready)
	return firstErr, <-ch
}

func runFactorRaces(t *testing.T, fixture func(*testing.T) *ceremony) {
	for _, name := range []string{"same ticket", "same step", "adjacent in order", "adjacent reversed"} {
		t.Run(name, func(t *testing.T) {
			c := fixture(t)
			c.enroll(t, SHA512)
			first, second := c.issue(t, c.b), c.issue(t, c.b)
			if name == "same ticket" {
				second = first
			}
			step := time.Second * stepSeconds
			current := testDigits(c.seed, SHA512, c.now)
			next := testDigits(c.seed, SHA512, c.now.Add(step))
			for next == current {
				c.now = c.now.Add(step)
				current, next = next, testDigits(c.seed, SHA512, c.now.Add(step))
			}
			a, b := current, current
			switch name {
			case "same ticket", "adjacent in order":
				b = next
			case "adjacent reversed":
				a = next
			}
			pa, err := c.service.PrepareVerify(t.Context(), first.Ticket, KindTOTP, "", a)
			if err != nil {
				t.Fatal(err)
			}
			pb, err := c.other.PrepareVerify(t.Context(), second.Ticket, KindTOTP, "", b)
			if err != nil {
				t.Fatal(err)
			}
			va, vb := c.verdict(t, c.b, pa.Proof()), c.verdict(t, c.b, pb.Proof())
			firstErr, secondErr := orderedCommits(func() error { return c.commit(t, pa, va) }, func() error { return c.commit(t, pb, vb) })
			if firstErr != nil {
				t.Fatal(firstErr)
			}
			switch name {
			case "same ticket":
				if !errors.Is(secondErr, ErrExpiredChallenge) {
					t.Fatal("ticket redeemed twice")
				}
			case "adjacent in order":
				if secondErr != nil {
					t.Fatal("increasing step refused")
				}
			default:
				if !errors.Is(secondErr, ErrBadCode) {
					t.Fatal("non-increasing step accepted")
				}
			}
		})
	}
	for _, regenFirst := range []bool{false, true} {
		name := "W273 consume then regenerate"
		if regenFirst {
			name = "W273 regenerate then consume"
		}
		t.Run(name, func(t *testing.T) {
			c := fixture(t)
			c.enroll(t, SHA512)
			pending, v := c.verify(t, c.b, KindRecovery, c.codes[0])
			bc := c.b
			bc.Use, bc.Category, bc.Act = StepUp, AccountSecurity, IssueRecoveryCodes
			totp, auth := c.verify(t, bc, KindTOTP, testDigits(c.seed, SHA512, c.now))
			issue, err := c.service.PrepareRecovery(bc, Anchors{}, TransportPQ)
			if err != nil {
				t.Fatal(err)
			}
			regenerate := func() error {
				return c.runner.Run(t.Context(), func(ctx context.Context) error {
					if err := totp.Commit(ctx, bc, auth); err != nil {
						return err
					}
					return issue.Commit(ctx, pending.Proof().FactorID, bc, auth)
				})
			}
			consume := func() error { return c.commit(t, pending, v) }
			if regenFirst {
				a, b := orderedCommits(regenerate, consume)
				if a != nil || !errors.Is(b, ErrFactorChanged) {
					t.Fatalf("regeneration=%v consumption=%v", a, b)
				}
			} else {
				a, b := orderedCommits(consume, regenerate)
				if a != nil || b != nil {
					t.Fatalf("consumption=%v regeneration=%v", a, b)
				}
			}
			batch, err := c.other.store.Recovery(t.Context(), c.b.UserID)
			if err != nil || len(batch.Digests) != 10 || batch.ID == pending.Proof().FactorID {
				t.Fatal("regeneration did not replace complete batch")
			}
			prompt := c.issue(t, c.b)
			if _, err := c.other.PrepareVerify(t.Context(), prompt.Ticket, KindRecovery, "", c.codes[1]); !errors.Is(err, ErrBadCode) {
				t.Fatal("old code worked against replacement batch")
			}
			p, v := c.verify(t, c.b, KindRecovery, issue.Codes()[0])
			if err := c.commit(t, p, v); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, eraseFirst := range []bool{false, true} {
		name := "confirm then erase"
		if eraseFirst {
			name = "erase then confirm"
		}
		t.Run(name, func(t *testing.T) {
			c := fixture(t)
			p, v := c.prepareEnroll(t, SHA512)
			another := fixture(t)
			another.enroll(t, SHA512)
			erase := func() error {
				return c.runner.Run(t.Context(), func(ctx context.Context) error { return c.service.store.DeleteByUser(ctx, c.b.UserID) })
			}
			confirm := func() error {
				return c.runner.Run(t.Context(), func(ctx context.Context) error { return p.Commit(ctx, p.Binding(), v) })
			}
			if eraseFirst {
				a, b := orderedCommits(erase, confirm)
				if a != nil || !errors.Is(b, ErrExpiredChallenge) {
					t.Fatalf("erasure=%v confirmation=%v", a, b)
				}
			} else {
				a, b := orderedCommits(confirm, erase)
				if a != nil || b != nil {
					t.Fatalf("confirmation=%v erasure=%v", a, b)
				}
			}
			if c.account(t).Enrolled() || !another.account(t).Enrolled() {
				t.Fatal("erasure crossed ownership boundary")
			}
		})
	}
}
