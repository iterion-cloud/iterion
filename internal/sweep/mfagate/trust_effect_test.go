package mfagate

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

// trustFieldWriters are the functions that write a trust field of an
// account outside a trustInEffect branch, each with what gates the value
// it writes. Any other write clears the field or stands in such a branch.
var trustFieldWriters = map[string]string{
	"identity.AccountProvenance.Clone":      "copies the record",
	"identity.AccountProvenance.RecordLink": "writes the birth cursor its caller read (TestTrustFromAtBirth)",
	"identity.AccountProvenance.NarrowLink": "keeps the birth the manifest holds",
	"auth.lossState.write":                  "writes the state foldVoids built where trust is in effect",
}

// trustAnswers are the functions whose answer carries trustInEffect to the
// write: every return but the one that writes nothing stands behind it.
var trustAnswers = map[string]func(p *modtypes.Package, e ast.Expr) bool{
	"auth.Service.birthCursor":  func(_ *modtypes.Package, e ast.Expr) bool { l, ok := e.(*ast.BasicLit); return ok && l.Value == "0" },
	"auth.Service.evidenceStep": func(p *modtypes.Package, e ast.Expr) bool { return usesConst(p.Info, e, mfa, "EvidenceSkip") },
}

// trustGatedFields are the provenance fields an unarmed fleet never writes.
var trustGatedFields = []string{"AccountProvenance.FlagKept", "AccountProvenance.TrustSeen", "AccountProvenance.ProtectionEndedSeq", "LinkEntry.TrustFrom"}

func usesConst(info *types.Info, e ast.Expr, pkg, name string) bool {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	c, ok := info.Uses[sel.Sel].(*types.Const)
	return ok && c.Pkg() != nil && c.Pkg().Path() == pkg && c.Name() == name
}

// inEffect accepts a condition that held trustInEffect, or trustView's own
// predicate, or that the answer of an evidenceStep call of in was one to
// write.
func inEffect(p *modtypes.Package, in ast.Node) func(ast.Expr, bool) bool {
	return func(e ast.Expr, value bool) bool {
		switch e := e.(type) {
		case *ast.CallExpr:
			fn := callee(p.Info, e.Fun)
			return value && fn != nil && (symbol(fn) == service+"trustInEffect" || symbol(fn) == "pkg/auth.trustView.inEffect")
		case *ast.BinaryExpr:
			step, ok := ast.Unparen(e.X).(*ast.Ident)
			return ok && (e.Op == token.EQL && !value || e.Op == token.NEQ && value) &&
				usesConst(p.Info, e.Y, mfa, "EvidenceSkip") && soleSource(p, in, step) == service+"evidenceStep"
		}
		return false
	}
}

// soleSource is the symbol of the function whose call makes the one
// assignment of id's variable in the function in; empty otherwise.
func soleSource(p *modtypes.Package, in ast.Node, id *ast.Ident) string {
	v, source, assigned := p.Info.Uses[id], "", 0
	ast.Inspect(in, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range as.Lhs {
			l, ok := ast.Unparen(lhs).(*ast.Ident)
			if !ok || v == nil || p.Info.Defs[l] != v && p.Info.Uses[l] != v {
				continue
			}
			assigned++
			if call, ok := ast.Unparen(as.Rhs[0]).(*ast.CallExpr); ok && len(as.Rhs) == 1 {
				if fn := callee(p.Info, call.Fun); fn != nil {
					source = symbol(fn)
				}
			}
		}
		return true
	})
	if assigned != 1 {
		return ""
	}
	return source
}

func isNil(info *types.Info, e ast.Expr) bool { return info.Types[e].IsNil() }

