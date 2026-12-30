package mfagate

import (
	"fmt"
	"go/ast"
	"go/types"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

// fieldOf reports the struct field a selector reads, as "<type>.<field>"
// with the type's path, or "".
func fieldOf(info *types.Info, e ast.Expr) string {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	s := info.Selections[sel]
	if s == nil || s.Kind() != types.FieldVal {
		return ""
	}
	return typeName(s.Recv()) + "." + s.Obj().Name()
}

// mapOf reports whether e is a map whose element type is the named type.
func mapOf(info *types.Info, e ast.Expr, elem string) bool {
	m, ok := types.Unalias(info.TypeOf(e)).Underlying().(*types.Map)
	return ok && typeName(m.Elem()) == elem
}

// walkDecls runs visit on every declaration body of p, with its census
// name and the expressions it assigns to.
func walkDecls(p *modtypes.Package, visit func(file, name string, n ast.Node, written map[ast.Expr]bool) bool) {
	for i, f := range p.Files {
		for _, d := range f.Decls {
			name, body := declScope(p, d)
			if body == nil {
				continue
			}
			written := map[ast.Expr]bool{}
			ast.Inspect(body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					for _, lhs := range x.Lhs {
						written[ast.Unparen(lhs)] = true
					}
				case *ast.IncDecStmt:
					written[ast.Unparen(x.X)] = true
				}
				return visit(p.FileRels[i], name, n, written)
			})
		}
	}
}

// trustMapBuilders build a fresh trust or hint map and alone may write
// into one (I-T11, R4-F3), which each makes itself (aliasedWrites): the
// replay's overlay, the view a loss of protection is judged from and
// pkg/auth's builder.
var trustMapBuilders = []string{"mfa.Account.withIdPTrust", "mfa.Account.protectedBy", "auth.accountPlan.linkTrust", "mfa.linkEvidenceOf"}

// genericMapReaders only read the map they are given. Any other generic
// function may write into it through a type parameter, where its body
// names no trust or hint map.
var genericMapReaders = []string{"maps.All", "maps.Clone", "maps.Equal", "maps.EqualFunc", "maps.Keys", "maps.Values"}

// genericCallee is the generic function a call names, its type arguments
// written or inferred, or the method it names on a generic type, or nil.
func genericCallee(info *types.Info, call *ast.CallExpr) *types.Func {
	fun := ast.Unparen(call.Fun)
	switch x := fun.(type) {
	case *ast.IndexExpr:
		fun = x.X
	case *ast.IndexListExpr:
		fun = x.X
	}
	f := callee(info, fun)
	if f == nil {
		return nil
	}
	f = f.Origin()
	if sig := f.Signature(); sig.TypeParams().Len()+sig.RecvTypeParams().Len() == 0 {
		return nil
	}
	return f
}

// handedMap reports whether a call receives a trust or hint map, as an
// argument, through a pointer to it, or as a method's receiver.
func handedMap(info *types.Info, call *ast.CallExpr, elems ...string) bool {
	operands := slices.Clone(call.Args)
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
		if s := info.Selections[sel]; s != nil && s.Kind() == types.MethodVal {
			operands = append(operands, sel.X)
		}
	}
	return slices.ContainsFunc(operands, func(e ast.Expr) bool {
		t := types.Unalias(info.TypeOf(e)).Underlying()
		if p, ok := t.(*types.Pointer); ok {
			t = types.Unalias(p.Elem()).Underlying()
		}
		m, ok := t.(*types.Map)
		return ok && slices.Contains(elems, typeName(m.Elem()))
	})
}

// calledValue reports whether a call goes through a function value: no
// declared function, builtin or conversion names what it runs, which may be
// an instantiated generic function.
func calledValue(info *types.Info, call *ast.CallExpr) bool {
	fun := ast.Unparen(call.Fun)
	if tv := info.Types[fun]; tv.IsType() || tv.IsBuiltin() {
		return false
	}
	return callee(info, fun) == nil && genericCallee(info, call) == nil
}

