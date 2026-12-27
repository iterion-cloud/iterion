package mfa

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
)

var replayDay0 = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

func replayDay(n int) time.Time { return replayDay0.Add(time.Duration(n) * 24 * time.Hour) }

// replayBinding is p's stored binding, whose digest the hint's evidence
// names.
func replayBinding() idpbind.Binding {
	return idpbind.Binding{Issuer: idpIssuer, ClientID: "client", JWKS: idpJWKSURL, JWKSObserved: true}
}

func replayState(standing bool) TrustState {
	return TrustState{Standing: standing, Binding: replayBinding(), Epoch: idpEpoch, Family: FamilyEntra, RequiredAMR: [][]string{{"fido"}}}
}

// replayWorld is org X requiring aal2 of its members, a seven-day grace,
// and an account whose only way to meet it is link L to p, multi-factor
// while p's flag stands (its hint describes p at every state).
type replayWorld struct {
	x       Scope
	snap    Snapshot
	entries []TrustChange
}

func newReplayWorld(changes ...TrustChange) replayWorld {
	x := ScopeForOrg(idpOrg)
	grace := int64(7 * 24 * 3600)
	w := replayWorld{x: x, snap: Snapshot{Current: map[string]Revision{
		"platform":    {Key: "platform", Scope: PlatformScope(), Policy: PolicySpec{GraceSeconds: &grace}},
		x.PolicyKey(): {Key: x.PolicyKey(), Scope: x, Policy: requireRole("org:member", AAL2)},
	}}}
	for i, c := range changes {
		c.Sequence = int64(i + 1)
		c.Key = idpKey()
		w.entries = append(w.entries, c)
	}
	return w
}

// change is a flag transition of p at day n.
func change(n int, standing bool) TrustChange {
	cause := TrustCauseFlagOff
	if standing {
		cause = TrustCauseFlagOn
	}
	return TrustChange{At: replayDay(n), Before: replayState(!standing), After: replayState(standing), Cause: cause}
}

// facts are the account's facts as a read at at sees them: p's trust after
// every change committed by then, assessed live.
func (w replayWorld) facts(at time.Time, initial bool) Facts {
	standing, seq := initial, int64(0)
	for _, e := range w.entries {
		if !e.At.After(at) {
			standing, seq = e.After.Standing, e.Sequence
		}
	}
	b := replayBinding()
	lt := IdPTrust{Key: idpKey(), Issuer: b.Issuer, Binding: b.Digest(), Epoch: idpEpoch, ChangeSeq: seq,
		Flagged: standing, Assessable: true, Family: FamilyEntra, RequiredAMR: [][]string{{"fido"}}}
	ev := testEvidence()
	ev.Binding = b.Digest()
	pw := Credential{ID: "password", Version: 1, Method: KindPassword, Level: AAL1, Anchors: Anchors{}}
	return Facts{Account: Account{Credentials: []Credential{pw, openingLink("L")}, Providers: Anchors{idpAnchor()},
		IdPTrust: map[string]IdPTrust{"L": lt}, IdPEvidence: map[string]LinkEvidence{"L": {Version: 1, Evidence: ev, FirstSeen: ev.VerifiedAt}}},
		Memberships: []Membership{{w.x, "org:member"}}, StepUpArmed: true}
}

// present replays what a read at at sees and resolves the landing at X:
// whether a requirement binds at aal2 and the account's facts there.
func (w replayWorld) present(t *testing.T, line *Timeline, at, armedAt time.Time, initial bool) (bool, Facts) {
	t.Helper()
	snap := w.snap
	snap.Trust = nil
	for _, e := range w.entries {
		if e.Sequence > line.Through && !e.At.After(at) {
			snap.Trust = append(snap.Trust, e.clone())
		}
	}
	f := w.facts(at, initial)
	snap.Replay(line, f, at, armedAt)
	p, _ := snap.ResolveFor(line, f, w.x, "", at, armedAt)
	return slices.Contains(p.Binding, Requirement{Scope: w.x, Minimum: AAL2}), f
}

