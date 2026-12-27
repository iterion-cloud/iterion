package agora

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"
)

// maxDepth is how deep a body may nest: its own object is level 1.
const maxDepth = 32

// maxNumber is the largest number every JSON reader holds exactly.
const maxNumber = 1<<53 - 1

// object is a JSON object whose fields are all different.
type object map[string]any

// parseStrict reads one JSON document under the contract's rules for every
// body. encoding/json forgives what they refuse — a field given twice, another
// case, 1e0, invalid UTF-8, half a surrogate pair — so nothing reaches a type
// of this package except through here.
//
// Its values are object, []any, string, uint64, bool and nil.
func parseStrict(data []byte) (any, error) {
	switch {
	case !utf8.Valid(data):
		return nil, errors.New("the body is not UTF-8")
	case !json.Valid(data):
		return nil, errors.New("the body is not one JSON document")
	case loneSurrogate(data):
		return nil, errors.New("a string holds half a surrogate pair")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return strictValue(d, 0)
}

func strictValue(d *json.Decoder, depth int) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch t := t.(type) {
	case json.Number:
		return strictNumber(t.String())
	case json.Delim:
		if depth == maxDepth {
			return nil, fmt.Errorf("the body nests more than %d levels", maxDepth)
		}
		if t == '[' {
			return strictArray(d, depth+1)
		}
		return strictObject(d, depth+1)
	default:
		return t, nil
	}
}

func strictArray(d *json.Decoder, depth int) ([]any, error) {
	out := []any{}
	for d.More() {
		v, err := strictValue(d, depth)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	_, err := d.Token()
	return out, err
}

func strictObject(d *json.Decoder, depth int) (object, error) {
	out := object{}
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		name, ok := t.(string)
		if !ok {
			return nil, errors.New("a field has no name")
		}
		if _, twice := out[name]; twice {
			return nil, errors.New("a field is given twice")
		}
		if out[name], err = strictValue(d, depth); err != nil {
			return nil, err
		}
	}
	_, err := d.Token()
	return out, err
}

func strictNumber(s string) (uint64, error) {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n > maxNumber {
		return 0, errors.New("a number is not whole, from 0 to 2^53-1, in digits alone")
	}
	return n, nil
}

// loneSurrogate reports a \u escape that names half a surrogate pair without
// the other. data is valid JSON: a backslash stands only in a string, before
// a whole escape.
func loneSurrogate(data []byte) bool {
	unit := func(i int) (uint64, bool) {
		if i+6 > len(data) || data[i] != '\\' || data[i+1] != 'u' {
			return 0, false
		}
		n, err := strconv.ParseUint(string(data[i+2:i+6]), 16, 16)
		return n, err == nil
	}
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		n, ok := unit(i)
		switch {
		case !ok:
			i++
		case n < 0xD800 || n > 0xDFFF:
			i += 5
		default:
			low, ok := unit(i + 6)
			if n > 0xDBFF || !ok || low < 0xDC00 || low > 0xDFFF {
				return true
			}
			i += 11
		}
	}
	return false
}
