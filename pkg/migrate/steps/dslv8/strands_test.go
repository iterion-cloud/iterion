package dslv8

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// strandedFixture are run documents of one bot as the runs collection
// holds them, in id order: a run in each status a rewrite strands, a
// cancel for each way a cancelled run says why it ended — the typed
// pr_closed reason, the pr_closed message alone (a run cancelled before
// the reason was typed), an operator's cancel, and no reason at all.
var strandedFixture = []runDoc{
	{ID: "run-cancelled", Status: string(store.RunStatusCancelled)},
	{ID: "run-operator", Status: string(store.RunStatusPausedOperator)},
	{ID: "run-operator-cancel", Status: string(store.RunStatusCancelled), EndReason: string(store.RunEndReasonOperator), Error: store.RunEndReasonOperator.Message()},
	{ID: "run-pr-closed", Status: string(store.RunStatusCancelled), EndReason: string(store.RunEndReasonPRClosed), Error: store.RunEndReasonPRClosed.Message()},
	{ID: "run-pr-prose", Status: string(store.RunStatusCancelled), Error: store.RunEndReasonPRClosed.Message() + " (was running: review in progress)"},
	{ID: "run-resumable", Status: string(store.RunStatusFailedResumable)},
	{ID: "run-waiting", Status: string(store.RunStatusPausedWaitingHuman)},
}

func strandedOf(docs []runDoc) []strandedRun {
	out := make([]strandedRun, len(docs))
	for i, d := range docs {
		out[i] = d.stranded()
	}
	return out
}

// A strands line advises answering or resuming only the runs that wait on
// a person's answer or an operator's resume (paused_waiting_human,
// failed_resumable); a paused_operator run and every cancelled one — a
// pull request closed, said by the typed reason or by the message alone,
// an operator's cancel, a cancel with no reason — are named without
// advice, a cancelled one with why it ended, and every run is counted. The
// census's line and the apply's differ by their lead and their advice: the
// apply's read, once the source is rewritten, also meets a run launched
// from the rewritten source, which resumes as it is.
func TestTheStrandsLineAdvisesOnlyTheRunsThatWaitOnAnAnswer(t *testing.T) {
	runs := strandedOf(strandedFixture)
	const head = "strands team-a/every (row-every v3): 7 run(s) "
	const owed = " — waiting on an answer or a resume: run-resumable (failed_resumable), run-waiting (paused_waiting_human); "
	const stopped = " — stopped: run-cancelled (cancelled), run-operator (paused_operator), run-operator-cancel (cancelled, operator), run-pr-closed (cancelled, pr_closed), run-pr-prose (cancelled, pr_closed)"
	census := head + "carry a workflow hash, which a resume compares with the stored source's: once the source is rewritten, a resume of any of them is refused (the workflow source changed) unless it is forced, as a resume of one launched from an earlier version of it already is" +
		owed + "answer or resume them before --apply" + stopped
	applied := head + "read once it was rewritten carry a workflow hash, which a resume compares with the stored source's: one launched from the rewritten source since resumes as it is, and a resume of any other is refused (the workflow source changed) unless it is forced" +
		owed + "answer or resume them, and force a resume refused because the workflow source changed" + stopped
	if got := strandsLine("team-a/every (row-every v3)", runs, censusLead, censusAdvice); got != census {
		t.Fatalf("the census's strands line:\n got %s\nwant %s", got, census)
	}
	if got := strandsLine("team-a/every (row-every v3)", runs, appliedLead, appliedAdvice); got != applied {
		t.Fatalf("the apply's strands line:\n got %s\nwant %s", got, applied)
	}
	sv, err := (&Step{}).survey(context.Background(), scanSlice([]botsource.BotSource{everyConstructRow()}))
	if err != nil {
		t.Fatal(err)
	}
	notes := sv.report(nil, map[botKey][]strandedRun{{tenant: "team-a", slug: "every"}: runs})
	if !slices.Contains(notes, census) || !strings.HasSuffix(notes[0], "; 7 run(s) of a source to rewrite resume only forced once it is") {
		t.Fatalf("the census report does not name the seven runs as its strands line does:\n%s", strings.Join(notes, "\n"))
	}
}

