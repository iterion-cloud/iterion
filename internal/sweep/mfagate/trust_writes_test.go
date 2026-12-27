package mfagate

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

const mfaPackage = module + "pkg/auth/mfa"

// trustRecordWriters are the functions that may write a provider trust
// record. write is each twin's one writer, which logs every change of the
// eligibility projection (stageTrustWrite); EnsureOff and AdvanceLinkSeq
// never change the projection, so they write without logging.
var trustRecordWriters = []string{"write", "EnsureOff", "AdvanceLinkSeq"}

// trustRecordReads are the collection methods that read.
var trustRecordReads = []string{"Find", "FindOne", "CountDocuments", "Aggregate", "Distinct", "Name"}

// trustCollectionNamedElsewhere names the files outside pkg/auth/mfa that
// may spell the trust collection's name, each with why it writes nothing.
var trustCollectionNamedElsewhere = map[string]string{
	"pkg/cloud/orgsweep/sweep.go": "the org purge's notPurged table: a name with its reason, never a handle",
}

// trustCollectionReadElsewhere names the files outside pkg/auth/mfa that
// may reference mfa.ProviderTrustCollection, each with why the handle only
// reads.
var trustCollectionReadElsewhere = map[string]string{
	"pkg/migrate/steps/mfaidptrust/step.go": "the idp-trust step reads which records exist through auth.KeyFinder (Find only); it writes through MongoTrustStore.EnsureOff",
}

// TestTrustRecordWritesLogged: no provider trust record is written outside
// its twins' writer, EnsureOff and AdvanceLinkSeq, so every change of a
// record's eligibility projection is logged in the same transaction
// (ADR-191 §6, the dated trust changes). The census reads every use of
// each twin's records field by type, every reference to the collection's
// constant and every spelling of its name across the module.
func TestTrustRecordWritesLogged(t *testing.T) {
	m := load(t)
	p := m.Package(mfaPackage)
	if p == nil {
		t.Fatal("no pkg/auth/mfa in the module")
	}
	fields := map[*types.Var]string{}
	for _, twin := range []string{"MongoTrustStore", "MemoryTrustStore"} {
		obj := p.Types.Scope().Lookup(twin)
		if obj == nil {
			t.Fatalf("no %s", twin)
		}
		st := obj.Type().Underlying().(*types.Struct)
		for i := range st.NumFields() {
			// Every handle on the records: the store's and the majority
			// read's.
			if name := st.Field(i).Name(); name == "records" || name == "majority" {
				fields[st.Field(i)] = twin
			}
		}
	}
	if len(fields) != 3 {
		t.Fatalf("found %d records handles, want one per twin and the Mongo majority read", len(fields))
	}
	uses, stages := 0, map[string]bool{}
	for _, f := range p.Files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			owner := receiverName(fn)
			name := fn.Name.Name
			writer := owner != "" && slices.Contains(trustRecordWriters, name)
			constructs := owner == "" && strings.HasPrefix(name, "New") && strings.HasSuffix(name, "TrustStore") || name == "view" && owner == "MemoryTrustStore"
			parents := map[ast.Node]ast.Node{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				for _, c := range childrenOf(n) {
					parents[c] = n
				}
				if call, ok := n.(*ast.CallExpr); ok {
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "stageTrustWrite" && name == "write" {
						stages[owner] = true
					}
				}
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				s := p.Info.Selections[sel]
				if s == nil {
					return true
				}
				v, ok := s.Obj().(*types.Var)
				if !ok {
					return true
				}
				twin, tracked := fields[v]
				if !tracked {
					return true
				}
				uses++
				where := p.FileRels[slices.Index(p.Files, f)] + ": " + owner + "." + name
				switch kind := trustFieldUse(sel, parents); {
				case kind == "read":
				case kind == "write" && writer && owner == twin:
				case kind == "assign" && constructs:
				default:
					t.Errorf("%s: %s use of %s.records outside its writers", where, kind, twin)
				}
				return true
			})
		}
		// Composite literal keys are the constructors' field writes.
		ast.Inspect(f, func(n ast.Node) bool {
			kv, ok := n.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			if id, ok := kv.Key.(*ast.Ident); ok {
				if v, ok := p.Info.Uses[id].(*types.Var); ok {
					if _, tracked := fields[v]; tracked {
						uses++
					}
				}
			}
			return true
		})
	}
	if uses < 10 {
		t.Fatalf("the census saw %d uses of the records fields: it reads nothing", uses)
	}
	for _, twin := range fields {
		if !stages[twin] {
			t.Errorf("%s.write does not stage its change through stageTrustWrite", twin)
		}
	}
	named, referenced := 0, map[string]bool{}
	for _, q := range m.Packages {
		if q.ImportPath == mfaPackage {
			continue
		}
		for i, f := range q.Files {
			rel := q.FileRels[i]
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.Ident:
					if c, ok := q.Info.Uses[x].(*types.Const); ok && c.Pkg() != nil && c.Pkg().Path() == mfaPackage && c.Name() == "ProviderTrustCollection" {
						if _, ok := trustCollectionReadElsewhere[rel]; !ok {
							t.Errorf("%s: mfa.ProviderTrustCollection used outside pkg/auth/mfa", rel)
						}
						referenced[rel] = true
					}
				case *ast.BasicLit:
					if x.Kind == token.STRING && constant.StringVal(constant.MakeFromLiteral(x.Value, x.Kind, 0)) == "mfa_provider_trust" {
						if _, ok := trustCollectionNamedElsewhere[rel]; !ok {
							t.Errorf("%s: names the trust collection outside pkg/auth/mfa", rel)
						}
						named++
					}
				}
				return true
			})
		}
	}
	for rel := range trustCollectionReadElsewhere {
		if !referenced[rel] {
			t.Errorf("%s no longer references the trust collection: drop its row", rel)
		}
	}
	if named != len(trustCollectionNamedElsewhere) {
		t.Errorf("found the trust collection named in %d allowed places, the table lists %d: drop the stale row", named, len(trustCollectionNamedElsewhere))
	}
}

