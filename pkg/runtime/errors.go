package runtime

import (
	"context"
	"errors"
	"fmt"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// ErrorCode categorizes runtime errors for programmatic handling.
//
// It IS the persisted store.FailureCode vocabulary (a type alias, so
// values are interchangeable across the package boundary) — the same
// code the engine classifies with in-process is what lands on
// Run.FailureCode at the store, instead of dying into free text
// (ADR-095). The constants below re-export the store's values under
// the historical runtime names; codes the engine does not emit itself
// (INTERRUPTED, FAIL_NODE, PROCESS_ORPHANED, QUEUE_SCHEMA_MISMATCH)
// live only under their store.Failure* names.
type ErrorCode = store.FailureCode

const (
	ErrCodeNodeNotFound           = store.FailureNodeNotFound
	ErrCodeNoOutgoingEdge         = store.FailureNoOutgoingEdge
	ErrCodeLoopExhausted          = store.FailureLoopExhausted
	ErrCodeBudgetExceeded         = store.FailureBudgetExceeded
	ErrCodeExecutionFailed        = store.FailureExecutionFailed
	ErrCodeWorkspaceSafety        = store.FailureWorkspaceSafety
	ErrCodeResourceRestore        = store.FailureResourceRestore
	ErrCodeTimeout                = store.FailureTimeout
	ErrCodeCancelled              = store.FailureCancelled
	ErrCodeJoinFailed             = store.FailureJoinFailed
	ErrCodeResumeInvalid          = store.FailureResumeInvalid
	ErrCodeScratchNotPortable     = store.FailureScratchNotPortable
	ErrCodeSchemaValidation       = store.FailureSchemaValidation
	ErrCodeExpressionFailed       = store.FailureExpressionFailed
	ErrCodeRateLimited            = store.FailureRateLimited
	ErrCodeUsageLimitBlocked      = store.FailureUsageLimitBlocked
	ErrCodeContextLengthExceeded  = store.FailureContextLengthExceeded
	ErrCodeToolFailedTransient    = store.FailureToolFailedTransient
	ErrCodeToolFailedPermanent    = store.FailureToolFailedPermanent
	ErrCodeNetworkTransient       = store.FailureNetworkTransient
	ErrCodeAuthFailed             = store.FailureAuthFailed
	ErrCodeModelUnavailable       = store.FailureModelUnavailable
	ErrCodeSchemaUnusable         = store.FailureSchemaUnusable
	ErrCodeProviderRequestInvalid = store.FailureProviderRequestInvalid
	ErrCodeCapabilityUnsupported  = store.FailureCapabilityUnsupported
	// Raised when the workflow requested an EXPLICIT sandbox mode
	// (`sandbox: { mode: inline, image/build: … }`) but no
	// container-runtime driver on this host can honour it. Distinct
	// from `sandbox: auto`, which degrades to unsandboxed with a
	// `sandbox_skipped` event when no runtime is present — see
	// resolveAndStartSandbox. #1425.
	ErrCodeSandboxDriverUnavailable = store.FailureSandboxDriverUnavailable
	// Raised at sandbox start for an UNTRUSTED (fork-lane) run whose
	// sandboxed nodes no credential can reach — the per-backend predicate
	// of #1768 (sandbox_credential_admission.go) settled it before the
	// container starts; the undecidable cases warn instead
	// (sandbox_no_credential_warning).
	ErrCodeSandboxCredentialUnreachable = store.FailureSandboxCredentialUnreachable
	// Raised by the same admission for a run stamped to its own credentials
	// (ADR-131 §7) whose node only the pod's environment would fund
	// (ADR-161 decision 7).
	ErrCodeCredentialAmbientRefused = store.FailureCredentialAmbientRefused
	// Raised by the same admission for a node whose only funding is a
	// subscription ITERION_FORBID_SUBSCRIPTION_OAUTH refuses (ADR-161
	// decision 7).
	ErrCodeCredentialSubscriptionForbidden = store.FailureCredentialSubscriptionForbidden
	// Raised for an UNTRUSTED (fork-lane) run whose credential cannot cross
	// the sandbox as a Layer 2 placeholder — a forfait, an SDK-signed key,
	// the launcher's ambient env (the arms, ADR-162 decision 7) — or whose
	// start cannot arm the substitution at all (TLS inspection off, a driver
	// that cannot inspect: sandbox.go's crossing floor).
	ErrCodeSandboxCrossingRefused = store.FailureSandboxCrossingRefused
	// Raised for an UNTRUSTED (fork-lane) run whose only route out is the
	// egress proxy on a driver that cannot enforce a network policy around
	// the container (sandbox.go's network floor, ADR-162 decision 7): the
	// proxy env would be a convention, not a floor.
	ErrCodeSandboxNetworkRefused = store.FailureSandboxNetworkRefused
	// Raised at sandbox start when the image a writable source chose (the
	// platform setting, a workflow, a devcontainer, a launch override) is
	// not admitted by the operator's image policy: not pinned by digest,
	// outside ITERION_SANDBOX_IMAGE_ALLOW, or a `build:`
	// (sandbox_image_policy.go).
	ErrCodeSandboxImageRefused = store.FailureSandboxImageRefused
	// Raised at sandbox start when the run carries attachments and the
	// selected driver can neither bind-mount nor copy their directory in
	// (sandbox_attachments.go). The operator attached the files on purpose;
	// a run that went on without them would read as a run that never had
	// them.
	ErrCodeAttachmentsUndeliverable = store.FailureAttachmentsUndeliverable
	// Raised before a node runs when it names an attachment's path and the
	// run holds that attachment with no path a node can open
	// (attachment_admission.go).
	ErrCodeAttachmentPathUnavailable = store.FailureAttachmentPathUnavailable
	// Raised before the sandbox when a store with no filesystem root did
	// not hand the run's attachments over (materializeAttachments): the
	// run parks resumable, a redelivery fetches again.
	ErrCodeAttachmentsUnfetchable = store.FailureAttachmentsUnfetchable
	// Raised before the first node when the attached bundle declares a
	// `requires.iterion` this build is below (engine_requirement.go).
	ErrCodeBotRequiresNewerEngine = store.FailureBotRequiresNewerEngine
	// Raised when a node's failure leaves a remote effect UNDECIDED — see
	// the AmbiguousEffect interface below.
	ErrCodeAmbiguousEffect = store.FailureAmbiguousEffect
	// Raised when a node's declared grant was REFUSED — a capability the
	// workflow never opted into (#78=A, ADR-151). Deterministic by
	// definition: the same IR meets the same grant on every attempt.
	ErrCodeCapabilityDenied = store.FailureCapabilityDenied
	// Raised when the run refused to book a node's spend: a figure no
	// budget counter can hold (spend_refusal.go). Deterministic: the same
	// output is refused identically on every attempt.
	ErrCodeSpendRefused = store.FailureSpendRefused
)

// AmbiguousEffect is implemented by an error whose operation may or may not
// have taken effect somewhere the engine cannot observe.
//
// It is an INTERFACE rather than a check against a concrete type because the
// engine must not learn what a connector is: any producer of side effects —
// today the connector executor, tomorrow a plugin or a tool adapter — can
// declare an outcome undecided by implementing this, and the recovery
// dispatcher will refuse to guess on its behalf. That is the same seam
// discipline the rest of the engine follows: a new capability implements an
// existing interface instead of adding an arm to the core.
//
// Implementations must return true ONLY when the effect is genuinely unknown.
// Returning true for an ordinary failure parks runs that should have retried;
// returning false for a real ambiguity duplicates side effects, which is the
// costlier direction and the reason this exists.
type AmbiguousEffect interface {
	error
	// AmbiguousEffect reports whether the operation may have taken effect
	// remotely despite the failure.
	AmbiguousEffect() bool
}

// IsAmbiguousEffect reports whether err — or any error it wraps — declares
// its remote effect undecided. It is the ONE reading of the interface, so a
// second call site cannot drift into a different rule. A RuntimeError read
// from a run document also carries this fact in its persisted code.
func IsAmbiguousEffect(err error) bool { return errtrack.IsAmbiguousEffect(err) }

// AmbiguousEffect exposes the durable code through the shared cause seam.
func (e *RuntimeError) AmbiguousEffect() bool { return e != nil && e.Code == ErrCodeAmbiguousEffect }

// CapabilityDenial is implemented by an error whose cause is a REFUSED
// grant: the node named something (a board verb, a host tool) its
// `capabilities:` list does not open. The seam discipline is
// AmbiguousEffect's: an interface any transport can implement — the board's
// native facade today — without the engine learning what the transport is
// (ADR-151), and one reading of it here so no call site drifts into its own
// rule.
//
// The refusal is DETERMINISTIC: the same IR meets the same grant on every
// attempt, so the classifier (pkg/runtime/recovery) fails it terminally
// rather than re-running the node to hear the same no.
type CapabilityDenial interface {
	error
	// CapabilityDenied reports whether the failure is a refused grant.
	CapabilityDenied() bool
}

// IsCapabilityDenial reports whether err — or any error it wraps — is a
// refused grant. A RuntimeError carrying the persisted code answers too, so
// a denial reloaded from a run document classifies the same.
func IsCapabilityDenial(err error) bool {
	var denial CapabilityDenial
	if errors.As(err, &denial) && denial.CapabilityDenied() {
		return true
	}
	var rt *RuntimeError
	if errors.As(err, &rt) && rt != nil && rt.Code == ErrCodeCapabilityDenied {
		return true
	}
	return false
}

// RuntimeError is a structured error carrying a machine-readable code,
// the node where the error occurred, and a human-friendly hint for
// resolution. It implements the error interface and can wrap an
// underlying cause.
type RuntimeError struct {
	Code    ErrorCode // machine-readable error category
	Message string    // human-readable description
	NodeID  string    // node where the error originated (may be empty)
	Hint    string    // suggested resolution for the user
	Cause   error     // underlying error (may be nil)
	// Quotes is the error Message quotes whole (may be nil), named when the
	// Cause is not that error but something its chain carries — a fan-out
	// join quoting the branch error it settles on, with the sentinel or the
	// loop decline that error carries as its Cause — or something that
	// carries it: an identical tool failure quoting the node's failure, with
	// the verdict that wraps that failure as its Cause. Error() reads it to
	// keep out of the tail what the quote already prints. Error() passes it
	// to errors.Is as the target, so it compares safely with ==: a struct
	// error whose field holds an uncomparable value panics there.
	Quotes error
	// AlsoNeedsForce marks a refusal of its own consent that also names a
	// change only --force accepts (WithSourceChange,
	// WithArtifactContractChange): the resume needs both.
	AlsoNeedsForce bool
}

// Error prints the code, the message, the node and the cause's text — once.
// A message that ends by quoting its cause (a node failure's
// `node "x" execution failed: <cause>`, a subbot node's
// `subbot "x" (source "y"): <child's error>`), that is the cause's text, or
// that quotes an error (Quotes) whose chain carries the cause and whose text
// prints it (a fan-out join quoting its branch's error, with the sentinel
// that error carries as its cause) keeps the cause out of the tail: printing
// it again would repeat the text at every level of a nested chain, a subbot
// tree carrying its leaf's words 2^depth times and a tree of fan-outs its
// sentinel once per level. A message that quotes an error (Quotes) the cause
// carries and prints as a quote (an identical tool failure quoting the
// node's failure, with the verdict wrapping it as its cause) keeps only the
// cause's own words in the tail (causeBeyondQuote). A cause whose text the
// message names only by coincidence — elsewhere in the message, inside a
// word, or in a quoted error whose chain does not carry it and that it does
// not carry — is printed whole. The cause stays in the chain through Unwrap
// either way.
func (e *RuntimeError) Error() string {
	s := fmt.Sprintf("[%s] %s", e.Code, e.Message)
	if e.NodeID != "" {
		s += fmt.Sprintf(" (node: %s)", e.NodeID)
	}
	if e.Cause != nil {
		if tail, printed := e.causeTail(); printed {
			s += ": " + tail
		}
	}
	return s
}

// causeTail is what Error() prints of e.Cause after the message and the node,
// and whether it prints anything: nothing when the message already prints
// the cause (messageQuotesCause), the cause's words beyond the quote when the
// cause carries the error the message quotes (causeBeyondQuote), the cause's
// whole text otherwise.
func (e *RuntimeError) causeTail() (string, bool) {
	cause := fmt.Sprint(e.Cause)
	if e.messageQuotesCause(cause) {
		return "", false
	}
	if rest, ok := e.causeBeyondQuote(cause); ok {
		return rest, rest != ""
	}
	return cause, true
}

// messageQuotesCause reports whether the message already prints cause, the
// text of e.Cause: as its own tail, `...: <cause>`, as its whole text, or
// inside the error it quotes whole (Quotes) when the message prints that
// error's text (printsQuote), that error's chain carries e.Cause and its text
// prints cause as a quote (quotesErrorText).
func (e *RuntimeError) messageQuotesCause(cause string) bool {
	if e.Message == cause || strings.HasSuffix(e.Message, ": "+cause) {
		return true
	}
	if e.Quotes == nil || cause == "" || !errors.Is(e.Quotes, e.Cause) {
		return false
	}
	quoted := fmt.Sprint(e.Quotes)
	return printsQuote(e.Message, quoted) && quotesErrorText(quoted, cause)
}

// causeBeyondQuote is cause, the text of e.Cause, without the text of the
// error the message quotes (Quotes): the words the cause adds to what the
// message already prints, joined where the quote stood — a tail the quote's
// line ends carries no trailing break, and one it opens, after empty lines
// at most, no leading break. ok is false — the cause is printed whole —
// unless e.Cause's chain carries Quotes, the message prints Quotes' text
// (printsQuote), and the cause prints that text as a quote (quoteIndex): a
// cause that holds the quoted words by coincidence, inside other words or
// without wrapping the quoted error, keeps them, and so does a cause whose
// quoted words the message holds only inside its own.
func (e *RuntimeError) causeBeyondQuote(cause string) (rest string, ok bool) {
	if e.Quotes == nil || !errors.Is(e.Cause, e.Quotes) {
		return "", false
	}
	quoted := fmt.Sprint(e.Quotes)
	if quoted == "" || !printsQuote(e.Message, quoted) {
		return "", false
	}
	start, found := quoteIndex(cause, quoted)
	if !found {
		return "", false
	}
	before, after := cause[:start], cause[start+len(quoted):]
	introduced := false
	if b, cut := strings.CutSuffix(before, ": "); cut {
		before, introduced = b, b != ""
	}
	if !introduced {
		// The quote opened the cause or one of its lines (errors.Join's
		// separator): what follows it stands on its own, on that line.
		if a, cut := strings.CutPrefix(after, ": "); cut {
			after = a
		} else {
			after = strings.TrimPrefix(strings.TrimPrefix(after, "\n"), " ")
		}
	}
	// When the quote ends the cause, its line loses its break; when only
	// empty lines precede the quote, the breaks that lead what follows it go
	// too, and the space after them as in the branch above.
	if after == "" {
		before = strings.TrimRight(before, "\n")
	}
	if strings.Trim(before, "\n") == "" {
		before, after = "", strings.TrimPrefix(strings.TrimLeft(after, "\n"), " ")
	}
	return before + after, true
}

// printsQuote reports whether text prints quoted with no word rune glued to
// it: a quote whose first or last rune is a word rune is not printed where
// text holds it only inside a longer word (`exit 1` in `exit 10`, in
// `exit 1.5`, in `exit 1_000`, `boom` in `boom-box`); a bracket, a space or a
// colon around it is a boundary.
func printsQuote(text, quoted string) bool {
	for from := 0; ; {
		i := strings.Index(text[from:], quoted)
		if i < 0 {
			return false
		}
		start := from + i
		end := start + len(quoted)
		first, _ := utf8.DecodeRuneInString(quoted)
		last, _ := utf8.DecodeLastRuneInString(quoted)
		prev, _ := utf8.DecodeLastRuneInString(text[:start])
		next, _ := utf8.DecodeRuneInString(text[end:])
		gluedBefore := isWordRune(first) && isWordRune(prev)
		gluedAfter := isWordRune(last) && isWordRune(next)
		if !gluedBefore && !gluedAfter {
			return true
		}
		from = start + 1
	}
}

// isWordRune reports whether r is a rune a word is made of: a letter, a
// digit, a dot, an underscore, a hyphen or a combining mark — `exit 1.5`,
// `exit 1_000`, `boom-box` and `boom` under a combining accent are each one
// word, and the quote they hold is not printed. A sentence's closing dot
// glued to a quote (`failed: boom.`) is read the same way: the cause is
// printed again, never lost.
func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '_' || r == '-' || unicode.Is(unicode.Mn, r)
}