// Once it has written, the apply reads the runs of the sources it wrote —
// and of those alone — that the rewrite strands, and its notes name every
// one of them after the count line, with the lead and the advice that hold
// once the source is rewritten. A run of a source it did not write is
// named nowhere, and the next apply starts from nothing.
func TestTheApplyNotesNameTheRunsOfTheSourcesItWrote(t *testing.T) {
	ctx := context.Background()
	every, other := botKey{tenant: "team-a", slug: "every"}, botKey{tenant: "team-b", slug: "loose"}
	var asked [][]botKey
	s := &Step{runs: func(_ context.Context, keys []botKey) (map[botKey][]strandedRun, error) {
		asked = append(asked, slices.Clone(keys))
		return map[botKey][]strandedRun{
			every: strandedOf(strandedFixture),
			other: {{id: "run-of-a-held-row", status: store.RunStatusPausedWaitingHuman}},
		}, nil
	}}
	s.noteRuns(ctx, nil, []rewritten{{key: every, source: "team-a/every (row-every v3)"}})
	if fmt.Sprint(asked) != fmt.Sprint([][]botKey{{every}}) {
		t.Fatalf("the apply read the runs of %v, want those of the one source it wrote", asked)
	}
	notes := s.AppliedNotes(1)
	if len(notes) != 2 || !strings.HasPrefix(notes[0], "1 source(s) rewritten: ") || !strings.HasSuffix(notes[0], "; read once the rewrite was written, 7 such run(s) are named below") ||
		strings.Contains(notes[0], "the census names them") {
		t.Fatalf("the apply's notes:\n%s\nwant the count line naming seven runs, then their strands line", strings.Join(notes, "\n"))
	}
	if want := strandsLine("team-a/every (row-every v3)", strandedOf(strandedFixture), appliedLead, appliedAdvice); notes[1] != want {
		t.Fatalf("the apply's strands line:\n got %s\nwant %s", notes[1], want)
	}
	if strings.Contains(strings.Join(notes, "\n"), "run-of-a-held-row") {
		t.Fatalf("the apply names a run of a source it did not write:\n%s", strings.Join(notes, "\n"))
	}
	if _, err := s.Apply(ctx, migrate.Target{Backend: migrate.BackendFS}, 1); err == nil {
		t.Fatal("an apply on a filesystem target succeeded")
	}
	if notes := s.AppliedNotes(1); len(notes) != 1 || !strings.HasSuffix(notes[0], "; read once the rewrite was written, no run of them is in such a status") {
		t.Fatalf("after another apply the notes are:\n%s\nwant the runs the earlier apply read gone", strings.Join(notes, "\n"))
	}
}

// A read of the runs that fails once the apply has written is named in
// its notes, with the read's error: the rows are written, so it never
// fails the apply, and it is never reported as no run.
func TestARunReadThatFailsAfterTheWriteIsNamedInTheNotes(t *testing.T) {
	boom := errors.New("runs collection unreachable")
	s := &Step{runs: func(context.Context, []botKey) (map[botKey][]strandedRun, error) { return nil, boom }}
	s.noteRuns(context.Background(), nil, []rewritten{{key: botKey{tenant: "team-a", slug: "every"}, source: "team-a/every (row-every v3)"}})
	notes := s.AppliedNotes(1)
	if len(notes) != 2 || !strings.HasPrefix(notes[0], "1 source(s) rewritten: ") || strings.Contains(notes[0], "no run of them") ||
		!strings.HasPrefix(notes[1], "strands: ") || !strings.Contains(notes[1], "could not be read") || !strings.Contains(notes[1], boom.Error()) {
		t.Fatalf("the apply's notes after a failed read:\n%s\nwant the count line, then the read's error", strings.Join(notes, "\n"))
	}
}

// The bound folds the build, the floor and the rows to rewrite as the
// survey pins them, nothing else: an edit to a row the step leaves as it
// is moves the fingerprint and leaves the bound, an edit to a row to
// rewrite moves both, and so does another build.
func TestTheBoundFoldsTheRowsToRewriteAlone(t *testing.T) {
	ctx := context.Background()
	s := &Step{}
	surveyOf := func(rows ...botsource.BotSource) survey {
		t.Helper()
		sv, err := s.survey(ctx, scanSlice(rows))
		if err != nil {
			t.Fatal(err)
		}
		return sv
	}
	base := surveyOf(everyConstructRow(), cleanRow())
	if base.bound == "" || base.bound == base.fingerprint {
		t.Fatalf("bound %q, fingerprint %q: want a bound of its own", base.bound, base.fingerprint)
	}
	clean := cleanRow()
	clean.Version++
	clean.Files = map[string]string{"main.bot": clean.Files["main.bot"] + "\n## an author's edit\n", "manifest.yaml": clean.Files["manifest.yaml"]}
	if c := surveyOf(everyConstructRow(), clean); c.fingerprint == base.fingerprint || c.bound != base.bound || c.count != 1 {
		t.Fatalf("an edit to a row left as it is: fingerprint moved %v, bound moved %v, count %d; want the fingerprint alone moved", c.fingerprint != base.fingerprint, c.bound != base.bound, c.count)
	}
	every := everyConstructRow()
	every.Version++
	if e := surveyOf(every, cleanRow()); e.bound == base.bound {
		t.Fatal("an edit to a row to rewrite leaves the bound as it was")
	}
	saved := appinfo.Version
	t.Cleanup(func() { appinfo.Version = saved })
	appinfo.Version = "v7.99.0"
	if b := surveyOf(everyConstructRow(), cleanRow()); b.bound == base.bound {
		t.Fatal("another build shares the bound")
	}
}
