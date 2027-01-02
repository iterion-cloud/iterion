package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// TestFlaggedDeclaredAdmin: the reconcile that installs the declared
// password removes the administrator's links, and no proof authorizes it.
func TestFlaggedDeclaredAdmin(t *testing.T) { flaggedDeclaredAdmin(t, newWarningFixture) }
func TestMongoFlaggedDeclaredAdmin(t *testing.T) {
	flaggedDeclaredAdmin(t, func(t *testing.T) *warningFixture {
		a, b, _, _ := mongoActPods(t)
		return warningFixtureOn(t, a, b)
	})
}

func flaggedDeclaredAdmin(t *testing.T, fixture func(*testing.T) *warningFixture) {
	const declared = "the declared password of this deployment"
	// adopted is a declared administrator with a link to sso, whose org asks
	// for aal2 and is inside its grace, after its mailbox's reset and the
	// boot that installs the declared password again. While the provider
	// stands the link met what the org asks. raised has it stand from
	// between that last boot's read and its transaction on.
	adopted := func(t *testing.T, stands, raised bool) (f *warningFixture, kept int) {
		t.Helper()
		f = fixture(t)
		ctx := t.Context()
		ring, err := secrets.NewKeyRingSealer(testKeyRing(t, "k1"), "k1")
		checkRecord(t, err)
		passwords := newArmedHasher(t, PasswordHasherOptions{Sealer: ring})
		if f.a.resets == nil {
			f.a.resets = NewMemoryPasswordResetStore()
		}
		put, _, ext := timelineLink(t, f, "", []string{"hwk", "pin"})
		if !stands {
			put(mfa.TrustCauseFlagOff, f.now, func(r *mfa.ProviderTrust) { r.Enabled, r.LastDisabled = false, f.now })
		}
		for _, s := range []*Service{f.a, f.b} {
			s.passwords, s.resets = passwords, f.a.resets
			s.bootstrapAdminEmail, s.bootstrapAdminPassword = f.owner.Email, declared
			s.records.ObserveRecords(func(e RecordEvent) {
				if e.AccountID == f.owner.ID && e.Action == "mfa.protection_kept" {
					kept++
				}
			})
		}
		ext.Email = f.owner.Email
		open, err := f.a.LoginWithExternal(ctx, ext, "ua", "ip")
		checkRecord(t, err)
		if open.Restricted || f.level().Due.IsZero() != stands {
			t.Fatalf("premise: the sign-in through the link: restricted %v, deadline %+v", open.Restricted, f.level())
		}
		f.a.bootstrapAdminPassword = ""
		askReset(t, f.a, f.owner)
		if _, err = f.a.ConfirmPasswordReset(ctx, "synthetic", replacementPassword, "ua", "ip"); stands != errors.Is(err, ErrSecondFactor) {
			t.Fatalf("the mailbox's reset: %v", err)
		}
		f.a.bootstrapAdminPassword = declared
		if raised {
			betweenAdmissionAndWrite(t, f.b, func() {
				put(mfa.TrustCauseFlagOn, f.now, func(r *mfa.ProviderTrust) { r.Enabled = true })
			})
		}
		if got := boot(t, f.b); !got.Installed {
			t.Fatalf("the boot left the mailbox's password: %+v", got)
		}
		return f, kept
	}
	// settled checks what the boot left, before and after another read of
	// the account: the link is gone from the manifest, recorded once.
	settled := func(f *warningFixture, sticky bool) {
		f.Helper()
		for _, when := range []string{"after the boot", "after another read"} {
			u, err := f.b.store.GetUser(f.Context(), f.owner.ID)
			checkRecord(f.T, err)
			p := u.Provenance
			if !p.Marked || p.Sticky != sticky || p.FlagKept != nil || len(p.Links) != 0 || len(p.Removed) != 1 {
				f.Fatalf("%s: marked %v, sticky %v (want %v), obligation %+v, links %+v, removed %+v", when, p.Marked, p.Sticky, sticky, p.FlagKept, p.Links, p.Removed)
			}
			checkRecord(f.T, f.a.records.acts.runner.Run(f.Context(), func(tx context.Context) error {
				_, _, err := f.a.facts(tx, identity.User{ID: f.owner.ID})
				return err
			}))
		}
	}
	t.Run("W279", func(t *testing.T) {
		f, kept := adopted(t, true, false)
		settled(f, true)
		if kept != 1 {
			t.Fatalf("the kept protection was reported %d times, want once", kept)
		}
		// What the link met keeps binding until the deadline its removal
		// starts.
		if d := f.level(); d.Lost != mfa.AAL2 || d.Due.IsZero() {
			t.Fatalf("the boot dated %+v, want the loss of aal2 and its deadline", d)
		}
		res, err := f.a.Login(t.Context(), f.owner.Email, declared, "ua", "ip")
		checkRecord(t, err)
		if !res.Restricted {
			t.Fatal("the declared password opened a full session in the org its removed link met")
		}
		// The designated password proves the first enrolment.
		id, err := f.a.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		if _, err = f.a.BeginTOTP(t.Context(), id, mfa.TransportPQ); err != nil {
			t.Fatalf("the declared administrator's first enrolment: %v", err)
		}
	})
	t.Run("W279/FlagEndedBefore", func(t *testing.T) {
		// The flag was off, so the link met nothing and protected nothing:
		// its removal takes nothing away.
		f, kept := adopted(t, false, false)
		settled(f, false)
		if kept != 0 {
			t.Fatalf("the removal of a link that protected nothing reported %d kept protections", kept)
		}
		res, err := f.a.Login(t.Context(), f.owner.Email, declared, "ua", "ip")
		checkRecord(t, err)
		if d := f.level(); res.Restricted || d.Lost != "" {
			t.Fatalf("inside the org's grace the declared password is restricted (%v) by %+v", res.Restricted, d)
		}
	})
	t.Run("W279/FlagRaisedInside", func(t *testing.T) {
		// The flag stands when the links go, whatever the boot read first.
		f, kept := adopted(t, false, true)
		settled(f, true)
		if kept != 1 {
			t.Fatalf("the kept protection was reported %d times, want once", kept)
		}
	})
}

