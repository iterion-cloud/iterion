package dslv8

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// runsCollection is the run store's collection of run documents, the name
// pkg/store/mongo writes.
const runsCollection = "runs"

// strandsKind opens the line naming the runs a rewrite strands, in the
// census report and in the apply's notes.
const strandsKind = "strands"

// The lead of a strands line, and the advice it gives the runs that wait
// on an answer or a resume: before the rewrite, in the census; once it is
// written, in the apply's notes. A resume that re-reads the stored source
// refuses a run whose workflow hash it no longer matches, and the step
// reads no hash, so a line states that rule and claims no outcome for a
// run: whether the rewrite moved its hash (it covers some files of the
// bundle only, and a run may come from an earlier version of the source,
// a fork copying its parent's hash, or the rewritten source itself), or
// whether its next resume re-reads the source at all (the retry sweeper
// re-admits a parked run on a program it froze). Its advice is the
// operator's test: force only a resume refused for a changed source. It
// names no command: a run is answered and resumed from the studio, the API
// or the CLI, and docs/migrations/v8.md names them.
const (
	censusLead    = "carry a workflow hash: once the source is rewritten, a resume that re-reads it refuses one whose hash it no longer matches (the workflow source changed) unless the resume is forced"
	censusAdvice  = "answer or resume them before --apply"
	appliedLead   = "read once it was rewritten carry a workflow hash: a resume that re-reads the source refuses one whose hash it no longer matches (the workflow source changed) unless the resume is forced, so one launched from the rewritten source since resumes as it is"
	appliedAdvice = "answer or resume them, and force a resume refused because the workflow source changed"
)

// keysPerRead bounds the bots one read of the runs collection names, so
// its filter stays far below what one query document holds.
const keysPerRead = 500

// botKey names a stored bot as a run of it records it: the tenant of the
// row it launched from (store.Run.BotSourceTenant) and the row's slug
// (store.Run.BotID).
type botKey struct {
	tenant, slug string
}

// strandedRun is a run a rewrite of its bot strands: its status admits a
// resume, under the workflow hash of the source as it stands, and a resume
// compares that hash with the rewritten source's.
type strandedRun struct {
	id     string
	status store.RunStatus
	// endedBy is why a cancelled run ended (endedBecause); empty for any
	// other status, and for a cancelled run that records no reason.
	endedBy store.RunEndReason
}

// strandingStatuses are the statuses a run is resumed from, the store's
// own predicate (store.RunStatus.IsResumable) over its status vocabulary:
// the engine checks the workflow hash on every resume, whatever the status
// it resumes from.
var strandingStatuses = func() []store.RunStatus {
	var out []store.RunStatus
	for _, st := range store.AllRunStatuses {
		if st.IsResumable() {
			out = append(out, st)
		}
	}
	return out
}()

// strandingStatusList is strandingStatuses as a report says them.
func strandingStatusList() string {
	names := make([]string, len(strandingStatuses))
	for i, st := range strandingStatuses {
		names[i] = string(st)
	}
	return strings.Join(names, ", ")
}

// owesResume reports whether a run in status s waits on someone: a
// person's answer (paused_waiting_human) or an operator's resume of the
// failure it parked on (failed_resumable). A strands line advises those
// alone; a paused_operator run and a cancelled one — an operator's cancel,
// a pull request closed — are named without advice.
func owesResume(s store.RunStatus) bool {
	return s == store.RunStatusPausedWaitingHuman || s == store.RunStatusFailedResumable
}

// endedBecause is why a cancelled run ended, as a strands line names it:
// pr_closed whenever store.EndedBecausePRClosed reads it so — the typed
// reason, or the message a run cancelled before the reason was typed
// carries — else its typed reason, empty when it records none.
func endedBecause(reason store.RunEndReason, runErr string) store.RunEndReason {
	if store.EndedBecausePRClosed(&store.Run{EndReason: reason, Error: runErr}) {
		return store.RunEndReasonPRClosed
	}
	return reason
}

// strandsLine is the line naming the runs a rewrite of src strands, the
// census's and the apply's alike: how many and lead, then the runs that
// wait on an answer or a resume (owesResume) with advice, then the others —
// a paused_operator run, a cancelled one with why it ended — named without
// advice. Every run is counted and named; none is dropped. runs are in id
// order.
func strandsLine(src string, runs []strandedRun, lead, advice string) string {
	var owed, stopped []string
	for _, r := range runs {
		name := fmt.Sprintf("%s (%s)", r.id, r.status)
		if r.endedBy != "" {
			name = fmt.Sprintf("%s (%s, %s)", r.id, r.status, r.endedBy)
		}
		if owesResume(r.status) {
			owed = append(owed, name)
		} else {
			stopped = append(stopped, name)
		}
	}
	line := fmt.Sprintf("%s %s: %d run(s) %s", strandsKind, src, len(runs), lead)
	if len(owed) > 0 {
		line += fmt.Sprintf(" — waiting on an answer or a resume: %s; %s", strings.Join(owed, ", "), advice)
	}
	if len(stopped) > 0 {
		line += " — stopped: " + strings.Join(stopped, ", ")
	}
	return line
}

