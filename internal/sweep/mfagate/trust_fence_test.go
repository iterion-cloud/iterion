package mfagate

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

const oidcPackage = auth + "/oidc"

// fenceFieldReaders are the functions allowed to read each field of the
// trust generation a connector carries (G-I2): a fence's revision guards
// only an observation's compare-and-set, its epoch and key label only the
// exchange's proof, and a proof's generation is read only where link
// evidence is minted. No act fences itself with a connector's fence.
var fenceFieldReaders = map[string][]string{
	"oidc.Fence.Revision":        {"auth.Service.observeRecord"},
	"oidc.Fence.Epoch":           {"oidc.GenericConnector.ExchangeCode"},
	"oidc.Fence.Key":             {"oidc.GenericConnector.ExchangeCode", "auth.Service.ObserveDiscovery"},
	"oidc.TrustGeneration.Key":   {"auth.Service.linkProof"},
	"oidc.TrustGeneration.Epoch": {"auth.Service.linkProof"},
}

// fenceFieldViolations lists the reads of a fence or trust generation
// field outside fenceFieldReaders, by the type of each selector. An
// assignment's target is a write, not a read.
func fenceFieldViolations(p *modtypes.Package) []string {
	var out []string
	for i, f := range p.Files {
		for _, d := range f.Decls {
			name, body := declScope(p, d)
			if body == nil {
				continue
			}
			written := map[ast.Expr]bool{}
			ast.Inspect(body, func(n ast.Node) bool {
				if as, ok := n.(*ast.AssignStmt); ok {
					for _, lhs := range as.Lhs {
						written[lhs] = true
					}
				}
				if whole := fenceWholeUse(p.Info, n); whole != "" {
					out = append(out, fmt.Sprintf("%s: %s %s", p.FileRels[i], name, whole))
				}
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || written[sel] {
					return true
				}
				s := p.Info.Selections[sel]
				if s == nil || s.Kind() != types.FieldVal {
					return true
				}
				key, ok := fenceFieldKey(s.Obj())
				if !ok {
					return true
				}
				if allowed, tracked := fenceFieldReaders[key]; tracked && !slices.Contains(allowed, name) {
					out = append(out, fmt.Sprintf("%s: %s reads %s", p.FileRels[i], name, key))
				}
				return true
			})
		}
	}
	slices.Sort(out)
	return out
}

// declScope names a declaration for the censuses and returns what they
// inspect: a function's body, or a package-level declaration as a whole,
// whose initializers run outside any allowed reader.
func declScope(p *modtypes.Package, d ast.Decl) (string, ast.Node) {
	switch d := d.(type) {
	case *ast.FuncDecl:
		if d.Body == nil {
			return "", nil
		}
		if r := receiverName(d); r != "" {
			return p.Name + "." + r + "." + d.Name.Name, d.Body
		}
		return p.Name + "." + d.Name.Name, d.Body
	case *ast.GenDecl:
		return p.Name + ".package-level", d
	}
	return "", nil
}

// fenceWholeUse names a read of a whole fence or trust generation that
// no selector shows: a comparison with ==/!=, or a conversion to another
// type. No reader needs either.
func fenceWholeUse(info *types.Info, n ast.Node) string {
	fenceType := func(e ast.Expr) string {
		t := info.TypeOf(e)
		if t == nil {
			return ""
		}
		if _, pointer := types.Unalias(t).(*types.Pointer); pointer {
			// A pointer's nil test reads nothing of the fence.
			return ""
		}
		switch typeName(t) {
		case oidcPackage + ".Fence":
			return "oidc.Fence"
		case oidcPackage + ".TrustGeneration":
			return "oidc.TrustGeneration"
		}
		return ""
	}
	switch n := n.(type) {
	case *ast.BinaryExpr:
		if n.Op != token.EQL && n.Op != token.NEQ {
			return ""
		}
		for _, e := range []ast.Expr{n.X, n.Y} {
			if typ := fenceType(e); typ != "" {
				return "compares " + typ
			}
		}
	case *ast.CallExpr:
		if len(n.Args) != 1 {
			return ""
		}
		tv, ok := info.Types[n.Fun]
		if !ok || !tv.IsType() {
			return ""
		}
		if typ := fenceType(n.Args[0]); typ != "" && fenceType(n) != typ {
			return "converts " + typ
		}
	}
	return ""
}

