package auth

import (
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// TestKeptFlaggedProtection: an act that does not end the protection a
// flagged link gave keeps it, and sends the first enrolment of an account
// that was not enrolled to the administrator's reset (ADR-191 §2 Rule 3,
// §4).
func TestKeptFlaggedProtection(t *testing.T)      { keptFlaggedProtection(t, memoryActPods) }
func TestMongoKeptFlaggedProtection(t *testing.T) { keptFlaggedProtection(t, mongoActPods) }

// flaggedMember is a member protected by the link to sso alone, and the
// session that wrote it.
func flaggedMember(t *testing.T, pods atomicPods) (*flaggedWorld, Identity, LinkWrite) {
	t.Helper()
	w := newFlaggedWorld(t, pods)
	w.arm()
	id, link := w.link("sso")
	w.protected(false, "before the flag")
	w.flag("sso")
	w.protected(true, "once the provider is flagged")
	w.resetPath(false, "while the flagged link stands")
	return w, id, link
}

// enrolledFlagged is a member enrolled in the session that wrote its link
// to flagged sso: that session, and its authenticator.
func enrolledFlagged(t *testing.T, pods atomicPods) (*flaggedWorld, Identity, string) {
	t.Helper()
	w := newFlaggedWorld(t, pods)
	w.arm()
	id, _ := w.link("sso")
	w.flag("sso")
	*w.now = w.now.Add(time.Minute)
	owner, uri := w.enrolsFirst(id)
	return w, owner, uri
}

func keptFlaggedProtection(t *testing.T, pods atomicPods) {
	keptByRemovals(t, pods)
	keptAcrossVoids(t, pods)
	keptOnFullInventory(t, pods)
	resetPathWrites(t, pods)
}

// refusesAutoLink checks that a sign-in through slug, trusted to link an
// account by its address, links nothing without the owner's consent.
func (w *flaggedWorld) refusesAutoLink(slug string) {
	w.Helper()
	w.a.trustedAutoLinkProviders = map[string]struct{}{slug: {}}
	if _, err := w.a.LoginWithExternal(w.Context(), w.external(slug), "ua", "ip"); !errors.Is(err, ErrLinkRequiresConsent) {
		w.Fatalf("an auto-link answered %v, want ErrLinkRequiresConsent", err)
	}
	w.unlinked(slug, "after the refused auto-link")
}

func keptByRemovals(t *testing.T, pods atomicPods) {
	flagged := func(t *testing.T) (*flaggedWorld, Identity, LinkWrite) { return flaggedMember(t, pods) }
	keptBy := func(w *flaggedWorld, cause mfa.ProtectionCause, after string) {
		w.Helper()
		w.protected(true, after)
		w.resetPath(true, after)
		w.kept(cause)
		if n := w.reported("mfa.protection_kept"); n != 1 {
			w.Fatalf("%s: %d mfa.protection_kept rows, want one", after, n)
		}
		if n, seq := w.reported("mfa.protection_ended"), w.stored().ProtectionEndedSeq; n != 0 || seq != 0 {
			w.Fatalf("%s: a kept protection reads as ended (%d rows, cursor %d)", after, n, seq)
		}
	}

	t.Run("W67", func(t *testing.T) {
		t.Run("Lineage", func(t *testing.T) {
			w, id, _ := flagged(t)
			w.reuse(w.b, id)
			w.unlinked("sso", "after the removal")
			keptBy(w, mfa.ProtectionReuse, "after the lineage's reuse revocation")
			if at := w.stored().FlagKept.At; !at.Equal(*w.now) {
				t.Fatalf("the obligation is dated %v, want the act's %v", at, *w.now)
			}
			if !w.mailedReset() {
				t.Fatal("the mailbox reset a protected account's password without recording mail")
			}
		})
		t.Run("RowWithoutLineage", func(t *testing.T) {
			w, id, _ := flagged(t)
			other := w.signIn(w.a, challengeFixturePassword)
			row := Session{ID: "prior", UserID: w.u.ID, IssuedAt: w.a.now(), ExpiresAt: w.a.now().Add(time.Hour)}
			checkRecord(t, w.a.sessions.CreateSession(t.Context(), row))
			if err := w.b.reuseDetected(t.Context(), row); !errors.Is(err, ErrSessionRevoked) {
				t.Fatalf("reuse answered %v", err)
			}
			w.unlinked("sso", "after the removal")
			keptBy(w, mfa.ProtectionReuse, "after the reuse of a row written before lineages")
			expectEnded(t, w.a, id)
			expectEnded(t, w.a, other)
		})
	})
	t.Run("W83", func(t *testing.T) {
		w, _, link := flagged(t)
		checkRecord(t, w.b.UndoLinkWrite(t.Context(), link))
		w.unlinked("sso", "after the removal")
		keptBy(w, mfa.ProtectionUndo, "after the link flow's undo")
		if !w.mailedReset() {
			t.Fatal("the mailbox reset a protected account's password without recording mail")
		}
	})
	t.Run("W83/PriorRowBack", func(t *testing.T) {
		// The undo of a link written again over a row that signed no one in
		// puts back a link that protects the account as it did.
		w, _, first := flagged(t)
		_, err := w.a.sessions.RecordAccountRevocation(t.Context(), w.u.ID, w.now.UTC(), true)
		checkRecord(t, err)
		*w.now = w.now.Add(time.Minute)
		_, again := w.link("sso")
		if !again.Created || again.prior == nil {
			t.Fatalf("premise: the connect wrote %+v, want the row again", again)
		}
		checkRecord(t, w.b.UndoLinkWrite(t.Context(), again))
		l, err := w.b.store.GetOIDCLink(t.Context(), first.ext.Provider, first.ext.Subject)
		if checkRecord(t, err); l.SessionLineage != first.lineage {
			t.Fatalf("the undo left the row to lineage %q, want %q", l.SessionLineage, first.lineage)
		}
		w.protected(true, "after the undo")
		w.resetPath(false, "after the undo")
		if p, n := w.stored(), w.reported("mfa.protection_kept"); p.Sticky || p.FlagKept != nil || n != 0 {
			t.Fatalf("the undo took nothing, yet it left sticky %v, obligation %+v and %d rows", p.Sticky, p.FlagKept, n)
		}
	})
	t.Run("W83/PriorRowCarriesMail", func(t *testing.T) {
		// The row put back carries mail and protects nothing: the undo takes
		// the protection the link written over it gave.
		w := newFlaggedWorld(t, pods)
		w.arm()
		_, first := w.link("sso")
		row, err := w.b.store.GetOIDCLink(t.Context(), first.ext.Provider, first.ext.Subject)
		checkRecord(t, err)
		row.Provenance = row.Provenance.Clone()
		row.Provenance.Credential.Anchors = mfa.Anchors{mfa.Mail}
		checkRecord(t, w.b.store.UpsertOIDCLink(t.Context(), row))
		p := w.stored()
		narrowed := p.Clone()
		narrowed.NarrowLink(row)
		_, err = w.b.store.PatchUser(t.Context(), w.u.ID, identity.UserPatch{Provenance: narrowed, IfProvenance: &p})
		checkRecord(t, err)
		w.flag("sso")
		w.protected(false, "with a link that carries mail")
		_, err = w.a.sessions.RecordAccountRevocation(t.Context(), w.u.ID, w.now.UTC(), true)
		checkRecord(t, err)
		*w.now = w.now.Add(time.Minute)
		_, again := w.link("sso")
		w.protected(true, "with the link written over it")
		checkRecord(t, w.b.UndoLinkWrite(t.Context(), again))
		keptBy(w, mfa.ProtectionUndo, "after the undo")
		w.refusesEnrolment(challengeFixturePassword, "after the undo")
	})
	t.Run("W110", func(t *testing.T) {
		// Before the step-ups are armed no proof authorizes a token's unlink.
		w := newFlaggedWorld(t, pods)
		id, _ := w.link("sso")
		w.flag("sso")
		w.protected(true, "once the provider is flagged")
		token := partialPersonalRow(t, w.a, id)
		ext := w.external("sso")
		checkRecord(t, w.a.UnlinkExternal(WithIdentity(t.Context(), token), w.u.ID, ext.Provider, ext.Subject))
		w.unlinked("sso", "after the removal")
		keptBy(w, mfa.ProtectionUnlink, "after a token's unlink")
		if !w.mailedReset() {
			t.Fatal("the mailbox reset a protected account's password without recording mail")
		}
	})
	name := "Renamed"
	for what, patch := range map[string]identity.UserPatch{"StatusAlone": {}, "WithTheName": {Name: &name}} {
		t.Run("W111/"+what, func(t *testing.T) {
			w, _, _ := flagged(t)
			for _, status := range []identity.UserStatus{identity.UserStatusDisabled, identity.UserStatusActive} {
				u, _ := w.facts(w.a)
				patch.Status = &status
				_, _, err := w.b.ChangeAccount(t.Context(), w.admin, u, patch)
				checkRecord(t, err)
			}
			w.unlinked("sso", "after the removal")
			keptBy(w, mfa.ProtectionDisable, "after an administrator's disable")
			if !w.mailedReset() {
				t.Fatal("the mailbox reset a protected account's password without recording mail")
			}
		})
	}
	t.Run("W233", func(t *testing.T) {
		w, id, _ := flagged(t)
		w.reuse(w.b, id)
		w.unlinked("sso", "after the removal")
		keptBy(w, mfa.ProtectionReuse, "after the thief's replay of the lineage")
		w.refusesEnrolment(challengeFixturePassword, "after the replay")
		// The thief's own step-up on the password ends the protection, and
		// proves no more than the password that would enrol.
		w.stepUp(w.a, w.signIn(w.a, challengeFixturePassword), challengeFixturePassword)
		w.protected(false, "after an untainted step-up")
		if n, seq := w.reported("mfa.protection_ended"), w.stored().ProtectionEndedSeq; n != 1 || seq == 0 {
			t.Fatalf("the step-up that ended the protection left %d rows and cursor %d", n, seq)
		}
		w.resetPath(true, "after the step-up")
		w.refusesEnrolment(challengeFixturePassword, "after the step-up")
		// A link written on the address alone would prove that enrolment.
		w.refusesAutoLink("sso2")
		w.adminReset()
		if p := w.stored(); p.FlagKept != nil || p.Sticky {
			t.Fatalf("the administrator's reset left sticky %v, obligation %+v", p.Sticky, p.FlagKept)
		}
		if err := w.enrol(w.b, replacementPassword); err != nil {
			t.Fatalf("after the administrator's reset: %v", err)
		}
		if p := w.stored(); p.FlagKept != nil || p.Marked {
			t.Fatalf("the first enrolment left marked %v, obligation %+v", p.Marked, p.FlagKept)
		}
	})
	t.Run("W233/EnrolledAutoLinks", func(t *testing.T) {
		// Only a first enrolment is held back: an enrolled member's sign-in
		// through a provider trusted to link by address still links it.
		w, _, _ := enrolledFlagged(t, pods)
		w.a.trustedAutoLinkProviders = map[string]struct{}{"sso2": {}}
		if _, err := w.a.LoginWithExternal(w.Context(), w.external("sso2"), "ua", "ip"); !errors.Is(err, ErrSecondFactor) {
			t.Fatalf("an enrolled member's auto-link: %v, want its second factor asked", err)
		}
		w.entry("sso2")
	})
	t.Run("W233/NonLiftableSurvivesLaterJudgement", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.bind("sso2", "https://other.example")
		id, _ := w.link("sso")
		w.link("sso2")
		w.flag("sso")
		w.flag("sso2")
		w.reuse(w.b, id)
		w.kept(mfa.ProtectionReuse)
		w.resetPath(true, "after the replay, the other link still flagged")
		w.voided(w.rotate("sso2", "rotated", w.a))
		w.signIn(w.a, challengeFixturePassword)
		w.refusesLink("sso3", "while the obligation stands")
		w.flag("sso2")
		w.resetPath(true, "once the voided provider is flagged again")
		w.refusesEnrolment(challengeFixturePassword, "once the voided provider is flagged again")
	})
	// enrolledLoss takes the flagged link of a member enrolled in the session
	// that wrote it, whose second factor keeps the first enrolment path clear.
	enrolledLoss := func(t *testing.T, take func(w *flaggedWorld, id Identity)) {
		w, owner, uri := enrolledFlagged(t, pods)
		take(w, owner)
		if p := w.stored(); p.FlagKept != nil {
			t.Fatalf("an enrolled account owes the reset path: %+v", p.FlagKept)
		}
		w.protected(true, "after the loss")
		w.ownerRemovesFactors(w.signInHeld(w.b, uri), uri)
		w.protected(false, "once its own held-factor step-ups ended the protection")
		if err := w.enrol(w.b, challengeFixturePassword); err != nil {
			t.Fatalf("the owner's enrolment on its password: %v", err)
		}
	}
	t.Run("W254", func(t *testing.T) {
		enrolledLoss(t, func(w *flaggedWorld, id Identity) {
			w.reuse(w.b, id)
			w.unlinked("sso", "after the removal")
			if !w.stored().Sticky {
				w.Fatal("a removal no proof authorized did not keep the protection")
			}
		})
	})
	t.Run("W254/VoidVariant", func(t *testing.T) {
		enrolledLoss(t, func(w *flaggedWorld, _ Identity) { w.voided(w.rotate("sso", "rotated", w.b)) })
	})
}