// runDoc is what the step reads of one run document.
type runDoc struct {
	ID        string `bson:"_id"`
	Status    string `bson:"status"`
	BotID     string `bson:"bot_id"`
	Tenant    string `bson:"bot_source_tenant"`
	EndReason string `bson:"end_reason"`
	Error     string `bson:"error"`
}

// stranded is the run d records, as a strands line names it.
func (d runDoc) stranded() strandedRun {
	r := strandedRun{id: d.ID, status: store.RunStatus(d.Status)}
	if r.status == store.RunStatusCancelled {
		r.endedBy = endedBecause(store.RunEndReason(d.EndReason), d.Error)
	}
	return r
}

// readRuns reads the runs a rewrite of the bots keys names strands, from
// runs (the run store's runs collection), or through the runs seam when a
// test sets it.
func (s *Step) readRuns(ctx context.Context, runs botsource.Finder, keys []botKey) (map[botKey][]strandedRun, error) {
	if s.runs != nil {
		return s.runs(ctx, keys)
	}
	return strandedRuns(ctx, runs, keys)
}

// strandedRuns reads, from runs, the live runs of the bots keys names
// whose status admits a resume and that carry a workflow hash (a run
// without one resumes on any source), by bot, each bot's in id order. A
// database without a runs collection reads as no run, and no key reads
// nothing.
func strandedRuns(ctx context.Context, runs botsource.Finder, keys []botKey) (map[botKey][]strandedRun, error) {
	bots := slices.Clone(keys)
	slices.SortFunc(bots, func(a, b botKey) int {
		if c := strings.Compare(a.tenant, b.tenant); c != 0 {
			return c
		}
		return strings.Compare(a.slug, b.slug)
	})
	bots = slices.Compact(bots)
	statuses := make(bson.A, len(strandingStatuses))
	for i, st := range strandingStatuses {
		statuses[i] = string(st)
	}
	nonBlank := bson.D{{Key: "$exists", Value: true}, {Key: "$nin", Value: bson.A{nil, ""}}}
	opts := options.Find().
		SetProjection(bson.D{{Key: "_id", Value: 1}, {Key: "status", Value: 1}, {Key: "bot_id", Value: 1}, {Key: "bot_source_tenant", Value: 1}, {Key: "end_reason", Value: 1}, {Key: "error", Value: 1}}).
		SetSort(bson.D{{Key: "_id", Value: 1}})
	out := map[botKey][]strandedRun{}
	for len(bots) > 0 {
		chunk := bots[:min(len(bots), keysPerRead)]
		bots = bots[len(chunk):]
		named := make(bson.A, len(chunk))
		for i, k := range chunk {
			named[i] = bson.D{{Key: "bot_source_tenant", Value: k.tenant}, {Key: "bot_id", Value: k.slug}}
		}
		filter := bson.D{
			{Key: "deleted_at", Value: bson.D{{Key: "$exists", Value: false}}},
			{Key: "status", Value: bson.D{{Key: "$in", Value: statuses}}},
			{Key: "bot_source_tenant", Value: nonBlank},
			{Key: "bot_id", Value: nonBlank},
			{Key: "workflow_hash", Value: nonBlank},
			{Key: "$or", Value: named},
		}
		if err := readStranded(ctx, runs, filter, opts, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// readStranded adds to out the runs filter reads, by bot.
func readStranded(ctx context.Context, runs botsource.Finder, filter bson.D, opts options.Lister[options.FindOptions], out map[botKey][]strandedRun) error {
	cur, err := runs.Find(ctx, filter, opts)
	if err != nil {
		return fmt.Errorf("dslv8: read the runs a rewrite strands: %w", err)
	}
	defer func() { _ = cur.Close(ctx) }()
	for cur.Next(ctx) {
		var d runDoc
		if err := cur.Decode(&d); err != nil {
			return fmt.Errorf("dslv8: read the runs a rewrite strands: decode: %w", err)
		}
		k := botKey{tenant: d.Tenant, slug: d.BotID}
		out[k] = append(out[k], d.stranded())
	}
	if err := cur.Err(); err != nil {
		return fmt.Errorf("dslv8: read the runs a rewrite strands: %w", err)
	}
	return nil
}
