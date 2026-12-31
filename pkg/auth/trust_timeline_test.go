package auth

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestTrustTimelineLoader holds D8c end to end through Service.facts,
// loadPolicy, Replay, ResolveFor and savePolicyState, on the memory twins:
// each trust change is dated at its own time, read once, cleared by the
// restoration at its time. Both pods load the stored hint.
func TestTrustTimelineLoader(t *testing.T) {
	runTrustTimeline(t, false)
}

// A watermark alone leaves the pending edit for the next drain. Replacing
// content must replay it against the old hint before installing the new one.
func TestLinkEvidenceDrain(t *testing.T) {
	runTrustTimeline(t, true)
}

type trustWriter func(mfa.TrustCause, time.Time, func(*mfa.ProviderTrust)) mfa.ProviderTrust

func timelineLink(t *testing.T, f *warningFixture, family mfa.Family, required []string) (trustWriter, mfa.ProviderTrust, oidc.ExternalUser) {
	t.Helper()
	ctx := t.Context()
	if mem, ok := f.a.records.store.(*mfa.MemoryStore); ok {
		shared := mfa.NewMemoryTrustStore(nil, mem)
		for _, pod := range []*Service{f.a, f.b} {
			pod.records.backfill.Evidence = &MemoryEvidence{TrustRecords: shared}
		}
	}
	backfill := f.a.records.backfill
	backfill.configure()
	trust := backfill.Evidence.Trust()
	b := observedBinding(t, observeIssuer, observeIssuer+"/jwks")
	armed := f.now.Add(-time.Hour)
	for _, pod := range []*Service{f.a, f.b} {
		pod.SetStepUpObserver(func() (time.Time, time.Time, bool) { return armed, armed, true })
		pod.SetDeploymentBindings(map[string]idpbind.Binding{"sso": configBinding(t, observeIssuer)})
	}
	// A link a session wrote, bound with no anchor: a row without provenance
	// created after its account reads as an auto-link, which carries mail.
	row := identity.OIDCLink{UserID: f.owner.ID, Provider: "sso", ProviderUserID: "subject", CreatedAt: time.Unix(1, 0)}
	row.Provenance = row.BindLink(mfa.Credential{Version: 1, Anchors: mfa.Anchors{}}, f.now)
	if err := f.a.store.UpsertOIDCLink(ctx, row); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.a.facts(ctx, f.owner); err != nil {
		t.Fatal(err)
	}
	key := mfa.DeploymentKey("sso")
	put := func(cause mfa.TrustCause, when time.Time, edit func(*mfa.ProviderTrust)) mfa.ProviderTrust {
		t.Helper()
		var written mfa.ProviderTrust
		err := f.a.records.acts.runner.Run(ctx, func(tx context.Context) error {
			rec, err := trust.EnsureOff(tx, key, when)
			if err != nil {
				return err
			}
			next := rec
			edit(&next)
			written, err = trust.Put(tx, next, rec.Revision, rec.LinkSeq, cause, when)
			return err
		})
		if err != nil {
			t.Fatalf("trust write %s: %v", cause, err)
		}
		return written
	}
	start := f.now

	// Enable trust before the first observation.
	on := put(mfa.TrustCauseFlagOn, start, func(r *mfa.ProviderTrust) {
		r.Family = family
		r.Binding, r.Enabled, r.RequiredAMR, r.LastEnabled = b, true, [][]string{required}, start
	})
	ext := oidc.ExternalUser{Provider: "sso", Subject: "subject", Proof: &oidc.IDProof{
		Subject: "subject", Issuer: b.Issuer, Binding: b, AMR: []string{"hwk", "pin"}, ExchangeHTTPS: true,
		Generation: oidc.TrustGeneration{Key: string(key), Epoch: on.Epoch}, Key: oidc.VerifiedKey{Alg: "PS384", RSABits: 3072, Use: "sig", JWKSURL: b.JWKS},
	}}
	return put, on, ext
}