// aliasedWrites returns the writes of a body into a map of elems the body
// did not make itself: a variable that ever holds another value than a made
// or literal map, a parameter, or a field.
func aliasedWrites(p *modtypes.Package, body ast.Node, elems ...string) (writes []ast.Expr) {
	made, foreign := map[types.Object]bool{}, map[types.Object]bool{}
	held := func(lhs, rhs ast.Expr) {
		id, ok := ast.Unparen(lhs).(*ast.Ident)
		if !ok {
			return
		}
		obj := p.Info.ObjectOf(id)
		if obj == nil {
			return
		}
		fresh := rhs == nil
		switch x := ast.Unparen(rhs).(type) {
		case *ast.CompositeLit:
			fresh = true
		case *ast.CallExpr:
			if fun, ok := ast.Unparen(x.Fun).(*ast.Ident); ok {
				b, builtin := p.Info.Uses[fun].(*types.Builtin)
				fresh = builtin && b.Name() == "make"
			}
		}
		if fresh {
			made[obj] = true
		} else {
			foreign[obj] = true
		}
	}
	var indexed []*ast.IndexExpr
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				if ix, ok := ast.Unparen(lhs).(*ast.IndexExpr); ok {
					indexed = append(indexed, ix)
				}
				if len(x.Rhs) == len(x.Lhs) {
					held(lhs, x.Rhs[i])
				} else {
					held(lhs, x.Rhs[0])
				}
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				if i < len(x.Values) {
					held(name, x.Values[i])
				} else {
					held(name, nil)
				}
			}
		}
		return true
	})
	for _, ix := range indexed {
		if !slices.ContainsFunc(elems, func(elem string) bool { return mapOf(p.Info, ix.X, elem) }) {
			continue
		}
		id, ok := ast.Unparen(ix.X).(*ast.Ident)
		if ok {
			obj := p.Info.ObjectOf(id)
			ok = made[obj] && !foreign[obj]
		}
		if !ok {
			writes = append(writes, ix)
		}
	}
	return writes
}

func trustMapViolations(p *modtypes.Package) []string {
	trust, hint := mfaPackage+".IdPTrust", mfaPackage+".LinkEvidence"
	var out []string
	for i, f := range p.Files {
		for _, d := range f.Decls {
			if name, body := declScope(p, d); body != nil && slices.Contains(trustMapBuilders, name) {
				for range aliasedWrites(p, body, trust, hint) {
					out = append(out, fmt.Sprintf("%s: %s writes into a trust map it did not make", p.FileRels[i], name))
				}
			}
		}
	}
	walkDecls(p, func(file, name string, n ast.Node, written map[ast.Expr]bool) bool {
		report := func(what string) {
			out = append(out, fmt.Sprintf("%s: %s %s", file, name, what))
		}
		switch x := n.(type) {
		case *ast.IndexExpr:
			if !written[x] {
				return true
			}
			if (mapOf(p.Info, x.X, trust) || mapOf(p.Info, x.X, hint)) && !slices.Contains(trustMapBuilders, name) {
				report("writes into a trust map")
			}
			for base := ast.Expr(x); ; {
				ix, ok := ast.Unparen(base).(*ast.IndexExpr)
				if !ok {
					if fieldOf(p.Info, base) == trust+".RequiredAMR" {
						report("writes into a trust's required_amr")
					}
					break
				}
				base = ix.X
			}
		case *ast.CallExpr:
			if slices.Contains(trustMapBuilders, name) || !handedMap(p.Info, x, trust, hint) {
				return true
			}
			if id, ok := ast.Unparen(x.Fun).(*ast.Ident); ok {
				if b, ok := p.Info.Uses[id].(*types.Builtin); ok && (b.Name() == "delete" || b.Name() == "clear") {
					report(b.Name() + "s from a trust map")
				}
			}
			if f := genericCallee(p.Info, x); f != nil && !slices.Contains(genericMapReaders, f.FullName()) {
				report("hands a trust map to " + f.FullName())
			}
			if calledValue(p.Info, x) {
				report("hands a trust map to a function value")
			}
		}
		return true
	})
	return out
}

