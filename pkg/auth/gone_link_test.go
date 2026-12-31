package auth

import (
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestGoneLinkSources: a link a binary from before slice 1 removed was a
// source of protection when its provider was on at any time since the link
// was written and since the account's protection last ended (ADR-191 §2).
func TestGoneLinkSources(t *testing.T)      { goneLinkSources(t, memoryActPods) }
func TestMongoGoneLinkSources(t *testing.T) { goneLinkSources(t, mongoActPods) }

// gone checks a vanished link that protected the member: the protection is
// kept, the first enrolment waits for an administrator, and the mailbox's
// reset records mail.
func (w *flaggedWorld) gone(after string) {
	w.Helper()
	w.protected(true, after)
	w.kept(mfa.ProtectionGoneLink)
	if n := w.reported("mfa.protection_kept"); n != 1 {
		w.Fatalf("%s: %d mfa.protection_kept rows, want one", after, n)
	}
	w.keepsMail(after)
}

// noSource checks a vanished link that protected nothing: no protection,
// and the owner enrols on its password.
func (w *flaggedWorld) noSource(after string) {
	w.Helper()
	w.protected(false, after)
	if p := w.stored(); p.Sticky || p.FlagKept != nil {
		w.Fatalf("%s: sticky %v, obligation %+v", after, p.Sticky, p.FlagKept)
	}
	if n := w.reported("mfa.protection_kept"); n != 0 {
		w.Fatalf("%s: %d mfa.protection_kept rows, want none", after, n)
	}
	if err := w.enrol(w.b, challengeFixturePassword); err != nil {
		w.Fatalf("%s: the owner's enrolment on its password: %v", after, err)
	}
}

// ends removes the second factors of the member enrolled in the session id
// on its own step-ups, the last act its protection had, and answers the end's
// cursor.
func (w *flaggedWorld) ends(id Identity, uri string) int64 {
	w.Helper()
	before := w.reported("mfa.protection_ended")
	w.ownerRemovesFactors(id, uri)
	w.protected(false, "once the owner's step-ups ended the protection")
	p := w.stored()
	if p.ProtectionEndedSeq == 0 || w.reported("mfa.protection_ended") != before+1 {
		w.Fatalf("the end left cursor %d and %d rows", p.ProtectionEndedSeq, w.reported("mfa.protection_ended"))
	}
	return p.ProtectionEndedSeq
}

// changes are slug's trust changes after the cursor from.
func (w *flaggedWorld) changes(slug string, from int64) []mfa.TrustChange {
	w.Helper()
	log, err := w.a.records.store.TrustChanges(w.Context(), []mfa.ProviderKey{w.key(slug)}, from)
	checkRecord(w.T, err)
	return log
}

func goneLinkSources(t *testing.T, pods atomicPods) {
	t.Run("W236/Slice6", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.flag("sso")
		w.off("sso")
		w.link("sso")
		w.oldBinarySignsOutEverywhere("sso")
		w.protected(false, "after an older binary's sign-out everywhere")
		if w.mailedReset() {
			t.Fatal("the mailbox's reset of an unprotected account recorded mail")
		}
	})
	t.Run("W256/Slice6/RepointedToGoogle", func(t *testing.T) {
		for _, test := range []struct {
			name string
			read func(w *flaggedWorld)
		}{
			{"ReadAfter", func(*flaggedWorld) {}},
			{"ReadBetween", func(w *flaggedWorld) { w.protected(true, "after the removal") }},
		} {
			t.Run(test.name, func(t *testing.T) {
				w, _, _ := flaggedMember(t, pods)
				w.oldBinaryRemoves("sso")
				test.read(w)
				w.move("sso", googleIssuer, observeClient)
				w.voided(w.boot("sso", w.a))
				w.gone("after the provider moved to Google's issuer")
			})
		}
	})
	t.Run("W256/Slice6/RecordLost", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		p := w.orgProvider("p", observeIssuer)
		w.link(p)
		w.flag(p)
		w.oldBinaryRemoves(p)
		w.deletesProvider(p)
		w.losesRecord(p)
		w.gone("after the provider went and its record was lost")
	})
	t.Run("W256/Slice6/RecordInsertedAgain", func(t *testing.T) {
		// The next boot inserts the lost record off: the log alone tells that
		// the provider stood, before the link's birth or after it.
		for name, steps := range map[string][]func(w *flaggedWorld){
			"LinkFirst": {func(w *flaggedWorld) { w.link("sso") }, func(w *flaggedWorld) { w.flag("sso") }},
			"FlagFirst": {func(w *flaggedWorld) { w.flag("sso") }, func(w *flaggedWorld) { w.link("sso") }},
		} {
			t.Run(name, func(t *testing.T) {
				w := newFlaggedWorld(t, pods)
				w.arm()
				for _, step := range steps {
					step(w)
				}
				w.oldBinaryRemoves("sso")
				w.losesRecord("sso")
				w.boot("sso", w.b)
				if rec := w.record("sso"); !rec.Exists() || rec.OnHistory() {
					t.Fatalf("premise: the boot left the record %+v, want one off with no history", rec)
				}
				w.gone("after a boot inserted the lost record again")
			})
		}
	})
	t.Run("W256/Slice6/BesideAVoid", func(t *testing.T) {
		// The act that meets the vanished link first also absorbs a void of
		// the member's other provider: the reset it owes for the link stands,
		// whatever returns.
		for name, steps := range map[string][]func(w *flaggedWorld){
			"TookTheOtherLink": {
				func(w *flaggedWorld) { w.link("sso2") },
				func(w *flaggedWorld) { w.voided(w.rotate("sso2", "rotated", w.b)) },
			},
			"BeforeTheOtherLink": {
				func(w *flaggedWorld) { w.voided(w.rotate("sso2", "rotated", w.b)) },
				func(w *flaggedWorld) { w.link("sso2") },
			},
		} {
			t.Run(name, func(t *testing.T) {
				w, _, _ := flaggedMember(t, pods)
				w.bind("sso2", "https://sso2.example")
				w.flag("sso2")
				for _, step := range steps {
					step(w)
				}
				w.oldBinaryRemoves("sso")
				if _, act := w.folds(w.b); !act.ResetPath() {
					t.Fatalf("the act that met both reads the obligation %+v", act.FlagKept)
				}
				w.gone("after the act that met both")
				w.absorbed("sso2", 1, 1)
				w.flag("sso2")
				w.resetPath(true, "once the other provider protects again")
			})
		}
	})
	t.Run("W269/Slice6", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		z := w.orgProvider("z", observeIssuer)
		w.link(z)
		w.oldBinaryRemoves(z)
		w.deletesProvider(z)
		if rec := w.record(z); !rec.Exists() || rec.OnHistory() {
			t.Fatalf("premise: record %+v, want one that was never on", rec)
		}
		w.noSource("after a provider never flagged was deleted")
	})
	t.Run("W261/Slice6", func(t *testing.T) {
		w, id, uri := enrolledFlagged(t, pods)
		w.off("sso")
		ended := w.ends(id, uri)
		w.oldBinarySignsOutEverywhere("sso")
		w.noSource("after an older binary's sign-out everywhere")
		if got := w.stored().ProtectionEndedSeq; got != ended {
			t.Fatalf("the vanished link moved the end's cursor from %d to %d", ended, got)
		}
	})
	// The store's clock is the serving node's: a failover or a time step may
	// set it back between two writes the shared sequence orders.
	for _, clock := range []struct {
		name string
		step time.Duration
	}{{"StoreClockStepsBack", -5 * time.Minute}, {"StoreClockMonotone", 5 * time.Minute}} {
		// stepped is a member whose protection ended after beforeEnd, with
		// the store's date of that end; step moves the store's clock.
		type ended struct {
			seq int64
			at  time.Time
		}
		stepped := func(t *testing.T, beforeEnd func(w *flaggedWorld, step func())) (*flaggedWorld, ended, func()) {
			t.Helper()
			w, id, uri := enrolledFlagged(t, pods)
			var skew time.Duration
			now := func() time.Time { return time.Now().Add(skew) }
			w.storeClock(now)
			step := func() { skew += clock.step }
			beforeEnd(w, step)
			seq := w.ends(id, uri)
			return w, ended{seq, now().UTC()}, step
		}
		t.Run("W261/Slice6/"+clock.name+"/OnOffAfterEnd", func(t *testing.T) {
			w, end, step := stepped(t, func(w *flaggedWorld, _ func()) { w.off("sso") })
			step()
			w.flag("sso")
			w.off("sso")
			after := w.changes("sso", end.seq)
			if len(after) != 2 || after[1].At.Before(end.at) != (clock.step < 0) {
				t.Fatalf("premise: changes %+v after an end at %v, cursor %d", after, end.at, end.seq)
			}
			w.oldBinaryRemoves("sso")
			w.protected(true, "after the provider stood since the end")
			w.kept(mfa.ProtectionGoneLink)
			if n, seq := w.reported("mfa.protection_kept"), w.stored().ProtectionEndedSeq; n != 1 || seq != end.seq {
				t.Fatalf("%d mfa.protection_kept rows and cursor %d, want one and %d", n, seq, end.seq)
			}
		})
		t.Run("W261/Slice6/"+clock.name+"/OffBeforeEnd", func(t *testing.T) {
			w, end, _ := stepped(t, func(w *flaggedWorld, step func()) {
				w.off("sso")
				step()
			})
			all := w.changes("sso", 0)
			if off := all[len(all)-1]; off.After.Standing || off.Sequence > end.seq || off.At.After(end.at) != (clock.step < 0) {
				t.Fatalf("premise: the provider went off at %v (sequence %d), the end at %v (cursor %d)", off.At, off.Sequence, end.at, end.seq)
			}
			w.oldBinaryRemoves("sso")
			w.noSource("after a provider off since before the end")
			if got := w.stored().ProtectionEndedSeq; got != end.seq {
				t.Fatalf("the vanished link moved the end's cursor from %d to %d", end.seq, got)
			}
		})
	}
}