// fenceFieldKey names a field of oidc.Fence or oidc.TrustGeneration by the
// field's own identity, whatever expression or embedding selects it.
func fenceFieldKey(obj types.Object) (string, bool) {
	v, ok := obj.(*types.Var)
	if !ok || !v.IsField() || v.Pkg() == nil || v.Pkg().Path() != oidcPackage {
		return "", false
	}
	for _, typ := range []string{"Fence", "TrustGeneration"} {
		tn := v.Pkg().Scope().Lookup(typ)
		if tn == nil {
			continue
		}
		st, ok := tn.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := range st.NumFields() {
			if st.Field(i) == v {
				return "oidc." + typ + "." + v.Name(), true
			}
		}
	}
	return "", false
}

// TestTrustFenceConsumers: a connector's fence flows only to an
// observation's compare-and-set and to the proof's generation (G-I2).
func TestTrustFenceConsumers(t *testing.T) {
	m := load(t)
	for _, p := range m.Packages {
		for _, v := range fenceFieldViolations(p) {
			t.Error(v)
		}
	}
	if o := m.Package(oidcPackage); o != nil {
		for _, typ := range []string{"Fence", "TrustGeneration"} {
			obj := o.Types.Scope().Lookup(typ)
			if obj == nil {
				t.Fatalf("oidc.%s is gone: the census guards nothing", typ)
			}
			st, ok := obj.Type().Underlying().(*types.Struct)
			if !ok {
				t.Fatalf("oidc.%s is no struct", typ)
			}
			for i := range st.NumFields() {
				key := "oidc." + typ + "." + st.Field(i).Name()
				if _, ok := fenceFieldReaders[key]; !ok {
					t.Errorf("%s has no reader list: a field added to the fence is confined like the others", key)
				}
			}
		}
	}
	t.Run("SelfCheck/ActReadsFenceRevision", func(t *testing.T) {
		fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import "github.com/iterion-cloud/iterion/pkg/auth/oidc"
type Service struct{}
type wrapped struct{ oidc.Fence }
type proofGen struct{ oidc.TrustGeneration }
func (s *Service) fenceActTrust(f oidc.Fence) int64 { return f.Revision }
func (s *Service) observeRecord(f oidc.Fence) int64 { return f.Revision }
func build(rev int64) oidc.Fence { var f oidc.Fence; f.Revision = rev; return f }
func actFence(f oidc.Fence) oidc.Fence { return f }
func (s *Service) viaCall(f oidc.Fence) int64 { return actFence(f).Revision }
func (s *Service) viaEmbedding(w wrapped) int64 { return w.Revision }
func (s *Service) viaGeneration(g proofGen) int64 { return g.Epoch }
var packageRevision = actFence(oidc.Fence{}).Revision
type sameFields struct{ Key string; Revision, Epoch int64 }
func (s *Service) compares(f oidc.Fence, rev int64) bool { return f == oidc.Fence{Revision: rev} }
func (s *Service) converts(f oidc.Fence) int64 { return sameFields(f).Revision }
func (s *Service) comparesGeneration(g oidc.TrustGeneration) bool { return g != oidc.TrustGeneration{} }
`)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(fenceFieldViolations(fixture), "\n")
		want := strings.Join([]string{
			"fixture.go: auth.Service.compares compares oidc.Fence",
			"fixture.go: auth.Service.comparesGeneration compares oidc.TrustGeneration",
			"fixture.go: auth.Service.converts converts oidc.Fence",
			"fixture.go: auth.Service.fenceActTrust reads oidc.Fence.Revision",
			"fixture.go: auth.Service.viaCall reads oidc.Fence.Revision",
			"fixture.go: auth.Service.viaEmbedding reads oidc.Fence.Revision",
			"fixture.go: auth.Service.viaGeneration reads oidc.TrustGeneration.Epoch",
			"fixture.go: auth.package-level reads oidc.Fence.Revision",
		}, "\n")
		if got != want {
			t.Fatalf("census answered:\n%s\nwant:\n%s", got, want)
		}
	})
}

// handleRule reserves one collection handle of a Mongo store to one
// method: the method goes through field alone, which one constructor
// assigns once from a collection built with exactly these options, and no
// other method uses it.
type handleRule struct {
	store, method, field string
	// options are the collection options the handle sets, by setter; built
	// names them in a violation.
	options map[string]string
	built   string
}

// generationHandle is the Mongo trust store's generation read (G-I1).
var generationHandle = handleRule{store: "MongoTrustStore", method: "Generation", field: "majority", built: "primary and majority",
	options: map[string]string{"SetReadPreference": "readpref.Primary", "SetReadConcern": "readconcern.Majority"}}

// violations judges p's store against the rule.
func (r handleRule) violations(p *modtypes.Package) []string {
	var out []string
	isStoreField := func(sel *ast.SelectorExpr) (string, bool) {
		s := p.Info.Selections[sel]
		if s == nil {
			return "", false
		}
		recv := s.Recv()
		if ptr, ok := recv.(*types.Pointer); ok {
			recv = ptr.Elem()
		}
		named, ok := types.Unalias(recv).(*types.Named)
		if !ok || named.Obj().Name() != r.store || named.Obj().Pkg() != p.Types {
			return "", false
		}
		return s.Obj().Name(), true
	}
	assigned := 0
	sawMethod := false
	for i, f := range p.Files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			reserved := receiverName(fn) == r.store && fn.Name.Name == r.method
			sawMethod = sawMethod || reserved
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					field, ok := isStoreField(n)
					switch {
					case !ok:
					case reserved && field != r.field:
						out = append(out, fmt.Sprintf("%s: %s.%s uses %s, not the %s handle", p.FileRels[i], r.store, r.method, field, r.field))
					case !reserved && field == r.field:
						out = append(out, fmt.Sprintf("%s: %s uses the %s handle", p.FileRels[i], fn.Name.Name, r.field))
					}
				case *ast.CompositeLit:
					if typeName(p.Info.TypeOf(n)) != p.ImportPath+"."+r.store {
						return true
					}
					for _, e := range n.Elts {
						kv, ok := e.(*ast.KeyValueExpr)
						if id, isID := kv.Key.(*ast.Ident); !ok || !isID || id.Name != r.field {
							continue
						}
						assigned++
						if !r.builds(p.Info, fn.Body, kv.Value) {
							out = append(out, fmt.Sprintf("%s: %s assigns the %s handle from a collection not built at %s", p.FileRels[i], fn.Name.Name, r.field, r.built))
						}
					}
				}
				return true
			})
		}
	}
	if !sawMethod {
		out = append(out, r.store+"."+r.method+" is gone")
	}
	if assigned != 1 {
		out = append(out, fmt.Sprintf("the %s handle is assigned %d times, want once", r.field, assigned))
	}
	slices.Sort(out)
	return out
}

// builds reports whether value is db.Collection(name, opts) with opts,
// inline or a variable of body, a chain that sets the rule's options and
// nothing else.
func (r handleRule) builds(info *types.Info, body *ast.BlockStmt, value ast.Expr) bool {
	call, ok := value.(*ast.CallExpr)
	if !ok || len(call.Args) != 2 {
		return false
	}
	if fn := callee(info, call.Fun); fn == nil || fn.Name() != "Collection" {
		return false
	}
	opts := call.Args[1]
	if id, ok := opts.(*ast.Ident); ok {
		opts = nil
		def := info.Uses[id]
		ast.Inspect(body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != len(as.Rhs) {
				return true
			}
			for j, lhs := range as.Lhs {
				if l, ok := lhs.(*ast.Ident); ok && info.Defs[l] == def && def != nil {
					opts = as.Rhs[j]
				}
			}
			return true
		})
		if opts == nil {
			return false
		}
	}
	setters := map[string]string{}
	for e := opts; ; {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		if sel.Sel.Name == "Collection" {
			break
		}
		if len(c.Args) != 1 {
			return false
		}
		arg, ok := c.Args[0].(*ast.CallExpr)
		if !ok {
			return false
		}
		fn := callee(info, arg.Fun)
		if fn == nil || fn.Pkg() == nil {
			return false
		}
		setters[sel.Sel.Name] = fn.Pkg().Name() + "." + fn.Name()
		e = sel.X
	}
	return maps.Equal(setters, r.options)
}

// generationCallers are the only callers of a trust store's Generation:
// the connector fence's bounded read (G-I1).
var generationCallers = []string{"auth.Service.TrustFence"}

// generationSignature reports a method shaped as TrustStore.Generation,
// whatever interface or type declares it: (context.Context,
// mfa.ProviderKey) (int64, int64, error). A method of that shape is a
// trust generation read wherever it is declared: one that is not renames,
// rather than the census trusting a declaring type it cannot follow.
func generationSignature(obj types.Object) bool {
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Params().Len() != 2 || sig.Results().Len() != 3 {
		return false
	}
	return typeName(sig.Params().At(1).Type()) == mfa+".ProviderKey"
}

// generationCallViolations lists the calls of a trust store's Generation
// outside generationCallers, through any interface, value or expression.
func generationCallViolations(p *modtypes.Package) []string {
	var out []string
	for i, f := range p.Files {
		for _, d := range f.Decls {
			name, body := declScope(p, d)
			if body == nil {
				continue
			}
			ast.Inspect(body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Generation" {
					return true
				}
				s := p.Info.Selections[sel]
				if s == nil || s.Kind() == types.FieldVal || !generationSignature(s.Obj()) {
					return true
				}
				if !slices.Contains(generationCallers, name) {
					out = append(out, fmt.Sprintf("%s: %s reads a trust generation", p.FileRels[i], name))
				}
				return true
			})
		}
	}
	return out
}

// TestTrustGenerationMajorityHandle: the trust generation is read through
// one handle at majority on the primary, with no other read in its place,
// and only by the connector fence (G-I1). A shape guard: the conformance
// and the PSA witnesses prove the behaviour.
func TestTrustGenerationMajorityHandle(t *testing.T) {
	m := load(t)
	p := m.Package(mfa)
	if p == nil {
		t.Fatal("no pkg/auth/mfa")
	}
	for _, v := range generationHandle.violations(p) {
		t.Error(v)
	}
	for _, pkg := range m.Packages {
		for _, v := range generationCallViolations(pkg) {
			t.Error(v)
		}
	}
	const fixtureHead = `package mfa
import (
	"context"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readconcern"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)
type MongoTrustStore struct{ records, majority *mongo.Collection }
`
	cases := map[string]struct{ src, want string }{
		"LocalFallback": {`
func New(db *mongo.Database) *MongoTrustStore {
	majority := options.Collection().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Majority())
	return &MongoTrustStore{records: db.Collection("t"), majority: db.Collection("t", majority)}
}
func (s *MongoTrustStore) Generation(ctx context.Context) error {
	if err := s.majority.FindOne(ctx, bson.M{}).Err(); err != nil {
		return s.records.FindOne(ctx, bson.M{}).Err()
	}
	return nil
}
`, "MongoTrustStore.Generation uses records, not the majority handle"},
		"LocalHandle": {`
func New(db *mongo.Database) *MongoTrustStore {
	majority := options.Collection().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Local())
	return &MongoTrustStore{majority: db.Collection("t", majority)}
}
func (s *MongoTrustStore) Generation(ctx context.Context) error { return s.majority.FindOne(ctx, bson.M{}).Err() }
`, "New assigns the majority handle from a collection not built at primary and majority"},
		"OtherReader": {`
func New(db *mongo.Database) *MongoTrustStore {
	return &MongoTrustStore{majority: db.Collection("t", options.Collection().SetReadPreference(readpref.Primary()).SetReadConcern(readconcern.Majority()))}
}
func (s *MongoTrustStore) Generation(ctx context.Context) error { return s.majority.FindOne(ctx, bson.M{}).Err() }
func (s *MongoTrustStore) Get(ctx context.Context) error { return s.majority.FindOne(ctx, bson.M{}).Err() }
`, "Get uses the majority handle"},
	}
	for name, tc := range cases {
		t.Run("SelfCheck/"+name, func(t *testing.T) {
			fixture, err := m.CheckSource(mfa, "fixture.go", fixtureHead+tc.src)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(generationHandle.violations(fixture), "\n")
			if got != "fixture.go: "+tc.want {
				t.Fatalf("census answered:\n%s\nwant fixture.go: %s", got, tc.want)
			}
		})
	}
	t.Run("SelfCheck/StrayCaller", func(t *testing.T) {
		fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import (
	"context"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)
type Service struct{ trust mfa.TrustStore }
type generations interface {
	Generation(context.Context, mfa.ProviderKey) (int64, int64, error)
}
func (s *Service) TrustFence(ctx context.Context) { s.trust.Generation(ctx, "k") }
func (s *Service) admit(ctx context.Context) { s.trust.Generation(ctx, "k") }
func (s *Service) local(ctx context.Context) { var g generations = s.trust; g.Generation(ctx, "k") }
func (s *Service) value(ctx context.Context) { read := s.trust.Generation; read(ctx, "k") }
func (s *Service) expression(ctx context.Context) { mfa.TrustStore.Generation(s.trust, ctx, "k") }
var packageRead = mfa.TrustStore.Generation
`)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(generationCallViolations(fixture), "\n")
		want := strings.Join([]string{
			"fixture.go: auth.Service.admit reads a trust generation",
			"fixture.go: auth.Service.local reads a trust generation",
			"fixture.go: auth.Service.value reads a trust generation",
			"fixture.go: auth.Service.expression reads a trust generation",
			"fixture.go: auth.package-level reads a trust generation",
		}, "\n")
		if got != want {
			t.Fatalf("census answered:\n%s\nwant:\n%s", got, want)
		}
	})
}