// TestAccountTrustMapsCopyOnWrite: no one writes through an account's
// trust or hint map, nor into a trust's required_amr, outside the
// builders of a fresh map (I-T11): Facts holds the account by value and
// these maps by reference.
func TestAccountTrustMapsCopyOnWrite(t *testing.T) {
	m := load(t)
	for _, p := range m.Packages {
		for _, v := range trustMapViolations(p) {
			t.Error(v)
		}
	}
	t.Run("SelfCheck", func(t *testing.T) {
		fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import (
	"maps"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)
func overlayInPlace(a mfa.Account, t mfa.IdPTrust) { a.IdPTrust["L"] = t }
func dropHint(a mfa.Account) { delete(a.IdPEvidence, "L") }
func clearTrust(f mfa.Facts) { clear(f.Account.IdPTrust) }
func alias(a mfa.Account) { m := a.IdPTrust; m["L"] = mfa.IdPTrust{} }
func shared(t mfa.IdPTrust) { t.RequiredAMR[0][0] = "pwd" }
func sharedSet(t mfa.IdPTrust) { t.RequiredAMR[0] = nil }
func fresh(t mfa.IdPTrust) mfa.IdPTrust { t.RequiredAMR = nil; return t }
func prune(a mfa.Account) { maps.DeleteFunc(a.IdPTrust, func(string, mfa.IdPTrust) bool { return true }) }
func pruneHints(a mfa.Account) { maps.DeleteFunc(a.IdPEvidence, func(string, mfa.LinkEvidence) bool { return true }) }
func merge(a, b mfa.Account) { maps.Copy(a.IdPTrust, b.IdPTrust) }
func put[M ~map[string]V, V any](m M, v V) { m["L"] = v }
func indirect(a mfa.Account, t mfa.IdPTrust) { put(a.IdPTrust, t) }
func explicit(a mfa.Account, t mfa.IdPTrust) { put[map[string]mfa.IdPTrust](a.IdPTrust, t) }
type bag[V any] map[string]V
func (b bag[V]) put(k string, v V) { b[k] = v }
func converted(a mfa.Account, t mfa.IdPTrust) { bag[mfa.IdPTrust](a.IdPTrust).put("L", t) }
func assigned(a mfa.Account, t mfa.IdPTrust) { var b bag[mfa.IdPTrust] = a.IdPTrust; b.put("L", t) }
type box[V any] struct{}
func (box[V]) put(m map[string]V, v V) { m["L"] = v }
func boxed(a mfa.Account, t mfa.IdPTrust) { box[mfa.IdPTrust]{}.put(a.IdPTrust, t) }
func reset[M any](m *M) { var zero M; *m = zero }
func pointed(a *mfa.Account) { reset(&a.IdPEvidence) }
func value(a mfa.Account) { f := maps.DeleteFunc[map[string]mfa.IdPTrust]; f(a.IdPTrust, nil) }
func read(a, b mfa.Account) int { return len(a.IdPTrust) + len(maps.Clone(b.IdPEvidence)) }
`)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(trustMapViolations(fixture), "\n")
		want := strings.Join([]string{
			"fixture.go: auth.overlayInPlace writes into a trust map",
			"fixture.go: auth.dropHint deletes from a trust map",
			"fixture.go: auth.clearTrust clears from a trust map",
			"fixture.go: auth.alias writes into a trust map",
			"fixture.go: auth.shared writes into a trust's required_amr",
			"fixture.go: auth.sharedSet writes into a trust's required_amr",
			"fixture.go: auth.prune hands a trust map to maps.DeleteFunc",
			"fixture.go: auth.pruneHints hands a trust map to maps.DeleteFunc",
			"fixture.go: auth.merge hands a trust map to maps.Copy",
			"fixture.go: auth.indirect hands a trust map to " + authPackage + ".put",
			"fixture.go: auth.explicit hands a trust map to " + authPackage + ".put",
			"fixture.go: auth.converted hands a trust map to (" + authPackage + ".bag[V]).put",
			"fixture.go: auth.assigned hands a trust map to (" + authPackage + ".bag[V]).put",
			"fixture.go: auth.boxed hands a trust map to (" + authPackage + ".box[V]).put",
			"fixture.go: auth.pointed hands a trust map to " + authPackage + ".reset",
			"fixture.go: auth.value hands a trust map to a function value",
		}, "\n")
		if got != want {
			t.Fatalf("census answered:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("BuildersMakeTheirMap", func(t *testing.T) {
		for body, aliased := range map[string]bool{
			`trust := make(map[string]mfa.IdPTrust); trust["L"] = t`:                               false,
			`var trust map[string]mfa.IdPTrust; trust = map[string]mfa.IdPTrust{}; trust["L"] = t`: false,
			`trust := a.IdPTrust; trust["L"] = t`:                                                  true,
			`trust := map[string]mfa.IdPTrust{}; trust = a.IdPTrust; trust["L"] = t`:               true,
			`trust, _ := given(a); trust["L"] = t`:                                                 true,
			`a.IdPTrust["L"] = t`:                                                                  true,
			`handed["L"] = t`:                                                                      true,
		} {
			fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import "github.com/iterion-cloud/iterion/pkg/auth/mfa"
func given(a mfa.Account) (map[string]mfa.IdPTrust, error) { return a.IdPTrust, nil }
type accountPlan struct{}
func (*accountPlan) linkTrust(a mfa.Account, t mfa.IdPTrust, handed map[string]mfa.IdPTrust) { `+body+` }
`)
			if err != nil {
				t.Fatal(err)
			}
			want := ""
			if aliased {
				want = "fixture.go: auth.accountPlan.linkTrust writes into a trust map it did not make"
			}
			if got := strings.Join(trustMapViolations(fixture), "\n"); got != want {
				t.Errorf("%s: census answered %q, want %q", body, got, want)
			}
		}
	})
}

