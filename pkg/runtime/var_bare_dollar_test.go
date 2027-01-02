package runtime

import (
	"context"
	"reflect"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// A launch value carries whatever text a caller sent, and an amount is text:
// `$80` names no environment variable, so the run reads it as written, as a
// default and as an override alike, under both value contracts. A name that
// could exist still expands.
func TestResolveVars_KeepsADollarAmountInText(t *testing.T) {
	t.Setenv("VAR_DOLLAR_CITY", "Paris")
	const text = "a $80 million ransom, $142M lost, $5 left in $VAR_DOLLAR_CITY"
	const want = "a $80 million ransom, $142M lost, $5 left in Paris"
	eng := &Engine{workflow: &ir.Workflow{Vars: map[string]*ir.Var{
		"default":  {Name: "default", Type: ir.VarString, HasDefault: true, Default: text},
		"override": {Name: "override", Type: ir.VarString},
		"list":     {Name: "list", Type: ir.VarStringArray},
	}}}

	for name, contract := range map[string]valueContract{"legacy": {}, "exact": {exact: true}} {
		t.Run(name, func(t *testing.T) {
			got, err := eng.resolveVarsUnder(context.Background(), contract,
				map[string]any{"override": text, "list": "$80,$VAR_DOLLAR_CITY"}, iterlog.Nop())
			if err != nil {
				t.Fatal(err)
			}
			if got["default"] != want {
				t.Errorf("default = %q, want %q", got["default"], want)
			}
			if got["override"] != want {
				t.Errorf("launch value = %q, want %q", got["override"], want)
			}
			if list := []any{"$80", "Paris"}; !reflect.DeepEqual(got["list"], list) {
				t.Errorf("list = %#v, want %#v", got["list"], list)
			}
		})
	}
}
