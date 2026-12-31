package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// runExecutionContext returns the context a run read through the read door
// goes on to execute under, from the bound context the door returned and ctx,
// the context the read was made from. A run under the incarnation data protocol
// keeps the binding: it refuses every unbound write. A protocol-0 run carries
// its value format alone, as a run born legacy does
// (store.LaunchBirthInvocation): the engine reads other runs under the same
// context, and a data binding would refuse them. pkg/dispatcher holds the same
// rule for the runs it executes.
func runExecutionContext(ctx, bound context.Context, run *store.Run) (context.Context, error) {
	if run.DataProtocol != store.HistoricalRunData {
		return bound, nil
	}
	return store.BindRunValueFormat(ctx, run)
}

// deletionBegunError refuses, for an operator, a run whose deletion has begun
// and has not finished. It says so in one sentence, and stays a
// store.ErrRunDeleted for a caller that classifies it. It names no command that
// finishes the deletion: `iterion runs prune` does it at its usual horizon, and
// a shorter one takes the markers of every deleted run away, which are what
// stops an engine that still works on one.
type deletionBegunError struct{ runID, refused string }

func (e *deletionBegunError) Error() string {
	return fmt.Sprintf("run %s is being deleted (its deletion has begun and has not finished): %s", e.runID, e.refused)
}

// finishDeletionsCommand finishes the deletions of store s that stopped over an
// hour ago and prunes no other run: --older-than ages the ended runs with the
// deletions, and --keep-last spares them.
func finishDeletionsCommand(s store.RunStore) string {
	root := s.Root()
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return "iterion runs prune --older-than 1h --keep-last 1000000 --store-dir " + shellQuote(root)
}

func (e *deletionBegunError) Unwrap() error { return store.ErrRunDeleted }

// deletionBegun answers a failed read of run runID through the read door: the
// refusal to show when the run's record still stands beside its deletion
// marker, nil for any other failure, a finished deletion included. refused says
// what the command does not do, and what to do instead.
func deletionBegun(s store.RunStore, runID string, err error, refused string) error {
	if !errors.Is(err, store.ErrRunDeleted) {
		return nil
	}
	if _, serr := os.Stat(runDocumentPath(s, runID)); serr != nil {
		return nil
	}
	return &deletionBegunError{runID: runID, refused: refused}
}

func runDocumentPath(s store.RunStore, runID string) string {
	return filepath.Join(s.Root(), store.FSRunsDir, runID, store.FSRunDocument)
}

// deletedRunMayStillWork reports whether an engine may still work on run runID,
// which the read door refused with store.ErrRunDeleted. The marker is no proof
// that none does: a resume can take the run between a delete's check of its
// status and its marker, and a delete may check no status at all. The marker
// refuses every later write, so the record keeps the status it had when
// the marker was planted. The run may still work when:
//   - its record does not read as ended or paused. A pause is over: answering it
//     needs a resume, which the marker refuses;
//   - its run lock is held, by an engine that has not claimed the run yet, or a
//     probe of it fails, which proves nothing. Without a lock file there is no
//     probe: it would create one beside the tombstone.
//
// pkg/dispatcher decides the same way before it launches a run on a ticket.
func deletedRunMayStillWork(ctx context.Context, s store.RunStore, runID string) bool {
	raw, err := os.ReadFile(runDocumentPath(s, runID))
	if err == nil {
		var record struct {
			Status store.RunStatus `json:"status"`
		}
		if json.Unmarshal(raw, &record) != nil || !record.Status.IsTerminal() && !record.Status.IsPaused() {
			return true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return true
	}
	if _, err := os.Stat(filepath.Join(s.Root(), store.FSRunsDir, runID, ".lock")); errors.Is(err, os.ErrNotExist) {
		return false
	}
	lock, err := store.LockRunForProbe(ctx, s, runID)
	if err != nil {
		return true
	}
	_ = lock.Unlock()
	return false
}