// verifiedAtReaders may read an evidence's VerifiedAt: the watermark only
// orders observations and is never a trust judgement (R5-F3).
var verifiedAtReaders = []string{
	"auth.Service.writeLinkEvidence",      // first sight and watermark
	"auth.Service.recordCallbackEvidence", // watermark only
	"mfa.linkEvidenceRowOf",               // first sight cannot follow the watermark
	"mfa.linkEvidenceEqual",               // exact compare-and-set
	"mfa.observeStep",                     // watermark advance
	"mfa.MongoStore.ObserveLinkEvidence",  // watermark update
	"mfa.IdPEvidence.valid",               // the minted shape
	"mfa.evidenceAfter",                   // the order of observations
	"mfa.storedProof",                     // a store round trip's normal form
	"mfa.sameEvidence",                    // a proof's identity, never its trust
}

func verifiedAtViolations(p *modtypes.Package) []string {
	field := mfaPackage + ".IdPEvidence.VerifiedAt"
	var out []string
	walkDecls(p, func(file, name string, n ast.Node, written map[ast.Expr]bool) bool {
		if e, ok := n.(ast.Expr); ok && !written[e] && fieldOf(p.Info, e) == field && !slices.Contains(verifiedAtReaders, name) {
			out = append(out, fmt.Sprintf("%s: %s reads IdPEvidence.VerifiedAt", file, name))
		}
		return true
	})
	return out
}

