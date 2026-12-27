package auth

import (
	"context"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// TestTrustTimelineLoader holds D8c end to end through Service.facts,
// loadPolicy, Replay, ResolveFor and savePolicyState, on the memory twins:
// each trust change is dated at its own time, read once, cleared by the
// restoration at its time. No hint row is loaded yet, so the test adds the
// hint to the account facts() returns, the one thing it injects.
func TestTrustTimelineLoader(t *testing.T) {
	f := newWarningFixture(t)
	ctx := t.Context()
	trust := mfa.NewMemoryTrustStore(nil, f.a.records.store.(*mfa.MemoryStore))
	b := observedBinding(t, observeIssuer, observeIssuer+"/jwks")
	armed := f.now.Add(-time.Hour)
	for _, pod := range []*Service{f.a, f.b} {
		pod.records.backfill.Evidence = &MemoryEvidence{TrustRecords: trust}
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
	id := identity.LinkCredentialID("sso", "subject")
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
	var epoch int64
	var link mfa.Credential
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
			for _, c := range a.Credentials {
				if c.ID == id {
					link = c
					ev := mfa.IdPEvidence{Provider: "sso", TrustKey: key, Issuer: b.Issuer, AMR: []string{"hwk", "pin"}, Alg: "PS384", KeyUse: "sig",
						JWKSURL: b.JWKS, KeyClasses: []mfa.Class{mfa.ClassInterim}, Binding: b.Digest(), Epoch: epoch,
						VerifiedAt: armed.UTC().Truncate(time.Millisecond), ExchangeHTTPS: true}
					a.IdPEvidence = map[string]mfa.LinkEvidence{id: {Version: c.Version, Evidence: ev, FirstSeen: ev.VerifiedAt}}
				}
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
	start := f.now

	// Flag on, then a first read: the account meets aal2 through its link.
	on := put(mfa.TrustCauseFlagOn, start, func(r *mfa.ProviderTrust) {
		r.Binding, r.Enabled, r.RequiredAMR, r.LastEnabled = b, true, [][]string{{"hwk", "pin"}}, start
	})
	epoch = on.Epoch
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
