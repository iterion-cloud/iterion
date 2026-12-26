package ir

import (
	"fmt"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
)

func TestContractUncheckedClausesAreIndividuallyPositioned(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body, clause, line string }{
		{"registered", "  inputs:\n    goal: string\n  criteria:\n    k:\n      kind: min_length\n      port: input.goal\n      params: {min: 2}\n", `criterion "k"`, "    k:"},
		{"input", "  inputs:\n    tags: string[]\n      min_items: 1\n", "min_items", "      min_items:"},
		{"minimum zero", "  outputs:\n    tags: string[]\n      from: build.tags\n      min_items: 0\n", "min_items", "      min_items:"},
		{"maximum zero", "  outputs:\n    tags: string[]\n      from: build.tags\n      max_items: 0\n", "max_items", "      max_items:"},
		{"empty media", "  outputs:\n    brief: string\n      from: publisher\n      file:\n        media_type: \"\"\n", "file.media_type", "        media_type:"},
		{"zero bytes", "  outputs:\n    brief: string\n      from: publisher\n      file:\n        min_bytes: 0\n", "file.min_bytes", "        min_bytes:"},
		{"file schema", "  outputs:\n    brief: string\n      from: publisher\n      file:\n        schema: report\n", "file.schema", "        schema:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contract := "contract c:\n" + tc.body
			cr := compileContractProgram(t, contract, "c")
			if errors := errorCodes(cr); len(errors) != 0 {
				t.Fatalf("errors: %v: %v", errors, cr.Diagnostics)
			}
			count := 0
			src := fmt.Sprintf(contractProgramFmt, contract, "c")
			wantLine := 1 + strings.Count(src[:strings.Index(src, tc.line)], "\n")
			wantColumn := 1 + len(tc.line) - len(strings.TrimLeft(tc.line, " "))
			for _, d := range cr.Diagnostics {
				if d.Code == DiagContractClauseUnchecked {
					count++
					if tc.name != "registered" && (d.Property != tc.clause || d.EndLine != wantLine || d.EndColumn <= d.Column) {
						t.Errorf("missing property span for %s: %+v", tc.clause, d)
					}
					if d.Severity != SeverityWarning || d.File != "x.bot" || d.Line != wantLine || d.Column != wantColumn || !strings.Contains(d.Message, tc.clause) || !strings.Contains(d.Message, "unchecked") {
						t.Errorf("warning=%+v, want clause %s at %d:%d", d, tc.clause, wantLine, wantColumn)
					}
				}
			}
			if count != 1 {
				t.Fatalf("want one warning, got %d: %v", count, cr.Diagnostics)
			}
		})
	}
}

func TestUncheckedFilePropertiesWithoutSourcePositions(t *testing.T) {
	t.Parallel()
	const decl = "contract c:\n  outputs:\n    brief: string\n      from: publisher\n      file:\n"
	file := parsertest.Parse("x.bot", fmt.Sprintf(contractProgramFmt, decl, "c")).File
	port := file.Contracts[0].Outputs[0]
	// A programmatic AST can supply values without any property positions.
	port.FileSpec = &ast.PortFileDecl{MediaType: "text/plain", MinBytes: 1, Span: port.FileSpec.Span}
	check := func(f *ast.File, line int) {
		t.Helper()
		result := Compile(f)
		for _, name := range []string{"file.min_bytes", "file.media_type"} {
			d := diagWith(result, DiagContractClauseUnchecked, name)
			if d == nil || d.Property != "" || d.Line != line || d.EndLine != 0 || d.EndColumn != 0 {
				t.Errorf("want %s at declaration line %d without a property span, got %+v", name, line, d)
			}
		}
	}
	check(file, port.FileSpec.Span.Start.Line)
	raw, err := ast.MarshalFile(file)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ast.UnmarshalFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	check(back, 0)
}

func TestContractUncheckedClausesAbsentAndUnknown(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"", "  outputs:\n    brief: string\n      from: publisher\n      file:\n", "  inputs:\n    goal: string\n  criteria:\n    custom:\n      kind: plugin.check\n      port: input.goal\n"} {
		cr := compileContractProgram(t, "contract c:\n"+body, "c")
		if errors := errorCodes(cr); len(errors) != 0 {
			t.Fatal(cr.Diagnostics)
		}
		for _, d := range cr.Diagnostics {
			if d.Code == DiagContractClauseUnchecked {
				t.Fatalf("no unchecked clause was declared: %+v", d)
			}
		}
		if strings.Contains(body, "plugin.check") && diagWith(cr, DiagContractUnknownKind, "plugin.check") == nil {
			t.Fatal("unregistered kind lost C303")
		}
	}
}