// TestEvidenceVerifiedAtNotJudged: an evidence's VerifiedAt is read only
// to order observations, never by a trust judgement.
func TestEvidenceVerifiedAtNotJudged(t *testing.T) {
	m := load(t)
	for _, p := range m.Packages {
		for _, v := range verifiedAtViolations(p) {
			t.Error(v)
		}
	}
	t.Run("SelfCheck", func(t *testing.T) {
		fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import ("time"; "github.com/iterion-cloud/iterion/pkg/auth/mfa")
func idpStands(ev mfa.IdPEvidence, now time.Time) bool { return now.Sub(ev.VerifiedAt) < time.Hour }
func stamp(ev *mfa.IdPEvidence, now time.Time) { ev.VerifiedAt = now }
`)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := strings.Join(verifiedAtViolations(fixture), "\n"), "fixture.go: auth.idpStands reads IdPEvidence.VerifiedAt"; got != want {
			t.Fatalf("census answered:\n%s\nwant:\n%s", got, want)
		}
	})
}

// openingLinkViolations judges I-O2: Choice.Alone is written only where a
// ticket is issued and read only by the opening reader, and a primary's
// mail anchor opens a link only inside opensLink.
func openingLinkViolations(p *modtypes.Package) []string {
	alone, binding := mfaPackage+".Choice.Alone", mfaPackage+".Binding"
	var out []string
	walkDecls(p, func(file, name string, n ast.Node, written map[ast.Expr]bool) bool {
		report := func(what string) { out = append(out, fmt.Sprintf("%s: %s %s", file, name, what)) }
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if fieldOf(p.Info, x) != alone {
				return true
			}
			if written[x] && name != "mfa.Service.issue" {
				report("writes Choice.Alone")
			}
			if !written[x] && name != "mfa.Service.linkChoice" {
				report("reads Choice.Alone")
			}
		case *ast.CompositeLit:
			if typeName(p.Info.TypeOf(x)) != mfaPackage+".Choice" {
				return true
			}
			for _, el := range x.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "Alone" {
						report("writes Choice.Alone")
					}
				}
			}
		case *ast.CallExpr:
			sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Contains" || len(x.Args) != 1 || name == "mfa.Binding.opensLink" {
				return true
			}
			anchors, ok := ast.Unparen(sel.X).(*ast.SelectorExpr)
			if !ok || anchors.Sel.Name != "Anchors" {
				return true
			}
			primary, ok := ast.Unparen(anchors.X).(*ast.SelectorExpr)
			if !ok || primary.Sel.Name != "Primary" || typeName(p.Info.TypeOf(primary.X)) != binding {
				return true
			}
			if c, ok := p.Info.Types[x.Args[0]]; ok && c.Value != nil && c.Value.String() == `"mail"` {
				report("opens on a primary's mail anchor")
			}
		}
		return true
	})
	return out
}

// TestOpeningLinkPredicateShared holds I-O2: opensLink is the only
// opening-link predicate, Choice.Alone is written only by issue and read
// only by linkChoice.
func TestOpeningLinkPredicateShared(t *testing.T) {
	m := load(t)
	for _, p := range m.Packages {
		for _, v := range openingLinkViolations(p) {
			t.Error(v)
		}
	}
	t.Run("SelfCheck", func(t *testing.T) {
		fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import "github.com/iterion-cloud/iterion/pkg/auth/mfa"
func thirdCopy(b mfa.Binding, id string) bool { return id != b.Primary.FactorID && b.Primary.Anchors.Contains(mfa.Mail) }
func mark(c *mfa.Choice) { c.Alone = true }
func markLiteral() mfa.Choice { return mfa.Choice{ID: "L", Alone: true} }
func trust(c mfa.Choice) bool { return c.Alone }
`)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(openingLinkViolations(fixture), "\n")
		want := strings.Join([]string{
			"fixture.go: auth.thirdCopy opens on a primary's mail anchor",
			"fixture.go: auth.mark writes Choice.Alone",
			"fixture.go: auth.markLiteral writes Choice.Alone",
			"fixture.go: auth.trust reads Choice.Alone",
		}, "\n")
		if got != want {
			t.Fatalf("census answered:\n%s\nwant:\n%s", got, want)
		}
	})
}

// besideProofCallers names, for each function that judges a flagged link's
// own proof, its only callers: the class split and the methods of a first
// enrolment are read in one predicate, whose identity check comes first, and
// the callback and the two satisfactions alone ask it (ADR-191 §4).
var besideProofCallers = map[string][]string{
	"pkg/auth/mfa.FirstEnrolmentSecond":    {"mfa.Policy.BesideProofMeets"},
	"pkg/auth/mfa.Policy.amrUsableByClass": {"mfa.Policy.BesideProofMeets", "mfa.Policy.idpUsable"},
	"pkg/auth/mfa.Policy.BesideProofMeets": {"auth.Service.FinishLinkProof", "auth.carriedSatisfies", "auth.receiptSatisfies"},
}