func runTrustTimeline(t *testing.T, replace bool) {
	t.Helper()
	f := newWarningFixture(t)
	put, on, ext := timelineLink(t, f, "", []string{"hwk", "pin"})
	ctx := t.Context()
	id := identity.LinkCredentialID(ext.Provider, ext.Subject)
	start := f.now
	resolve := func(pod *Service) (mfa.Guidance, mfa.Timeline, mfa.IdPTrust) {
		t.Helper()
		var info mfa.Guidance
		var lt mfa.IdPTrust
		err := pod.policyRead(ctx, func(tx context.Context) error {
			u, a, err := pod.facts(tx, f.owner)
			if err != nil {
				return err
			}
			lt = a.IdPTrust[id]
			if _, ok := a.IdPEvidence[id]; !ok {
				t.Error("policy read did not load the persisted hint")
			}
			info, err = pod.resolvePolicy(tx, u, &mfa.Request{Account: a, Scope: f.scope})
			return err
		})
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		return info, f.read(), lt
	}
	deadline := func(line mfa.Timeline) mfa.Deadline {
		for _, d := range line.Levels {
			if d.Key == f.scope.PolicyKey() {
				return d
			}
		}
		return mfa.Deadline{}
	}
	link, account, err := f.a.primaryFacts(ctx, f.owner, id)
	checkRecord(t, err)
	proof, err := f.a.linkProof(link, account.IdPTrust[id], ext, start)
	checkRecord(t, err)
	checkRecord(t, f.a.recordCallbackEvidence(ctx, f.owner.ID, account, proof))
	f.now = start.Add(time.Minute)
	info, line, lt := resolve(f.a)
	t.Logf("the link credential: %+v", link)
	t.Logf("1 flag on  : flagged=%t changeSeq=%d through=%d warnings=%d deadline=%+v", lt.Flagged, lt.ChangeSeq, line.Through, len(info.Warnings), deadline(line))
	if !lt.Flagged || line.Through < on.ChangeSeq || len(info.Warnings) != 0 || !deadline(line).Due.IsZero() {
		t.Fatalf("after the flag-on: flagged %t, cursor %d (change %d), %d warnings, deadline %+v", lt.Flagged, line.Through, on.ChangeSeq, len(info.Warnings), deadline(line))
	}

	// Flag off an hour later, read two days after: the loss is dated at the
	// flag-off, the grace runs from the read.
	offAt := start.Add(time.Hour)
	off := put(mfa.TrustCauseFlagOff, offAt, func(r *mfa.ProviderTrust) { r.Enabled, r.LastDisabled = false, offAt })
	f.now = offAt.Add(48 * time.Hour)
	if replace {
		c, current, err := f.b.primaryFacts(ctx, f.owner, id)
		checkRecord(t, err)
		observed, err := f.b.linkProof(c, current.IdPTrust[id], ext, f.now)
		checkRecord(t, err)
		checkRecord(t, f.b.recordCallbackEvidence(ctx, f.owner.ID, current, observed))
		if got := f.read().Through; got >= off.ChangeSeq {
			t.Fatalf("watermark drained pending flag-off: cursor %d", got)
		}
		ext.Proof.AMR = []string{"pwd"}
		changed, err := f.b.linkProof(c, current.IdPTrust[id], ext, f.now.Add(time.Second))
		checkRecord(t, err)
		checkRecord(t, f.b.recordCallbackEvidence(ctx, f.owner.ID, current, changed))
		drained := f.read()
		if drained.Through < off.ChangeSeq || !deadline(drained).Since.Equal(offAt) {
			t.Fatalf("replacement did not replay the flag-off on the old hint: cursor %d, since %v", drained.Through, deadline(drained).Since)
		}
		_, after, err := f.a.facts(ctx, f.owner)
		checkRecord(t, err)
		if !mfa.SameEvidenceContent(after.IdPEvidence[id].Evidence, *changed.IdP) {
			t.Fatal("other pod did not read the replacement")
		}
		return
	}
	info, line, lt = resolve(f.a)
	d := deadline(line)
	t.Logf("2 flag off : flagged=%t changeSeq=%d through=%d warnings=%d since=%s due=%s", lt.Flagged, lt.ChangeSeq, line.Through, len(info.Warnings), d.Since.Sub(start), d.Due.Sub(start))
	if lt.Flagged || line.Through < off.ChangeSeq {
		t.Fatalf("after the flag-off: flagged %t, cursor %d (change %d)", lt.Flagged, line.Through, off.ChangeSeq)
	}
	if !d.Since.Equal(offAt) {
		t.Errorf("the loss is dated %s after the start, want the flag-off's %s", d.Since.Sub(start), offAt.Sub(start))
	}
	if d.Due.IsZero() {
		t.Errorf("no deadline runs after the loss: %+v", d)
	}
	firstDue := d.Due

	// A second read, on the other pod: nothing pending, nothing re-dated.
	f.now = f.now.Add(time.Hour)
	_, line, _ = resolve(f.b)
	d = deadline(line)
	t.Logf("3 re-read  : through=%d since=%s due=%s", line.Through, d.Since.Sub(start), d.Due.Sub(start))
	if !d.Since.Equal(offAt) || !d.Due.Equal(firstDue) {
		t.Errorf("a second read moved the dates: since %s due %s, want %s and %s", d.Since.Sub(start), d.Due.Sub(start), offAt.Sub(start), firstDue.Sub(start))
	}

	// Flag on again: the next read clears the deadline.
	onAt := f.now.Add(time.Hour)
	put(mfa.TrustCauseFlagOn, onAt, func(r *mfa.ProviderTrust) { r.Enabled, r.LastEnabled = true, onAt })
	f.now = onAt.Add(time.Hour)
	info, line, lt = resolve(f.a)
	d = deadline(line)
	t.Logf("4 flag on  : flagged=%t through=%d warnings=%d deadline=%+v", lt.Flagged, line.Through, len(info.Warnings), d)
	if !lt.Flagged || !d.Due.IsZero() {
		t.Errorf("after the flag is restored: flagged %t, deadline %+v", lt.Flagged, d)
	}
	// The deadline is cleared by the restoration, once: a walk that replays
	// the changes already consumed clears it at the first flag-on instead.
	if !d.Cleared.Equal(onAt) {
		t.Errorf("the deadline is cleared at %s after the start, want the restoration's %s", d.Cleared.Sub(start), onAt.Sub(start))
	}

	// A void (epoch moves) dated, then read: the hint of the old epoch
	// describes the before state, not the after one.
	voidAt := f.now.Add(time.Hour)
	voided := put(mfa.TrustCauseVoid, voidAt, func(r *mfa.ProviderTrust) {
		r.Enabled, r.RequiredAMR, r.Family = false, nil, ""
		r.Epoch++
		r.Voids++
		r.LastDisabled, r.LastVoided = voidAt, voidAt
	})
	f.now = voidAt.Add(24 * time.Hour)
	_, line, lt = resolve(f.a)
	d = deadline(line)
	t.Logf("5 void     : flagged=%t epoch=%d through=%d since=%s due=%s", lt.Flagged, lt.Epoch, line.Through, d.Since.Sub(start), d.Due.Sub(start))
	if lt.Flagged || line.Through < voided.ChangeSeq || !d.Since.Equal(voidAt) {
		t.Errorf("after the void: flagged %t, cursor %d (change %d), loss dated %s, want %s", lt.Flagged, line.Through, voided.ChangeSeq, d.Since.Sub(start), voidAt.Sub(start))
	}
}

