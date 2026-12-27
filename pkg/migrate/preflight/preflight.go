// Package preflight holds the census items of the v8 cut (v8 L6-02): the
// read-only counts an operator reads, at T-weeks, T-7, T-1 and in the
// window, of what the store still holds that the cut must drain, answer
// or carry. Each item is a migrate.CensusItem, run by `iterion migrate
// epoch --census` beside the steps' censuses, on the same read-only
// Source: a filesystem store through an fs.FS confined to its root, the
// cloud database through migrate.ReadDB. Nothing here writes.
//
// What the census does not reach is named, never counted as zero: an item
// with nothing to count on a backend reports that it does not apply and
// why, naming the read that counts it; a source that is not a run store (a
// root without runs/, a database without a runs collection) fails the
// census. The queue's dead-letter streams, the fleet registry and the
// bucket (scratch banks, the per-run key spaces) are read by the operator
// steps of the runbook (docs/agents/ops/migration-runner.md).
package preflight

import (
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/migrate"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Items returns the v8 cut's census items in report order. An item's id
// never changes once shipped; its version moves when what it counts does.
func Items() []migrate.CensusItem {
	return []migrate.CensusItem{
		runsToDrain{},
		humanQueue{},
		cancelledRuns{},
		forgeGatedRuns{},
		dlqParkedRuns{},
		runReferences{},
		untenantedDocuments{},
		preLineageSessions{},
		orgsAndTeams{},
		memoryEntries{},
		scratchBanks{},
		fleetRegistry{},
	}
}

// The operator reads the report names for what the census handle does not
// reach. Each runs as written in a POSIX shell: cmd/iterion runs them
// against a test server and checks the route they reach.
const (
	// DLQReadCommand reads the first page of the shared dead-letter stream:
	// 200 messages, the largest page the queue answers (pkg/queue/nats pages
	// a larger limit by 50). The server answers one page and the cursor of
	// the next (next_cursor, 0 once the stream is read): the stream is read
	// by running it again with cursor=<next_cursor> until next_cursor is 0.
	// DLQPoolQuery appended to the query reads a dedicated pool's stream.
	DLQReadCommand = "iterion remote api GET '/api/admin/dlq?limit=200&cursor=0'"
	// DLQPoolQuery names a dedicated pool's stream in the DLQ read's query.
	DLQPoolQuery = "&pool=<name>"
	// FleetReadCommand lists the fleet registry.
	FleetReadCommand = "iterion remote api GET /api/admin/fleet"
)

// drains reports whether the cut must drain a run in status s: every
// status that is not terminal, an unknown one included, and
// failed_resumable, which is terminal for polling but resumable by an
// operator, and which the cut's pre-epoch refusal would strand.
func drains(s store.RunStatus) bool {
	return !s.IsTerminal() || s == store.RunStatusFailedResumable
}

// StrandedAtCut reports whether the cut strands a run in status s: one
// not terminal, which the cut must drain, or a terminal one a resume still
// starts from (failed_resumable, cancelled), which the cut's refusal of
// every pre-epoch resume (L6-14) leaves behind. The census of exact births
// holds such a run through HeldAtExactBirths; TierOf names the tier the
// preflight counts each such run in.
func StrandedAtCut(s store.RunStatus) bool {
	return !s.IsTerminal() || s.IsResumable()
}

// HeldAtExactBirths reports whether the census of exact births
// (pkg/migrate/steps/exactbirths, ADR-181 D6) refuses a live run in status
// s: every run the cut strands (StrandedAtCut), whatever the fleet registry
// says, but a cancelled one (TierCancelled). Nobody owes a cancelled run a
// resume: cancelled-runs lists each for L6-14's typed refusal of a pre-epoch
// resume (decision C on #4375, Q6 of #3967). An unknown status is held.
func HeldAtExactBirths(s store.RunStatus) bool {
	tier, _ := TierOf(s)
	return StrandedAtCut(s) && tier != TierCancelled
}

// Tier is where the preflight counts a run the cut strands.
type Tier string

const (
	// TierInFlight: a run still moving (running, queued), drained by the
	// cut (runs-to-drain).
	TierInFlight Tier = "in-flight"
	// TierHumanQueue: a run someone owes an answer or a resume
	// (paused_waiting_human, paused_operator, failed_resumable): the gate
	// at zero before the cut (human-queue, plan amendment A5 and decision C
	// on #4375).
	TierHumanQueue Tier = "human-queue"
	// TierCancelled: a cancelled run, resumable in v7 and lost at the cut:
	// counted by why it ended and listed for L6-14 (cancelled-runs), not
	// gated.
	TierCancelled Tier = "cancelled"
	// TierNone: a run the cut does not strand (finished, failed).
	TierNone Tier = "none"
)

// TierOf is the tier of a run in status s, and false for a status it does
// not name: it has no default, so a status the store adds picks a tier here
// before any tier counts it, and a test ties the tiers to StrandedAtCut over
// store.AllRunStatuses.
func TierOf(s store.RunStatus) (Tier, bool) {
	switch s {
	case store.RunStatusRunning, store.RunStatusQueued:
		return TierInFlight, true
	case store.RunStatusPausedWaitingHuman, store.RunStatusPausedOperator, store.RunStatusFailedResumable:
		return TierHumanQueue, true
	case store.RunStatusCancelled:
		return TierCancelled, true
	case store.RunStatusFinished, store.RunStatusFailed:
		return TierNone, true
	}
	return "", false
}

// inTier reports whether a run in status s counts in tier t.
func inTier(s store.RunStatus, t Tier) bool {
	got, ok := TierOf(s)
	return ok && got == t
}

// statusesIn are the known statuses of tier t: what a Mongo filter narrows
// a tier's read to.
func statusesIn(t Tier) bson.A {
	var out bson.A
	for _, s := range store.AllRunStatuses {
		if inTier(s, t) {
			out = append(out, string(s))
		}
	}
	return out
}

// endReasonKey is the breakdown key of why a cancelled run ended:
// pr_closed whenever store.EndedBecausePRClosed reads it so — the typed
// reason, or the message a run cancelled before the reason was typed
// carries — else its typed reason, "(none)" when it records none.
func endReasonKey(reason store.RunEndReason, runErr string) string {
	switch {
	case store.EndedBecausePRClosed(&store.Run{EndReason: reason, Error: runErr}):
		return "end_reason:" + string(store.RunEndReasonPRClosed)
	case reason == "":
		return "end_reason:(none)"
	}
	return "end_reason:" + string(reason)
}

// notDrainedStatuses are the known statuses drains refuses: what a Mongo
// filter leaves out, so the database applies the same predicate the
// filesystem walk does, unknown statuses included.
func notDrainedStatuses() []string {
	var out []string
	for _, s := range store.AllRunStatuses {
		if !drains(s) {
			out = append(out, string(s))
		}
	}
	return out
}

// statusKey is the breakdown key of a run status.
func statusKey(s store.RunStatus) string {
	if s == "" {
		return "status:(none)"
	}
	return "status:" + string(s)
}

func notApplicable(reason string) migrate.ItemCensus {
	return migrate.ItemCensus{Reason: reason}
}