// TestProtectionEnded: an end takes the cursor of the last trust change it
// saw, which never brings the protection back.
func TestOlderBinaryRewritesALink(t *testing.T)      { olderBinaryRewritesALink(t, memoryActPods) }
func TestMongoOlderBinaryRewritesALink(t *testing.T) { olderBinaryRewritesALink(t, mongoActPods) }

// olderBinaryRewritesALink: a binary older than the step-up step writes a link
// again after the step's claim. This one reads the row as carrying mail, and
// the manifest's entry stays as it was: what the link protected before is not
// forgotten, and an undo is judged on the row it puts back.
func olderBinaryRewritesALink(t *testing.T, pods atomicPods) {
	rewrite := func(w *flaggedWorld) {
		w.Helper()
		ext := w.external("sso")
		row, err := w.b.store.GetOIDCLink(w.Context(), ext.Provider, ext.Subject)
		checkRecord(w.T, err)
		row.Provenance = row.Provenance.Clone()
		row.Provenance.Stamp.Steps = []string{identity.RecordsStep}
		row.Provenance.Stamp.At = w.now.UTC().Truncate(time.Millisecond)
		checkRecord(w.T, w.b.store.UpsertOIDCLink(w.Context(), row))
		w.folds(w.b)
	}
	t.Run("ProtectedThenGone", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.link("sso")
		w.flag("sso")
		w.protected(true, "a flagged link")
		rewrite(w)
		w.oldBinaryRemoves("sso")
		w.folds(w.a)
		w.gone("a link that protected, rewritten, then gone")
	})
	t.Run("UndoPutsItBack", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.link("sso")
		rewrite(w)
		w.flag("sso")
		w.protected(false, "a row that carries mail")
		_, err := w.a.sessions.RecordAccountRevocation(t.Context(), w.u.ID, w.now.UTC(), true)
		checkRecord(t, err)
		*w.now = w.now.Add(time.Minute)
		_, again := w.link("sso")
		w.protected(true, "connected again, without mail")
		checkRecord(t, w.b.UndoLinkWrite(t.Context(), again))
		for _, read := range []func(){func() {}, func() { w.folds(w.a) }, func() { w.folds(w.b) }} {
			read()
			ext := w.external("sso")
			row, err := w.b.store.GetOIDCLink(t.Context(), ext.Provider, ext.Subject)
			checkRecord(t, err)
			if !reflect.DeepEqual(row.Provenance.Credential, again.prior.Provenance.Credential) {
				t.Fatalf("the undo left the row %+v, want the one before the flow %+v", row.Provenance.Credential, again.prior.Provenance.Credential)
			}
			if e := w.entry("sso"); !reflect.DeepEqual(e, *again.priorEntry) {
				t.Fatalf("the undo left the entry %+v, want the one before the flow %+v", e, *again.priorEntry)
			}
		}
		// The link that protected is gone, on no proof.
		w.protected(true, "undone")
		w.kept(mfa.ProtectionUndo)
		w.refusesEnrolment(challengeFixturePassword, "undone")
	})
}