// keptAcrossVoids: a void of the flag keeps the protection it gave, and the
// obligation it leaves lifts once every link it judged protects the account
// again (ADR-191 §4).
func keptAcrossVoids(t *testing.T, pods atomicPods) {
	t.Run("W259/LiftOnlyForVoids", func(t *testing.T) {
		t.Run("Void", func(t *testing.T) {
			w, _, link := flaggedMember(t, pods)
			w.voided(w.rotate("sso", "rotated", w.b))
			w.protected(true, "after the void")
			w.refusesEnrolment(challengeFixturePassword, "after the void")
			w.commits(w.a, challengeFixturePassword)
			w.kept(mfa.ProtectionVoid, linkID(link.ext))
			w.refusesEnrolment(challengeFixturePassword, "after the thief's step-up")
			w.flag("sso")
			w.protected(true, "once the provider is flagged again")
			w.resetPath(false, "once the provider is flagged again")
		})
		// two is a member two flagged links protect.
		two := func(t *testing.T) (*flaggedWorld, []string) {
			t.Helper()
			w, _, _ := flaggedMember(t, pods)
			w.bind("sso2", "https://other.example")
			w.link("sso2")
			w.flag("sso2")
			return w, []string{linkID(w.external("sso")), linkID(w.external("sso2"))}
		}
		t.Run("EveryLinkOfTheVoid", func(t *testing.T) {
			// The void judged both links: the one it left standing is
			// waited for too.
			w, both := two(t)
			w.voided(w.rotate("sso", "rotated", w.b))
			w.commits(w.a, challengeFixturePassword)
			w.kept(mfa.ProtectionVoid, both...)
			w.off("sso2")
			w.flag("sso")
			w.resetPath(true, "without the link the void left standing")
			w.flag("sso2")
			w.resetPath(false, "with both links flagged again")
		})
		t.Run("OwnerRemovesTheOneStanding", func(t *testing.T) {
			// The owner's untainted unlink ended what the link the void left
			// standing gave: only the voided one is waited for.
			w, both := two(t)
			w.voided(w.rotate("sso", "rotated", w.b))
			w.unlinks("sso2")
			w.kept(mfa.ProtectionVoid, both[0])
			w.refusesEnrolment(challengeFixturePassword, "with the voided flag still off")
			w.flag("sso")
			w.protected(true, "once the voided flag is on again")
			w.resetPath(false, "once the voided flag is on again")
		})
		t.Run("ThiefRemovesTheVoidedOne", func(t *testing.T) {
			// The password alone unlinks a link whose flag is void: that
			// frees nothing.
			w, _, link := flaggedMember(t, pods)
			w.voided(w.rotate("sso", "rotated", w.b))
			w.unlinks("sso")
			w.kept(mfa.ProtectionVoid, linkID(link.ext))
			w.refusesEnrolment(challengeFixturePassword, "after the thief's unlink")
			w.flag("sso")
			w.refusesEnrolment(challengeFixturePassword, "with the flag on again over no link")
		})
		t.Run("SecondVoidBeforeRestoration", func(t *testing.T) {
			w, both := two(t)
			w.voided(w.rotate("sso", "rotated", w.b))
			w.voided(w.rotate("sso2", "rotated", w.a))
			w.commits(w.a, challengeFixturePassword)
			w.kept(mfa.ProtectionVoid, both...)
			w.flag("sso2")
			w.resetPath(true, "once one of two providers is flagged again")
			w.refusesEnrolment(challengeFixturePassword, "once one of two providers is flagged again")
			w.flag("sso")
			w.resetPath(false, "once both providers are flagged again")
		})
		t.Run("Removal", func(t *testing.T) {
			w, id, _ := flaggedMember(t, pods)
			w.bind("sso2", "https://other.example")
			w.link("sso2")
			w.flag("sso2")
			w.reuse(w.b, id)
			w.kept(mfa.ProtectionReuse)
			w.off("sso2")
			w.flag("sso2")
			w.resetPath(true, "with the other provider flagged again")
			w.refusesEnrolment(challengeFixturePassword, "with the other provider flagged again")
		})
		t.Run("RemovalOverAVoid", func(t *testing.T) {
			// The replay replaces the obligation a void left: the return of
			// the voided flag alone no longer lifts it.
			w, _, link := flaggedMember(t, pods)
			w.bind("sso2", "https://other.example")
			second, _ := w.link("sso2")
			w.voided(w.rotate("sso", "rotated", w.b))
			w.folds(w.a)
			w.kept(mfa.ProtectionVoid, linkID(link.ext))
			w.flag("sso2")
			w.reuse(w.b, second)
			w.kept(mfa.ProtectionReuse)
			w.flag("sso")
			w.resetPath(true, "with the voided provider flagged again")
			w.refusesEnrolment(challengeFixturePassword, "with the voided provider flagged again")
		})
	})
	between := map[string]func(w *flaggedWorld){
		"NothingBetween": func(*flaggedWorld) {},
		"RefusedEnrolmentBetween": func(w *flaggedWorld) {
			w.Helper()
			id := w.signIn(w.a, challengeFixturePassword)
			w.proves(w.a, id, mfa.ForFirstEnrolment, id.UserID)
			e, err := w.a.BeginTOTP(w.Context(), id, mfa.TransportPQ)
			checkRecord(w.T, err)
			code := authenticatorCode(w.T, e.URI, w.now.Add(-24*time.Hour))
			if _, err := w.a.FinishTOTP(w.Context(), id, e.ID, e.Ticket, code, mfa.TransportPQ, "ua", "ip"); !errors.Is(err, mfa.ErrBadCode) {
				w.Fatalf("an enrolment on a stale code answered %v", err)
			}
		},
		"RefusedLinkWriteBetween": func(w *flaggedWorld) { w.refusesAutoLink("sso2") },
	}
	second := map[string]func(w *flaggedWorld) TrustObservation{
		"BootThenBoot":      func(w *flaggedWorld) TrustObservation { return w.rotate("sso", "rotated-again", w.a) },
		"BootThenDiscovery": func(w *flaggedWorld) TrustObservation { return w.discover("sso", "https://keys.example/moved", w.a) },
	}
	for _, b := range slices.Sorted(maps.Keys(between)) {
		for _, v := range slices.Sorted(maps.Keys(second)) {
			t.Run("W259/RepeatedVoids/"+b+"/"+v, func(t *testing.T) {
				w, _, link := flaggedMember(t, pods)
				lo := linkID(link.ext)
				w.voided(w.rotate("sso", "rotated", w.b))
				w.refusesEnrolment(challengeFixturePassword, "after the first void")
				w.commits(w.b, challengeFixturePassword)
				w.kept(mfa.ProtectionVoid, lo)
				w.flag("sso")
				w.resetPath(false, "after the first restoration")
				between[b](w)
				w.voided(second[v](w))
				w.refusesEnrolment(challengeFixturePassword, "after the second void")
				w.commits(w.a, challengeFixturePassword)
				w.kept(mfa.ProtectionVoid, lo)
				w.refusesEnrolment(challengeFixturePassword, "after the thief's step-up")
				w.flag("sso")
				w.protected(true, "after the second restoration")
				w.resetPath(false, "after the second restoration")
			})
		}
	}
	t.Run("JudgedAtTheAct", func(t *testing.T) {
		// The removal of the last factor is the first write after the void:
		// it judges the void on the factor the account held when it came.
		w, owner, uri := enrolledFlagged(t, pods)
		owner = w.provenByTOTP(owner, uri)
		w.removes(owner, mfa.KindRecovery)
		w.voided(w.rotate("sso", "rotated", w.b))
		w.removes(owner, mfa.KindTOTP)
		if p := w.stored(); !p.Sticky || p.FlagKept != nil {
			t.Fatalf("the void judged at the removal left sticky %v, obligation %+v", p.Sticky, p.FlagKept)
		}
		w.protected(true, "after the removal")
		w.resetPath(false, "after the removal")
	})
}

