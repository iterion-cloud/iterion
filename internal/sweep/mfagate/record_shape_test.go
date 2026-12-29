package mfagate

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

// recordShapes are the functions that write a persisted account record in a
// form the censuses of its fields do not follow, each with why it may.
var recordShapes = map[string]string{
	"auth.Service.createBootstrap: builds a record with fields": "the record of an account it creates",
	"auth.Service.FinishTOTP: unmarks an account":               "the first enrolment ends the marking it proves",
}

// recordShapeSites lists where p replaces or builds a whole account record,
// writes its link manifest, an entry of it included, beside the record's own
// methods, may end a marking, or reaches a protection field through its
// address, a path or a folded loss state. A write by field alone is what the
// other censuses judge.
func recordShapeSites(p *modtypes.Package) []string {
	var sites []string
	walkStacks(p, func(file, name string, stack []ast.Node) {
		report := func(what string) { sites = append(sites, fmt.Sprintf("%s: %s", name, what)) }
		field := func(e ast.Expr) string {
			e = ast.Unparen(e)
			if i, ok := e.(*ast.IndexExpr); ok {
				e = ast.Unparen(i.X)
			}
			if sel, ok := e.(*ast.SelectorExpr); ok {
				return provenanceField(p.Info, sel)
			}
			return ""
		}
		// manifest is the link manifest e is, or is a part of.
		manifest := func(e ast.Expr) string {
			for p.ImportPath != identity {
				switch x := ast.Unparen(e).(type) {
				case *ast.IndexExpr:
					e = x.X
				case *ast.SelectorExpr:
					if f := provenanceField(p.Info, x); f == "AccountProvenance.Links" || f == "AccountProvenance.Removed" {
						return f
					}
					e = x.X
				default:
					return ""
				}
			}
			return ""
		}
		// emptied reports a new record without a field given to to.
		emptied := func(to types.Type, e ast.Expr) bool {
			if typeName(to) != identity+".AccountProvenance" {
				return false
			}
			switch x := ast.Unparen(e).(type) {
			case *ast.UnaryExpr:
				lit, ok := ast.Unparen(x.X).(*ast.CompositeLit)
				return ok && len(lit.Elts) == 0
			case *ast.CallExpr:
				id, ok := ast.Unparen(x.Fun).(*ast.Ident)
				return ok && id.Name == "new"
			}
			return false
		}
		switch n := stack[len(stack)-1].(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				lhs = ast.Unparen(lhs)
				if _, whole := lhs.(*ast.StarExpr); whole && typeName(p.Info.TypeOf(lhs)) == identity+".AccountProvenance" {
					report("replaces a whole record")
				}
				if f := manifest(lhs); f != "" {
					report("writes " + f)
				}
				if field(lhs) == "AccountProvenance.Marked" {
					var v constant.Value
					if len(n.Lhs) == len(n.Rhs) {
						v = p.Info.Types[n.Rhs[i]].Value
					}
					if v == nil || v.String() != "true" {
						report("unmarks an account")
					}
				}
				if sel, ok := lhs.(*ast.SelectorExpr); ok {
					if typeName(p.Info.TypeOf(sel.X)) == authPackage+".lossState" {
						report("changes a folded loss state")
					}
					if len(n.Lhs) == len(n.Rhs) && emptied(p.Info.TypeOf(sel), n.Rhs[i]) {
						report("replaces a whole record")
					}
				}
			}
		case *ast.UnaryExpr:
			if f := field(n.X); n.Op == token.AND && (f == "AccountProvenance.Sticky" || f == "AccountProvenance.Marked") {
				report("takes the address of " + f)
			} else if f := manifest(n.X); n.Op == token.AND && f != "" {
				report("takes the address of " + f)
			}
		case *ast.KeyValueExpr:
			if emptied(p.Info.TypeOf(n.Value), n.Value) {
				report("replaces a whole record")
			}
		case *ast.CallExpr:
			id, ok := n.Fun.(*ast.Ident)
			if ok && id.Name == "clear" && len(n.Args) == 1 && strings.HasPrefix(field(n.Args[0]), "AccountProvenance.") {
				report("clears " + field(n.Args[0]) + " in place")
			}
			if ok && id.Name == "copy" && len(n.Args) == 2 && manifest(n.Args[0]) != "" {
				report("writes " + manifest(n.Args[0]))
			}
		case *ast.CompositeLit:
			if typeName(p.Info.TypeOf(n)) == identity+".AccountProvenance" && len(n.Elts) > 0 {
				report("builds a record with fields")
			}
		case *ast.BasicLit:
			if n.Kind == token.STRING && protectionPath.MatchString(n.Value) {
				report("spells a protection field's path")
			}
		}
	})
	slices.Sort(sites)
	return slices.Compact(sites)
}

