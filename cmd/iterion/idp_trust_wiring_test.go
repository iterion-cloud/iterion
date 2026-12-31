package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	iterconfig "github.com/iterion-cloud/iterion/pkg/config"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// trustSetters record what provider trust is judged with, trustUsers judge
// an account or observe a connector, and trustBindingUses is every statement
// that names the deployment connectors' bindings: nothing else changes them.
var (
	trustSetters = []string{
		"authStack.authSvc.SetTrustAudit(server.TrustAuditWriter(stores.audit, logger.Warn))",
		"authStack.authSvc.SetDeploymentBindings(trustBindings)",
	}
	trustUsers       = []string{"recordsArm", "startPasswordSealingArming", "bootstrapAdmin", "buildOIDCRegistry", "bootIdPTrust"}
	trustBindingUses = []string{
		"trustBindings := deploymentTrustBindings(cfg, logger)",
		"authStack.authSvc.SetDeploymentBindings(trustBindings)",
		"bootIdPTrust(rootCtx, trustBindings, authStack.authSvc, mreg.AuthTrustVoidWriteFailuresTotal, logger)",
	}
)

// trustWiringGaps reports what keeps src's start-up from calling each
// setter once, as a statement of its own that always runs, before the first
// use, on the bindings the configuration names.
func trustWiringGaps(src string) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "server.go", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	calls := map[string]int{}
	var start []ast.Stmt
	ast.Inspect(file, func(n ast.Node) bool {
		var body *ast.BlockStmt
		switch n := n.(type) {
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
				calls[sel.Sel.Name]++
			}
		case *ast.FuncDecl:
			body = n.Body
		case *ast.FuncLit:
			body = n.Body
		}
		if body != nil && slices.ContainsFunc(body.List, func(s ast.Stmt) bool { return callsAny(s, "bootIdPTrust") }) {
			start = body.List
		}
		return true
	})
	first := slices.IndexFunc(start, func(s ast.Stmt) bool { return callsAny(s, append([]string{"ReconcileBootstrap"}, trustUsers...)...) })
	var gaps, uses []string
	for _, s := range start {
		if named := func(n ast.Node) (found bool) {
			ast.Inspect(n, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				found = found || ok && id.Name == "trustBindings"
				return !found
			})
			return found
		}; named(s) {
			uses = append(uses, src[fset.Position(s.Pos()).Offset:fset.Position(s.End()).Offset])
		}
	}
	if !slices.Equal(uses, trustBindingUses) {
		gaps = append(gaps, fmt.Sprintf("the start-up names the bindings in %q", uses))
	}
	for _, user := range trustUsers {
		if !slices.ContainsFunc(start, func(s ast.Stmt) bool { return callsAny(s, user) }) {
			gaps = append(gaps, user+" is not called at start-up")
		}
	}
	for _, setter := range trustSetters {
		name := strings.TrimPrefix(setter[:strings.Index(setter, "(")], "authStack.authSvc.")
		if calls[name] != 1 {
			gaps = append(gaps, fmt.Sprintf("%s is called %d times, want once", name, calls[name]))
		}
		at := slices.IndexFunc(start, func(s ast.Stmt) bool {
			e, ok := s.(*ast.ExprStmt)
			return ok && types.ExprString(e.X) == setter
		})
		if at < 0 || at > first {
			gaps = append(gaps, setter+" does not always run before the first use")
		}
	}
	return gaps, nil
}

// callsAny reports whether s calls one of the functions or methods named.
func callsAny(s ast.Stmt, names ...string) (found bool) {
	ast.Inspect(s, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				found = found || slices.Contains(names, fun.Name)
			case *ast.SelectorExpr:
				found = found || slices.Contains(names, fun.Sel.Name)
			}
		}
		return !found
	})
	return found
}

