package scripthost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"

	"github.com/iterion-cloud/iterion/pkg/valuecodec"
)

// ErrInexactValue refuses a structured frame of an Exact run (ADR-181 P9b)
// that a script cannot hold exactly: a script's numbers are JavaScript's
// binary64, so a JSON number crosses into a program losslessly only when the
// number a program reads renders back as the lexeme it was given.
var ErrInexactValue = errors.New("scripthost: a script's binary64 numbers cannot carry this value exactly")

// CarriesExactly reports whether payload, a structured frame handed to a
// program, crosses into it exactly under an Exact run's contract: nil when
// it does, an ErrInexactValue naming the first value that does not
// otherwise. Refusal is the default — a value is carried only when it is
// proved carriable:
//
//   - a string, a boolean and null;
//   - a number in integer form inside the safe range (|n| <= 2^53-1), "-0"
//     excepted, since a program renders it 0;
//   - a number in plain decimal form, no exponent and no trailing zero,
//     whose binary64 value lies in [1e-6, 1e21), where JavaScript renders a
//     number in that form, and renders back as the lexeme;
//   - an object or an array whose members all are.
//
// So 9007199254740993 (past the safe range), 1.10 (rendered 1.1), 1e3
// (rendered 1000) and a payload the exact reading itself refuses (a
// repeated key, invalid Unicode) are refused. Objects are walked in key
// order, so the value named is the same on every run.
func CarriesExactly(ctx context.Context, payload []byte) error {
	value, err := valuecodec.DecodeJSON(ctx, payload)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("%w: %w", ErrInexactValue, err)
	}
	return carriedExactly(value)
}

func carriedExactly(value any) error {
	switch v := value.(type) {
	case nil, bool, string:
		return nil
	case json.Number:
		if jsExactNumber(string(v)) {
			return nil
		}
		return fmt.Errorf("%w: the number %s does not render back as itself in a program", ErrInexactValue, v)
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if err := carriedExactly(v[k]); err != nil {
				return fmt.Errorf("%q: %w", k, err)
			}
		}
		return nil
	case []any:
		for i, item := range v {
			if err := carriedExactly(item); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
		return nil
	}
	return fmt.Errorf("%w: a %T", ErrInexactValue, value)
}

var (
	jsIntegerLexeme  = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	jsFractionLexeme = regexp.MustCompile(`^-?(0|[1-9][0-9]*)\.[0-9]*[1-9]$`)
)

// maxSafeInteger is JavaScript's Number.MAX_SAFE_INTEGER.
const maxSafeInteger = 1<<53 - 1

// jsExactNumber reports whether a program reads the JSON number lexeme as a
// binary64 that renders back as lexeme (CarriesExactly's number rule). For a
// fraction it compares the lexeme with the shortest decimal that round-trips
// the binary64 value, in fixed notation, which is JavaScript's rendering of
// a number in [1e-6, 1e21).
func jsExactNumber(lexeme string) bool {
	switch {
	case jsIntegerLexeme.MatchString(lexeme):
		if lexeme == "-0" {
			return false
		}
		n, err := strconv.ParseInt(lexeme, 10, 64)
		return err == nil && n >= -maxSafeInteger && n <= maxSafeInteger
	case jsFractionLexeme.MatchString(lexeme):
		f, err := strconv.ParseFloat(lexeme, 64)
		if err != nil {
			return false
		}
		magnitude := math.Abs(f)
		return magnitude >= 1e-6 && magnitude < 1e21 && strconv.FormatFloat(f, 'f', -1, 64) == lexeme
	}
	return false
}
