package auth

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

func TestLinkEvidenceOrder(t *testing.T) {
	t.Run("StepUpObserves", stepUpObserves)
	for _, change := range []string{"Relink", "Rebind"} {
		t.Run("InertRowNeverBlocks/"+change, func(t *testing.T) {
			inertRowNeverBlocks(t, change == "Relink")
		})
	}
	linkOrderCases(t, newWarningFixture, 24*time.Hour)
	// Each callback holds the snapshot it took before the competing write.
	// Deliver the callbacks in a fixed order instead of racing goroutines.
	run := func(t *testing.T, methods []string, offsets []int) mfa.LinkEvidence {
		t.Helper()
		f, u, ext := linkObservation(t)
		ctx := t.Context()
		id := identity.LinkCredentialID(ext.Provider, ext.Subject)
		c, a, err := f.a.primaryFacts(ctx, u, id)
		checkRecord(t, err)
		at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		for i, method := range methods {
			ext.Proof.AMR = []string{method}
			p, err := f.a.linkProof(c, a.IdPTrust[id], ext, at.Add(time.Duration(offsets[i])*time.Millisecond))
			checkRecord(t, err)
			checkRecord(t, f.a.recordCallbackEvidence(ctx, u.ID, a, p))
			if i == 0 {
				_, a, err = f.a.facts(ctx, u)
				checkRecord(t, err)
			}
		}
		row, ok := loadHint(t, f, u, id)
		if !ok || len(row.Evidence.AMR) != 1 {
			t.Fatalf("missing observation: %+v", row)
		}
		return row
	}
	t.Run("ABA", func(t *testing.T) {
		row := run(t, []string{"fido", "pwd", "fido"}, []int{0, 1, 2})
		if row.Evidence.AMR[0] != "fido" || row.FirstSeen.Nanosecond() != 2000000 || !row.FirstSeen.Equal(row.Evidence.VerifiedAt) {
			t.Fatalf("the lost watermark CAS did not replace the intervening content: %+v", row)
		}
	})
	t.Run("LateReplacement", func(t *testing.T) {
		row := run(t, []string{"fido", "fido", "pwd"}, []int{0, 2, 1})
		if row.Evidence.AMR[0] != "fido" || row.FirstSeen.Nanosecond() != 0 || row.Evidence.VerifiedAt.Sub(row.FirstSeen) != 2*time.Millisecond {
			t.Fatalf("a late observation undid a watermark advance: %+v", row)
		}
	})
	t.Run("EqualMillisecond", func(t *testing.T) {
		x := run(t, []string{"fido", "pwd"}, []int{0, 0})
		y := run(t, []string{"pwd", "fido"}, []int{0, 0})
		if !mfa.SameEvidenceContent(x.Evidence, y.Evidence) || !x.FirstSeen.Equal(y.FirstSeen) {
			t.Fatalf("commit order decided the tie: %+v vs %+v", x, y)
		}
	})
}

func TestMongoLinkEvidenceOrder(t *testing.T) {
	linkOrderCases(t, func(t *testing.T) *warningFixture {
		a, b, _, _ := mongoActPods(t)
		return warningFixtureOn(t, a, b)
	}, time.Millisecond)
}

func linkOrderCases(t *testing.T, fixture func(*testing.T) *warningFixture, tick time.Duration) {
	t.Helper()
	for _, direction := range []string{"StandsThenNot", "NotThenStands"} {
		for _, order := range []string{"BDelayed", "BFirst"} {
			t.Run("W244/Slice6/ABA/"+direction+"/"+order, func(t *testing.T) {
				linkOrderTimeline(t, fixture(t), tick, direction == "StandsThenNot", order == "BDelayed")
			})
		}
	}
}

