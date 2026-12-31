package auth

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// timelineRace is an account whose flagged link is multi-factor by its hint
// and met its policy: a trust change that takes the link's level away dates
// the loss. Entries are dated an hour before the pods' clocks, so that a
// date taken from a read shows.
type timelineRace struct {
	*warningFixture
	key mfa.ProviderKey
	ext oidc.ExternalUser
	// on is the flag-on the account met its policy under.
	on mfa.ProviderTrust
	// entries is the date of the racing entries.
	entries time.Time
	// member is another account, with a password and no link.
	member identity.User
}

func newTimelineRace(t *testing.T, pods atomicPods) *timelineRace {
	t.Helper()
	a, b, _, member := pods(t)
	f := warningFixtureOn(t, a, b)
	for _, s := range []*Service{a, b} {
		// The fixture's clock runs hours ahead of the one tokens and
		// sessions expire on.
		s.signer.accessTTL, s.refreshTTL = 24*time.Hour, 24*time.Hour
		if _, ok := s.sessions.(*MemorySessionStore); !ok {
			s.sessions = steppedSessions{s.sessions, func() time.Time { return f.now }}
		}
	}
	_, on, ext := timelineLink(t, f, "", []string{"hwk", "pin"})
	r := &timelineRace{warningFixture: f, key: mfa.DeploymentKey(ext.Provider), ext: ext, on: on, member: member}
	r.presents(f.a, ext, func() {})
	if d := f.level(); !d.Due.IsZero() || f.read().Through < on.ChangeSeq {
		t.Fatalf("premise: deadline %+v at cursor %d, want the policy met under the flag-on, %d", d, f.read().Through, on.ChangeSeq)
	}
	r.entries = f.now.Add(time.Hour)
	f.now = r.entries.Add(time.Hour)
	return r
}

// writes commits one edit of the provider's record on pod s, dated at,
// retried until it lands.
func (r *timelineRace) writes(s *Service, cause mfa.TrustCause, at time.Time, edit func(*mfa.ProviderTrust)) {
	r.Helper()
	trust, err := s.trustRecords()
	if err == nil {
		err = credentialtx.Retry(r.Context(), steadyActBudget, func(ctx context.Context) error {
			err := s.records.acts.runner.Run(ctx, func(tx context.Context) error {
				rec, err := trust.Get(tx, r.key)
				if err != nil {
					return err
				}
				next := rec
				edit(&next)
				_, err = trust.Put(tx, next, rec.Revision, rec.LinkSeq, cause, at)
				return err
			})
			if errors.Is(err, mfa.ErrTrustMoved) {
				return credentialtx.ErrConflict
			}
			return err
		})
	}
	if err != nil {
		r.Errorf("the trust write %s: %v", cause, err)
	}
}

func (r *timelineRace) voids(s *Service) {
	r.Helper()
	r.writes(s, mfa.TrustCauseVoid, r.entries, func(rec *mfa.ProviderTrust) {
		rec.Enabled, rec.RequiredAMR, rec.Family = false, nil, ""
		rec.Epoch++
		rec.Voids++
		rec.LastDisabled, rec.LastVoided = r.entries, r.entries
	})
}

func (r *timelineRace) flagsOff(s *Service, at time.Time) {
	r.Helper()
	r.writes(s, mfa.TrustCauseFlagOff, at, func(rec *mfa.ProviderTrust) { rec.Enabled, rec.LastDisabled = false, at })
}

// presents verifies the answer ext carries on pod s, runs between, records
// the answer as its callback does, then reads the account's policy.
func (r *timelineRace) presents(s *Service, ext oidc.ExternalUser, between func()) {
	r.Helper()
	if err := r.presented(s, ext, between); err != nil {
		r.Errorf("the presented answer: %v", err)
	}
}

func (r *timelineRace) presented(s *Service, ext oidc.ExternalUser, between func()) error {
	ctx := r.Context()
	c, a, err := s.primaryFacts(ctx, r.owner, identity.LinkCredentialID(ext.Provider, ext.Subject))
	if err != nil {
		return err
	}
	proof, err := s.linkProof(c, a.IdPTrust[c.ID], ext, r.now)
	if err != nil {
		return err
	}
	between()
	if err = s.recordCallbackEvidence(ctx, r.owner.ID, a, proof); err != nil {
		return err
	}
	return r.reads(s)
}