func TestProtectionEnded(t *testing.T)      { protectionEnded(t, memoryActPods) }
func TestMongoProtectionEnded(t *testing.T) { protectionEnded(t, mongoActPods) }

func protectionEnded(t *testing.T, pods atomicPods) {
	t.Run("GoneLinkDoesNotResurrect", func(t *testing.T) {
		w, id, uri := enrolledFlagged(t, pods)
		id = w.provenByTOTP(id, uri)
		w.removes(id, mfa.KindRecovery)
		off := w.off("sso")
		w.removes(id, mfa.KindTOTP)
		if p := w.stored(); p.Sticky || p.ProtectionEndedSeq != off.ChangeSeq {
			t.Fatalf("premise: the end left sticky %v and cursor %d, want the flag-off's %d", p.Sticky, p.ProtectionEndedSeq, off.ChangeSeq)
		}
		w.oldBinaryRemoves("sso")
		w.noSource("after a provider went off right before the end")
	})
}

// TestGoneLinkBoundary: the changes a vanished link is judged on are those
// after the later of its birth and the account's last end, on the shared
// sequence and never on a clock.
func TestGoneLinkBoundary(t *testing.T)      { goneLinkBoundary(t, memoryActPods) }
func TestMongoGoneLinkBoundary(t *testing.T) { goneLinkBoundary(t, mongoActPods) }

