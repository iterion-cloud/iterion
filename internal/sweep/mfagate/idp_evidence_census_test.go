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
// into one (I-T11, R4-F3): the replay's overlay and pkg/auth's builder.
var trustMapBuilders = []string{"mfa.Account.withIdPTrust", "auth.accountPlan.linkTrust"}

func trustMapViolations(p *modtypes.Package) []string {
	trust, hint := mfaPackage+".IdPTrust", mfaPackage+".LinkEvidence"
	var out []string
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
			id, ok := ast.Unparen(x.Fun).(*ast.Ident)
			if !ok || len(x.Args) == 0 {
				return true
			}
			if b, ok := p.Info.Uses[id].(*types.Builtin); ok && (b.Name() == "delete" || b.Name() == "clear") &&
				(mapOf(p.Info, x.Args[0], trust) || mapOf(p.Info, x.Args[0], hint)) && !slices.Contains(trustMapBuilders, name) {
				report(b.Name() + "s from a trust map")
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
import "github.com/iterion-cloud/iterion/pkg/auth/mfa"
func overlayInPlace(a mfa.Account, t mfa.IdPTrust) { a.IdPTrust["L"] = t }
func dropHint(a mfa.Account) { delete(a.IdPEvidence, "L") }
func clearTrust(f mfa.Facts) { clear(f.Account.IdPTrust) }
func alias(a mfa.Account) { m := a.IdPTrust; m["L"] = mfa.IdPTrust{} }
func shared(t mfa.IdPTrust) { t.RequiredAMR[0][0] = "pwd" }
func sharedSet(t mfa.IdPTrust) { t.RequiredAMR[0] = nil }
func fresh(t mfa.IdPTrust) mfa.IdPTrust { t.RequiredAMR = nil; return t }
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
		}, "\n")
		if got != want {
			t.Fatalf("census answered:\n%s\nwant:\n%s", got, want)
		}
	})
}

// verifiedAtReaders may read an evidence's VerifiedAt: the watermark only
// orders observations and is never a trust judgement (R5-F3).
var verifiedAtReaders = []string{
	"mfa.IdPEvidence.valid", // the minted shape
	"mfa.evidenceAfter",     // the order of observations
	"mfa.storedProof",       // a store round trip's normal form
	"mfa.sameEvidence",      // a proof's identity, never its trust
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