// reads is a policy read of the account on pod s.
func (r *timelineRace) reads(s *Service) error {
	return s.policyRead(r.Context(), func(tx context.Context) error {
		u, a, err := s.facts(tx, r.owner)
		if err != nil {
			return err
		}
		_, err = s.resolvePolicy(tx, u, &mfa.Request{Account: a, Scope: r.scope})
		return err
	})
}

// changes are the provider's trust changes after the flag-on.
func (r *timelineRace) changes() []mfa.TrustChange {
	r.Helper()
	log, err := r.a.records.store.TrustChanges(r.Context(), []mfa.ProviderKey{r.key}, r.on.ChangeSeq)
	checkRecord(r.T, err)
	return log
}

// dated checks that every later read, on either pod, dates the loss at want
// with one grace, and has replayed the trust changes to the sequence
// through.
func (r *timelineRace) dated(want time.Time, through int64, by string) {
	r.Helper()
	var first mfa.Deadline
	for i, s := range []*Service{r.a, r.b, r.a} {
		r.now = r.now.Add(time.Hour)
		checkRecord(r.T, r.reads(s))
		d := r.level()
		if !d.Since.Equal(want) || d.Due.IsZero() || d.Cleared.After(d.Since) {
			r.Fatalf("read %d: the loss is dated %v by %+v, want %v, %s", i, d.Since, d, want, by)
		}
		if at := r.read().Through; at < through {
			r.Fatalf("read %d: cursor %d, want every change replayed, to %d", i, at, through)
		}
		if i == 0 {
			first = d
		} else if !d.Due.Equal(first.Due) {
			r.Fatalf("read %d moved the deadline from %v to %v", i, first.Due, d.Due)
		}
	}
}

// TestTrustTimelineRaces: whichever of a trust change and an act of the
// account commits first, the account's loss is dated by the first committed
// change that caused it, once, on every pod.
func TestTrustTimelineRaces(t *testing.T)      { trustTimelineRaces(t, memoryActPods) }
func TestMongoTrustTimelineRaces(t *testing.T) { trustTimelineRaces(t, mongoActPods) }

