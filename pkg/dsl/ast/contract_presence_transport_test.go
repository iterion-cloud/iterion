package ast_test

import (
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/author"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	"github.com/iterion-cloud/iterion/pkg/dsl/unparse"
)

func TestContractExplicitFileZerosSurviveEveryTransport(t *testing.T) {
	t.Parallel()
	source := strings.ReplaceAll(strings.ReplaceAll(contractTransportFixture, `media_type: "text/markdown"`, `media_type: ""`), "min_bytes: 1", "min_bytes: 0")
	file := parsertest.Parse("presence.bot", source).File
	check := func(t *testing.T, f *ast.File) {
		t.Helper()
		v := f.Contracts[0].Inputs[3].FileSpec
		if v == nil || !v.HasMediaType() || v.MediaType != "" || !v.HasMinBytes() || v.MinBytes != 0 {
			t.Fatalf("explicit zero/empty lost: %+v", v)
		}
		if *v == (ast.PortFileDecl{Schema: v.Schema, Span: v.Span}) {
			t.Fatal("explicit zero and empty values compare equal to omitted declarations")
		}
	}
	check(t, file)
	t.Run("AST JSON", func(t *testing.T) {
		data, err := ast.MarshalFile(file)
		if err != nil {
			t.Fatal(err)
		}
		f, err := ast.UnmarshalFile(data)
		if err != nil {
			t.Fatal(err)
		}
		check(t, f)
	})
	t.Run("source", func(t *testing.T) {
		text := unparse.Unparse(file)
		if err := unparse.Verify(file, text); err != nil {
			t.Fatal(err)
		}
		check(t, parsertest.Parse("rewritten.bot", text).File)
	})
	t.Run("author", func(t *testing.T) {
		data, err := author.Write(file)
		if err != nil {
			t.Fatal(err)
		}
		f := author.Parse("presence.bot.yaml", data)
		if f.HasErrors() {
			t.Fatal(f.Diagnostics)
		}
		check(t, f.File)
	})
}
