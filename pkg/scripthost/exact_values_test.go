package scripthost

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// CarriesExactly is the script host's exact-or-refuse rule for an Exact
// run's structured frames (ADR-181 P9b): a value crosses only when it is
// proved carriable, refusal is the default.
func TestCarriesExactlyProvesCarriageOrRefuses(t *testing.T) {
	ctx := context.Background()
	for _, payload := range []string{
		`null`, `true`, `"9007199254740993"`, `{"s":"x","b":false,"z":null}`,
		`0`, `42`, `-42`, `9007199254740991`, `-9007199254740991`,
		`0.5`, `-0.5`, `0.1`, `123.456`, `0.000001`, `[1,{"a":[2,0.25]}]`,
	} {
		if err := CarriesExactly(ctx, []byte(payload)); err != nil {
			t.Errorf("%s is refused (%v), but a program holds it exactly", payload, err)
		}
	}
	for _, tc := range []struct{ payload, names string }{
		{`9007199254740993`, "9007199254740993"},
		{`9007199254740992`, "9007199254740992"},
		{`-9007199254740992`, "-9007199254740992"},
		{`1.10`, "1.10"},
		{`5.0`, "5.0"},
		{`1e3`, "1e3"},
		{`1E3`, "1E3"},
		{`-0`, "-0"},
		{`0.0000001`, "0.0000001"},
		{`0.30000000000000001`, "0.30000000000000001"},
		{`{"a":{"z":1,"b":1.10}}`, `"a": "b"`},
		{`[1,2,1e400]`, "[2]"},
		{`{"a":1,"a":2}`, "duplicate"},
		{"\"\xff\"", "UTF-8"},
	} {
		err := CarriesExactly(ctx, []byte(tc.payload))
		if !errors.Is(err, ErrInexactValue) {
			t.Errorf("%s crossed (%v), want ErrInexactValue", tc.payload, err)
			continue
		}
		if !strings.Contains(err.Error(), tc.names) {
			t.Errorf("%s is refused as %q, which does not name %s", tc.payload, err, tc.names)
		}
	}
}

// The value a refusal names is the same on every run: objects are walked in
// key order.
func TestCarriesExactlyNamesTheFirstValueInKeyOrder(t *testing.T) {
	ctx := context.Background()
	for range 20 {
		err := CarriesExactly(ctx, []byte(`{"z":1.10,"m":9007199254740993,"a":1e3}`))
		if err == nil || !strings.Contains(err.Error(), `"a"`) {
			t.Fatalf("the refusal named %v, want the first key in order, \"a\"", err)
		}
	}
}