// trustFieldUse classifies a use of a records field: a read, a write of the
// stored records, or an assignment of the field itself.
func trustFieldUse(sel *ast.SelectorExpr, parents map[ast.Node]ast.Node) string {
	switch parent := parents[sel].(type) {
	case *ast.SelectorExpr:
		if call, ok := parents[parent].(*ast.CallExpr); ok && call.Fun == parent {
			if slices.Contains(trustRecordReads, parent.Sel.Name) {
				return "read"
			}
			return "write"
		}
	case *ast.IndexExpr:
		if a, ok := parents[parent].(*ast.AssignStmt); ok && slices.Contains(a.Lhs, ast.Expr(parent)) {
			return "write"
		}
		return "read"
	case *ast.CallExpr:
		if id, ok := parent.Fun.(*ast.Ident); ok && (id.Name == "delete" || id.Name == "clear") {
			return "write"
		}
		if sel, ok := parent.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Clone" {
			return "read"
		}
	case *ast.AssignStmt:
		// Either side: the map itself is replaced or aliased.
		return "assign"
	}
	return "escape"
}

func receiverName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	typ := fn.Recv.List[0].Type
	if star, ok := typ.(*ast.StarExpr); ok {
		typ = star.X
	}
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// childrenOf lists n's direct children.
func childrenOf(n ast.Node) []ast.Node {
	if n == nil {
		return nil
	}
	var out []ast.Node
	ast.Inspect(n, func(c ast.Node) bool {
		if c == n {
			return true
		}
		if c != nil {
			out = append(out, c)
		}
		return false
	})
	return out
}

// trustWriterOwnedFields are the fields of mfa.ProviderTrust only package
// mfa writes: a void's count and the epoch.
var trustWriterOwnedFields = []string{"Epoch", "Voids"}

// trustFieldWritesOutsideMfa reports each write of a writer-owned field of
// mfa.ProviderTrust in p: an assignment, an increment, an address taken or
// a composite literal key.
func trustFieldWritesOutsideMfa(p *modtypes.Package) []string {
	if p.ImportPath == mfaPackage {
		return nil
	}
	isTrust := func(t types.Type) bool {
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		n, ok := types.Unalias(t).(*types.Named)
		return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == mfaPackage && n.Obj().Name() == "ProviderTrust"
	}
	// owned resolves the struct that holds the selected field along the
	// selection's path, so a field promoted through an embedding is judged
	// by its holder, not by the receiver it is spelled on.
	owned := func(e ast.Expr) bool {
		sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
		if !ok {
			return false
		}
		s := p.Info.Selections[sel]
		if s == nil || s.Kind() != types.FieldVal || !slices.Contains(trustWriterOwnedFields, s.Obj().Name()) {
			return false
		}
		holder := s.Recv()
		for i, idx := range s.Index() {
			if ptr, ok := holder.Underlying().(*types.Pointer); ok {
				holder = ptr.Elem()
			}
			st, ok := holder.Underlying().(*types.Struct)
			if !ok {
				return false
			}
			if i == len(s.Index())-1 {
				return isTrust(holder)
			}
			holder = st.Field(idx).Type()
		}
		return false
	}
	var out []string
	for i, f := range p.Files {
		ast.Inspect(f, func(n ast.Node) bool {
			hit := false
			switch x := n.(type) {
			case *ast.AssignStmt:
				hit = slices.ContainsFunc(x.Lhs, owned)
			case *ast.IncDecStmt:
				hit = owned(x.X)
			case *ast.UnaryExpr:
				hit = x.Op == token.AND && owned(x.X)
			case *ast.CompositeLit:
				if tv, ok := p.Info.Types[x]; ok && isTrust(tv.Type) {
					for _, el := range x.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							if id, ok := kv.Key.(*ast.Ident); ok && slices.Contains(trustWriterOwnedFields, id.Name) {
								hit = true
							}
						}
					}
				}
			}
			if hit {
				out = append(out, fmt.Sprintf("%s: writes a writer-owned field of mfa.ProviderTrust", p.FileRels[i]))
			}
			return true
		})
	}
	return out
}

// TestTrustWriterOwnedFieldsWrittenInMfaOnly: no package but mfa writes a
// trust record's epoch or void count, so bumpEpoch and the void stay their
// only writers module-wide (TestTrustEpochSingleWriter and
// TestTrustVoidsSingleWriter judge package mfa).
func TestTrustWriterOwnedFieldsWrittenInMfaOnly(t *testing.T) {
	m := load(t)
	for _, p := range m.Packages {
		for _, v := range trustFieldWritesOutsideMfa(p) {
			t.Error(v)
		}
	}
	t.Run("SelfCheck/StrayEpochWrite", func(t *testing.T) {
		fixture, err := m.CheckSource(module+"pkg/auth", "fixture.go", `package auth
import "github.com/iterion-cloud/iterion/pkg/auth/mfa"
func strayEpoch(rec *mfa.ProviderTrust) { rec.Epoch++ }
func strayVoids() mfa.ProviderTrust { return mfa.ProviderTrust{Voids: 1} }
type wrapper[T any] struct{ *mfa.ProviderTrust }
func strayPromoted(w wrapper[int]) { w.Voids++; w.Epoch += 1 }
`)
		if err != nil {
			t.Fatal(err)
		}
		if got := trustFieldWritesOutsideMfa(fixture); len(got) != 4 {
			t.Fatalf("the census saw %d of the fixture's four stray writes: %v", len(got), got)
		}
	})
}
