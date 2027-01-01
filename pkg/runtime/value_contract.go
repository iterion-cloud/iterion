package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/dsl/expr"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/numeric"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// ErrExactValueRefused refuses a value an Exact run cannot hold without
// changing it: a var or a human answer whose text the exact reading refuses
// (a repeated object key, invalid Unicode, a non-finite number), a loop cap
// that is fractional or past int64. The run never approximates such a value
// and never falls back to its raw text.
var ErrExactValueRefused = errors.New("runtime: the run's exact numeric contract refuses this value")

// valueContract is the numeric contract one execution reads its values
// under (ADR-181 P9), derived from the run's bound value format by
// runValueContract and carried on its runState. Under the exact contract
// (format 2) expressions evaluate in expr.ExactNumeric, var text reads
// through ir.ResolveVarTextExact and JSON text decodes through
// valuecodec.DecodeJSON: a number keeps its lexeme and its integer range
// through the vars, the branches, the loops, the children and the resume,
// and arithmetic that cannot stay exact is refused (expr.ErrInexactArithmetic).
// A declared `float` is binary64 in both formats. The legacy contract
// (format 1) is the reading a run has always had. The zero value is legacy.
type valueContract struct{ exact bool }

// runValueContract derives the contract from the value format ctx binds for
// runID (store.ValueFormatForWrite): exact for format 2, legacy for format 1
// and for a context that binds no run. It is the one place a format selects
// a numeric reading; a site reads its contract, never the format.
func runValueContract(ctx context.Context, runID string) (valueContract, error) {
	format, err := store.ValueFormatForWrite(ctx, runID)
	if err != nil {
		return valueContract{}, err
	}
	return valueContract{exact: format == store.ExactValueFormat}, nil
}

// numericMode is the expression evaluator's mode under c.
func (c valueContract) numericMode() expr.NumericMode {
	if c.exact {
		return expr.ExactNumeric
	}
	return expr.LegacyNumeric
}

// text is s as a run under c holds it (delegate.ValueContract.Text): its bytes
// under the legacy contract, and under the exact one, whose records hold UTF-8
// only, U+FFFD for each byte that starts no UTF-8 sequence.
func (c valueContract) text(s string) string {
	if !c.exact {
		return s
	}
	return valuecodec.ValidText(s)
}

// texts is values with every string and key read by text: values itself, not a
// copy, under the legacy contract and where nothing differs. A map whose text
// started as bytes outside the run (an operator's answers, an error quoted in
// a question) is read here where it enters, so the live value and every record
// agree and no write is refused for a byte.
//
// A host in the same process also hands over Go values (the messages of a chat,
// the runs a watch reports): the record holds decoded JSON, so such a map is
// read as the JSON it encodes to, what a queue would have carried of it. A map
// JSON cannot encode is left as it is, for the codec to refuse.
func (c valueContract) texts(values map[string]any) map[string]any {
	if !c.exact {
		return values
	}
	read, _ := valuecodec.ValidTextValue(values).(map[string]any)
	ctx := context.Background()
	if _, err := valuecodec.EncodeValue(ctx, read); err == nil {
		return read
	}
	raw, err := json.Marshal(read)
	if err != nil {
		return read
	}
	decoded, err := valuecodec.DecodeJSON(ctx, raw)
	if err != nil {
		return read
	}
	object, _ := decoded.(map[string]any)
	return object
}

// readVar reads one var's text, or its launch value, as its declared type.
func (c valueContract) readVar(ctx context.Context, raw any, vt ir.VarType, lookup func(string) string) (any, error) {
	if c.exact {
		return ir.ResolveVarTextExact(ctx, raw, vt, lookup)
	}
	return ir.ResolveVarText(raw, vt, lookup)
}

// exactRefusal reports whether err is the exact reading refusing a value's
// fidelity, or the context ending, as opposed to a declared-type mismatch
// both readings share (an `int` var given "abc").
func exactRefusal(err error) bool {
	return errors.Is(err, valuecodec.ErrInvalidJSON) || errors.Is(err, valuecodec.ErrUnsupportedValue) ||
		errors.Is(err, valuecodec.ErrInvalidFrame) || errors.Is(err, valuecodec.ErrUnsupportedVersion) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// array is coerceToArray under c: the exact contract decodes a collection
// given as JSON text without rounding its numbers. Text that is no JSON
// reads as in a legacy run, and JSON `null` is the empty collection there
// too; JSON text the exact reading cannot hold (a repeated key, invalid
// Unicode) is refused, typed (ErrExactValueRefused). owner names the
// collection's node for the error: `fan_out_each router "r"`, `foreach "f"`.
func (c valueContract) array(ctx context.Context, val any, owner, name, over string) ([]any, error) {
	text, isText := val.(string)
	trimmed := strings.TrimSpace(text)
	if !c.exact || !isText || trimmed == "" || !json.Valid([]byte(trimmed)) {
		return coerceToArray(val, name, over)
	}
	decoded, err := valuecodec.DecodeJSON(ctx, []byte(trimmed))
	if err != nil {
		return nil, fmt.Errorf("%w: %s %q: 'over' %q resolved to a string that is not an exact JSON array: %w", ErrExactValueRefused, owner, name, over, err)
	}
	if decoded == nil {
		return nil, nil
	}
	arr, ok := decoded.([]any)
	if !ok {
		return nil, fmt.Errorf("%s %q: 'over' %q resolved to a string that is not a JSON array: it holds %T", owner, name, over, decoded)
	}
	return arr, nil
}

// answerValue is coerceStringToFieldType under c: the exact contract decodes
// a `json` or `string[]` answer without rounding its numbers, and refuses
// one whose text it cannot hold (ErrExactValueRefused). ok=false leaves the
// raw string in place, as the legacy reading does for text that is no JSON.
func (c valueContract) answerValue(ctx context.Context, field, s string, t ir.FieldType) (any, bool, error) {
	ts := strings.TrimSpace(s)
	if !c.exact || (t != ir.FieldTypeJSON && t != ir.FieldTypeStringArray) || ts == "" || !json.Valid([]byte(ts)) {
		v, ok := coerceStringToFieldType(s, t)
		return v, ok, nil
	}
	v, err := valuecodec.DecodeJSON(ctx, []byte(ts))
	if err != nil {
		return nil, false, fmt.Errorf("%w: answer %q: %w", ErrExactValueRefused, field, err)
	}
	return v, true, nil
}

// loopCap is loopCapInteger under c: the exact contract reads a decimal
// lexeme cap by its exact value, so a fractional or out-of-range cap is
// refused instead of rounding through binary64.
func (c valueContract) loopCap(ctx context.Context, value any) (int, error) {
	if lexeme, ok := value.(json.Number); ok && c.exact {
		n, err := numeric.Read(ctx, lexeme)
		if err != nil {
			return 0, fmt.Errorf("%w: cap %q: %w", ErrExactValueRefused, lexeme, err)
		}
		i, fits, fractional := n.Int64()
		if fractional || !fits {
			return 0, fmt.Errorf("%w: cap %q is not an integer of the int64 range", ErrExactValueRefused, lexeme)
		}
		value = i
	}
	return loopCapInteger(value)
}