// TestDeclaredAdminLosesEveryLink: the reconcile judges all the links it
// removes, whichever of them protected the declared administrator.
func TestDeclaredAdminLosesEveryLink(t *testing.T) { declaredAdminLosesEveryLink(t, memoryActPods) }
func TestMongoDeclaredAdminLosesEveryLink(t *testing.T) {
	declaredAdminLosesEveryLink(t, mongoActPods)
}

func declaredAdminLosesEveryLink(t *testing.T, pods atomicPods) {
	for _, flagged := range []string{"sso", "sso2"} {
		t.Run("Flagged/"+flagged, func(t *testing.T) {
			w := newFlaggedWorld(t, pods)
			w.arm()
			w.bind("sso2", "https://other.example")
			ring, err := secrets.NewKeyRingSealer(testKeyRing(t, "k1"), "k1")
			checkRecord(t, err)
			passwords := newArmedHasher(t, PasswordHasherOptions{Sealer: ring})
			for _, s := range []*Service{w.a, w.b} {
				s.passwords, s.bootstrapAdminEmail, s.bootstrapAdminPassword = passwords, w.u.Email, "the declared password of this deployment"
			}
			w.link("sso")
			w.link("sso2")
			w.flag(flagged)
			if got := boot(t, w.b); !got.Installed {
				t.Fatalf("the boot left the member's password: %+v", got)
			}
			if p, n := w.stored(), w.reported("mfa.protection_kept"); len(p.Links) != 0 || !p.Sticky || n != 1 {
				t.Fatalf("the boot left links %+v, sticky %v and %d mfa.protection_kept rows, want none, kept and one", p.Links, p.Sticky, n)
			}
		})
	}
}

// level is the owner's deadline at the fixture's team.
func (f *warningFixture) level() mfa.Deadline {
	f.Helper()
	for _, d := range f.read().Levels {
		if d.Key == f.scope.PolicyKey() {
			return d
		}
	}
	return mfa.Deadline{}
}
