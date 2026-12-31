package migrate_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/migrate"
)

// recentRecordStep is an AsOfCensus step that is not a StableCohort one, as
// passwordseal is: its census counts the records older than its cutoff, so a
// record written after the census is counted by Verify alone, and its apply
// changes every record it finds whatever their age. Its requirements are
// passwordseal's: an unnamed --census takes it.
type recentRecordStep struct {
	*guardedStep
	old, recent int64
	cutoff      time.Time
	notes       []string
	verifies    int
}

func (*recentRecordStep) Requirements() migrate.Requirements {
	return migrate.Requirements{Capabilities: []string{recordsCapability}}
}

func (s *recentRecordStep) census() migrate.Census {
	return migrate.Census{Fingerprint: fmt.Sprintf("old=%d", s.old), Count: s.old, Cutoff: s.cutoff, Notes: s.notes}
}

func (s *recentRecordStep) Census(context.Context, migrate.Source) (migrate.Census, error) {
	return s.census(), nil
}

func (s *recentRecordStep) CensusAsOf(context.Context, migrate.Source, time.Time) (migrate.Census, error) {
	return s.census(), nil
}

func (s *recentRecordStep) ApplyAsOf(ctx context.Context, dst migrate.Target, count int64, _ time.Time) (int64, error) {
	if _, err := s.Apply(ctx, dst, count); err != nil {
		return 0, err
	}
	changed := s.old + s.recent
	s.old, s.recent = 0, 0
	return changed, nil
}

func (s *recentRecordStep) Verify(context.Context, migrate.Source) (int64, error) {
	s.verifies++
	return s.old + s.recent, nil
}

// A replay of an applied AsOfCensus step measures what is left through
// Verify, as a StableCohort step's does: its census counts the records
// older than its cutoff, so a record written since (an unsealed password
// hash a pod of the previous release wrote) is invisible to it. Recording
// that replay as a no-op would say the step holds while Verify counts a
// record to change.
func TestAnAsOfCensusReplayMeasuresWhatIsLeftThroughVerify(t *testing.T) {
	for _, recent := range []int64{0, 1} {
		t.Run(fmt.Sprintf("recent=%d", recent), func(t *testing.T) {
			ctx := t.Context()
			r, g, _ := fleetRun(t)
			s := &recentRecordStep{guardedStep: g, old: 1, cutoff: time.Unix(1000, 0).UTC()}
			reg, err := migrate.NewRegistry(s)
			if err != nil {
				t.Fatal(err)
			}
			r.Registry = reg
			ids := []string{s.ID()}
			if _, err := r.Census(ctx, ids); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil || s.old != 0 {
				t.Fatalf("the apply left old=%d: %v", s.old, err)
			}
			s.recent = recent
			out, err := r.Apply(ctx, ids, migrate.ApplyOptions{})
			if recent == 0 {
				if err != nil || len(out) != 1 || out[0].Outcome != migrate.OutcomeNoop {
					t.Fatalf("a replay with nothing left = %v, %v, want a no-op", out, err)
				}
				return
			}
			if !errors.Is(err, migrate.ErrDrift) {
				t.Fatalf("a replay with a record written after the census = %v, %v, want ErrDrift (Verify counts %d)", out, err, s.recent)
			}
			// The refusal says: run --census, then --apply. The census
			// still counts no record older than its cutoff; Verify's count
			// puts the step back to censused, and the apply changes the
			// recent record without waiting for it to age.
			census, err := r.Census(ctx, ids)
			if err != nil || len(census) != 1 || census[0].State != migrate.StateCensused {
				t.Fatalf("the census after the refusal = %v, %v, want the step censused while Verify counts %d", census, err, s.recent)
			}
			recordsTheVerifyNote(t, r, s.ID(), census[0].Notes)
			// A second census of the censused entry, here an unnamed
			// --census, measures Verify again and keeps the count.
			again, err := r.Census(ctx, nil)
			if err != nil || len(again) != 1 || again[0].State != migrate.StateCensused {
				t.Fatalf("a second census = %v, %v, want the step censused while Verify counts %d", again, err, s.recent)
			}
			recordsTheVerifyNote(t, r, s.ID(), again[0].Notes)
			if _, err := r.Apply(ctx, ids, migrate.ApplyOptions{}); err != nil || s.recent != 0 {
				t.Fatalf("the apply after that census left recent=%d: %v", s.recent, err)
			}
			if _, err := r.Verify(ctx, ids); err != nil {
				t.Fatalf("Verify after the apply: %v", err)
			}
		})
	}
}

const verifyNote = "Verify counts 1 written since"