func linkOrderTimeline(t *testing.T, f *warningFixture, tick time.Duration, stands, delayed bool) {
	t.Helper()
	_, _, ext := timelineLink(t, f, mfa.FamilyEntra, []string{"hwk"})
	ctx := t.Context()
	ext.Email = f.owner.Email
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	start := f.now.UTC().Truncate(time.Millisecond)
	at := func(n int) time.Time { return start.Add(time.Duration(n) * tick) }
	a, b := []string{"hwk", "pwd"}, []string{"pwd"}
	if !stands {
		a, b = b, a
	}
	callback := func(pod *Service, n int, methods []string) {
		t.Helper()
		f.now = at(n)
		request := ext
		proof := *ext.Proof
		proof.AMR = methods
		request.Proof = &proof
		d, err := pod.LoginWithExternalDesktop(ctx, request, "ua", "ip")
		checkRecord(t, err)
		if d.Primary == nil || d.Primary.IdP == nil || !d.Primary.IdP.VerifiedAt.Equal(at(n)) {
			t.Fatalf("wrong mint tick: want %d", n)
		}
	}
	if !stands && tick == 24*time.Hour {
		f.now = start
		f.discover(f.a)
	}
	callback(f.a, 1, a)
	first := at(3)
	if delayed {
		first = at(1)
		betweenAdmissionAndWrite(t, f.b, func() { callback(f.a, 3, a) })
	}
	level := func() (d mfa.Deadline) {
		for _, level := range f.read().Levels {
			if level.Key == f.scope.PolicyKey() {
				d = level
			}
		}
		return d
	}
	callback(f.b, 2, b)
	if !delayed {
		// The first factor alone takes away what the link met: the write
		// starts the grace and the level keeps binding meanwhile.
		if stands && tick == 24*time.Hour {
			if d := level(); !d.Due.Equal(at(9)) || d.Lost != mfa.AAL2 {
				t.Fatalf("day two left due=%v lost=%q", d.Due.Sub(start), d.Lost)
			}
		}
		callback(f.a, 3, a)
	}
	// Read before the decision below, which settles the deadline too.
	written := level()
	u, account, err := f.b.facts(ctx, f.owner)
	checkRecord(t, err)
	row := account.IdPEvidence[id]
	if !slices.Equal(row.Evidence.AMR, a) || !row.Evidence.VerifiedAt.Equal(at(3)) || !row.FirstSeen.Equal(first) {
		t.Fatalf("unexpected final observation: %v %v %v", row.Evidence.AMR, row.Evidence.VerifiedAt, row.FirstSeen)
	}
	primary, err := f.b.primary(ctx, u, "password")
	checkRecord(t, err)
	r := mfa.Request{AccountID: u.ID, Root: "password-opening", Use: mfa.Open, Scope: f.scope, Account: account, Verified: []mfa.Proof{primary}, Now: f.now, RecordsArmed: f.b.records.Armed()}
	d, err := f.b.policyDecision(ctx, u, &r)
	checkRecord(t, err)
	// The link that stood and no longer does leaves the password restricted
	// (W244); one never seen standing took nothing, inside the grace.
	want := mfa.ChallengeRequired
	if !stands && delayed {
		want = mfa.Full
	} else if !stands {
		want = mfa.Restricted
	}
	if d.Outcome != want || stands && !slices.Equal(d.Alone, []string{id}) || !stands && slices.Contains(d.Alone, id) {
		t.Errorf("password opening: %v alone %v, want %v", d.Outcome, d.Alone, want)
	}
	// Mongo uses its own clock for policy dates; only memory advances in days.
	if tick != 24*time.Hour {
		return
	}
	// The replacing write dates the recovery or the loss itself, and starts
	// the loss's deadline: here the date the recovery had cleared, taken back.
	if !delayed {
		recovered, lost, prior, due := at(3), time.Time{}, at(9), time.Time{}
		if !stands {
			recovered, lost, prior, due = at(2), at(3), at(7), at(7)
		}
		if !written.Due.Equal(due) || !written.Cleared.Equal(recovered) || !written.PriorDate.Equal(prior) || !written.Since.Equal(lost) {
			t.Errorf("the write left due=%v cleared=%v prior=%v since=%v", written.Due.Sub(start), written.Cleared.Sub(start), written.PriorDate.Sub(start), written.Since.Sub(start))
		}
	}
	deadline := level()
	if !stands && !deadline.Due.Equal(at(7)) || stands && !deadline.Due.IsZero() {
		t.Errorf("due: %v from start", deadline.Due.Sub(start))
	}
	if stands && !delayed && (!deadline.Cleared.Equal(at(3)) || !deadline.PriorDate.Equal(at(9))) {
		t.Errorf("cleared=%v prior=%v", deadline.Cleared.Sub(start), deadline.PriorDate.Sub(start))
	}
	if stands && delayed && !deadline.Cleared.IsZero() {
		t.Errorf("superseded sample cleared a deadline at %v", deadline.Cleared)
	}
}

