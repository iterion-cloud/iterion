package expr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/numeric"
)

// NumericMode selects a whole evaluation's numeric contract. It is independent
// of the values returned by its callbacks and does not mutate the parsed AST.
type NumericMode uint8

const (
	LegacyNumeric NumericMode = iota
	ExactNumeric
)

func (st *evalState) exactNumbers() bool { return st.numericMode == ExactNumeric }

func (st *evalState) numberContext() context.Context {
	if st.cancel != nil {
		return st.cancel
	}
	return context.Background()
}

// readNumber charges the unbounded decimal representation before any reader
// validates, normalizes, hashes or compares it. Native numbers have fixed size.
func (st *evalState) readNumber(v any) (numeric.Number, bool, error) {
	if err := st.chargeNumberBytes(v); err != nil {
		return numeric.Number{}, false, err
	}
	n, err := numeric.Read(st.numberContext(), v)
	if errors.Is(err, numeric.ErrNotNumber) {
		return numeric.Number{}, false, nil
	}
	return n, err == nil, err
}

func (st *evalState) chargeNumberBytes(v any) error {
	cost := 1
	if n, ok := v.(json.Number); ok {
		cost = len(n)
	}
	return st.debit(cost)
}

// The lexer accepts leading zeroes in decimal literals. JSON does not. Keep
// their fractional digits verbatim while normalizing only that integer prefix.
func normalizeDecimalLiteral(text string) string {
	i := strings.IndexByte(text, '.')
	if i < 0 {
		return text
	}
	integer := strings.TrimLeft(text[:i], "0")
	if integer == "" {
		integer = "0"
	}
	return integer + text[i:]
}

func (st *evalState) decimalLiteral(text string) (any, error) {
	v := json.Number(text)
	if _, _, err := st.readNumber(v); err != nil {
		return nil, err
	}
	return v, nil
}

func (st *evalState) boolean(v any) (bool, error) {
	if !st.exactNumbers() {
		return truthy(v), nil
	}
	n, ok, err := st.readNumber(v)
	if err != nil {
		return false, err
	}
	if ok {
		return !n.IsZero(), nil
	}
	if s, ok := v.(string); ok {
		if err := st.debit(len(s)); err != nil {
			return false, err
		}
	}
	return truthy(v), nil
}

func (st *evalState) integer(v any) (int64, bool, error) {
	if !st.exactNumbers() {
		n, ok := toInt(v)
		return n, ok, nil
	}
	n, ok, err := st.readNumber(v)
	if err != nil || !ok {
		return 0, false, err
	}
	i, fits, _ := n.Int64()
	return i, fits, nil
}

func (st *evalState) exactEqual(a, b any) (bool, error) {
	an, anOK, err := st.readNumber(a)
	if err != nil {
		return false, err
	}
	bn, bnOK, err := st.readNumber(b)
	if err != nil {
		return false, err
	}
	if anOK || bnOK {
		if !anOK || !bnOK {
			return false, nil
		}
		cmp, err := an.Compare(st.numberContext(), bn)
		return cmp == 0, err
	}
	if as, ok := a.(string); ok {
		if bs, ok := b.(string); ok {
			if err := st.debit(len(as)); err != nil {
				return false, err
			}
			if err := st.debit(len(bs)); err != nil {
				return false, err
			}
		}
	}
	return equals(a, b), nil
}