// The server process records what provider trust is judged with before
// anything judges an account or observes a connector. Without its audit a
// trust write is refused, so an earlier observation could not void. Without
// the deployment connectors' bindings an account linked to a flagged one
// reads as voided, so the arming and the bootstrap reconcile would keep, at
// each boot, a protection nothing ended.
func TestProviderTrustWiredBeforeUse(t *testing.T) {
	raw, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	gaps, err := trustWiringGaps(src)
	if err != nil || len(gaps) != 0 {
		t.Fatalf("server.go: %v (%v)", gaps, err)
	}
	const use = "\tregistry := buildOIDCRegistry("
	for _, setter := range trustSetters {
		line := "\t" + setter + "\n"
		if strings.Count(src, line) != 1 || strings.Count(src, use) != 1 {
			t.Fatalf("server.go holds %q %d times and %q %d times", line, strings.Count(src, line), use, strings.Count(src, use))
		}
		for name, unwired := range map[string]string{
			"Commented":  strings.Replace(src, line, "\t// "+setter+"\n", 1),
			"DeadBranch": strings.Replace(src, line, "\tif disableAuth {\n\t"+line+"\t}\n", 1),
			"Deferred":   strings.Replace(src, line, "\tdefer "+setter+"\n", 1),
			"Goroutine":  strings.Replace(src, line, "\tgo "+setter+"\n", 1),
			"Closure":    strings.Replace(src, line, "\tlater := func() {\n\t"+line+"\t}\n\tdefer later()\n", 1),
			"AfterUse":   strings.Replace(strings.Replace(src, line, "", 1), use, line+use, 1),
			"Twice":      strings.Replace(src, line, line+line, 1),
			"OtherValue": strings.Replace(src, line, strings.Replace(line, setter[strings.Index(setter, "("):], "(nil)", 1), 1),
		} {
			if gaps, err := trustWiringGaps(unwired); err != nil || len(gaps) == 0 {
				t.Errorf("%s/%s: %d gaps found (%v), want the setter missed", setter, name, len(gaps), err)
			}
		}
	}
	const built, set = "\ttrustBindings := deploymentTrustBindings(cfg, logger)\n", "\tauthStack.authSvc.SetDeploymentBindings(trustBindings)\n"
	for name, unwired := range map[string]string{
		"BuiltEmpty":   strings.Replace(src, built, "\ttrustBindings := map[string]idpbind.Binding{}\n", 1),
		"Cleared":      strings.Replace(src, set, "\tclear(trustBindings)\n"+set, 1),
		"SetToNil":     strings.Replace(src, built, built+"\ttrustBindings = nil\n", 1),
		"JudgedBefore": strings.Replace(src, built, "\tif _, err := authStack.authSvc.ReconcileBootstrap(rootCtx); err != nil {\n\t\treturn err\n\t}\n"+built, 1),
	} {
		if gaps, err := trustWiringGaps(unwired); unwired == src || err != nil || len(gaps) == 0 {
			t.Errorf("%s: %d gaps found (%v), want the bindings missed", name, len(gaps), err)
		}
	}
}

// TestDeploymentTrustBindings: the generic connector is bound to what its
// configuration names, only while it is enabled and a binding is built on
// that configuration.
func TestDeploymentTrustBindings(t *testing.T) {
	want, err := oidc.ConfigBinding("https://idp.example", "client")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		enabled bool
		issuer  string
		want    map[string]idpbind.Binding
	}{
		"Enabled":  {true, "https://idp.example", map[string]idpbind.Binding{"sso": want}},
		"Disabled": {false, "https://idp.example", map[string]idpbind.Binding{}},
		"Refused":  {true, "https://\u00efdp.example", map[string]idpbind.Binding{}},
	} {
		t.Run(name, func(t *testing.T) {
			var cfg iterconfig.Config
			cfg.Auth.OIDC.Generic.Enabled, cfg.Auth.OIDC.Generic.IssuerURL, cfg.Auth.OIDC.Generic.ClientID = tc.enabled, tc.issuer, "client"
			cfg.Auth.OIDC.Google.Enabled, cfg.Auth.OIDC.GitHub.Enabled = true, true
			if got := deploymentTrustBindings(cfg, iterlog.Nop()); !maps.Equal(got, tc.want) {
				t.Fatalf("bound %+v, want %+v", got, tc.want)
			}
		})
	}
}