// A pod ahead of the others has already written a later timestamp. It only
// orders observations of the same link version and provider binding.
func inertRowNeverBlocks(t *testing.T, relink bool) {
	t.Helper()
	f, u, ext := linkObservation(t)
	ctx := t.Context()
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	at := time.Now().UTC().Truncate(time.Millisecond)
	f.a.now = func() time.Time { return at.Add(time.Millisecond) }
	f.b.now = func() time.Time { return at }
	_, err := f.a.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
	checkRecord(t, err)
	old, ok := loadHint(t, f, u, id)
	if !ok || !old.Evidence.VerifiedAt.After(at) {
		t.Fatal("missing later watermark")
	}
	if relink {
		login, err := f.a.Login(ctx, u.Email, "synthetic fixture only", "ua", "ip")
		checkRecord(t, err)
		actor, err := f.a.signer.Verify(login.AccessToken)
		checkRecord(t, err)
		checkRecord(t, f.a.UnlinkExternal(WithIdentity(ctx, actor), u.ID, ext.Provider, ext.Subject))
		// Reconnect without an assertion so the next callback sees the stale hint.
		connect := ext
		connect.Proof = nil
		linkFixture(t, f.b, actor, connect)
	} else {
		key := mfa.DeploymentKey(ext.Provider)
		moved := observedBinding(t, observeIssuer, observeIssuer+"/rotated")
		f.observe(t, f.a, key, f.fence(t, f.a, key), moved)
		rec := flagDeployment(t, f, moved)
		ext.Proof.Binding = moved
		ext.Proof.Key.JWKSURL = moved.JWKS
		ext.Proof.Generation.Epoch = rec.Epoch
	}
	c, account, err := f.b.primaryFacts(ctx, u, id)
	checkRecord(t, err)
	prior, ok := account.IdPEvidence[id]
	if !ok || !prior.Evidence.VerifiedAt.Equal(old.Evidence.VerifiedAt) || prior.Version != old.Version || !mfa.SameEvidenceContent(prior.Evidence, old.Evidence) {
		t.Fatal("the stale row must still exist before the callback")
	}
	if (c.Version != old.Version) != relink || mfa.EvidenceDescribes(account.IdPTrust[id], old.Evidence) != relink {
		t.Fatal("expected exactly one reason for the old row to be inert")
	}
	d, err := f.b.LoginWithExternalDesktop(ctx, ext, "ua", "ip")
	checkRecord(t, err)
	got, ok := loadHint(t, f, u, id)
	if !ok || d.Primary == nil || d.Primary.IdP == nil || got.Version != c.Version || !got.FirstSeen.Equal(at) || !got.Evidence.VerifiedAt.Equal(at) || !mfa.SameEvidenceContent(got.Evidence, *d.Primary.IdP) {
		t.Fatal("an inert watermark blocked the current observation")
	}
}

func stepUpObserves(t *testing.T) {
	f := newWarningFixture(t)
	f.rule(false)
	_, _, ext := timelineLink(t, f, mfa.FamilyEntra, []string{"hwk"})
	ctx := t.Context()
	now := proofClock(t, f.a, f.b)
	first := *now
	ext.Email = f.owner.Email
	ext.AuthTime = first.Add(-16 * time.Minute)
	ext.Proof.AMR = []string{"hwk", "pwd"}
	open, err := f.a.LoginWithExternal(ctx, ext, "ua", "ip")
	checkRecord(t, err)
	id, err := f.a.signer.Verify(open.AccessToken)
	checkRecord(t, err)
	link := identity.LinkCredentialID(ext.Provider, ext.Subject)
	c, snap, err := f.b.primaryFacts(ctx, f.owner, link)
	checkRecord(t, err)
	late := ext
	other := *ext.Proof
	other.AMR = []string{"pwd"}
	late.Proof = &other
	pending, err := f.b.linkProof(c, snap.IdPTrust[link], late, first.Add(time.Millisecond))
	checkRecord(t, err)
	*now = first.Add(2 * time.Millisecond)
	f.now = *now
	prompt := requireStep(t, f.a, id, enrollAction(id), mfa.KindLink, func(_ context.Context, provider string, age time.Duration) (bool, error) {
		return provider == ext.Provider && age == 15*time.Minute, nil
	})
	answer, err := f.b.BeginStepUpLink(ctx, id, prompt.Ticket, link)
	checkRecord(t, err)
	ext.AuthTime = *now
	_, err = f.a.FinishStepUpLink(ctx, id, answer, ext, "ua", "ip")
	checkRecord(t, err)
	checkRecord(t, f.b.recordCallbackEvidence(ctx, f.owner.ID, snap, pending))
	_, account, err := f.b.facts(ctx, f.owner)
	checkRecord(t, err)
	row := account.IdPEvidence[link]
	if !row.FirstSeen.Equal(first) || !row.Evidence.VerifiedAt.Equal(*now) || !slices.Equal(row.Evidence.AMR, ext.Proof.AMR) {
		t.Fatalf("step-up observation lost: first=%v last=%v methods=%v", row.FirstSeen, row.Evidence.VerifiedAt, row.Evidence.AMR)
	}
}

func TestDesktopCallbackRecordsEvidence(t *testing.T) {
	f, u, ext := linkObservation(t)
	d, err := f.a.LoginWithExternalDesktop(t.Context(), ext, "ua", "ip")
	checkRecord(t, err)
	row, ok := loadHint(t, f, u, identity.LinkCredentialID(ext.Provider, ext.Subject))
	if !ok || d.Primary == nil || d.Primary.IdP == nil || !mfa.SameEvidenceContent(row.Evidence, *d.Primary.IdP) || !row.Evidence.VerifiedAt.Equal(d.Primary.IdP.VerifiedAt) {
		t.Fatalf("desktop callback did not persist the deferred proof's evidence: %+v", row)
	}
}
