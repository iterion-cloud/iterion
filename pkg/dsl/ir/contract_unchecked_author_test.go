package ir_test

import (
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/author"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
)

func TestContractUncheckedClausesKeepAuthorPositions(t *testing.T) {
	t.Parallel()
	source := `schema report:
  tags: string[]

prompt p:
  Test.

agent a:
  model: m
  user: p
  output: report
  publish: brief

contract c:
  outputs:
    tags: string[]
      from: a.tags
      min_items: 0
      max_items: 12
    brief: string
      from: a
      file:
        min_bytes: 0
        media_type: ""
        schema: report
  criteria:
    enough:
      kind: min_length
      port: output.tags
      params: {min: 1}

workflow w:
  contract: c
  entry: a
  a -> done
`
	f := parsertest.Parse("c.bot", source).File
	doc, err := author.Write(f)
	if err != nil {
		t.Fatal(err)
	}
	parsed := author.Parse("c.bot.yaml", doc)
	if parsed.HasErrors() {
		t.Fatal(parsed.Diagnostics)
	}
	result := ir.Compile(parsed.File)
	wanted := map[string]string{"min_items": "min_items:", "max_items": "max_items:", "file.min_bytes": "min_bytes:", "file.media_type": "media_type:", "file.schema": "schema: report", `criterion "enough"`: "enough:"}
	count := 0
	for _, d := range result.Diagnostics {
		if d.Severity == ir.SeverityError {
			t.Fatal(d)
		}
		if d.Code != ir.DiagContractClauseUnchecked {
			continue
		}
		count++
		matched := false
		for clause, needle := range wanted {
			if strings.Contains(d.Message, clause) {
				index := strings.Index(string(doc), needle)
				if index < 0 {
					t.Fatalf("no %s in %s", needle, doc)
				}
				line := 1 + strings.Count(string(doc[:index]), "\n")
				if d.File != "c.bot.yaml" || d.Line != line {
					t.Errorf("clause %s at line %d, want %d: %+v\n%s", clause, d.Line, line, d, doc)
				}
				delete(wanted, clause)
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("duplicate or unexpected warning: %+v", d)
		}
	}
	if count != 6 || len(wanted) != 0 {
		t.Fatalf("warnings=%d missing=%v", count, wanted)
	}
}