// quotesErrorText reports whether text prints cause as a quote (quoteIndex).
func quotesErrorText(text, cause string) bool {
	_, found := quoteIndex(text, cause)
	return found
}

// quoteIndex is where text first prints quoted where an error chain prints a
// wrapped error: at the start of the text or after `: ` (or a line break,
// errors.Join's separator), and followed by the end of the text, by `: `, by
// ` (` — a RuntimeError's ` (node: x)` — or by a line break. It reports false
// when text holds quoted only inside other words.
func quoteIndex(text, quoted string) (int, bool) {
	for from := 0; ; {
		i := strings.Index(text[from:], quoted)
		if i < 0 {
			return 0, false
		}
		start := from + i
		end := start + len(quoted)
		before, after := text[:start], text[end:]
		if (before == "" || strings.HasSuffix(before, ": ") || strings.HasSuffix(before, "\n")) &&
			(after == "" || strings.HasPrefix(after, ": ") || strings.HasPrefix(after, " (") || strings.HasPrefix(after, "\n")) {
			return start, true
		}
		from = start + 1
	}
}

func (e *RuntimeError) Unwrap() error { return e.Cause }

// Remedy is what a record of a failure or a refusal tells the operator to do
// about it: the hint of the RuntimeError the error carries, and whether a
// resume needs --force besides. Error() leaves the hint out, so every
// operator-facing record — the run document's error, run_failed,
// run_retry_skipped, the HTTP refusal — reads it here instead of composing a
// remedy of its own.
type Remedy struct {
	Hint           string
	AlsoNeedsForce bool
}