// TestTrustReplay: a sign-in creates an account whose link is multi-factor
// by its hint in every state of its provider, after a flag-on and a flag-off.
// Its timeline starts at zero, so only the link's birth cursor keeps both
// changes off its first policy read, whose grace runs from that read and not
// from a flag-off older than the link. A flag-off after the birth dates its
// loss.
func TestTrustReplay(t *testing.T) {
	t.Run("LinkBornAfterChanges", func(t *testing.T) {
		f := newWarningFixture(t)
		ctx := t.Context()
		put, _, ext := timelineLink(t, f, "", []string{"hwk", "pin"})
		turn := func(on bool) mfa.ProviderTrust {
			f.now = f.now.Add(time.Hour)
			if on {
				return put(mfa.TrustCauseFlagOn, f.now, func(r *mfa.ProviderTrust) { r.Enabled, r.LastEnabled = true, f.now })
			}
			return put(mfa.TrustCauseFlagOff, f.now, func(r *mfa.ProviderTrust) { r.Enabled, r.LastDisabled = false, f.now })
		}
		before := turn(false)
		f.now = f.now.Add(time.Hour)

		proof := *ext.Proof
		proof.Subject = "newcomer"
		ext.Subject, ext.Email, ext.Proof = proof.Subject, "newcomer@example.test", &proof
		if _, err := f.a.LoginWithExternal(ctx, ext, "ua", "ip"); err != nil {
			t.Fatalf("the first sign-in: %v", err)
		}
		u, err := f.a.store.GetUserByEmail(ctx, ext.Email)
		checkRecord(t, err)
		checkRecord(t, f.a.store.UpsertMembership(ctx, identity.Membership{UserID: u.ID, TeamID: f.scope.TeamID, Role: identity.RoleMember, JoinedAt: f.now}))
		f.owner = u
		entry := u.Provenance.LinkEntry(ext.Provider, ext.Subject)
		if entry == nil || entry.TrustFrom != before.ChangeSeq || before.ChangeSeq < 2 {
			t.Fatalf("born as %+v, want the cursor of the last change, %d", entry, before.ChangeSeq)
		}
		if _, a, err := f.a.facts(ctx, u); err != nil || len(a.IdPEvidence) != 1 || f.read().Through != 0 {
			t.Fatalf("premise: hints %+v, cursor %d, %v", a.IdPEvidence, f.read().Through, err)
		}
		since := func() time.Time {
			f.discover(f.b)
			for _, d := range f.read().Levels {
				if d.Key == f.scope.PolicyKey() {
					return d.Since
				}
			}
			return time.Time{}
		}
		if at := since(); !at.Equal(f.now) {
			t.Fatalf("the first policy read dated the loss at %v, want its own time %v: the flag-off of %v is older than the link", at, f.now, before.LastDisabled)
		}
		turn(true)
		lost := turn(false)
		f.now = f.now.Add(time.Hour)
		if at := since(); !at.Equal(lost.LastDisabled) {
			t.Fatalf("the flag-off after the link's birth dated %v, want %v", at, lost.LastDisabled)
		}
	})
}
