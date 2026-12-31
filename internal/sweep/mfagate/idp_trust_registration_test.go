package mfagate

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

const (
	authPackage   = module + "pkg/auth"
	idpTrustStep  = "mfa-idp-trust-armed"
	idpTrustCapab = "mfa-idp-trust-v1"

	idpTrustPackage = module + "pkg/migrate/steps/mfaidptrust"
)

// idpTrustReads are the functions of pkg/auth allowed to read each piece of
// the idp-trust arming. The observer is loaded by observedArms (the gate's
// one observation) and by the latch; the armed bit is read by the gate;
// the claim by the writer epoch (from the registration); the latch by the
// writes that follow trust in effect.
var idpTrustReads = map[string][]string{
	"Service.idpTrustObserver": {"Service.SetIdPTrustObserver", "Service.observedArms", "Service.IdPTrustArmed"},
	"mfaArms.idpTrustArmed":    {"Service.idpTrustGate"},
	"mfaArms.idpTrustClaim":    {"Service.writerEpoch"},
	"Service.IdPTrustArmed":    {"Service.trustView"},
}

// idpTrustGated are the functions that must decide through idpTrustGate.
// The widenings and the reopen join the list in the commits that add them.
var idpTrustGated = []string{"Service.emailOTPAllowance"}

// idpTrustReadViolations judges one package against idpTrustReads and
// idpTrustGated, by the type of each selector, never its spelling.
func idpTrustReadViolations(p *modtypes.Package) []string {
	var out []string
	gates := map[string]bool{}
	seen := map[string]bool{}
	for i, f := range p.Files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			if r := receiverName(fn); r != "" {
				name = r + "." + name
			}
			seen[name] = true
			keys := map[ast.Expr]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if kv, ok := n.(*ast.KeyValueExpr); ok {
					keys[kv.Key] = true
				}
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				s := p.Info.Selections[sel]
				if s == nil {
					return true
				}
				recv := s.Recv()
				if ptr, ok := recv.(*types.Pointer); ok {
					recv = ptr.Elem()
				}
				named, ok := types.Unalias(recv).(*types.Named)
				if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != p.ImportPath {
					return true
				}
				key := named.Obj().Name() + "." + s.Obj().Name()
				if key == "Service.idpTrustGate" {
					gates[name] = true
				}
				allowed, tracked := idpTrustReads[key]
				if tracked && !slices.Contains(allowed, name) {
					out = append(out, fmt.Sprintf("%s: %s reads %s", p.FileRels[i], name, key))
				}
				return true
			})
		}
	}
	for _, g := range idpTrustGated {
		if seen[g] && !gates[g] {
			out = append(out, g+" does not decide through idpTrustGate")
		}
	}
	slices.Sort(out)
	return out
}