func trustTimelineRaces(t *testing.T, pods atomicPods) {
	// orders races x against y: y commits after x, or between what x read
	// and what it writes, or beside it.
	orders := func(name, first, second string, race func(t *testing.T, run func(x func(between func()), y func()), order string)) {
		for order, run := range map[string]func(x func(func()), y func()){
			first + "First":  func(x func(func()), y func()) { x(func() {}); y() },
			second + "First": func(x func(func()), y func()) { x(y) },
			"Together":       func(x func(func()), y func()) { together(func() { x(func() {}) }, y) },
		} {
			t.Run(name+"/"+order, func(t *testing.T) { race(t, run, order) })
		}
	}

	orders("VoidVsPresentation", "Presentation", "Void", func(t *testing.T, run func(func(func()), func()), _ string) {
		// The same answer again, under the epoch it was verified in.
		r := newTimelineRace(t, pods)
		run(func(between func()) { r.presents(r.b, r.ext, between) }, func() { r.voids(r.a) })
		log := r.changes()
		if len(log) != 1 {
			t.Fatalf("logged %+v, want the void alone", log)
		}
		r.dated(r.entries, log[0].Sequence, "the void's date")
	})

	orders("EvidenceVsVoid", "Evidence", "Void", func(t *testing.T, run func(func(func()), func()), order string) {
		// An answer that no longer meets the provider's requirement takes the
		// level away where it was recorded, and says nothing of a record the
		// void moved to another epoch.
		r := newTimelineRace(t, pods)
		weak, proof := r.ext, *r.ext.Proof
		proof.AMR = []string{"pwd"}
		weak.Proof = &proof
		replacedAt := r.now
		run(func(between func()) { r.presents(r.b, weak, between) }, func() { r.voids(r.a) })
		replaced := slices.Equal(r.hint(t).Evidence.AMR, proof.AMR)
		if order != "Together" && replaced != (order == "EvidenceFirst") {
			t.Fatalf("%s: the weaker answer was recorded: %v", order, replaced)
		}
		void := r.changes()[0].Sequence
		if replaced {
			r.dated(replacedAt, void, "the date of the weaker answer")
			return
		}
		r.dated(r.entries, void, "the void's date")
	})

	orders("LinkWriteVsTrustChange", "Link", "Change", func(t *testing.T, run func(func(func()), func()), order string) {
		// A member whose deadline runs links an identity that is
		// multi-factor by its hint while the provider's flag stands, as the
		// flag goes off. Only a link born under the flag met the policy.
		r := newTimelineRace(t, pods)
		ctx := t.Context()
		checkRecord(t, r.a.store.UpsertMembership(ctx, identity.Membership{UserID: r.member.ID, TeamID: r.scope.TeamID, Role: identity.RoleMember, JoinedAt: r.now}))
		r.owner = r.member
		checkRecord(t, r.reads(r.a))
		owed := r.level()
		if owed.Due.IsZero() || !owed.Since.Equal(r.now) {
			t.Fatalf("premise: deadline %+v, want one from the first read at %v", owed, r.now)
		}
		r.now = r.now.Add(time.Hour)
		ext, proof := r.ext, *r.ext.Proof
		proof.Subject = "another"
		ext.Subject, ext.Email, ext.Proof = proof.Subject, r.member.Email, &proof
		id := signInForAct(t, r.b, r.member, challengeFixturePassword)
		pending, err := r.b.ResumeLink(ctx, pendingAccountLink(t, r.b, id, ext.Provider))
		checkRecord(t, err)
		offAt := r.now.Add(30 * time.Minute)
		run(func(between func()) {
			if order == "ChangeFirst" {
				betweenAdmissionAndWrite(t, r.b, between)
			}
			if got, err := r.b.ConnectExternal(pending, ext, id.UserID, id.SessionLineage, id.SessionGeneration); err != nil || !got.Created {
				t.Errorf("the link: created %v, %v", got.Created, err)
			}
		}, func() { r.flagsOff(r.a, offAt) })
		u, err := r.a.store.GetUser(ctx, r.member.ID)
		checkRecord(t, err)
		log, entry := r.changes(), u.Provenance.LinkEntry(ext.Provider, ext.Subject)
		if len(log) != 1 || entry == nil {
			t.Fatalf("logged %+v, manifest entry %+v: want the flag-off alone, and the link", log, entry)
		}
		held := entry.TrustFrom < log[0].Sequence
		if order != "Together" && held != (order == "LinkFirst") {
			t.Fatalf("%s: a link born at %d, the flag-off at %d", order, entry.TrustFrom, log[0].Sequence)
		}
		if held {
			r.dated(offAt, log[0].Sequence, "the date of the flag-off the link stood under")
			return
		}
		r.dated(owed.Since, 0, "the date of the first deadline, which a link born after the flag-off never met")
	})

	orders("TwoWritersOneRecord", "Requirement", "FlagOff", func(t *testing.T, run func(func(func()), func()), order string) {
		// Each write takes the level away by itself, and both land. The
		// second dates nothing, though its own clock reads earlier.
		r := newTimelineRace(t, pods)
		run(func(between func()) {
			between()
			r.writes(r.b, mfa.TrustCauseRequiredAMR, r.entries.Add(30*time.Minute), func(rec *mfa.ProviderTrust) { rec.RequiredAMR = [][]string{{"hwk", "face"}} })
		}, func() { r.flagsOff(r.a, r.entries) })
		log := r.changes()
		if len(log) != 2 || log[0].Sequence >= log[1].Sequence || log[0].Cause == log[1].Cause {
			t.Fatalf("logged %+v, want both writes in order", log)
		}
		if order != "Together" && (log[0].Cause == mfa.TrustCauseFlagOff) != (order == "FlagOffFirst") {
			t.Fatalf("%s: logged %s before %s", order, log[0].Cause, log[1].Cause)
		}
		r.dated(log[0].At, log[1].Sequence, "the first write's date")
	})
}