func (st *evalState) exactBinary(op string, a, b any) (any, error) {
	if op == "==" || op == "!=" {
		eq, err := st.exactEqual(a, b)
		if op == "!=" {
			eq = !eq
		}
		return eq, err
	}
	if op == "<" || op == "<=" || op == ">" || op == ">=" {
		an, aOK, err := st.readNumber(a)
		if err != nil {
			return nil, err
		}
		bn, bOK, err := st.readNumber(b)
		if err != nil {
			return nil, err
		}
		if aOK && bOK {
			cmp, err := an.Compare(st.numberContext(), bn)
			if err != nil {
				return nil, err
			}
			switch op {
			case "<":
				return cmp < 0, nil
			case "<=":
				return cmp <= 0, nil
			case ">":
				return cmp > 0, nil
			default:
				return cmp >= 0, nil
			}
		}
		as, aOK := a.(string)
		bs, bOK := b.(string)
		if !aOK || !bOK {
			return nil, fmt.Errorf("expr: cannot compare %T %s %T", a, op, b)
		}
		if err := st.debit(len(as)); err != nil {
			return nil, err
		}
		if err := st.debit(len(bs)); err != nil {
			return nil, err
		}
		return compare(op, as, bs)
	}
	if op == "+" {
		_, aString := a.(string)
		_, bString := b.(string)
		if aString || bString {
			as, err := st.scalarText(a)
			if err != nil {
				return nil, err
			}
			bs, err := st.scalarText(b)
			if err != nil {
				return nil, err
			}
			return as + bs, nil
		}
	}
	return st.numberArithmetic(op, a, b)
}

// ErrInexactArithmetic refuses, under ExactNumeric, arithmetic whose result
// cannot stay exact: an integer past int64 or an int64 overflow, an operand
// that binary64 does not hold exactly (the decimal 0.1, an integer past 2^53)
// meeting a fraction, and a fractional computation whose exact result binary64
// does not hold (0.5 / 3, 2^53 - 1 + 0.5) or that leaves the finite range.
// Decimal arithmetic is not implemented: a fraction computes only on operands
// and to a result binary64 holds exactly, and the result is its decimal
// lexeme. A native binary float (a declared `float`, run.cost_usd) is binary64
// already: an operation with one rounds as IEEE 754 does, the domain a
// declared `float` chose, and yields a float64.
var ErrInexactArithmetic = errors.New("expr: arithmetic cannot stay exact")

// arithmeticOperand is one operand of an exact computation, in the domain
// chosen before conversion: an int64 (fractional false), or a binary64 value
// that holds the operand exactly or is a native float (fractional true).
type arithmeticOperand struct {
	i          int64
	f          float64
	fractional bool
	native     bool
}

// operand chooses the domain before conversion. A decimal fraction stays
// fractional even if IEEE rounding later makes it an integral float. It
// enters binary64 only when binary64 holds its exact value.
func (st *evalState) operand(v any) (arithmeticOperand, error) {
	n, ok, err := st.readNumber(v)
	if err != nil {
		return arithmeticOperand{}, err
	}
	if !ok {
		return arithmeticOperand{}, fmt.Errorf("expr: expected numeric operand, got %T", v)
	}
	native := n.NativeFloat()
	i, fits, fractional := n.Int64()
	if fits {
		return arithmeticOperand{i: i, native: native}, nil
	}
	if !fractional && !native {
		return arithmeticOperand{}, fmt.Errorf("%w: exact integer is outside int64 arithmetic domain", ErrInexactArithmetic)
	}
	f, finite := n.Float64()
	if !finite {
		return arithmeticOperand{}, fmt.Errorf("%w: number is outside finite IEEE arithmetic domain", ErrInexactArithmetic)
	}
	if !native {
		if err := st.requireBinary64(n, f); err != nil {
			return arithmeticOperand{}, err
		}
	}
	return arithmeticOperand{f: f, fractional: true, native: native}, nil
}

// binary64 is the operand entering a fractional computation: an int64 enters
// only when binary64 holds it exactly (binary64Integer).
func (o arithmeticOperand) binary64() (float64, error) {
	if o.fractional {
		return o.f, nil
	}
	return binary64Integer(o.i)
}

// requireBinary64 refuses a decimal whose binary64 reading f is not its
// exact value: computing on f would approximate it silently.
func (st *evalState) requireBinary64(n numeric.Number, f float64) error {
	back, err := numeric.Read(st.numberContext(), f)
	if err != nil {
		return err
	}
	cmp, err := back.Compare(st.numberContext(), n)
	if err != nil {
		return err
	}
	if cmp != 0 {
		return fmt.Errorf("%w: binary64 does not hold the decimal %v, and decimal arithmetic is not implemented", ErrInexactArithmetic, f)
	}
	return nil
}