// trustWriteViolations lists p's writes of a trust field, and of a link
// evidence hint, that trustInEffect does not gate. used collects the listed
// functions met.
func trustWriteViolations(p *modtypes.Package, used map[string]bool) []string {
	var out []string
	walkStacks(p, func(file, name string, stack []ast.Node) {
		gated := func() bool { return dominated(stack, inEffect(p, innermost(stack)), nil) }
		written := func(what string) {
			if _, listed := trustFieldWriters[name]; listed {
				used[name] = true
			} else if !gated() {
				out = append(out, fmt.Sprintf("%s: %s writes %s outside trustInEffect", file, name, what))
			}
		}
		field := func(e ast.Expr) string {
			if sel, ok := ast.Unparen(e).(*ast.SelectorExpr); ok {
				if f := provenanceField(p.Info, sel); slices.Contains(trustGatedFields, f) {
					return f
				}
			}
			return ""
		}
		switch n := stack[len(stack)-1].(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				cleared := len(n.Lhs) == len(n.Rhs) && isNil(p.Info, n.Rhs[i])
				if f := field(lhs); f != "" && !cleared {
					written(f)
				}
			}
		case *ast.IncDecStmt:
			if f := field(n.X); f != "" {
				written(f)
			}
		case *ast.UnaryExpr:
			if f := field(n.X); f != "" && n.Op == token.AND {
				written("through the address of " + f)
			}
		case *ast.CompositeLit:
			switch typ := typeName(p.Info.TypeOf(n)); typ {
			case identity + ".AccountProvenance", identity + ".LinkEntry", authPackage + ".lossState":
				for _, e := range n.Elts {
					kv, ok := e.(*ast.KeyValueExpr)
					if !ok {
						out = append(out, fmt.Sprintf("%s: %s builds a positional %s", file, name, strings.TrimPrefix(typ, module)))
						break
					}
					id, ok := kv.Key.(*ast.Ident)
					if !ok {
						continue
					}
					if f := provenanceVar(p.Info.Uses[id]); slices.Contains(trustGatedFields, f) {
						written(f)
					} else if typ == authPackage+".lossState" && id.Name == "trustSeen" {
						written("a folded loss state")
					}
				}
			}
		case *ast.SelectorExpr:
			fn, ok := p.Info.Uses[n.Sel].(*types.Func)
			if ok && fn.Pkg() != nil && fn.Pkg().Path() == mfa && fn.Signature().Recv() != nil && (fn.Name() == "RecordLinkEvidence" || fn.Name() == "ObserveLinkEvidence") {
				written("a hint through " + fn.Name())
			}
		case *ast.ReturnStmt:
			nothing, answers := trustAnswers[name]
			if !answers {
				return
			}
			used[name] = true
			if len(n.Results) == 0 || !nothing(p, ast.Unparen(n.Results[0])) && !gated() {
				out = append(out, fmt.Sprintf("%s: %s answers a write outside trustInEffect", file, name))
			}
		case *ast.BasicLit:
			// A write by path would name the field: only its tag does.
			if n.Kind != token.STRING {
				return
			}
			for _, tag := range []string{"flag_kept", "trust_seen", "protection_ended_seq", "trust_from"} {
				if strings.Contains(n.Value, tag) && !strings.Contains(n.Value, `bson:"`) {
					out = append(out, fmt.Sprintf("%s: %s spells %s", file, name, tag))
				}
			}
		}
	})
	slices.Sort(out)
	return out
}

const trustFixtureHead = `package auth
import (
	"context"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)
type Service struct{ hints mfa.EvidenceStore }
type lossState struct{ sticky bool; flagKept *mfa.KeptFlag; trustSeen []mfa.TrustMark }
func (s *Service) trustInEffect(mfa.Account, ...mfa.ProviderTrust) bool { return false }
var _ context.Context
var _ identity.AccountProvenance
`

