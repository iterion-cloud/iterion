package auth

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// The callbacks run synchronously on distinct pods, before the actual Mongo
// writes. Neither the CAS result nor the transaction conflict is simulated.
type interleavedEvidence struct {
	*mfa.MongoStore
	beforeRecord, beforeObserve func()
	records, misses             int
	failedWrite                 error
}

func (s *interleavedEvidence) RecordLinkEvidence(ctx context.Context, user, id string, prior *mfa.LinkEvidence, next mfa.LinkEvidence) error {
	s.records++
	if fn := s.beforeRecord; fn != nil {
		s.beforeRecord = nil
		fn()
	}
	err := s.MongoStore.RecordLinkEvidence(ctx, user, id, prior, next)
	if err != nil {
		s.failedWrite = err
	}
	return err
}

func (s *interleavedEvidence) ObserveLinkEvidence(ctx context.Context, user, id string, prior, next mfa.LinkEvidence) (bool, error) {
	if fn := s.beforeObserve; fn != nil {
		s.beforeObserve = nil
		fn()
	}
	moved, err := s.MongoStore.ObserveLinkEvidence(ctx, user, id, prior, next)
	if err == nil && !moved {
		s.misses++
	}
	return moved, err
}

// TestMongoLinkEvidenceVsErasure: an erasure's cut commits between the
// callback transaction's reads and its insert. It found no row to delete, and
// the callback changes nothing else on the account, so the account's own
// counter is the only document both write: without it the row would outlive
// the account, for the rest of the erasure deletes no evidence.
func TestMongoLinkEvidenceVsErasure(t *testing.T) {
	a, b, admin, _ := mongoActPods(t)
	f := warningFixtureOn(t, a, b)
	_, _, ext := timelineLink(t, f, mfa.FamilyEntra, []string{"hwk"})
	// A settled timeline, and methods that leave it as it is.
	f.discover(a)
	ext.Email, ext.Proof.AMR = f.owner.Email, []string{"pwd"}
	ctx := t.Context()
	store := &interleavedEvidence{MongoStore: a.records.store.(*mfa.MongoStore)}
	a.records.store = store
	standing, err := b.CheckStanding(ctx, admin)
	checkRecord(t, err)
	acting := WithTarget(WithIdentity(WithAdmission(ctx, standing), admin), f.owner)
	var cut EraseResult
	store.beforeRecord = func() {
		// The rest waits for the callback's policy fences.
		_, err := b.beginErasure(acting, f.owner, &cut)
		checkRecord(t, err)
	}
	if _, err := a.LoginWithExternalDesktop(ctx, ext, "ua", "ip"); err == nil {
		t.Error("an erased account signed in")
	}
	if !cut.Marked || store.records != 1 || store.failedWrite != nil {
		t.Fatalf("the erasure (%t) did not land before the one insert (%d, %v)", cut.Marked, store.records, store.failedWrite)
	}
	_, err = b.EraseUser(acting, f.owner.ID, EraseOptions{})
	checkRecord(t, err)
	rows, err := store.LinkEvidence(ctx, f.owner.ID)
	checkRecord(t, err)
	if len(rows) != 0 {
		t.Fatalf("%d link evidence rows outlive the erased account", len(rows))
	}
}

func TestMongoLinkEvidenceInterleaving(t *testing.T) {
	for _, order := range []string{"BReadsThenAObserves", "AReadsThenBReplaces"} {
		t.Run(order, func(t *testing.T) {
			a, b, _, _ := mongoActPods(t)
			f := warningFixtureOn(t, a, b)
			_, _, ext := timelineLink(t, f, mfa.FamilyEntra, []string{"hwk"})
			ext.Email = f.owner.Email
			id := identity.LinkCredentialID(ext.Provider, ext.Subject)
			ctx := t.Context()
			start := f.now.UTC().Truncate(time.Millisecond)
			last := start.Add(2 * time.Millisecond)
			strong := []string{"hwk", "pwd"}
			login := func(pod *Service, at time.Time, methods []string) {
				t.Helper()
				f.now = at
				request := ext
				proof := *ext.Proof
				proof.AMR = methods
				request.Proof = &proof
				_, err := pod.LoginWithExternalDesktop(ctx, request, "ua", "ip")
				checkRecord(t, err)
			}
			login(a, start, strong)
			observe := func() { login(a, last, strong) }
			replace := func() { login(b, start.Add(time.Millisecond), []string{"pwd"}) }
			pod := b
			if order == "AReadsThenBReplaces" {
				pod = a
			}
			store := &interleavedEvidence{MongoStore: pod.records.store.(*mfa.MongoStore)}
			pod.records.store = store
			runner := &countingRunner{Runner: pod.records.acts.runner}
			pod.records.acts.runner = runner
			first := start
			if pod == b {
				store.beforeRecord = observe
				replace()
				if store.failedWrite == nil || store.records != 1 || runner.runs.Load() != 2 || runner.commits.Load() != 0 {
					t.Fatalf("expected conflict then a skip that commits nothing: err=%v writes=%d runs=%d commits=%d", store.failedWrite, store.records, runner.runs.Load(), runner.commits.Load())
				}
			} else {
				first = last
				level := func() (d mfa.Deadline) {
					for _, level := range f.read().Levels {
						if level.Key == f.scope.PolicyKey() {
							d = level
						}
					}
					return d
				}
				var due, lower time.Time
				store.beforeObserve = func() {
					replace()
					// The replacing write itself starts the deadline, and the
					// level keeps binding what the link met until then.
					lost := level()
					if due = lost.Due; due.IsZero() || lost.Lost != mfa.AAL2 {
						t.Fatalf("the replacement left due=%v lost=%q", lost.Due, lost.Lost)
					}
					var err error
					lower, err = b.sessions.Now(ctx)
					checkRecord(t, err)
				}
				observe()
				upper, err := a.sessions.Now(ctx)
				checkRecord(t, err)
				restored := level()
				if restored.Lost != "" || restored.Cleared.IsZero() || restored.Cleared.Before(lower) || restored.Cleared.After(upper) || !restored.PriorDate.Equal(due) || !restored.Due.IsZero() {
					t.Fatalf("expected restoration between %v and %v of deadline %v, got %+v", lower, upper, due, restored)
				}
				if store.misses != 1 || store.records != 1 || runner.commits.Load() != 1 {
					t.Fatalf("expected lost CAS then replacement: misses=%d writes=%d commits=%d", store.misses, store.records, runner.commits.Load())
				}
			}
			_, account, err := b.facts(ctx, f.owner)
			checkRecord(t, err)
			row := account.IdPEvidence[id]
			if !row.FirstSeen.Equal(first) || !row.Evidence.VerifiedAt.Equal(last) || !slices.Equal(row.Evidence.AMR, strong) {
				t.Fatalf("unexpected final row: first=%v last=%v methods=%v", row.FirstSeen, row.Evidence.VerifiedAt, row.Evidence.AMR)
			}
		})
	}
}