// ErrResumeSuperseded is a resume whose run was queued again after its
// delivery was published: the newer resume's own delivery runs it, with its
// own answers and consents. Nothing of this resume happened — no answer
// recorded, no claim — and there is nothing to retry.
var ErrResumeSuperseded = errors.New("runtime: resume superseded — the run was queued again after this delivery was published")

// ErrAdmissionStopped means a concurrent execution-state change invalidated
// this admission before it could save a verdict. The invocation executed
// nothing and must not overwrite, finalize or account for the replacement row.
// A plain admission stop acknowledges the delivery.
var ErrAdmissionStopped = errors.New("runtime: admission stopped by a concurrent execution-state change")

// ErrStartHasCheckpoint stops a launch that would replay a saved cursor
// from the entry. A queue delivery can retry adoption under a fresh lease.
var ErrStartHasCheckpoint = fmt.Errorf("%w: run already has a checkpoint", ErrAdmissionStopped)

// RemedyOf is the remedy err carries: its RuntimeError's hint, else the one
// its chain's typed refusal names under that error's code (a provider's, a
// run fork replay's), else the one that code names (CodeRemedy). Every record
// of a failure reads it: the run document, run_failed, and the runner's
// run_retry_skipped. Zero when err carries no RuntimeError.
func RemedyOf(err error) Remedy {
	var rt *RuntimeError
	if !errors.As(err, &rt) || rt == nil {
		return Remedy{}
	}
	if rt.Hint == "" {
		if hint := ProviderRefusalRemedy(err, rt.Code); hint != "" {
			return Remedy{Hint: hint}
		}
		if rt.Code == ErrCodeProviderRequestInvalid {
			return Remedy{Hint: ProviderRequestRemedy(err)}
		}
		if rt.Code == ErrCodeResumeInvalid {
			if hint := ForkReplayRemedy(err); hint != "" {
				return Remedy{Hint: hint}
			}
		}
		return CodeRemedy(rt.Code)
	}
	return Remedy{Hint: rt.Hint, AlsoNeedsForce: rt.AlsoNeedsForce}
}