// besideProofViolations lists another caller of the predicate or of its two
// terms, and a satisfaction that judges a record its caller did not pass.
func besideProofViolations(p *modtypes.Package) []string {
	var out []string
	walkDecls(p, func(file, name string, n ast.Node, written map[ast.Expr]bool) bool {
		report := func(what string) { out = append(out, fmt.Sprintf("%s: %s %s", file, name, what)) }
		satisfies := name == "auth.carriedSatisfies" || name == "auth.receiptSatisfies"
		if e, ok := n.(ast.Expr); ok && satisfies && written[e] {
			root := ast.Unparen(e)
			for sel, ok := root.(*ast.SelectorExpr); ok; sel, ok = root.(*ast.SelectorExpr) {
				root = ast.Unparen(sel.X)
			}
			if id, ok := root.(*ast.Ident); ok && id.Name == "rec" {
				report("writes the record it judges")
			}
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fn := callee(p.Info, call.Fun)
		if fn == nil {
			return true
		}
		callers, known := besideProofCallers[symbol(fn)]
		if !known {
			return true
		}
		if !slices.Contains(callers, name) {
			report("calls " + fn.Name())
		}
		if id, ok := ast.Unparen(call.Args[0]).(*ast.Ident); satisfies && (!ok || id.Name != "rec") {
			report("judges another record than its caller's")
		}
		return true
	})
	return out
}

// TestBesideProofSingleSplit: no act judges a flagged link's own proof by a
// split of its own.
func TestBesideProofSingleSplit(t *testing.T) {
	m := load(t)
	seen := map[string]bool{}
	for _, p := range m.Packages {
		for _, v := range besideProofViolations(p) {
			t.Error(v)
		}
		walkDecls(p, func(_, name string, n ast.Node, _ map[ast.Expr]bool) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if fn := callee(p.Info, call.Fun); fn != nil && besideProofCallers[symbol(fn)] != nil {
					seen[symbol(fn)+" "+name] = true
				}
			}
			return true
		})
	}
	for fn, callers := range besideProofCallers {
		for _, name := range callers {
			if !seen[fn+" "+name] {
				t.Errorf("%s no longer calls %s: the census would guard nothing there", name, fn)
			}
		}
	}
	t.Run("SelfCheck", func(t *testing.T) {
		fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import "github.com/iterion-cloud/iterion/pkg/auth/mfa"
func ownSplit(ev mfa.IdPEvidence, usable bool) bool { return !usable || mfa.FirstEnrolmentSecond(mfa.FamilyEntra, ev.AMR) }
func third(p mfa.Policy, t mfa.IdPTrust, ev *mfa.IdPEvidence) bool { return p.BesideProofMeets(t, ev) }
func carriedSatisfies(p mfa.Policy, rec mfa.IdPTrust, ev *mfa.IdPEvidence) bool {
	rec.Epoch = ev.Epoch
	return p.BesideProofMeets(rec, ev)
}
func receiptSatisfies(p mfa.Policy, rec, live mfa.IdPTrust, ev *mfa.IdPEvidence) bool { return p.BesideProofMeets(live, ev) }
`)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(besideProofViolations(fixture), "\n")
		want := strings.Join([]string{
			"fixture.go: auth.ownSplit calls FirstEnrolmentSecond",
			"fixture.go: auth.third calls BesideProofMeets",
			"fixture.go: auth.carriedSatisfies writes the record it judges",
			"fixture.go: auth.receiptSatisfies judges another record than its caller's",
		}, "\n")
		if got != want {
			t.Fatalf("census answered:\n%s\nwant:\n%s", got, want)
		}
	})
}

// levelRankReaders judge a proof's stored level: the stored assurance's
// shape and a held factor's level in meets, never a link proof's, whose
// level is evaluation.level's alone (I1).
var levelRankReaders = []string{"mfa.evaluation.storedValid", "mfa.evaluation.meets"}

// proofSites are the reviewed calls of Credential.Proof in pkg/auth/mfa
// that are no projection of a fresh answer; a projection goes through
// evaluation.projected, which lends a link its evidence.
var proofSites = []string{
	"mfa.Policy.Restriction",       // a held factor's acceptance
	"mfa.Policy.mailboxHeld",       // the mailbox's hold
	"mfa.Policy.usableHeld",        // a held factor's acceptance
	"mfa.PreparedEnrollment.Proof", // a factor's enrolment proof
	"mfa.Snapshot.award",           // a hold's excluded filters
	"mfa.Snapshot.replayRevision",  // a hold's excluded filters
	"mfa.emailOTP.Verify",          // a verified mailbox proof
	"mfa.evaluation.held",          // a held factor's acceptance
	"mfa.evaluation.heldSecond",    // a held factor's acceptance
	"mfa.evaluation.offerable",     // a held factor or the mailbox
	"mfa.evaluation.opening",       // a primary's account-level trust (Rule 11)
	"mfa.evaluation.prepare",       // a verified proof, its evidence copied
	"mfa.evaluation.projected",     // the projection
	"mfa.recovery.Verify",          // a verified recovery proof
	"mfa.search.candidates",        // an answer's exclusion
	"mfa.totp.Verify",              // a verified TOTP proof
}

// requestLiteralExempt are the pkg/auth functions whose mfa.Request
// literal sets no StepUpArmed: an empty literal returned with an error,
// a request resolvePolicy completes (it sets the arming from the facts'
// one observation), or the listed password-only fixture.
var requestLiteralExempt = []string{
	"auth.Service.DeviceStanding",        // evaluatePresentation → policyDecision
	"auth.Service.MyMFAPolicy",           // resolvePolicy
	"auth.Service.carry",                 // evaluatePresentation → policyDecision
	"auth.Service.enrolmentRoom",         // resolvePolicy
	"auth.Service.opening",               // policyDecision
	"auth.Service.presentationRequest",   // its callers resolve (evaluatePresentation, resolvePolicy)
	"auth.Service.replaceProvingSession", // evaluatePresentation
	"auth.Service.replaceSession",        // policyDecision
	"auth.Service.reviewPATDeadline",     // resolvePolicy
	"auth.sessionVerdictForTest",         // a password-only fixture
	"auth.signInRequest",                 // its callers' policyDecision
}

func singleSiteViolations(p *modtypes.Package) (ranks, proofs, requests []string) {
	walkDecls(p, func(file, name string, n ast.Node, _ map[ast.Expr]bool) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr)
			if !ok {
				return true
			}
			fn, ok := p.Info.Uses[sel.Sel].(*types.Func)
			if !ok || fn.Pkg() == nil || fn.Pkg().Path() != mfaPackage {
				return true
			}
			recv := fn.Type().(*types.Signature).Recv()
			switch {
			case fn.Name() == "rank" && fieldOf(p.Info, sel.X) == mfaPackage+".Proof.Level" && !slices.Contains(levelRankReaders, name):
				ranks = append(ranks, fmt.Sprintf("%s: %s ranks a proof's stored level", file, name))
			case fn.Name() == "Proof" && recv != nil && typeName(recv.Type()) == mfaPackage+".Credential" && p.ImportPath == mfaPackage:
				proofs = append(proofs, name)
			}
		case *ast.CompositeLit:
			if p.ImportPath != authPackage || typeName(p.Info.TypeOf(x)) != mfaPackage+".Request" || len(x.Elts) == 0 {
				return true
			}
			for _, el := range x.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "StepUpArmed" {
						return true
					}
				}
			}
			requests = append(requests, name)
		}
		return true
	})
	slices.Sort(proofs)
	proofs = slices.Compact(proofs)
	slices.Sort(requests)
	requests = slices.Compact(requests)
	return ranks, proofs, requests
}

// TestMultiFactorSingleSite: a proof's level is judged through
// evaluation.level, a fresh answer is projected through
// evaluation.projected, and every pkg/auth request literal that reaches an
// evaluation without resolvePolicy sets the facts' step-up arming.
func TestMultiFactorSingleSite(t *testing.T) {
	m := load(t)
	var proofs, requests []string
	for _, p := range m.Packages {
		ranks, ps, rs := singleSiteViolations(p)
		for _, v := range ranks {
			t.Error(v)
		}
		proofs = append(proofs, ps...)
		requests = append(requests, rs...)
	}
	if !slices.Equal(proofs, proofSites) {
		t.Errorf("Credential.Proof is called by %q, reviewed %q: a projection of a fresh answer goes through evaluation.projected", proofs, proofSites)
	}
	if !slices.Equal(requests, requestLiteralExempt) {
		t.Errorf("mfa.Request literals without StepUpArmed in %q, reviewed %q: one that reaches an evaluation without resolvePolicy sets the facts' arming", requests, requestLiteralExempt)
	}
	t.Run("SelfCheck", func(t *testing.T) {
		fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import ("time"; "github.com/iterion-cloud/iterion/pkg/auth/mfa")
func warn(a mfa.Account, now time.Time) mfa.Decision { return mfa.Evaluate(mfa.Request{Account: a, Now: now}) }
func armed(a mfa.Account, now time.Time, on bool) mfa.Decision { return mfa.Evaluate(mfa.Request{Account: a, Now: now, StepUpArmed: on}) }
func zero() mfa.Request { return mfa.Request{} }
`)
		if err != nil {
			t.Fatal(err)
		}
		_, _, got := singleSiteViolations(fixture)
		if !slices.Equal(got, []string{"auth.warn"}) {
			t.Fatalf("census answered %q, want auth.warn", got)
		}
	})
}