func TestTrustReplay(t *testing.T) {
	t.Run("W247/Slice6/Replay", func(t *testing.T) {
		// Lost on days 1, 8, 23 and 38, regained on 7, 22 and 37, used
		// on days 1 to 7, 15 to 22, 30 to 37 and 45 to 51: the used days
		// with the flag off are restricted from the deadline on day 8.
		w := newReplayWorld(change(1, false), change(7, true), change(8, false), change(22, true), change(23, false), change(37, true), change(38, false))
		var line Timeline
		var restricted []int
		var due time.Time
		for _, span := range [][2]int{{1, 7}, {15, 22}, {30, 37}, {45, 51}} {
			for n := span[0]; n <= span[1]; n++ {
				binds, f := w.present(t, &line, replayDay(n).Add(12*time.Hour), replayDay0, true)
				if binds && !f.Account.IdPTrust["L"].Flagged {
					restricted = append(restricted, n)
				}
				if n == 15 {
					due = line.deadline(w.x.PolicyKey()).Due
				}
			}
		}
		var want []int
		for _, span := range [][2]int{{15, 21}, {30, 36}, {45, 51}} {
			for n := span[0]; n <= span[1]; n++ {
				want = append(want, n)
			}
		}
		// The deadline runs from the first armed evaluation (day 1, noon),
		// the loss dated at its own day (I-T6).
		if !slices.Equal(restricted, want) || !due.Truncate(24*time.Hour).Equal(replayDay(8)) {
			t.Fatalf("restricted on %v with the deadline %v on day 15, want %v and day 8 (ADR-191 W247; the reversal mutant reads none and day 22)", restricted, due, want)
		}
	})
	t.Run("Aliasing/CallerFactsUnchanged", func(t *testing.T) {
		// A pending flag-on then a void, two links of p, one born between
		// them: after Replay the caller's facts are what they were.
		for _, name := range []string{"InitialBefore", "PerEntryAfter"} {
			t.Run(name, func(t *testing.T) {
				w := newReplayWorld(change(1, true), change(3, false))
				mk := func() Facts {
					f := w.facts(replayDay(5), false)
					l2 := openingLink("L2")
					f.Account.Credentials = append(f.Account.Credentials, l2)
					lt := f.Account.IdPTrust["L"]
					lt.From = 1
					f.Account.IdPTrust = map[string]IdPTrust{"L": f.Account.IdPTrust["L"], "L2": lt}
					return f
				}
				f := mk()
				snap := w.snap
				snap.Trust = w.entries
				if name == "PerEntryAfter" {
					snap.Trust = w.entries[1:]
				}
				var line Timeline
				snap.Replay(&line, f, replayDay(5), replayDay0)
				if !reflect.DeepEqual(f, mk()) {
					t.Fatalf("Replay wrote through the caller's facts: %+v", f.Account.IdPTrust)
				}
			})
		}
	})
	t.Run("PolicyAndTrust", func(t *testing.T) {
		// A void at s, a platform revision at s+1 raising nothing but
		// replayed in the same walk, the flag restored at s+2: one cursor
		// orders both, and each is judged on the trust at its own
		// sequence.
		for _, tc := range []struct {
			name string
			// revision is the revision's sequence among the entries'.
			revision int64
		}{{"PolicyFirst", 1}, {"TrustFirst", 2}} {
			t.Run(tc.name, func(t *testing.T) {
				w := newReplayWorld(change(1, false), change(3, true))
				for i := range w.entries {
					if w.entries[i].Sequence >= tc.revision {
						w.entries[i].Sequence++
					}
				}
				x := w.x
				raised := requireRole("org:member", AAL2)
				raised.Roles["org:owner"] = RoleRule{Required: ptr(true), Minimum: AAL2}
				snap := w.snap
				snap.Trust = w.entries
				snap.Changes = []Revision{{Key: x.PolicyKey(), Scope: x, Revision: 2, Sequence: tc.revision, At: replayDay(2),
					Before: requireRole("org:member", AAL2), Policy: raised}}
				snap.Current[x.PolicyKey()] = snap.Changes[0]
				var line Timeline
				f := w.facts(replayDay(4), false)
				snap.Replay(&line, f, replayDay(4), replayDay0)
				if line.Through != 3 {
					t.Fatalf("the cursor stops at %d, want the last of three sequences", line.Through)
				}
				d := line.deadline(x.PolicyKey())
				if !d.Since.IsZero() && !d.Since.Equal(replayDay(1)) {
					t.Fatalf("the loss is dated %v, want the void's day 1", d.Since)
				}
			})
		}
		t.Run("TrustFirst/RestoredLater", func(t *testing.T) {
			// The void at s, a platform revision breaking the evidence's
			// interim class at s+1, the flag restored at s+2: the revision
			// is judged on the trust state at its sequence, the flag off,
			// so the break takes nothing and dates no immediate deadline;
			// judged on the caller's restored facts it would take aal2 at
			// once (Due at the break).
			w := newReplayWorld(change(1, false), change(3, true))
			w.entries[1].Sequence = 3
			snap := w.snap
			snap.Trust = w.entries
			before := snap.Current["platform"].Policy
			after := before
			after.Broken = []Class{ClassInterim}
			snap.Changes = []Revision{{Key: "platform", Scope: PlatformScope(), Revision: 2, Sequence: 2, At: replayDay(2), Before: before, Policy: after}}
			snap.Current["platform"] = snap.Changes[0]
			var line Timeline
			snap.Replay(&line, w.facts(replayDay(4), false), replayDay(4), replayDay0)
			d := line.deadline(w.x.PolicyKey())
			if !d.Due.IsZero() || !d.Since.Equal(replayDay(1)) {
				t.Fatalf("the break dated %+v, want the void's day 1 and no deadline yet", d)
			}
		})
	})
	t.Run("QuietRestorationClears", func(t *testing.T) {
		w := newReplayWorld(change(1, false), change(3, true))
		var line Timeline
		w.present(t, &line, replayDay(1).Add(time.Hour), replayDay0, true)
		if d := line.deadline(w.x.PolicyKey()); d.Due.IsZero() {
			t.Fatal("fixture: the loss owes no deadline")
		}
		w.present(t, &line, replayDay(5), replayDay0, true)
		if d := line.deadline(w.x.PolicyKey()); !d.Due.IsZero() {
			t.Fatalf("a restoration replayed later leaves the deadline %v", d.Due)
		}
	})
	t.Run("BeforeArming", func(t *testing.T) {
		w := newReplayWorld(change(1, false))
		var line Timeline
		snap := w.snap
		snap.Trust = w.entries
		snap.Replay(&line, w.facts(replayDay(2), true), replayDay(2), time.Time{})
		if line.Through != 1 || len(line.Levels) != 0 {
			t.Fatalf("an unarmed replay dated a loss or kept its cursor: %+v", line)
		}
	})
	t.Run("OffRecordEntriesChangeNothing", func(t *testing.T) {
		rebind := TrustChange{At: replayDay(1), Before: TrustState{Binding: replayBinding()}, After: TrustState{Binding: replayBinding(), Epoch: idpEpoch}, Cause: TrustCauseRebind}
		w := newReplayWorld(rebind)
		var line Timeline
		snap := w.snap
		snap.Trust = w.entries
		snap.Replay(&line, w.facts(replayDay(2), false), replayDay(2), replayDay0)
		if d := line.deadline(w.x.PolicyKey()); !d.Since.IsZero() || !d.Due.IsZero() {
			t.Fatalf("an off-to-off rebind dated %+v", d)
		}
	})
	t.Run("LinkBornAfterTheChange", func(t *testing.T) {
		// A flag-on then a void, both before the link's birth: neither
		// applies to it, so no loss is dated (applied, the void would date
		// one before the link existed).
		w := newReplayWorld(change(1, true), change(2, false))
		f := w.facts(replayDay(3), false)
		lt := f.Account.IdPTrust["L"]
		lt.From = 2
		f.Account.IdPTrust = map[string]IdPTrust{"L": lt}
		var line Timeline
		snap := w.snap
		snap.Trust = w.entries
		snap.Replay(&line, f, replayDay(3), replayDay0)
		if d := line.deadline(w.x.PolicyKey()); !d.Since.IsZero() {
			t.Fatalf("a change older than the link's birth dated a loss at %v", d.Since)
		}
		if line.Through != 2 {
			t.Fatalf("the cursor stops at %d, want 2", line.Through)
		}
	})
	t.Run("W245/Slice6/Replay/MemberHalf", func(t *testing.T) {
		// The member half of W245 (aal2; the owner half needs the
		// promotion's membership change and runs end to end from commit
		// 10): voided on day 0, restored on day 1, voided on day 3,
		// restored on day 8, presented on days 0 to 3 and 6 to 9. The
		// day-3 loss takes back the day-0 date: days 3 and 6 in grace,
		// day 7 restricted, days 8 and 9 restored.
		w := newReplayWorld(change(0, false), change(1, true), change(3, false), change(8, true))
		var line Timeline
		var restricted []int
		for _, n := range []int{0, 1, 2, 3, 6, 7, 8, 9} {
			binds, f := w.present(t, &line, replayDay(n).Add(12*time.Hour), replayDay0.Add(-time.Hour), true)
			if binds && !f.Account.IdPTrust["L"].Flagged {
				restricted = append(restricted, n)
			}
		}
		if !slices.Equal(restricted, []int{7}) {
			t.Fatalf("restricted on %v, want day 7 alone (ADR-191 W245, the member's date taken back from day 0)", restricted)
		}
	})
	t.Run("ReopenWithdrawnDated", func(t *testing.T) {
		reopen := ProviderReopen{Key: idpKey(), Issuer: idpIssuer, Epoch: idpEpoch, Classes: []Class{ClassLegacy}}
		before := PolicySpec{ProviderClasses: []ProviderReopen{reopen}}
		w := newReplayWorld()
		snap := w.snap
		snap.Changes = []Revision{{Key: "platform", Scope: PlatformScope(), Revision: 2, Sequence: 1, At: replayDay(1), Before: before, Policy: PolicySpec{GraceSeconds: before.GraceSeconds}}}
		snap.Current["platform"] = Revision{Key: "platform", Scope: PlatformScope(), Revision: 2, Sequence: 1, At: replayDay(1), Policy: w.snap.Current["platform"].Policy}
		f := w.facts(replayDay(2), true)
		ev := f.Account.IdPEvidence["L"]
		ev.Evidence.KeyClasses = []Class{ClassLegacy}
		f.Account.IdPEvidence = map[string]LinkEvidence{"L": ev}
		var line Timeline
		snap.Replay(&line, f, replayDay(2), replayDay0)
		if d := line.deadline(w.x.PolicyKey()); !d.Since.Equal(replayDay(1)) {
			t.Fatalf("a reopen withdrawn dated its loss at %v, want day 1", d.Since)
		}
	})
}

