package delegate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// ValueContract is the numeric contract a run's values cross a backend or a
// sandbox under (ADR-181 P9b): the backend-side twin of the runtime's value
// contract, derived from the same bound format. Under the exact contract
// (an Exact run, format 2) a JSON value a backend reads — a tool node's
// stdout, claw's answer, the sandboxed runner's result and relays — decodes
// through valuecodec.DecodeJSON: a number keeps its lexeme and its integer
// range (json.Number), and a JSON text the exact reading cannot hold (a
// repeated key, invalid Unicode) is refused (ErrExactValueRefused). What a
// program printed is bytes before it is text: a byte that is no UTF-8 reads
// there as U+FFFD, as in a legacy run, and refuses nothing (DecodePrinted,
// Text). The legacy contract (format 1) is the reading a run has always had.
// The zero value is legacy.
//
// It is derived at each model executor entry the runtime calls — a node's
// execution, a review gate's companion, an interaction model's answers
// (RunValueContract) — frozen with an output-correction handle for its
// rounds, carried on the context inside a process (WithValueContract) and on
// the task across the backend boundary (Task.Values) and the sandbox wire
// (the exact task frame, IOTask).
type ValueContract struct{ exact bool }

// ExactValueContract is the contract of an Exact run.
func ExactValueContract() ValueContract { return ValueContract{exact: true} }

// Exact reports whether c is the exact contract.
func (c ValueContract) Exact() bool { return c.exact }

// String names the contract for logs and errors.
func (c ValueContract) String() string {
	if c.exact {
		return "exact"
	}
	return "legacy"
}

// RunValueContract derives the contract from the value format ctx binds for
// runID (store.ValueFormatForWrite), the read runtime.runValueContract makes:
// exact for format 2, legacy for format 1 and for a context that binds no
// run. A context bound to another run than runID is refused
// (store.ErrValueFormatChanged), never read as legacy.
func RunValueContract(ctx context.Context, runID string) (ValueContract, error) {
	format, err := store.ValueFormatForWrite(ctx, runID)
	if err != nil {
		return ValueContract{}, err
	}
	return ValueContract{exact: format == store.ExactValueFormat}, nil
}

type valueContractKey struct{}

// WithValueContract returns ctx carrying c: every read below it in this
// process — the claw generation, the tool node's stdout, an MCP call's
// arguments and result, the script host's frames — decodes under c.
func WithValueContract(ctx context.Context, c ValueContract) context.Context {
	return context.WithValue(ctx, valueContractKey{}, c)
}

// ValueContractFrom is the contract ctx carries; legacy when it carries none.
func ValueContractFrom(ctx context.Context) ValueContract {
	if ctx == nil {
		return ValueContract{}
	}
	c, _ := ctx.Value(valueContractKey{}).(ValueContract)
	return c
}

// ErrExactValueRefused refuses a value an Exact run cannot carry across a
// backend or a sandbox without changing it: a JSON text whose exact reading
// fails (a repeated object key, invalid Unicode), a structured frame the
// script host's binary64 numbers cannot hold. The value is never rounded nor
// read as its raw text.
var ErrExactValueRefused = errors.New("backend: the run's exact numeric contract refuses this value")

// CapabilityExactValues is the capability an ErrCapabilityUnsupported names
// when a backend or a sandbox image cannot carry an Exact run's values.
const CapabilityExactValues = "an Exact run's values (ADR-181: numbers keep their lexeme and integer range)"

// exactValuesBackend is the capability of a backend that reads its output
// under the task's value contract (Task.Values): a `CarriesExactValues() bool`
// method answering true, which a backend implements to opt in. A backend
// that does not — claude_code, frozen by ADR-178, and every CLI-agent
// backend whose SDK decodes the answer into binary64 before iterion reads
// it — is refused an Exact run's task before it runs
// (ErrCapabilityUnsupported).
type exactValuesBackend interface {
	CarriesExactValues() bool
}

// CarriesExactValues reports whether b reads an Exact run's values exactly.
func CarriesExactValues(b Backend) bool {
	exact, ok := b.(exactValuesBackend)
	return ok && exact.CarriesExactValues()
}

// DecodeObject reads data as one JSON object under c. ok is false where the
// legacy reading (json.Unmarshal into a map) fails — text that is no JSON,
// JSON of another kind — so a caller keeps its own answer for it; a JSON
// null is (nil, true), as there. Under the legacy contract it is that
// reading, byte for byte. Under the exact contract, an object the exact
// reading cannot hold (a repeated key, invalid Unicode) is refused
// (ErrExactValueRefused) rather than read as text, and a number the legacy
// reading cannot hold as a float64 (1e400) keeps its lexeme. JSON of another
// kind is no object under the exact contract either, and is not read: what
// the caller keeps for it (a text wrapper) holds its bytes as they are.
func (c ValueContract) DecodeObject(ctx context.Context, data []byte) (object map[string]any, ok bool, err error) {
	if !c.exact {
		if json.Unmarshal(data, &object) != nil {
			return nil, false, nil
		}
		return object, true, nil
	}
	return exactObject(ctx, data, valuecodec.DecodeJSON)
}

// DecodePrinted is DecodeObject for what a program printed, which is bytes
// before it is text. Under the exact contract a byte that starts no UTF-8
// sequence reads as U+FFFD, as the legacy reading has it, and refuses nothing
// (valuecodec.DecodeJSONText). Under the legacy contract it is DecodeObject.
func (c ValueContract) DecodePrinted(ctx context.Context, stdout []byte) (object map[string]any, ok bool, err error) {
	if !c.exact {
		return c.DecodeObject(ctx, stdout)
	}
	return exactObject(ctx, stdout, valuecodec.DecodeJSONText)
}

// Text is s as a run under c holds it. A legacy run holds its bytes. An Exact
// run's records hold UTF-8 only, so it holds the text a legacy record reads
// back: each byte that starts no UTF-8 sequence is U+FFFD
// (valuecodec.ValidText). A value whose text starts as bytes is read here
// where it enters the run, so the live value and every record agree.
func (c ValueContract) Text(s string) string {
	if !c.exact {
		return s
	}
	return valuecodec.ValidText(s)
}

// exactObject is the exact arm of DecodeObject and DecodePrinted, which differ
// by decode alone.
func exactObject(ctx context.Context, data []byte, decode func(context.Context, []byte) (any, error)) (object map[string]any, ok bool, err error) {
	if !json.Valid(data) {
		return nil, false, nil
	}
	// Valid JSON opens, past its whitespace, on the byte that names its kind.
	if kind := bytes.TrimLeft(data, " \t\r\n")[0]; kind != '{' && kind != 'n' {
		return nil, false, nil
	}
	value, err := decode(ctx, data)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, false, cerr
		}
		return nil, false, fmt.Errorf("%w: %w", ErrExactValueRefused, err)
	}
	if value == nil {
		return nil, true, nil
	}
	object, ok = value.(map[string]any)
	return object, ok, nil
}

// DecodeValue reads data as one JSON value of any kind under c: under the
// legacy contract json.Unmarshal into an interface, under the exact contract
// valuecodec.DecodeJSON, its failure refused (ErrExactValueRefused).
func (c ValueContract) DecodeValue(ctx context.Context, data []byte) (any, error) {
	if !c.exact {
		var value any
		if err := json.Unmarshal(data, &value); err != nil {
			return nil, err
		}
		return value, nil
	}
	value, err := valuecodec.DecodeJSON(ctx, data)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, fmt.Errorf("%w: %w", ErrExactValueRefused, err)
	}
	return value, nil
}
