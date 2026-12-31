package orgsweep

import (
	"context"
	"errors"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// refusingDoorStore is the fake run store whose read door refuses one run
// with refusal — a record whose metadata it cannot decode, say — and whose
// decided delete answers decided for it, recording each call.
type refusingDoorStore struct {
	*fakeRunStore
	odd          string
	refusal      error
	onRefuse     func()
	decided      func() (bool, error)
	decidedCalls int
}

func (s *refusingDoorStore) ObserveRunDataHeader(ctx context.Context, id string) (store.RunDataHeader, error) {
	if id == s.odd {
		if s.onRefuse != nil {
			s.onRefuse()
		}
		return store.RunDataHeader{}, s.refusal
	}
	return s.fakeRunStore.ObserveRunDataHeader(ctx, id)
}

func (s *refusingDoorStore) DeleteDecidedRun(context.Context, string) (bool, error) {
	s.decidedCalls++
	return s.decided()
}

var _ store.DecidedRunDeleter = (*refusingDoorStore)(nil)

// TestPurgeStepAsksTheDecidedDeleteOfARunTheDoorRefuses: a run the read door
// refuses with neither ErrRunNotFound nor ErrRunDeleted may be a deletion the
// store decided, which the decided delete reads with fewer demands than the
// door. The step asks it: a deletion it finishes is the run deleted, one it
// finds complete is nothing; a record it refuses as no decided deletion
// (ErrRunNotFound) keeps the door's refusal as the step's failure, and a
// refusal of its own is joined to the door's. A step whose context ended
// after the door's refusal asks nothing more.
func TestPurgeStepAsksTheDecidedDeleteOfARunTheDoorRefuses(t *testing.T) {
	refusal := store.RunMetadataUndecodable("odd", errors.New("error decoding key v"))
	finishErr := errors.New("the decided delete was refused")
	for _, c := range []struct {
		name        string
		decided     func() (bool, error)
		cancelled   bool
		wantGone    bool
		wantErr     []error
		wantNotErr  error
		wantDecided int
	}{
		{"finished", func() (bool, error) { return true, nil }, false, true, nil, nil, 1},
		{"already complete", func() (bool, error) { return false, nil }, false, false, nil, nil, 1},
		{"no decided deletion", func() (bool, error) { return false, store.ErrRunNotFound }, false, false, []error{refusal}, store.ErrRunNotFound, 1},
		{"refused again", func() (bool, error) { return false, finishErr }, false, false, []error{refusal, finishErr}, nil, 1},
		{"context ended", func() (bool, error) { return true, nil }, true, false, []error{refusal}, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			fake := newFakeRunStore()
			fake.addRun("odd", "team-a", 1)
			ctx, cancel := context.WithCancel(store.WithTenant(context.Background(), "team-a"))
			defer cancel()
			runs := &refusingDoorStore{fakeRunStore: fake, odd: "odd", refusal: refusal, decided: c.decided}
			if c.cancelled {
				runs.onRefuse = cancel
			}
			p := &Purger{Runs: runs}
			gone, err := p.deleteRun(ctx, "odd")
			if gone != c.wantGone || (err == nil) != (len(c.wantErr) == 0) {
				t.Fatalf("the step = (%v, %v), want gone %v and failure %v", gone, err, c.wantGone, c.wantErr)
			}
			for _, want := range c.wantErr {
				if !errors.Is(err, want) {
					t.Fatalf("the step's failure %v does not carry %v", err, want)
				}
			}
			if c.wantNotErr != nil && errors.Is(err, c.wantNotErr) {
				t.Fatalf("the step's failure %v carries %v: the decided delete's refusal is no verdict on the run", err, c.wantNotErr)
			}
			if runs.decidedCalls != c.wantDecided {
				t.Fatalf("the step asked the decided delete %d time(s), want %d", runs.decidedCalls, c.wantDecided)
			}
			if len(fake.attempts) != 0 {
				t.Fatalf("the step made DeleteRun call(s) %v on a run the door refused", fake.attempts)
			}
		})
	}
}