// TestTrustInEffectWrites: the trust fields of an account, and the link
// evidence hints, are written only where trust is in effect (ADR-191 §10):
// a fleet with no flag writes what it wrote before them. Clearing a field
// is no write: it restores the shape an earlier binary wrote.
func TestTrustInEffectWrites(t *testing.T) {
	m := load(t)
	used := map[string]bool{}
	for _, p := range m.Packages {
		for _, v := range trustWriteViolations(p, used) {
			t.Error(v)
		}
	}
	for name := range trustFieldWriters {
		if !used[name] {
			t.Errorf("%s writes no trust field any more: drop its row", name)
		}
	}
	for name := range trustAnswers {
		if !used[name] {
			t.Errorf("%s is gone: the census guards nothing through it", name)
		}
	}
	cases := map[string]struct{ src, want string }{
		"Gated": {`func (s *Service) act(a mfa.Account, p *identity.AccountProvenance, k *mfa.KeptFlag) {
	if s.trustInEffect(a) { p.FlagKept = k }
}
func (s *Service) guard(a mfa.Account, p *identity.AccountProvenance, k *mfa.KeptFlag) {
	if k == nil || !s.trustInEffect(a) { return }
	p.FlagKept, p.ProtectionEndedSeq = k, 1
}
func clear(p *identity.AccountProvenance) { p.Marked, p.FlagKept = false, nil }`, ""},
		"FlagKeptUndominated": {`func (s *Service) act(a mfa.Account, p *identity.AccountProvenance, k *mfa.KeptFlag) {
	if s.trustInEffect(a) { p.Sticky = true }
	p.FlagKept = k
}`, "fixture.go: auth.Service.act writes AccountProvenance.FlagKept outside trustInEffect"},
		"WrongBranch": {`func (s *Service) act(a mfa.Account, p *identity.AccountProvenance) {
	if s.trustInEffect(a) { return }
	p.ProtectionEndedSeq = 1
}`, "fixture.go: auth.Service.act writes AccountProvenance.ProtectionEndedSeq outside trustInEffect"},
		"EitherHolds": {`func (s *Service) act(a mfa.Account, e *identity.LinkEntry, armed bool) {
	if armed || s.trustInEffect(a) { e.TrustFrom++ }
}`, "fixture.go: auth.Service.act writes LinkEntry.TrustFrom outside trustInEffect"},
		"LaterClosure": {`func (s *Service) act(a mfa.Account, p *identity.AccountProvenance) func() {
	if !s.trustInEffect(a) { return nil }
	return func() { p.TrustSeen = append(p.TrustSeen, mfa.TrustMark{}) }
}`, "fixture.go: auth.Service.act writes AccountProvenance.TrustSeen outside trustInEffect"},
		"Literals": {`func build(k *mfa.KeptFlag) (identity.AccountProvenance, lossState) {
	return identity.AccountProvenance{FlagKept: k}, lossState{trustSeen: nil}
}
func positional() lossState { return lossState{false, nil, nil} }
func address(p *identity.AccountProvenance) **mfa.KeptFlag { return &p.FlagKept }
var path = "provenance.flag_kept"`, `fixture.go: auth.address writes through the address of AccountProvenance.FlagKept outside trustInEffect
fixture.go: auth.build writes AccountProvenance.FlagKept outside trustInEffect
fixture.go: auth.build writes a folded loss state outside trustInEffect
fixture.go: auth.package-level spells flag_kept
fixture.go: auth.positional builds a positional pkg/auth.lossState`},
		"Hints": {`func (s *Service) evidenceStep(a mfa.Account, seen bool) (mfa.EvidenceStep, *mfa.LinkEvidence) {
	if seen { return mfa.EvidenceObserve, nil }
	if !s.trustInEffect(a) { return mfa.EvidenceSkip, nil }
	return mfa.EvidenceObserve, nil
}
func (s *Service) gated(ctx context.Context, a mfa.Account) error {
	step, _ := s.evidenceStep(a, false)
	if step == mfa.EvidenceSkip { return nil }
	return s.hints.RecordLinkEvidence(ctx, "", "", nil, mfa.LinkEvidence{})
}
func (s *Service) other(ctx context.Context, step mfa.EvidenceStep) error {
	if step == mfa.EvidenceSkip { return nil }
	return s.hints.RecordLinkEvidence(ctx, "", "", nil, mfa.LinkEvidence{})
}
func (s *Service) observes(ctx context.Context) { _, _ = s.hints.ObserveLinkEvidence(ctx, "", "", mfa.LinkEvidence{}, mfa.LinkEvidence{}) }`,
			`fixture.go: auth.Service.evidenceStep answers a write outside trustInEffect
fixture.go: auth.Service.observes writes a hint through ObserveLinkEvidence outside trustInEffect
fixture.go: auth.Service.other writes a hint through RecordLinkEvidence outside trustInEffect`},
	}
	for name, tc := range cases {
		t.Run("SelfCheck/"+name, func(t *testing.T) {
			fixture, err := m.CheckSource(authPackage, "fixture.go", trustFixtureHead+tc.src+"\n")
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(trustWriteViolations(fixture, map[string]bool{}), "\n"); got != tc.want {
				t.Fatalf("census answered:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// ackSites lists what counts the voids an account's loss state absorbed:
// the marks built or changed, the calls of ackVoids, and the writes of the
// field the marks persist in.
func ackSites(p *modtypes.Package) []string {
	var sites []string
	mark := func(e ast.Expr) bool {
		sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
		return ok && typeName(p.Info.TypeOf(sel.X)) == mfa+".TrustMark"
	}
	walkStacks(p, func(_, name string, stack []ast.Node) {
		switch n := stack[len(stack)-1].(type) {
		case *ast.CompositeLit:
			if typeName(p.Info.TypeOf(n)) == mfa+".TrustMark" {
				sites = append(sites, name+":builds")
			}
		case *ast.UnaryExpr:
			if n.Op == token.AND && (mark(n.X) || typeName(p.Info.TypeOf(n.X)) == mfa+".TrustMark") {
				sites = append(sites, name+":address")
			}
		case *ast.IncDecStmt:
			if mark(n.X) {
				sites = append(sites, name+":changes")
			}
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				if mark(lhs) {
					sites = append(sites, name+":changes")
				}
				if sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr); ok && provenanceField(p.Info, sel) == "AccountProvenance.TrustSeen" {
					sites = append(sites, name+":persists")
				}
			}
		case *ast.Ident:
			if fn, ok := p.Info.Uses[n].(*types.Func); ok && symbol(fn) == "pkg/auth.ackVoids" {
				sites = append(sites, name+":acks")
			}
		}
	})
	slices.Sort(sites)
	return slices.Compact(sites)
}

// TestTrustSeenWrittenByAck: ackVoids alone counts an absorbed void, and
// the fold that judged it alone asks for the count (ADR-191 §2 Rule 3): a
// count moved anywhere else would lose the void's judgement.
func TestTrustSeenWrittenByAck(t *testing.T) {
	m := load(t)
	var got []string
	for _, p := range m.Packages {
		got = append(got, ackSites(p)...)
	}
	slices.Sort(got)
	want := []string{
		"auth.accountPlan.foldVoids:acks",
		"auth.ackVoids:builds", "auth.ackVoids:changes",
		"auth.lossState.write:persists",
		"identity.AccountProvenance.Clone:persists",
	}
	if !slices.Equal(got, want) {
		t.Errorf("absorbed voids are counted at %v, want %v", got, want)
	}
	fixture, err := m.CheckSource(authPackage, "fixture.go", trustFixtureHead+`
func ackVoids(marks []mfa.TrustMark, key mfa.ProviderKey, voids int64) []mfa.TrustMark { return marks }
func literal() []mfa.TrustMark { return []mfa.TrustMark{{Voids: 1}} }
func bump(marks []mfa.TrustMark) { marks[0].Voids++ }
func set(marks []mfa.TrustMark, n int64) { marks[0].Voids = n }
func point(marks []mfa.TrustMark) *mfa.TrustMark { return &marks[0] }
func persist(p *identity.AccountProvenance, marks []mfa.TrustMark) { p.TrustSeen = marks }
func stray(marks []mfa.TrustMark) []mfa.TrustMark { return ackVoids(marks, "", 1) }
var ack = ackVoids
`)
	if err != nil {
		t.Fatal(err)
	}
	wantFixture := []string{"auth.bump:changes", "auth.literal:builds", "auth.package-level:acks", "auth.persist:persists", "auth.point:address", "auth.set:changes", "auth.stray:acks"}
	if got := ackSites(fixture); !slices.Equal(got, wantFixture) {
		t.Fatalf("fixture sites %v, want %v", got, wantFixture)
	}
}

// keptFlagSites lists the uses of the reset path an act kept, by what each
// does with it: clear writes nil, write sets it, copy carries the raw value
// to another FlagKept, read judges on it.
func keptFlagSites(p *modtypes.Package) []string {
	var sites []string
	kept := func(e ast.Expr) bool {
		sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "FlagKept" {
			return false
		}
		s := p.Info.Selections[sel]
		return s != nil && s.Kind() == types.FieldVal && typeName(s.Type()) == mfa+".KeptFlag"
	}
	// carried is the FlagKept e copies, itself or a clone of it.
	carried := func(e ast.Expr) ast.Expr {
		e = ast.Unparen(e)
		if call, ok := e.(*ast.CallExpr); ok && len(call.Args) == 0 {
			if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && sel.Sel.Name == "Clone" {
				e = ast.Unparen(sel.X)
			}
		}
		if kept(e) {
			return e
		}
		return nil
	}
	seen := map[ast.Expr]bool{}
	walkStacks(p, func(_, name string, stack []ast.Node) {
		pair := func(target, value ast.Expr, set bool) {
			if set {
				seen[target] = true
			}
			switch from := carried(value); {
			case isNil(p.Info, value):
				sites = append(sites, name+":clear")
			case from != nil:
				seen[from] = true
				sites = append(sites, name+":copy")
			default:
				sites = append(sites, name+":write")
			}
		}
		switch n := stack[len(stack)-1].(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				if !kept(lhs) {
					continue
				}
				if len(n.Lhs) != len(n.Rhs) {
					seen[ast.Unparen(lhs)] = true
					sites = append(sites, name+":write")
					continue
				}
				pair(ast.Unparen(lhs), n.Rhs[i], true)
			}
		case *ast.KeyValueExpr:
			if id, ok := n.Key.(*ast.Ident); ok && (id.Name == "FlagKept" || id.Name == "flagKept") && typeName(p.Info.TypeOf(n.Value)) == mfa+".KeptFlag" {
				pair(nil, n.Value, false)
			}
		case *ast.SelectorExpr:
			if kept(n) && !seen[n] {
				sites = append(sites, name+":read")
			}
		}
	})
	slices.Sort(sites)
	return slices.Compact(sites)
}

// TestFlagKeptReadsThroughLift: an account's kept reset path is judged only
// where the links it names may lift it, by ResetPath and the judge itself;
// every other site carries the raw value or clears it. A gate that read the
// field would hold a path a restored link lifted.
func TestFlagKeptReadsThroughLift(t *testing.T) {
	m := load(t)
	var got []string
	for _, p := range m.Packages {
		got = append(got, keptFlagSites(p)...)
	}
	slices.Sort(got)
	want := []string{
		"auth.Service.FinishTOTP:clear",
		"auth.Service.facts:copy",
		"auth.Service.reset:clear",
		"auth.Service.writeProtectionLoss:copy",
		"auth.accountPlan.foldVoids:copy",
		"auth.accountPlan.resolvePrimaries:copy",
		"auth.lossState.write:write",
		"identity.AccountProvenance.Clone:copy",
		"identity.AccountProvenance.Mark:clear",
		"mfa.Account.AfterEnrollment:clear",
		"mfa.Account.AfterProtectionLoss:clear", "mfa.Account.AfterProtectionLoss:read", "mfa.Account.AfterProtectionLoss:write",
		"mfa.Account.AfterReset:clear",
		"mfa.Account.ResetPath:read",
		"mfa.Account.liftedKept:read",
		"mfa.Account.withLossOf:copy",
		"mfa.ProtectionOutcome.Marked:clear",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the kept reset path is used at\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	fixture, err := m.CheckSource(authPackage, "fixture.go", trustFixtureHead+`
func gate(a mfa.Account) bool { return a.FlagKept != nil }
func provenance(p *identity.AccountProvenance) string { return string(p.FlagKept.Cause) }
func held(a mfa.Account) *mfa.KeptFlag { k := a.FlagKept; return k }
func carries(a mfa.Account, p *identity.AccountProvenance) { p.FlagKept = a.FlagKept.Clone() }
func loads(p *identity.AccountProvenance) mfa.Account { return mfa.Account{FlagKept: p.FlagKept} }
func sets(p *identity.AccountProvenance) { p.FlagKept = &mfa.KeptFlag{} }
func clears(p *identity.AccountProvenance) { p.FlagKept = nil }
`)
	if err != nil {
		t.Fatal(err)
	}
	wantFixture := []string{"auth.carries:copy", "auth.clears:clear", "auth.gate:read", "auth.held:read", "auth.loads:copy", "auth.provenance:read", "auth.sets:write"}
	if got := keptFlagSites(fixture); !slices.Equal(got, wantFixture) {
		t.Fatalf("fixture sites %v, want %v", got, wantFixture)
	}
}

// birthSites lists what gives a manifest entry its birth: each RecordLink
// with where its cursor comes from, each entry written back, and what the
// undo's entry was read from.
func birthSites(p *modtypes.Package) []string {
	var sites []string
	walkStacks(p, func(_, name string, stack []ast.Node) {
		switch n := stack[len(stack)-1].(type) {
		case *ast.SelectorExpr:
			fn, ok := p.Info.Uses[n.Sel].(*types.Func)
			if !ok || fn.Pkg() == nil || fn.Pkg().Path() != identity {
				return
			}
			switch symbol(fn) {
			case "pkg/identity.AccountProvenance.RecordLink":
				call, ok := stack[len(stack)-2].(*ast.CallExpr)
				if !ok || call.Fun != ast.Expr(n) || len(call.Args) != 3 {
					sites = append(sites, name+":records a value")
					return
				}
				sites = append(sites, name+":records "+birthOf(p, innermost(stack), call.Args[2]))
			case "pkg/identity.AccountProvenance.RestoreLink":
				sites = append(sites, name+":restores")
			}
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "priorEntry" || len(n.Lhs) != len(n.Rhs) || isNil(p.Info, n.Rhs[i]) {
					continue
				}
				from := "another value"
				if call, ok := ast.Unparen(n.Rhs[i]).(*ast.CallExpr); ok {
					if fn := callee(p.Info, call.Fun); fn != nil && symbol(fn) == "pkg/identity.AccountProvenance.LinkEntry" {
						from = "the manifest"
					}
				}
				sites = append(sites, name+":keeps "+from)
			}
		}
	})
	slices.Sort(sites)
	return sites
}

// birthOf names where a birth cursor comes from: the record linkAnchor
// answered in the same function, through birthCursor; none, a constant
// zero; or another value.
func birthOf(p *modtypes.Package, in ast.Node, e ast.Expr) string {
	if l, ok := ast.Unparen(e).(*ast.BasicLit); ok && l.Value == "0" {
		return "no birth"
	}
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok || len(call.Args) != 2 {
		return "another value"
	}
	fn := callee(p.Info, call.Fun)
	id, isID := ast.Unparen(call.Args[1]).(*ast.Ident)
	if fn == nil || symbol(fn) != service+"birthCursor" || !isID {
		return "another value"
	}
	if soleSource(p, in, id) != service+"linkAnchor" {
		return "another record"
	}
	return "the anchor's record"
}

// TestTrustFromAtBirth: a link's birth cursor is the trust record's that
// linkAnchor read in the link's own transaction, never an admission's, and
// an undo writes back the entry the manifest held. Only a link older than
// the manifest is born undated.
func TestTrustFromAtBirth(t *testing.T) {
	m := load(t)
	var got []string
	for _, p := range m.Packages {
		got = append(got, birthSites(p)...)
	}
	slices.Sort(got)
	want := []string{
		"auth.Service.createWithPrimary:records the anchor's record",
		"auth.Service.recordLink:keeps the manifest",
		"auth.Service.recordLink:records the anchor's record",
		"auth.Service.undoRecordedLink:restores",
		"auth.accountPlan.resolvePrimaries:records no birth",
		"identity.AccountProvenance.RecordLink:restores",
	}
	if !slices.Equal(got, want) {
		t.Errorf("link births come from\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	fixture, err := m.CheckSource(authPackage, "fixture.go", trustFixtureHead+`
type flow struct{ priorEntry *identity.LinkEntry }
func (s *Service) birthCursor(mfa.Account, mfa.ProviderTrust) int64 { return 0 }
func (s *Service) linkAnchor() (string, mfa.ProviderTrust, error) { return "", mfa.ProviderTrust{}, nil }
func (s *Service) admission(p *identity.AccountProvenance, l identity.OIDCLink, rec mfa.ProviderTrust) { p.RecordLink(l, l.CreatedAt, s.birthCursor(mfa.Account{}, rec)) }
func (s *Service) raw(p *identity.AccountProvenance, l identity.OIDCLink, rec mfa.ProviderTrust) { p.RecordLink(l, l.CreatedAt, rec.ChangeSeq) }
func (s *Service) replaced(p *identity.AccountProvenance, l identity.OIDCLink, old mfa.ProviderTrust) {
	_, rec, _ := s.linkAnchor()
	rec = old
	p.RecordLink(l, l.CreatedAt, s.birthCursor(mfa.Account{}, rec))
}
func (s *Service) good(p *identity.AccountProvenance, l identity.OIDCLink) {
	_, rec, _ := s.linkAnchor()
	p.RecordLink(l, l.CreatedAt, s.birthCursor(mfa.Account{}, rec))
}
func value(p *identity.AccountProvenance) any { return p.RecordLink }
func rewrite(p *identity.AccountProvenance, e identity.LinkEntry) { p.RestoreLink(e) }
func keep(f *flow, e *identity.LinkEntry) { f.priorEntry = e }
`)
	if err != nil {
		t.Fatal(err)
	}
	wantFixture := []string{
		"auth.Service.admission:records another record", "auth.Service.good:records the anchor's record",
		"auth.Service.raw:records another value", "auth.Service.replaced:records another record",
		"auth.keep:keeps another value", "auth.rewrite:restores", "auth.value:records a value",
	}
	if got := birthSites(fixture); !slices.Equal(got, wantFixture) {
		t.Fatalf("fixture sites %v, want %v", got, wantFixture)
	}
}