// TestOverlayTrust: a replayed state is built from scratch, flagged only
// where the current read's terms held, sharing no required_amr.
func TestOverlayTrust(t *testing.T) {
	lt := IdPTrust{Key: idpKey(), ChangeSeq: 7, From: 2, OnHistory: true, Assessable: true, Flagged: false, Epoch: 1}
	st := replayState(true)
	got := overlayTrust(lt, st)
	b := replayBinding()
	if !got.Flagged || got.Issuer != b.Issuer || got.Binding != b.Digest() || got.Epoch != idpEpoch || got.Family != FamilyEntra ||
		got.ChangeSeq != 7 || got.From != 2 || !got.OnHistory || got.Key != idpKey() {
		t.Fatalf("overlay %+v", got)
	}
	got.RequiredAMR[0][0] = "x"
	if st.RequiredAMR[0][0] != "fido" {
		t.Fatal("the overlay shares the state's required_amr")
	}
	lt.Assessable = false
	if overlayTrust(lt, st).Flagged {
		t.Fatal("a standing state is flagged where the current read's terms did not hold")
	}
	if overlayTrust(IdPTrust{Key: idpKey(), Assessable: true}, replayState(false)).Flagged {
		t.Fatal("a state that does not stand is flagged")
	}
}

// TestTrustReplayBirthAndArming holds two guards of the walk: a link born
// between two changes starts from the state before the first change after
// its birth (I-T5), and a change before a non-zero arming date dates no
// loss.
func TestTrustReplayBirthAndArming(t *testing.T) {
	t.Run("LinkBornBetweenChanges", func(t *testing.T) {
		// A flag-on before the link's birth, a void after it: the walk
		// starts the link at the void's before state (standing), so the
		// void dates its loss; starting it at the flag-on's before state
		// (not standing) would date none.
		w := newReplayWorld(change(1, true), change(2, false))
		f := w.facts(replayDay(3), false)
		lt := f.Account.IdPTrust["L"]
		lt.From = 1
		f.Account.IdPTrust = map[string]IdPTrust{"L": lt}
		var line Timeline
		snap := w.snap
		snap.Trust = w.entries
		snap.Replay(&line, f, replayDay(3), replayDay0)
		if d := line.deadline(w.x.PolicyKey()); !d.Since.Equal(replayDay(2)) {
			t.Fatalf("the void after the link's birth dated %v, want day 2", d.Since)
		}
	})
	t.Run("ChangeBeforeArming", func(t *testing.T) {
		w := newReplayWorld(change(1, false))
		var line Timeline
		snap := w.snap
		snap.Trust = w.entries
		snap.Replay(&line, w.facts(replayDay(5), true), replayDay(5), replayDay(3))
		if d := line.deadline(w.x.PolicyKey()); !d.Since.IsZero() || line.Through != 1 {
			t.Fatalf("a change before arming dated %+v (cursor %d)", d, line.Through)
		}
	})
}