// recordsTheVerifyNote fails unless the census report leads with the
// runner's note of what Verify counts and the ledger records that report.
func recordsTheVerifyNote(t *testing.T, r *migrate.Runner, id string, report []string) {
	t.Helper()
	if len(report) == 0 || !strings.Contains(report[0], verifyNote) {
		t.Fatalf("the census report (%d notes) does not lead with the count Verify found: %s", len(report), firstNote(report))
	}
	e, ok, err := r.Ledger.Entry(t.Context(), id)
	if err != nil || !ok || e.Census == nil {
		t.Fatalf("the ledger's census = %+v (ok=%v, err=%v)", e.Census, ok, err)
	}
	recordsTheReport(t, e.Census.Notes, report)
}

// recordsTheReport fails unless the ledger's notes are the report's: all of
// them within migrate.RecordedNotesBytes, else their head and a last line
// whose count and digest are the report's.
func recordsTheReport(t *testing.T, recorded, report []string) {
	t.Helper()
	size := func(notes []string) (n int) {
		for _, s := range notes {
			n += len(s)
		}
		return n
	}
	if n := size(recorded); n > migrate.RecordedNotesBytes {
		t.Fatalf("the ledger records %d bytes of notes, above the %d it keeps", n, migrate.RecordedNotesBytes)
	}
	if size(report) <= migrate.RecordedNotesBytes {
		if !slices.Equal(recorded, report) {
			t.Fatalf("the ledger records %d notes (%s), the report carries %d (%s)", len(recorded), firstNote(recorded), len(report), firstNote(report))
		}
		return
	}
	kept := len(recorded) - 1
	if kept < 1 || !slices.Equal(recorded[:kept], report[:kept]) {
		t.Fatalf("the ledger keeps %d note(s), want the head of the report", kept)
	}
	sum := sha256.Sum256([]byte(strings.Join(report, "\n")))
	tail := recorded[kept]
	if !strings.Contains(tail, fmt.Sprintf("%d more note(s)", len(report)-kept)) || !strings.Contains(tail, fmt.Sprintf("all %d,", len(report))) || !strings.Contains(tail, hex.EncodeToString(sum[:])) {
		t.Fatalf("the last recorded note = %q, want the count and digest of the report's %d notes", tail, len(report))
	}
}

// firstNote quotes the head of a list of notes for a failure message.
func firstNote(notes []string) string {
	if len(notes) == 0 {
		return "none"
	}
	return fmt.Sprintf("first %.120q", notes[0])
}

// randomLines returns incompressible notes of about size bytes in all.
func randomLines(t *testing.T, size int) []string {
	t.Helper()
	var out []string
	for n := 0; n < size; n += 4096 {
		b := make([]byte, 2048)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		out = append(out, hex.EncodeToString(b))
	}
	return out
}

// The ledger records the census report of an applied AsOfCensus step: the
// runner's own note leads it, so the bound on recorded notes, which keeps
// their head, keeps that note first, and a report above the bound is named
// by its own count and digest.
func TestTheLedgerRecordsTheCensusReportOfAnAppliedAsOfStep(t *testing.T) {
	applied := func(t *testing.T) (*migrate.Runner, *recentRecordStep, []string) {
		t.Helper()
		r, g, _ := fleetRun(t)
		s := &recentRecordStep{guardedStep: g, old: 1, cutoff: time.Unix(1000, 0).UTC()}
		reg, err := migrate.NewRegistry(s)
		if err != nil {
			t.Fatal(err)
		}
		r.Registry = reg
		ids := []string{s.ID()}
		if _, err := r.Census(t.Context(), ids); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Apply(t.Context(), ids, migrate.ApplyOptions{}); err != nil {
			t.Fatal(err)
		}
		return r, s, ids
	}
	t.Run("TheVerifyCountAboveTheBound", func(t *testing.T) {
		r, s, ids := applied(t)
		s.recent, s.notes = 1, randomLines(t, migrate.RecordedNotesBytes+64<<10)
		census, err := r.Census(t.Context(), ids)
		if err != nil || len(census) != 1 || census[0].State != migrate.StateCensused {
			t.Fatalf("the census = %v, %v, want the step censused", census, err)
		}
		if len(census[0].Notes) != len(s.notes)+1 {
			t.Fatalf("the report carries %d notes, want the step's %d and the runner's", len(census[0].Notes), len(s.notes))
		}
		recordsTheVerifyNote(t, r, s.ID(), census[0].Notes)
	})
	t.Run("RecordsToChangeAgain", func(t *testing.T) {
		r, s, ids := applied(t)
		s.old, s.notes = 2, []string{"two old records"}
		census, err := r.Census(t.Context(), ids)
		if err != nil || len(census) != 1 || census[0].State != migrate.StateCensused {
			t.Fatalf("the census = %v, %v, want the step censused", census, err)
		}
		// The second census finds the entry censused with the apply record
		// a census keeps: the step was applied all the same.
		for i := range 2 {
			if i == 1 {
				if census, err = r.Census(t.Context(), nil); err != nil || len(census) != 1 || census[0].State != migrate.StateCensused {
					t.Fatalf("the second census = %v, %v, want the step censused", census, err)
				}
			}
			report := census[0].Notes
			if len(report) != 2 || !strings.Contains(report[0], "has 2 records to change again") {
				t.Fatalf("census %d: the report = %q, want the runner's note leading the step's", i+1, report)
			}
			e, ok, err := r.Ledger.Entry(t.Context(), s.ID())
			if err != nil || !ok || e.Census == nil {
				t.Fatalf("the ledger's census = %+v (ok=%v, err=%v)", e.Census, ok, err)
			}
			recordsTheReport(t, e.Census.Notes, report)
		}
	})
}