// binary64Integer is i entering a float computation, refused when binary64
// does not hold it exactly (past 2^53, i may round).
func binary64Integer(i int64) (float64, error) {
	f := float64(i)
	if f < -0x1p63 || f >= 0x1p63 || int64(f) != i {
		return 0, fmt.Errorf("%w: binary64 does not hold the integer %d", ErrInexactArithmetic, i)
	}
	return f, nil
}

func (st *evalState) numberArithmetic(op string, a, b any) (any, error) {
	x, err := st.operand(a)
	if err != nil {
		return nil, err
	}
	y, err := st.operand(b)
	if err != nil {
		return nil, err
	}
	if !x.fractional && !y.fractional {
		out, err := arith(op, x.i, y.i)
		// arith refuses two integers for a zero divisor or an overflow; the
		// overflow is the result that cannot stay exact.
		zeroDivisor := (op == "/" || op == "%") && y.i == 0
		if err != nil && !zeroDivisor {
			err = fmt.Errorf("%w: %w", ErrInexactArithmetic, err)
		}
		return out, err
	}
	af, err := x.binary64()
	if err != nil {
		return nil, err
	}
	bf, err := y.binary64()
	if err != nil {
		return nil, err
	}
	if op != "+" && op != "-" && op != "*" && op != "/" {
		return nil, fmt.Errorf("expr: %s requires integer operands", op)
	}
	if op == "/" && bf == 0 {
		return nil, fmt.Errorf("expr: float division by zero")
	}
	if !x.native && !y.native {
		return exactFractionResult(op, af, bf)
	}
	var result float64
	switch op {
	case "+":
		result = af + bf
	case "-":
		result = af - bf
	case "*":
		result = af * bf
	default:
		result = af / bf
	}
	if math.IsNaN(result) || math.IsInf(result, 0) {
		return nil, fmt.Errorf("%w: float arithmetic overflow", ErrInexactArithmetic)
	}
	return result, nil
}

// exactFractionResult computes af op bf, two binary64 values that hold their
// operands exactly, on their exact values. The result is the decimal lexeme
// of that exact value, refused when binary64 does not hold it: an IEEE result
// would be its rounding, and a later operation would read the rounding as a
// native float.
func exactFractionResult(op string, af, bf float64) (json.Number, error) {
	x, y := new(big.Rat).SetFloat64(af), new(big.Rat).SetFloat64(bf)
	var r big.Rat
	switch op {
	case "+":
		r.Add(x, y)
	case "-":
		r.Sub(x, y)
	case "*":
		r.Mul(x, y)
	default:
		r.Quo(x, y)
	}
	if _, exact := r.Float64(); !exact {
		return "", fmt.Errorf("%w: binary64 does not hold the exact result of %v %s %v, and decimal arithmetic is not implemented", ErrInexactArithmetic, af, op, bf)
	}
	// A binary64 value's reduced denominator is 2^k: k decimal places spell
	// it exactly.
	return json.Number(r.FloatString(int(r.Denom().TrailingZeroBits()))), nil
}

// negateNumber negates exactly. A decimal lexeme outside int64 negates by its
// text, so -0.1 stays the decimal it reads, never the binary64 near it.
func (st *evalState) negateNumber(v any) (any, error) {
	if lexeme, ok := v.(json.Number); ok {
		n, isNumber, err := st.readNumber(lexeme)
		if err != nil {
			return nil, err
		}
		if !isNumber {
			return nil, fmt.Errorf("expr: cannot negate %T", v)
		}
		i, fits, _ := n.Int64()
		if !fits {
			return negateLexeme(lexeme), nil
		}
		if i == math.MinInt64 {
			return nil, fmt.Errorf("%w: integer negation overflow", ErrInexactArithmetic)
		}
		return -i, nil
	}
	o, err := st.operand(v)
	if err != nil {
		return nil, err
	}
	if o.fractional {
		return -o.f, nil
	}
	if o.i == math.MinInt64 {
		return nil, fmt.Errorf("%w: integer negation overflow", ErrInexactArithmetic)
	}
	return -o.i, nil
}

// negateLexeme flips the sign of a valid JSON number's text.
func negateLexeme(n json.Number) json.Number {
	if strings.HasPrefix(string(n), "-") {
		return n[1:]
	}
	return "-" + n
}