// CodeRemedy is the remedy a failure code names on its own, for a record that
// kept the code but not the error (a run document read back). A code whose
// remedy is a consent of its own — SCRATCH_NOT_PORTABLE, which --force never
// gives — is never left to a writer's generic advice. Zero for every other
// code.
func CodeRemedy(code ErrorCode) Remedy {
	if code == ErrCodeScratchNotPortable {
		return Remedy{Hint: scratchLossHint}
	}
	return Remedy{}
}

// Annotate is text, a record's rendering of the failure, followed by the
// hint: a run document keeps a single error string, which a reader that
// bounds it clips on the failure's text (store.ClipRunError).
func (r Remedy) Annotate(text string) string {
	if r.Hint == "" {
		return text
	}
	return text + store.RunErrorHintSeparator + r.Hint
}

// Record puts the remedy in an event's data under the keys the HTTP refusal
// answers with: hint, and also_needs_force when --force is needed too.
func (r Remedy) Record(data map[string]any) {
	if r.Hint != "" {
		data["hint"] = r.Hint
	}
	if r.AlsoNeedsForce {
		data["also_needs_force"] = true
	}
}

// OperatorMessage is err's text as an operator-facing record carries it:
// Error() followed by the remedy err names.
func OperatorMessage(err error) string {
	if err == nil {
		return ""
	}
	return RemedyOf(err).Annotate(err.Error())
}

