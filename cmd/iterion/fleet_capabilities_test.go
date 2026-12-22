package main

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/store"
)

// withCapabilityTokens makes the capabilityTokens seam answer tokens for the
// rest of t and restores it in t.Cleanup. The seam is process-wide: a test
// that calls it never runs in parallel.
func withCapabilityTokens(t *testing.T, tokens ...string) {
	t.Helper()
	prev := capabilityTokens
	capabilityTokens = func() []string { return slices.Clone(tokens) }
	t.Cleanup(func() { capabilityTokens = prev })
}

// W5: presence advertises the epoch's capabilities, then the capability
// tokens, each once. No build of this tree carries a token, so with the
// real seam the list is the epoch's.
func TestAdvertisedCapabilitiesAreTheEpochsThenTheTokens(t *testing.T) {
	epochCaps := compiledEpoch().Capabilities
	if len(epochCaps) == 0 {
		t.Fatal("the compiled epoch carries no capability: the comparison below would prove nothing")
	}
	want := slices.Concat(epochCaps, []string{store.ExactBirthsToken})
	for _, tc := range []struct {
		name   string
		tokens []string
	}{
		{"the token", []string{store.ExactBirthsToken}},
		{"the token twice and an epoch capability", []string{store.ExactBirthsToken, epochCaps[0], store.ExactBirthsToken}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withCapabilityTokens(t, tc.tokens...)
			if got := advertisedCapabilities(); !slices.Equal(got, want) {
				t.Fatalf("advertisedCapabilities() = %v with tokens %v, want %v", got, tc.tokens, want)
			}
		})
	}
	t.Run("the real seam", func(t *testing.T) {
		if reflect.ValueOf(capabilityTokens).Pointer() != reflect.ValueOf(store.CapabilityTokens).Pointer() {
			t.Fatal("capabilityTokens is not store.CapabilityTokens")
		}
		if tokens := store.CapabilityTokens(); tokens != nil {
			t.Fatalf("store.CapabilityTokens() = %v: no build of this tree carries a token", tokens)
		}
		got := advertisedCapabilities()
		if got == nil || !slices.Equal(got, epochCaps) {
			t.Fatalf("advertisedCapabilities() = %#v, want the epoch's %v", got, epochCaps)
		}
		got[0] = "changed"
		if again := advertisedCapabilities(); !slices.Equal(again, epochCaps) {
			t.Fatalf("a caller's write reached the next list: %v", again)
		}
	})
}

// W6: every presence record this command builds advertises
// advertisedCapabilities(): each NewPresence of the package is a direct call
// in runRunner or runServer whose variadic argument is
// `advertisedCapabilities()...`, and each of the two makes one.
func TestEveryPresenceRecordAdvertisesTheCapabilityTokens(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(src, []byte("NewPresence")) {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, d := range file.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			called := map[*ast.SelectorExpr]bool{}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "NewPresence" {
					return true
				}
				called[sel] = true
				where := name + ":" + fd.Name.Name
				calls[where]++
				if len(call.Args) == 0 {
					t.Errorf("%s (%s) calls NewPresence without arguments", where, fset.Position(call.Pos()))
					return true
				}
				last := call.Args[len(call.Args)-1]
				if !call.Ellipsis.IsValid() || types.ExprString(last) != "advertisedCapabilities()" {
					t.Errorf("%s (%s) builds a presence record advertising %s, want advertisedCapabilities()...", where, fset.Position(call.Pos()), types.ExprString(last))
				}
				return true
			})
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "NewPresence" && !called[sel] {
					t.Errorf("%s (%s) takes NewPresence as a value: this scan cannot follow it", fd.Name.Name, fset.Position(sel.Pos()))
				}
				return true
			})
		}
	}
	want := map[string]int{"runner.go:runRunner": 1, "server.go:runServer": 1}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("NewPresence calls by function = %v, want %v: a new presence record must advertise advertisedCapabilities() and join this inventory", calls, want)
	}
}
