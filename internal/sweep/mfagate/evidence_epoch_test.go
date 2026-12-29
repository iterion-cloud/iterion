package mfagate

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

func verificationEpoch(info *types.Info, x ast.Expr) bool {
	for _, field := range []string{"Epoch", "Generation", "Proof"} {
		sel, ok := x.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != field {
			return false
		}
		x = sel.X
	}
	return typeName(info.TypeOf(x)) == oidcPackage+".ExternalUser"
}

// Only the constructor's keyed literal labels new evidence. No subsequent
// assignment may replace the epoch with a later read of the record.
func evidenceEpochSites(p *modtypes.Package) []string {
	var sites []string
	for _, f := range p.Files {
		for _, d := range f.Decls {
			name, body := declScope(p, d)
			if body == nil {
				continue
			}
			checkWrite := func(x ast.Expr) {
				sel, ok := x.(*ast.SelectorExpr)
				if ok && sel.Sel.Name == "Epoch" && typeName(p.Info.TypeOf(sel.X)) == mfa+".IdPEvidence" {
					sites = append(sites, name+":write")
				}
			}
			ast.Inspect(body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						checkWrite(lhs)
					}
				case *ast.IncDecStmt:
					checkWrite(n.X)
				case *ast.CompositeLit:
					if typeName(p.Info.TypeOf(n)) != mfa+".IdPEvidence" {
						return true
					}
					for _, e := range n.Elts {
						kv, ok := e.(*ast.KeyValueExpr)
						if !ok {
							sites = append(sites, name+":positional")
							break
						}
						if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "Epoch" {
							source := ":other"
							if verificationEpoch(p.Info, kv.Value) {
								source = ":verified"
							}
							sites = append(sites, name+source)
						}
					}
				}
				return true
			})
		}
	}
	return sites
}

func TestEvidenceEpochFromGeneration(t *testing.T) {
	m := load(t)
	var got []string
	for _, p := range m.Packages {
		got = append(got, evidenceEpochSites(p)...)
	}
	if !slices.Equal(got, []string{"auth.Service.linkProof:verified"}) {
		t.Errorf("unexpected evidence epoch writers: %v", got)
	}
	fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import "github.com/iterion-cloud/iterion/pkg/auth/mfa"
func stray(t mfa.IdPTrust) { ev:=mfa.IdPEvidence{Epoch:t.Epoch}; ev.Epoch=t.Epoch }
`)
	if err != nil {
		t.Fatal(err)
	}
	if sites := evidenceEpochSites(fixture); !slices.Equal(sites, []string{"auth.stray:other", "auth.stray:write"}) {
		t.Fatalf("unexpected fixture epoch sites: %v", sites)
	}
}

// generationWriteSites lists what builds, sets or takes the address of a
// verification's trust generation: a relabelled copy of a proof would pass
// verificationEpoch.
func generationWriteSites(p *modtypes.Package) []string {
	var sites []string
	for _, f := range p.Files {
		for _, d := range f.Decls {
			name, body := declScope(p, d)
			if body == nil {
				continue
			}
			checkWrite := func(x ast.Expr) {
				sel, ok := ast.Unparen(x).(*ast.SelectorExpr)
				if !ok {
					return
				}
				s := p.Info.Selections[sel]
				if s == nil || s.Kind() != types.FieldVal {
					return
				}
				key, ok := fenceFieldKey(s.Obj())
				if ok && (key == "oidc.TrustGeneration.Key" || key == "oidc.TrustGeneration.Epoch") || typeName(s.Type()) == oidcPackage+".TrustGeneration" {
					sites = append(sites, name+":write")
				}
			}
			ast.Inspect(body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						checkWrite(lhs)
					}
				case *ast.IncDecStmt:
					checkWrite(n.X)
				case *ast.UnaryExpr:
					if n.Op == token.AND {
						checkWrite(n.X)
					}
				case *ast.CompositeLit:
					switch typeName(p.Info.TypeOf(n)) {
					case oidcPackage + ".TrustGeneration":
						sites = append(sites, name+":literal")
					case oidcPackage + ".IDProof":
						for _, e := range n.Elts {
							kv, ok := e.(*ast.KeyValueExpr)
							if !ok {
								sites = append(sites, name+":positional")
								break
							}
							if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "Generation" {
								sites = append(sites, name+":proof")
							}
						}
					}
				}
				return true
			})
		}
	}
	return sites
}

// TestVerificationGenerationWriters: the exchange that verified an ID token
// alone says which trust generation it was verified under.
func TestVerificationGenerationWriters(t *testing.T) {
	m := load(t)
	var got []string
	for _, p := range m.Packages {
		got = append(got, generationWriteSites(p)...)
	}
	if want := []string{"oidc.GenericConnector.ExchangeCode:proof", "oidc.GenericConnector.ExchangeCode:literal"}; !slices.Equal(got, want) {
		t.Errorf("trust generation writers: %v, want %v", got, want)
	}
	fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import "github.com/iterion-cloud/iterion/pkg/auth/oidc"
func relabel(p oidc.IDProof, epoch int64) { p.Generation.Epoch = epoch }
func rekey(p *oidc.IDProof, key string) { (p.Generation).Key = key }
func bump(g oidc.TrustGeneration) { g.Epoch++ }
func swap(p, q oidc.IDProof) { p.Generation = q.Generation }
func point(p *oidc.IDProof) *int64 { return &p.Generation.Epoch }
func whole(p *oidc.IDProof) *oidc.TrustGeneration { return &p.Generation }
func rebuild(epoch int64) oidc.TrustGeneration { return oidc.TrustGeneration{Epoch: epoch} }
func reproof(q oidc.IDProof) oidc.IDProof { return oidc.IDProof{Generation: q.Generation} }
func reads(p oidc.IDProof) int64 { q := p; return q.Generation.Epoch }
`)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"auth.relabel:write", "auth.rekey:write", "auth.bump:write", "auth.swap:write", "auth.point:write", "auth.whole:write", "auth.rebuild:literal", "auth.reproof:proof"}
	if sites := generationWriteSites(fixture); !slices.Equal(sites, want) {
		t.Fatalf("fixture sites %v, want %v", sites, want)
	}
}