// ---------------------------------------------------------------------------
// Recovery dispatch surface
// ---------------------------------------------------------------------------

// RecoveryActionKind enumerates how the engine should handle a node
// failure.
type RecoveryActionKind int

const (
	RecoveryRetrySameNode RecoveryActionKind = iota
	// RecoveryCompactAndRetry: the engine asks the executor to drop
	// older conversation turns first; falls back to a plain retry when
	// the executor does not implement Compactor.
	RecoveryCompactAndRetry
	// RecoveryPauseForHuman writes a synthetic interaction so the run
	// is resumable via `iterion resume --answers-file`.
	RecoveryPauseForHuman
	// RecoveryFailTerminal still produces a checkpoint (failRunWithCheckpoint),
	// just no further retries.
	RecoveryFailTerminal
)

// RecoveryAction is the engine-facing decision returned by a
// RecoveryDispatch. The zero value (RecoveryRetrySameNode with no
// delay, no attempts left) is safe to apply.
type RecoveryAction struct {
	Kind         RecoveryActionKind
	Delay        time.Duration
	AttemptsLeft int
	Reason       string
}

// RecoveryDispatch is the callback consulted by the engine when a node
// execution returns an error. The engine passes a `priorAttempts`
// resolver so the dispatcher can classify the error first and only
// then look up the per-class attempt count — avoiding a redundant
// double-call. Implementations classify, look up the recipe, and
// return the action together with the matched ErrorCode (so the
// engine can bucket attempt counts on runState).
//
// Implementations live in runtime/recovery so they don't cycle back
// into runtime; this signature is the only contract the engine cares
// about.
type RecoveryDispatch func(ctx context.Context, err error, priorAttempts func(ErrorCode) int) (RecoveryAction, ErrorCode)