func goneLinkBoundary(t *testing.T, pods atomicPods) {
	t.Run("EndCursorIsMax/BirthLater", func(t *testing.T) {
		w, id, uri := enrolledFlagged(t, pods)
		w.off("sso")
		ended := w.ends(id, uri)
		w.bind("sso2", "https://other.example")
		w.flag("sso2")
		w.off("sso2")
		w.link("sso2")
		if from := w.entry("sso2").TrustFrom; from <= ended || len(w.changes("sso2", ended)) != 2 {
			t.Fatalf("premise: a link born at %d, the end at %d", from, ended)
		}
		w.oldBinaryRemoves("sso2")
		w.noSource("after a link born past the provider's last flag vanished")
	})
	t.Run("EndCursorIsMax/EndLater", func(t *testing.T) {
		w, id, uri := enrolledFlagged(t, pods)
		w.off("sso")
		ended := w.ends(id, uri)
		if from := w.entry("sso").TrustFrom; from >= ended || len(w.changes("sso", from)) != 2 {
			t.Fatalf("premise: a link born at %d, the end at %d", from, ended)
		}
		w.oldBinaryRemoves("sso")
		w.noSource("after a link whose provider went off before the end vanished")
	})
	t.Run("PodAheadVoidAfterBirth", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.storeClock(func() time.Time { return w.now.Add(-time.Hour) })
		w.arm()
		w.link("sso")
		w.flag("sso")
		w.voided(w.rotate("sso", "rotated", w.b))
		entry, log := w.entry("sso"), w.changes("sso", 0)
		if last := log[len(log)-1]; !last.At.Before(entry.WrittenAt) || last.Sequence <= entry.TrustFrom {
			t.Fatalf("premise: the last change at %v (%d), the link at %v (%d)", last.At, last.Sequence, entry.WrittenAt, entry.TrustFrom)
		}
		w.oldBinaryRemoves("sso")
		w.gone("after a link flagged once it was written vanished")
	})
	t.Run("DatabaseAheadOffBeforeBirth", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.storeClock(func() time.Time { return w.now.Add(time.Hour) })
		w.arm()
		w.flag("sso")
		w.off("sso")
		w.link("sso")
		entry, log := w.entry("sso"), w.changes("sso", 0)
		if last := log[len(log)-1]; !last.At.After(entry.WrittenAt) || last.Sequence > entry.TrustFrom {
			t.Fatalf("premise: the last change at %v (%d), the link at %v (%d)", last.At, last.Sequence, entry.WrittenAt, entry.TrustFrom)
		}
		w.oldBinaryRemoves("sso")
		w.noSource("after a link written once its provider was off vanished")
	})
	// A link written before cursors reads every change of its provider.
	legacy := func(w *flaggedWorld) {
		w.Helper()
		u, err := w.a.store.GetUser(w.Context(), w.u.ID)
		checkRecord(w.T, err)
		p := u.Provenance.Clone()
		entry := w.entry("sso")
		entry.TrustFrom = 0
		p.RestoreLink(entry)
		_, err = w.a.store.PatchUser(w.Context(), w.u.ID, identity.UserPatch{Provenance: p})
		checkRecord(w.T, err)
	}
	t.Run("LegacyFromZero/EverOn", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.flag("sso")
		w.off("sso")
		w.link("sso")
		legacy(w)
		w.oldBinaryRemoves("sso")
		w.gone("after a link with no birth cursor vanished, its provider once on")
	})
	t.Run("LegacyFromZero/NeverOn", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.link("sso")
		legacy(w)
		w.oldBinaryRemoves("sso")
		w.noSource("after a link with no birth cursor vanished, its provider never on")
	})
	// The end of a protection races the flag of the provider the account is
	// linked to: whichever commits first, the link protects from then, and a
	// written end lies below the flag it did not see.
	race := func(t *testing.T, run func(w *flaggedWorld, end, flag func())) {
		t.Helper()
		w, id, uri := enrolledFlagged(t, pods)
		id = w.provenByTOTP(id, uri)
		w.removes(id, mfa.KindRecovery)
		w.off("sso")
		run(w, func() { w.removes(id, mfa.KindTOTP) }, func() { w.flag("sso") })
		on := w.record("sso")
		if ended := w.stored().ProtectionEndedSeq; ended >= on.ChangeSeq {
			t.Fatalf("the end's cursor is %d, the flag's change %d", ended, on.ChangeSeq)
		}
		w.protected(true, "once the provider is flagged")
		w.off("sso")
		w.oldBinaryRemoves("sso")
		w.gone("after the link of a provider flagged beside the end vanished")
	}
	t.Run("Races/EndVsFlagOn/EndFirst", func(t *testing.T) {
		race(t, func(_ *flaggedWorld, end, flag func()) { end(); flag() })
	})
	t.Run("Races/EndVsFlagOn/FlagFirst", func(t *testing.T) {
		race(t, func(w *flaggedWorld, end, flag func()) {
			flag()
			end()
			if seq := w.stored().ProtectionEndedSeq; seq != 0 {
				w.Fatalf("a removal beside a flagged link ended the protection at %d", seq)
			}
		})
	})
	t.Run("Races/EndVsFlagOn/Together", func(t *testing.T) {
		race(t, func(_ *flaggedWorld, end, flag func()) {
			var wg sync.WaitGroup
			wg.Go(end)
			wg.Go(flag)
			wg.Wait()
		})
	})
}