var protectionPath = regexp.MustCompile(`provenance\.(sticky|marked|links|removed)`)

// TestAccountRecordWrittenByField: an account's protection is written field
// by field, and its link manifest by the record's own methods, so the
// censuses of those fields see the writes. A record replaced through a
// variable, or a path put together from parts, is out of its reach: each
// act's witnesses read the stored account.
func TestAccountRecordWrittenByField(t *testing.T) {
	m := load(t)
	met := map[string]bool{}
	for _, p := range m.Packages {
		for _, site := range recordShapeSites(p) {
			if met[site] = true; recordShapes[site] == "" {
				t.Errorf("%s: no census of the record's fields follows it", site)
			}
		}
	}
	for site := range recordShapes {
		if !met[site] {
			t.Errorf("%s: gone, drop its row", site)
		}
	}
	for src, want := range map[string]string{
		`func f(p, q *identity.AccountProvenance) { *p = *q }`: "replaces a whole record",
		`func f(p *identity.AccountProvenance) identity.UserPatch {
	return identity.UserPatch{Provenance: &identity.AccountProvenance{Links: p.Links}}
}`: "builds a record with fields",
		`func f(p *identity.AccountProvenance) { p.Links = nil }`:                                              "writes AccountProvenance.Links",
		`func f(p *identity.AccountProvenance, e identity.LinkEntry) { p.Links[0] = e }`:                       "writes AccountProvenance.Links",
		`func f(p *identity.AccountProvenance) { p.Removed = p.Removed[:0] }`:                                  "writes AccountProvenance.Removed",
		`func f(p *identity.AccountProvenance) *[]identity.LinkEntry { return &p.Links }`:                      "takes the address of AccountProvenance.Links",
		`func f(p *identity.AccountProvenance) *bool { return &p.Sticky }`:                                     "takes the address of AccountProvenance.Sticky",
		`func f(p *identity.AccountProvenance) { p.Links[0].Mail = true }`:                                     "writes AccountProvenance.Links",
		`func f(p, q *identity.AccountProvenance) { copy(p.Links, q.Links) }`:                                  "writes AccountProvenance.Links",
		`func f(p *identity.AccountProvenance, armed bool) { p.Marked = armed }`:                               "unmarks an account",
		`func f(p *identity.AccountProvenance, g func() (bool, bool)) { p.Marked, _ = g() }`:                   "unmarks an account",
		`func f(u *identity.User) { u.Provenance = &identity.AccountProvenance{} }`:                            "replaces a whole record",
		`func f(u *identity.User) { u.Provenance = new(identity.AccountProvenance) }`:                          "replaces a whole record",
		`func f() identity.UserPatch { return identity.UserPatch{Provenance: &identity.AccountProvenance{}} }`: "replaces a whole record",
		`var f = "provenance.links"`:                                   "spells a protection field's path",
		`func f(p *identity.AccountProvenance) { p.Marked = false }`:   "unmarks an account",
		`func f(p *identity.AccountProvenance) { clear(p.TrustSeen) }`: "clears AccountProvenance.TrustSeen in place",
		`func f(l *lossState, k *mfa.KeptFlag) { l.flagKept = k }`:     "changes a folded loss state",
		`var f = "provenance.sticky"`:                                  "spells a protection field's path",
		`func f(p *identity.AccountProvenance) *identity.AccountProvenance { p.Marked = true; return &identity.AccountProvenance{} }`: "",
	} {
		fixture, err := m.CheckSource(authPackage, "fixture.go", trustFixtureHead+src+"\n")
		if err != nil {
			t.Fatal(err)
		}
		got := recordShapeSites(fixture)
		if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || !strings.HasSuffix(got[0], ": "+want)) {
			t.Errorf("%s\nanswered %v, want %q", src, got, want)
		}
	}
}
