package model

import (
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

func TestPromptInputMissingOnlyAtTheDeclaredRoot(t *testing.T) {
	t.Parallel()
	schema := &ir.Schema{Fields: []*ir.SchemaField{{Name: "notes"}, {Name: "meta"}}}
	var missing []string
	r := TemplateResolver{
		InputSchema: schema,
		Unresolved:  func(ref string) { missing = append(missing, ref) },
	}
	const body = "[{{ input.notes }}][{{!input.notes}}][{{input.meta.title}}][{{input.typo}}][{{vars.notes}}]"
	if got, want := r.Resolve(body, nil, nil), "[][][][{{input.typo}}][{{vars.notes}}]"; got != want {
		t.Errorf("missing fields rendered as %q, want %q", got, want)
	}
	if want := []string{"input.notes", "!input.notes", "input.meta.title", "input.typo", "vars.notes"}; !slices.Equal(missing, want) {
		t.Errorf("dry run saw %q, want %q", missing, want)
	}
	if _, ok := r.ResolveValue("input.notes", nil, nil); ok {
		t.Error("raw tool lookup manufactured a value")
	}
	input := map[string]any{"notes": "{{input.typo}}", "meta": map[string]any{"count": 0, "valid": false}}
	const supplied = "{{input.notes}} {{input.meta.title}} {{input.meta.count}} {{input.meta.valid}}"
	if got, want := r.Resolve(supplied, input, nil), "{{input.typo}} {{input.meta.title}} 0 false"; got != want {
		t.Errorf("supplied fields rendered as %q, want %q", got, want)
	}
	r.InputSchema = nil
	if got := r.Resolve("{{input.notes}}", nil, nil); got != "{{input.notes}}" {
		t.Errorf("undeclared field rendered as %q", got)
	}
}