// TestLinkBirth: only the write of a link dates its birth.
func TestLinkBirth(t *testing.T)      { linkBirth(t, memoryActPods) }
func TestMongoLinkBirth(t *testing.T) { linkBirth(t, mongoActPods) }

func linkBirth(t *testing.T, pods atomicPods) {
	t.Run("ReanchorKeepsTrustFrom", func(t *testing.T) {
		// Before the step-ups are armed, a session opened by an org's
		// provider links another identity on its opening proof.
		w := newFlaggedWorld(t, pods)
		q := w.orgProvider("q", "https://other.example")
		w.link(q)
		w.flag("sso")
		w.off("sso")
		// A link written in a session an org's provider opened carries that
		// provider's anchor, which its first use beside a factor drops.
		via := verifiedLinkLogin(t, w.a, w.external(q))
		linkFixture(t, w.a, via, w.external("sso"))
		w.arm()
		_, _, uri := enrollForRemoval(t, w.a, w.signIn(w.a, challengeFixturePassword))
		w.flag("sso")
		w.off("sso")
		before := w.entry("sso")
		if before.TrustFrom == 0 || before.TrustFrom >= w.record("sso").ChangeSeq {
			t.Fatalf("premise: a link born at %d, its provider's last change %d", before.TrustFrom, w.record("sso").ChangeSeq)
		}
		anchors := func() mfa.Anchors {
			row, err := w.a.store.GetOIDCLink(t.Context(), "sso", w.external("sso").Subject)
			checkRecord(t, err)
			return row.Provenance.Credential.Anchors
		}
		wide := anchors()
		*w.now = w.now.Add(time.Minute)
		ext := w.external("sso")
		ext.AuthTime = *w.now
		res, err := w.a.LoginWithExternal(t.Context(), ext, "ua", "ip")
		p := mustChallengeOnly(t, res, err, mfa.KindTOTP)
		_, err = w.a.VerifySecondFactor(t.Context(), p.Ticket, mfa.KindTOTP, p.Factors[0].ID, authenticatorCode(t, uri, *w.now), "ua", "ip")
		checkRecord(t, err)
		after := w.entry("sso")
		if narrow := anchors(); narrow.Equal(wide) || !narrow.SubsetOf(wide) {
			t.Fatalf("premise: the link stood on %v, now on %v: it was not re-anchored", wide, narrow)
		}
		if after.TrustFrom != before.TrustFrom || !after.WrittenAt.Equal(before.WrittenAt) {
			t.Fatalf("re-anchoring moved the birth from %d (%v) to %d (%v)", before.TrustFrom, before.WrittenAt, after.TrustFrom, after.WrittenAt)
		}
	})
	t.Run("UndoRestoresTrustFrom", func(t *testing.T) {
		w := newFlaggedWorld(t, pods)
		w.arm()
		w.flag("sso")
		w.off("sso")
		w.link("sso")
		before := w.entry("sso")
		// An end of every session that did not reach the link row: the row
		// signs no one in, and a session of the owner may write it again.
		_, err := w.a.sessions.RecordAccountRevocation(t.Context(), w.u.ID, w.now.UTC(), true)
		checkRecord(t, err)
		w.flag("sso")
		w.off("sso")
		*w.now = w.now.Add(time.Minute)
		_, link := w.link("sso")
		if again := w.entry("sso"); again.TrustFrom <= before.TrustFrom || !again.WrittenAt.After(before.WrittenAt) {
			t.Fatalf("premise: written again, the link was born at %d (%v), first at %d (%v)", again.TrustFrom, again.WrittenAt, before.TrustFrom, before.WrittenAt)
		}
		checkRecord(t, w.b.UndoLinkWrite(t.Context(), link))
		if after := w.entry("sso"); after.TrustFrom != before.TrustFrom || !after.WrittenAt.Equal(before.WrittenAt) {
			t.Fatalf("the undo left a birth at %d (%v), want %d (%v)", after.TrustFrom, after.WrittenAt, before.TrustFrom, before.WrittenAt)
		}
	})
}