// Compactor is an optional executor capability surfaced for
// RecoveryCompactAndRetry. Backends that can drop older conversation
// turns (e.g. claw's ConversationLoop.Compact) implement it
// structurally; the engine falls back to a plain retry when the
// underlying executor does not. Compact may return
// model.ErrCompactionUnsupported to signal an architectural no-op
// without alarming the operator.
type Compactor interface {
	Compact(ctx context.Context, nodeID string) error
}

// ErrCompactionUnsupported is re-exported from the model package so
// runtime callers can match on it without importing model directly.
// This is a const alias — the canonical sentinel lives in model/.
var ErrCompactionUnsupported = model.ErrCompactionUnsupported

// LoopDeclined is the cause a death with no edge left carries when the
// engine had declined a loop edge at that node: Reason is the decline's —
// `loop_out_of_fuel`, `liveness_stall`, `loop_budget_guard`, the word the
// budget_warning of the decline says, or `loop_cap`, a bounded loop's cap,
// which no event says: it is the program's design, carried by the error
// alone. A reader of the error tells a ceiling the run's shapes imposed
// (Ceiling) from the program's own dead end by it, without reading the
// event stream, whose order across the trunk and the branches is no fact.
type LoopDeclined struct {
	Loop, Reason string
}

func (d *LoopDeclined) Error() string {
	return fmt.Sprintf("loop %q declined (%s)", d.Loop, d.Reason)
}