// TestIdPTrustGateSingleRead: every act mfa-idp-trust-armed arms reads the
// step through idpTrustGate, which reads it from observedArms: the ordering
// check (D-31) and the gate share one observation, and no act reads the
// observer, the latch or the armed bit on its own.
func TestIdPTrustGateSingleRead(t *testing.T) {
	m := load(t)
	p := m.Package(authPackage)
	if p == nil {
		t.Fatal("no pkg/auth")
	}
	for _, v := range idpTrustReadViolations(p) {
		t.Error(v)
	}
	t.Run("SelfCheck/DirectObserverRead", func(t *testing.T) {
		fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import "time"
type observer func() (time.Time, time.Time, bool)
type Service struct{ idpTrustObserver observer }
type mfaArms struct{ idpTrustArmed bool }
func (s *Service) idpTrustGate(refusal error) error { return refusal }
func (s *Service) emailOTPAllowance() error {
	if _, armed, _ := s.idpTrustObserver(); armed.IsZero() {
		return nil
	}
	return nil
}
`)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(idpTrustReadViolations(fixture), "\n")
		if !strings.Contains(got, "Service.emailOTPAllowance reads Service.idpTrustObserver") || !strings.Contains(got, "does not decide through idpTrustGate") {
			t.Fatalf("the census missed a direct read of the observer:\n%s", got)
		}
	})
}

// target is a function the registration census looks up by package,
// receiver and name (INV-S4). A missing target is a protection absent.
type target struct{ pkg, recv, name string }

func (x target) String() string {
	if x.recv != "" {
		return strings.TrimPrefix(x.pkg, module) + "." + x.recv + "." + x.name
	}
	return strings.TrimPrefix(x.pkg, module) + "." + x.name
}

// protection is a call-graph edge each from must have to to.
type protection struct {
	id   string
	from []target
	to   target
}

func svc(name string) target { return target{authPackage, "Service", name} }

// idpTrustProtections are what a binary that registers the step must ship
// (ADR-191 L2106-2108): receipts (P1), the membership fence (P2), the judged
// provider acts (P3, judged by the protection writer, never the deadline's
// Snapshot.ApplyLoss) and the gated trust widenings (P4).
var idpTrustProtections = []protection{
	{"P1", []target{svc("FinishTOTP"), svc("linkAct"), svc("endAccountAccess")}, svc("owedLinkProofs")},
	{"P1", []target{svc("GrantMutation")}, svc("consumeLinkProofs")},
	{"P2", []target{svc("linkAnchor")}, target{module + "pkg/auth/mfa", "TrustStore", "AdvanceLinkSeq"}},
	{"P2", []target{svc("takeFlag"), svc("PutProviderTrust")}, target{module + "pkg/auth/mfa", "TrustStore", "Put"}},
	{"P3", []target{svc("GrantMutation"), svc("DeploymentTrustWrite")}, svc("judgeTaking")},
	{"P3", []target{svc("GrantMutation"), svc("DeploymentTrustWrite")}, svc("writeProtectionLoss")},
	{"P4", []target{svc("GrantMutation"), svc("DeploymentTrustWrite")}, target{module + "pkg/auth/mfa", "Action", "ExcludeProvider"}},
	{"P4", []target{svc("GrantMutation"), svc("DeploymentTrustWrite"), svc("PutProviderTrust")}, svc("idpTrustGate")},
}

// registrationSites are the seven places a registration names the step or
// its capability; a registration is all of them or none.
var registrationSites = []struct {
	site string
	at   target
}{
	{"epoch.capabilities", target{module + "pkg/migrate/epoch", "", "capabilities"}},
	{"epoch.steps", target{module + "pkg/migrate/epoch", "", "steps"}},
	{"epoch.stepIDs", target{module + "pkg/migrate/epoch", "", "stepIDs"}},
	{"mfa.WriterSteps", target{module + "pkg/auth/mfa", "", "WriterSteps"}},
	{"auth.writerEpoch", svc("writerEpoch")},
	{"cmd.mfaObservers", target{module + "cmd/iterion", "", "mfaObservers"}},
	{"cmd.checkResetPolicy", target{module + "cmd/iterion", "", "checkResetPolicy"}},
}

// registrationVerdict judges the census: named says which sites name the
// step; reaches answers whether from's code reaches to, and whether both
// were found.
func registrationVerdict(named map[string]bool, reaches func(from, to target) (reached, found bool)) []string {
	var out, at, missing []string
	for _, s := range registrationSites {
		if named[s.site] {
			at = append(at, s.site)
		} else {
			missing = append(missing, s.site)
		}
	}
	if len(at) > 0 && len(missing) > 0 {
		out = append(out, fmt.Sprintf("partial registration of %s: named at %s, not at %s", idpTrustStep, strings.Join(at, ", "), strings.Join(missing, ", ")))
	}
	for _, p := range idpTrustProtections {
		for _, from := range p.from {
			switch reached, found := reaches(from, p.to); {
			case !found:
				out = append(out, fmt.Sprintf("%s without protection %s: %s or %s does not exist", idpTrustStep, p.id, from, p.to))
			case !reached:
				out = append(out, fmt.Sprintf("%s without protection %s: %s does not reach %s", idpTrustStep, p.id, from, p.to))
			}
		}
	}
	return out
}

// lookupTarget finds x's function in the module, or nil.
func lookupTarget(m *modtypes.Module, x target) *types.Func {
	p := m.Package(x.pkg)
	if p == nil {
		return nil
	}
	if x.recv == "" {
		fn, _ := p.Types.Scope().Lookup(x.name).(*types.Func)
		return fn
	}
	tn, ok := p.Types.Scope().Lookup(x.recv).(*types.TypeName)
	if !ok {
		return nil
	}
	recv := types.Type(types.NewPointer(tn.Type()))
	if types.IsInterface(tn.Type()) {
		recv = tn.Type()
	}
	obj, _, _ := types.LookupFieldOrMethod(recv, true, p.Types, x.name)
	fn, _ := obj.(*types.Func)
	return fn
}

// siteNames reports whether the declaration at x names the step or its
// capability: an expression whose constant value is either, a value of the
// step's own type, a reference to the observer's setter, or the arming's claim.
func siteNames(m *modtypes.Module, x target) bool {
	p := m.Package(x.pkg)
	return p != nil && declNames(p, x)
}

// declNames is siteNames on one package.
func declNames(p *modtypes.Package, x target) bool {
	named := false
	for _, f := range p.Files {
		for _, d := range f.Decls {
			var body ast.Node
			switch decl := d.(type) {
			case *ast.FuncDecl:
				if decl.Body != nil && decl.Name.Name == x.name && receiverName(decl) == x.recv {
					body = decl.Body
				}
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok && x.recv == "" && slices.ContainsFunc(vs.Names, func(n *ast.Ident) bool { return n.Name == x.name }) {
						body = vs
					}
				}
			}
			if body == nil {
				continue
			}
			ast.Inspect(body, func(n ast.Node) bool {
				e, ok := n.(ast.Expr)
				if !ok {
					return true
				}
				if tv, ok := p.Info.Types[e]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
					if v := constant.StringVal(tv.Value); v == idpTrustStep || v == idpTrustCapab {
						named = true
					}
				}
				if n, ok := p.Info.TypeOf(e).(*types.Named); ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == idpTrustPackage {
					named = true
				}
				if sel, ok := e.(*ast.SelectorExpr); ok && (sel.Sel.Name == "SetIdPTrustObserver" || sel.Sel.Name == "idpTrustClaim") {
					named = true
				}
				return true
			})
		}
	}
	return named
}

// TestIdPTrustStepShipsWithItsProtections: mfa-idp-trust-armed is
// registered at all seven sites or none, by a binary whose code reaches
// every protection it arms.
func TestIdPTrustStepShipsWithItsProtections(t *testing.T) {
	m := load(t)
	named := map[string]bool{}
	for _, s := range registrationSites {
		if lookupTarget(m, s.at) == nil && s.site != "epoch.stepIDs" {
			t.Fatalf("registration site %s (%s) no longer exists: the census would read nothing there", s.site, s.at)
		}
		named[s.site] = siteNames(m, s.at)
	}
	g := m.Graph()
	reaches := func(from, to target) (bool, bool) {
		f, tt := lookupTarget(m, from), lookupTarget(m, to)
		if f == nil || tt == nil {
			return false, false
		}
		_, ok := g.Reaching(modtypes.Key(tt))[modtypes.Key(f)]
		return ok, true
	}
	for _, v := range registrationVerdict(named, reaches) {
		t.Error(v)
	}

	all := map[string]bool{}
	for _, s := range registrationSites {
		all[s.site] = true
	}
	everywhere := func(from, to target) (bool, bool) { return true, true }
	t.Run("SelfCheck/AllOrNone", func(t *testing.T) {
		got := registrationVerdict(map[string]bool{"epoch.capabilities": true}, everywhere)
		if len(got) != 1 || !strings.Contains(got[0], "partial registration") {
			t.Fatalf("a registration at one site: %v", got)
		}
	})
	t.Run("SelfCheck/EndAccountAccessWithoutReceipts", func(t *testing.T) {
		got := strings.Join(registrationVerdict(all, func(from, to target) (bool, bool) {
			return from.name != "endAccountAccess" || to.name != "owedLinkProofs", true
		}), "\n")
		if !strings.Contains(got, "P1: pkg/auth.Service.endAccountAccess does not reach pkg/auth.Service.owedLinkProofs") {
			t.Fatalf("the census missed a registration without receipts on endAccountAccess:\n%s", got)
		}
	})
	t.Run("SelfCheck/P3DeadlineLoss", func(t *testing.T) {
		// The paths reach the deadline's ApplyLoss, never the protection
		// writer: P3 is absent.
		got := strings.Join(registrationVerdict(all, func(from, to target) (bool, bool) {
			return to.name != "writeProtectionLoss", true
		}), "\n")
		if !strings.Contains(got, "P3: pkg/auth.Service.GrantMutation does not reach pkg/auth.Service.writeProtectionLoss") {
			t.Fatalf("the census took the deadline loss for the protection writer:\n%s", got)
		}
	})
	t.Run("SelfCheck/MissingTargets", func(t *testing.T) {
		missing := func(from, to target) (bool, bool) { return false, false }
		if got := registrationVerdict(map[string]bool{}, missing); len(got) == 0 || !strings.Contains(got[0], "does not exist") {
			t.Fatalf("a step whose protections do not exist: %v", got)
		}
	})
	t.Run("SelfCheck/SiteSeesTheStep", func(t *testing.T) {
		fixture, err := m.CheckSource(module+"pkg/migrate/epoch", "fixture.go", `package epoch
import ("github.com/iterion-cloud/iterion/pkg/migrate"; "github.com/iterion-cloud/iterion/pkg/migrate/steps/mfaidptrust"; "github.com/iterion-cloud/iterion/pkg/migrate/steps/mfastepup")
func steps() []migrate.Step { return []migrate.Step{mfastepup.Step{}, mfaidptrust.Step{}} }
func others() []migrate.Step { return []migrate.Step{mfastepup.Step{}} }
`)
		if err != nil {
			t.Fatal(err)
		}
		if !declNames(fixture, target{module + "pkg/migrate/epoch", "", "steps"}) || declNames(fixture, target{module + "pkg/migrate/epoch", "", "others"}) {
			t.Fatal("a step is not told by its own type")
		}
	})
	t.Run("SelfCheck/SiteSeesTheCapability", func(t *testing.T) {
		fixture, err := m.CheckSource(module+"pkg/migrate/epoch", "fixture.go", `package epoch
import "github.com/iterion-cloud/iterion/pkg/migrate/steps/mfaidptrust"
func capabilities() []string { return []string{"mfa-step-up-v1", mfaidptrust.Capability} }
`)
		if err != nil {
			t.Fatal(err)
		}
		found := declNames(fixture, target{module + "pkg/migrate/epoch", "", "capabilities"})
		if !found {
			t.Fatal("a capability named through its constant is not seen")
		}
	})
}