// A census asks Verify of an AsOfCensus step only once an apply finished on
// it: not on a step never applied, censused or not, and not on an entry
// whose apply record no apply finished, which the ledger accepts. Neither
// says the step was applied.
func TestACensusAsksVerifyOnlyOfAStepAnApplyFinished(t *testing.T) {
	ctx := t.Context()
	r, g, _ := fleetRun(t)
	s := &recentRecordStep{guardedStep: g, recent: 1, cutoff: time.Unix(1000, 0).UTC()}
	reg, err := migrate.NewRegistry(s)
	if err != nil {
		t.Fatal(err)
	}
	r.Registry = reg
	unapplied := func(what string) {
		t.Helper()
		census, err := r.Census(ctx, nil)
		if err != nil || len(census) != 1 || census[0].State != migrate.StateCensused {
			t.Fatalf("%s: the census = %v, %v, want the step censused", what, census, err)
		}
		if s.verifies != 0 || slices.ContainsFunc(census[0].Notes, func(n string) bool { return strings.Contains(n, "was applied") }) {
			t.Fatalf("%s: Verify asked %d time(s), notes %q: want neither on a step no apply finished", what, s.verifies, census[0].Notes)
		}
	}
	unapplied("a step never censused")
	unapplied("a censused step never applied")
	e, ok, err := r.Ledger.Entry(ctx, s.ID())
	if err != nil || !ok {
		t.Fatalf("the entry: ok=%v, %v", ok, err)
	}
	next := e.Clone()
	next.Apply = &migrate.ApplyRecord{Fingerprint: e.Census.Fingerprint, Token: "unfinished", StartedAt: time.Unix(2, 0).UTC()}
	if _, err := r.Ledger.Swap(ctx, e, next); err != nil {
		t.Fatalf("record an apply that never finished: %v", err)
	}
	unapplied("an entry whose apply never finished")
}

// An entry the ledger records applied is one an apply changed, whatever its
// apply record says: one with no finish time (an apply document decoded
// without finished_at) still has its census ask Verify, and still goes back
// to censused while Verify counts a record.
func TestACensusAsksVerifyOfAnAppliedEntryWhoseApplyHasNoFinishTime(t *testing.T) {
	ctx := t.Context()
	r, g, _ := fleetRun(t)
	s := &recentRecordStep{guardedStep: g, cutoff: time.Unix(1000, 0).UTC()}
	reg, err := migrate.NewRegistry(s)
	if err != nil {
		t.Fatal(err)
	}
	r.Registry = reg
	if _, err := r.Census(ctx, nil); err != nil {
		t.Fatal(err)
	}
	e, ok, err := r.Ledger.Entry(ctx, s.ID())
	if err != nil || !ok {
		t.Fatalf("the entry: ok=%v, %v", ok, err)
	}
	next := e.Clone()
	next.State = migrate.StateApplied
	next.Apply = &migrate.ApplyRecord{Fingerprint: e.Census.Fingerprint, Token: "no-finish-time", StartedAt: time.Unix(2, 0).UTC()}
	if _, err := r.Ledger.Swap(ctx, e, next); err != nil {
		t.Fatalf("record an applied entry with no finish time: %v", err)
	}
	s.recent = 1
	census, err := r.Census(ctx, nil)
	if err != nil || len(census) != 1 || census[0].State != migrate.StateCensused || s.verifies != 1 {
		t.Fatalf("the census = %v, %v, Verify asked %d time(s): want the step censused after one Verify", census, err, s.verifies)
	}
	recordsTheVerifyNote(t, r, s.ID(), census[0].Notes)
}

// The census report is the runner's own: a step that reuses the notes slice
// it returned does not change a report already returned, which the ledger
// recorded as it was.
func TestTheCensusReportDoesNotShareTheStepsNotes(t *testing.T) {
	ctx := t.Context()
	r, g, _ := fleetRun(t)
	s := &recentRecordStep{guardedStep: g, old: 1, cutoff: time.Unix(1000, 0).UTC(), notes: []string{"before"}}
	reg, err := migrate.NewRegistry(s)
	if err != nil {
		t.Fatal(err)
	}
	r.Registry = reg
	census, err := r.Census(ctx, nil)
	if err != nil || len(census) != 1 {
		t.Fatalf("the census = %v, %v", census, err)
	}
	s.notes[0] = "after"
	if got := census[0].Notes; !slices.Equal(got, []string{"before"}) {
		t.Fatalf("the report reads %q once the step reused its notes, want [\"before\"]", got)
	}
}
