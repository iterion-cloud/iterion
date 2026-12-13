package runtime

import "github.com/iterion-cloud/iterion/pkg/store"

// SubbotChildRefusal types a refusal of a subbot child that a SubbotRunner
// decides before the child's birth and that no retry can change: the child's
// program does not load as a child on this runner — its source does not
// resolve or cannot be read, it does not compile, it nests past the runner's
// depth guard, or it declares what a child may not run with. A retry meets
// the same files, the same depth, the same declarations and the same frozen
// routing, so the refusal wears IR_UNLOADABLE, a code pkg/retrypolicy
// classifies deterministic. The engine records the parent's node failure
// under it and its recovery does not re-run the node; every retry layer above
// the engine reads the same classification: the cloud runner acks the
// delivery and banks the attempt, `iterion run --auto-resume` leaves the run
// failed_resumable, and the dispatcher gives the ticket up instead of
// climbing its retry ladder.
//
// Every SubbotRunner — the cloud runner (pkg/runner), the studio's in-process
// runner (pkg/runview), the CLI's (pkg/cli) and the dispatcher's
// (pkg/dispatcher) — types its structural refusals here, so a bot refused on
// one surface settles the same way on the others.
//
// The text is the refusal's own words, the message followed by its cause, as
// an untyped `message: cause` error reads; the cause stays in the chain for
// errors.Is.
func SubbotChildRefusal(message string, cause error) error {
	return &RuntimeError{Code: store.FailureIRUnloadable, Message: message, Cause: cause}
}