// keptOnFullInventory: a loss is judged on the factors the account holds as
// the store has them, by whatever read meets it first.
func keptOnFullInventory(t *testing.T, pods atomicPods) {
	losses := map[string]struct {
		take  func(w *flaggedWorld)
		cause mfa.ProtectionCause
		links []string
	}{
		"Void":     {func(w *flaggedWorld) { w.voided(w.rotate("sso", "rotated", w.b)) }, mfa.ProtectionVoid, []string{linkID(oidc.ExternalUser{Provider: "sso", Subject: "subject-of-sso"})}},
		"GoneLink": {func(w *flaggedWorld) { w.oldBinaryRemoves("sso") }, mfa.ProtectionGoneLink, nil},
	}
	// unowed checks that the loss left an enrolled account sticky, on its
	// own enrolment path once its owner removes its factors.
	unowed := func(w *flaggedWorld, uri string) {
		w.Helper()
		if p := w.stored(); !p.Sticky || p.FlagKept != nil {
			w.Fatalf("an enrolled account's loss left sticky %v, obligation %+v", p.Sticky, p.FlagKept)
		}
		w.ownerRemovesFactors(w.signInHeld(w.a, uri), uri)
		id := w.signIn(w.b, challengeFixturePassword)
		w.proves(w.b, id, mfa.ForFirstEnrolment, id.UserID)
		if err := w.enrolIn(w.b, id); err != nil {
			w.Fatalf("the owner's next enrolment: %v", err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(losses)) {
		loss := losses[name]
		t.Run("JudgedOnFullInventory/"+name+"/Enrolled", func(t *testing.T) {
			w, _, uri := enrolledFlagged(t, pods)
			loss.take(w)
			w.signInHeld(w.b, uri)
			unowed(w, uri)
		})
		t.Run("JudgedOnFullInventory/"+name+"/Unenrolled", func(t *testing.T) {
			w, _, _ := flaggedMember(t, pods)
			loss.take(w)
			w.commits(w.b, challengeFixturePassword)
			w.kept(loss.cause, loss.links...)
			w.refusesEnrolment(challengeFixturePassword, "after the loss")
		})
	}
	// goneFrom is an enrolled member whose link to sso vanished, beside a
	// link to a provider whose record shows trust in effect to a reader the
	// latch did not reach.
	goneFrom := func(t *testing.T) (*flaggedWorld, string) {
		t.Helper()
		w, _, uri := enrolledFlagged(t, pods)
		w.bind("sso2", "https://other.example")
		_, err := w.connect(w.a, w.provenByTOTP(w.signInHeld(w.a, uri), uri), "sso2")
		checkRecord(t, err)
		w.flag("sso2")
		w.oldBinaryRemoves("sso")
		return w, uri
	}
	t.Run("JudgedOnFullInventory/GoneLink/BootstrapAdmission", func(t *testing.T) {
		w, uri := goneFrom(t)
		w.b.bootstrapAdminEmail = w.u.Email
		boot(t, w.b)
		if w.stored().Marked {
			t.Fatal("the bootstrap marked an enrolled administrator")
		}
		w.b.bootstrapAdminEmail = ""
		unowed(w, uri)
	})
	t.Run("JudgedOnFullInventory/GoneLink/MigrateAccount", func(t *testing.T) {
		w, uri := goneFrom(t)
		b := w.b.records.backfill
		var err error
		if b.DB != nil {
			_, err = Backfill{}.MigrateAccount(t.Context(), migrate.Target{Mongo: b.DB}, w.u.ID, time.Now(), false)
		} else {
			b.eager, b.trust, b.writers = true, trustView{}, writerEpoch{}
			_, _, _, err = b.apply(t.Context(), w.b.store, w.u.ID, time.Now(), false)
		}
		checkRecord(t, err)
		unowed(w, uri)
	})
}

// resetPathWrites: what an account on the administrator's reset path may
// write before that reset, and after it.
func resetPathWrites(t *testing.T, pods atomicPods) {
	t.Run("ResetPathLinkWrite/NothingOwed", func(t *testing.T) {
		// No flagged link is left that a proof could answer for.
		w, id, _ := flaggedMember(t, pods)
		w.reuse(w.b, id)
		w.bind("sso2", "https://other.example")
		w.refusesLink("sso2", "on the reset path")
	})
	t.Run("ResetPathLinkWrite/RestrictedRelinkExempt", func(t *testing.T) {
		w, id, link := flaggedMember(t, pods)
		w.reuse(w.b, id)
		if !w.mailedReset() {
			t.Fatal("the mailed password carries no mail")
		}
		res, err := w.b.Login(t.Context(), w.u.Email, replacementPassword, "ua", "ip")
		checkRecord(t, err)
		if !res.Restricted {
			t.Fatal("a mailed password opened a full session on a protected account")
		}
		session, err := w.b.signer.Verify(res.AccessToken)
		checkRecord(t, err)
		linkFixture(t, w.b, session, link.ext)
		w.resetPath(true, "after the relink")
	})
	// markedAfterVoid is an account an administrator reset, whose surviving
	// flagged link a void then took.
	markedAfterVoid := func(t *testing.T) *flaggedWorld {
		t.Helper()
		w, _, _ := flaggedMember(t, pods)
		w.adminReset()
		w.voided(w.rotate("sso", "rotated", w.b))
		w.commits(w.b, replacementPassword)
		if p := w.stored(); !p.Marked || p.FlagKept == nil {
			t.Fatalf("after the void: marked %v, obligation %+v", p.Marked, p.FlagKept)
		}
		w.resetPath(false, "on a marked account")
		return w
	}
	t.Run("ResetPathLinkWrite/MarkedAfterVoid", func(t *testing.T) {
		w := markedAfterVoid(t)
		w.bind("sso2", "https://other.example")
		_, err := w.connect(w.a, w.signIn(w.a, replacementPassword), "sso2")
		if !errors.Is(err, ErrLinkRequiresConsent) {
			t.Fatalf("a link before the marked account's enrolment answered %v", err)
		}
		w.unlinked("sso2", "on a marked account")
	})
	t.Run("ResetPath/MarkedEnrols", func(t *testing.T) {
		w := markedAfterVoid(t)
		if err := w.enrol(w.a, replacementPassword); err != nil {
			t.Fatalf("the enrolment on the designated password: %v", err)
		}
		if p := w.stored(); p.FlagKept != nil || p.Marked {
			t.Fatalf("the first enrolment left marked %v, obligation %+v", p.Marked, p.FlagKept)
		}
	})
}

// The undo of a link flow takes a protection unless the row it puts back
// gives the same one.
func TestUndoReturnsProtection(t *testing.T) {
	row := func(provider string, anchors ...string) identity.OIDCLink {
		return identity.OIDCLink{Provider: "sso", ProviderUserID: "s", Provenance: &identity.LinkProvenance{Credential: mfa.Credential{ProviderAnchor: provider, Anchors: anchors}}}
	}
	clean, mail, moved := row("org:x", "org:x"), row("org:x", "org:x", mfa.Mail), row("org:y", "org:y")
	deployment, unbound := row(""), identity.OIDCLink{Provider: "sso", ProviderUserID: "s"}
	for name, tc := range map[string]struct {
		prior   *identity.OIDCLink
		written identity.OIDCLink
		want    bool
	}{
		"SameProvider":    {&clean, clean, true},
		"Deployment":      {&deployment, deployment, true},
		"NoPriorRow":      {nil, clean, false},
		"PriorCarryMail":  {&mail, clean, false},
		"PriorOtherOwner": {&moved, clean, false},
		"PriorUnbound":    {&unbound, clean, false},
		"WrittenUnbound":  {&clean, unbound, false},
	} {
		if got := returnsProtection(tc.prior, tc.written); got != tc.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}
