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
// include), in its text where the read error prints it: both are read. The
// bundle a child belongs to is probed the same way — an opener hands up a
// manifest it cannot read rather than compiling the child loose
// (bundle.OpenForWorkflow) — so a probe's transient errno reaches here too.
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
// in its chain, or in its text where a formatted read error puts it
// (printedErrno), which is all a diagnostic keeps of a read error.
func transientOSError(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	for _, errno := range transientOSErrnos {
		if errors.Is(err, errno) || printedErrno(text, errno) {
			return true
		}
	}
	return false
}

// errnoClosers are what follows the errno a read error prints, when the
// text goes on past it: the next error of a joined list (the compiler's
// `; `, errors.Join's new line), the remedy a read refusal appends
// (parser.ReadRefusal's ` — `).
var errnoClosers = []string{"; ", "\n", " — "}

// printedErrno reports whether text carries errno where a formatted
// *fs.PathError (`op path: <errno>`) or *os.SyscallError (`syscall:
// <errno>`) prints it: after `: ` — the path before it is the author's, and
// may end with a space — and closing the text or a segment of it
// (errnoClosers). The same words inside a name an author wrote — an
// include `notes: input/output error.md` that does not exist, a prompt
// named after an errno — go on past them, so a refusal that only spells an
// errno stays IR_UNLOADABLE.
func printedErrno(text string, errno syscall.Errno) bool {
	words := ": " + errno.Error()
	for from := 0; ; {
		i := strings.Index(text[from:], words)
		if i < 0 {
			return false
		}
		start := from + i
		end := start + len(words)
		if start > 0 && closesSegment(text[end:]) {
			return true
		}
		from = start + 1
	}
}

// closesSegment reports whether rest, the text after an errno, ends there
// or opens on one of errnoClosers.
func closesSegment(rest string) bool {
	if rest == "" {
		return true
	}
	for _, c := range errnoClosers {
		if strings.HasPrefix(rest, c) {
			return true
		}
	}
	return false
}
