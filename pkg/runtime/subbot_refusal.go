package runtime

import (
	"errors"
	"fmt"
	"strings"
	"syscall"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// SubbotChildRefusal types a refusal of a subbot child that a SubbotRunner
// decides before the child's birth and that no retry can change: the child's
// program does not load as a child on this runner — its source does not
// resolve out of a tree no one rewrites under the run or cannot be read, it
// does not compile, it nests past the runner's depth guard, or it declares
// what a child may not run with. A retry meets the same files, the same
// depth, the same declarations and the same frozen routing, so the refusal
// wears IR_UNLOADABLE, a code pkg/retrypolicy classifies deterministic. Every
// retry layer reads that classification: the cloud runner acks the delivery
// and banks the attempt, `iterion run --auto-resume` leaves the run
// failed_resumable, and the dispatcher, when its failed_state names a state,
// moves the ticket there instead of climbing its retry ladder.
//
// A cause carrying a transient OS error (transientOSErrnos: descriptors or
// memory exhausted, an interrupted or would-block call, an I/O error, a stale
// NFS handle) is not a fact of the child's program: a retry may read the
// same files cleanly. Such a refusal stays the untyped `message: cause`
// error, which the retry layers re-drive. The cause carries the errno in its
// chain or, where the DSL loader or the compiler flattens a read error into
// a diagnostic (a fragment or the main file read by pkg/dsl/unit, a prompt
// include), in its text: both are read.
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
	if transientOSError(cause) {
		return fmt.Errorf("%s: %w", message, cause)
	}
	return &RuntimeError{Code: store.FailureIRUnloadable, Message: message, Cause: cause}
}

// transientOSErrnos are the OS errors a read of a child's files can meet
// without the files being at fault: the next attempt may not meet them.
var transientOSErrnos = []syscall.Errno{
	syscall.EMFILE, syscall.ENFILE, syscall.ENOMEM, syscall.EAGAIN,
	syscall.EINTR, syscall.EIO, syscall.ESTALE,
}

// transientOSError reports whether err carries a transientOSErrnos entry:
// in its chain, or in its text where a formatted *fs.PathError puts it —
// `op path: <errno text>` — which is all a diagnostic keeps of a read error.
// A structural refusal whose words merely contain that text stays untyped
// too: the retry layers re-drive it, and it fails the same way again.
func transientOSError(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	for _, errno := range transientOSErrnos {
		if errors.Is(err, errno) || strings.Contains(text, ": "+errno.Error()) {
			return true
		}
	}
	return false
}