// CeilingReason says a loop decline's reason is the run's circumstances' —
// the liveness monitor on unchanging outputs, the budget guard, an
// unbounded loop out of fuel, a simulation's own crossing bound
// (SimulationLoopCrossingsDecline) — rather than the program's: a bounded
// loop declined at its cap (`loop_cap`) is the shape C145 names, a death
// when nothing else matches. The one place the split is made; a reader of
// the run's end (the dry run's ceiling) asks it here.
func CeilingReason(reason string) bool {
	switch reason {
	case "liveness_stall", "loop_budget_guard", "loop_out_of_fuel", SimulationLoopCrossingsDecline:
		return true
	}
	return false
}

// Ceiling says the decline was the run's circumstances' (CeilingReason).
func (d *LoopDeclined) Ceiling() bool { return CeilingReason(d.Reason) }

// ForkReplayRemedy is the remedy of the run fork replay refusal err's chain
// carries (model.ForkReplayRefusal), by what was refused; "" when it carries
// none. The refusal spends the pinned conversation (dropRefusedRestartPin),
// so any later execution runs the node from its prompt and redoes the
// parent's work before the fork point: an operator's choice, never iterion's.
func ForkReplayRemedy(err error) string {
	if !model.IsForkReplayRefusal(err) {
		return ""
	}
	const byHand = "or resume this run by hand to run the node again from its prompt, redoing the parent's work before the fork point — iterion will not retry this by itself"
	switch model.ForkReplayRefusalKindOf(err) {
	case model.ForkReplayConversation:
		return "the conversation the run fork pins at this turn does not replay as is: fork the parent again at another turn of the node, " + byHand
	case model.ForkReplayCommandTool:
		return "a run fork cannot carry the workspace command narrowing of a node that holds the `command` tool, at any of its turns: fork the parent at another node, " + byHand
	case model.ForkReplayPersistedSession:
		return "a `session: persist` node resumes only on a pending call, which a run fork's conversation never holds, at any of its turns: fork the parent at another node, " + byHand
	default:
		return "the run fork's replay was refused: fork the parent again elsewhere, " + byHand
	}
}

// ProviderRequestRemedy keeps the provider's explanation available to an
// operator changing the request, bounded before reaching persisted hints.
func ProviderRequestRemedy(err error) string {
	return "fix the provider request parameters before resuming; provider refused: " + iterlog.Truncate(providerParameterCause(err), 2048)
}
