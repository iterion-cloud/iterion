package envspec_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	"github.com/iterion-cloud/iterion/internal/isolationenv"
	"github.com/iterion-cloud/iterion/pkg/envspec"
)

// The agreement test holds each class to the gates of internal/envtrust as
// they answer today. A family row is asked by its prefix: a member's own
// spelling may add a credential word the prefix does not carry.
func TestEachClassAgreesWithEnvtrust(t *testing.T) {
	perClass := map[envspec.Class]int{}
	perRunSetting := map[bool]int{}
	for _, v := range envspec.All() {
		perClass[v.Class]++
		credential := envtrust.CredentialShapedName(v.Name)
		refused := envtrust.OperatorGradeRefused(v.Name)
		if (v.Class == envspec.Credential) != credential {
			t.Errorf("%s: class %s, and envtrust.CredentialShapedName answers %v: Credential is exactly the names it reads as one", v.Name, v.Class, credential)
		}
		if v.Writable == refused {
			t.Errorf("%s: Writable is %v, and envtrust.OperatorGradeRefused answers %v: Writable is exactly the names it does not refuse", v.Name, v.Writable, refused)
		}
		switch v.Class {
		case envspec.Guard, envspec.EngineChild, envspec.Process:
			// A guard, a value the engine writes for a child and the
			// process's own configuration are never a stored var's nor a
			// project .env's to set.
			if !refused {
				t.Errorf("%s: class %s, and envtrust.OperatorGradeRefused accepts it: a stored bot var or a project .env could set it", v.Name, v.Class)
			}
		case envspec.Harness, envspec.NotEnv:
			// A harness knob and a stream name bind nothing a run does.
			if refused {
				t.Errorf("%s: class %s, and envtrust.OperatorGradeRefused refuses it", v.Name, v.Class)
			}
		case envspec.RunSetting:
			// The class alone gives no verdict: ADR-132 §2 splits it, and
			// the row's Writable carries the split, held above. The bot
			// knobs are writable today, and so is ITERION_COMPRESS, a
			// run-behaviour default and one of L5-09's four launch knobs;
			// the tenant-tunable ceilings, the other three launch knobs, the
			// routing defaults and the usage-cap settings are refused.
			perRunSetting[v.Writable]++
		case envspec.BuildMetadata:
			// No gate asks: an image bakes the value and the image screen
			// reports it.
		}
	}
	for _, c := range []envspec.Class{envspec.Process, envspec.Guard, envspec.RunSetting, envspec.EngineChild, envspec.Credential, envspec.Harness, envspec.NotEnv, envspec.BuildMetadata} {
		if perClass[c] == 0 {
			t.Errorf("no row has class %s: the agreement over it holds vacuously", c)
		}
	}
	if perRunSetting[true] == 0 || perRunSetting[false] == 0 {
		t.Errorf("run settings: %d writable, %d refused: the class no longer splits, and Writable over it holds vacuously", perRunSetting[true], perRunSetting[false])
	}
}

// A name a stored bot var may carry says why in its note, the reason the
// bot-var gate's allow list gave it.
func TestEveryNameAStoredVarMayCarrySaysWhy(t *testing.T) {
	for _, v := range envspec.All() {
		if !envtrust.OperatorGradeRefused(v.Name) && v.Note == "" {
			t.Errorf("%s: a stored bot var may carry it and its row says not why", v.Name)
		}
	}
}

// Every isolation-lowering name internal/isolationenv reads has a row that a
// stored var and a project .env cannot set.
func TestEveryIsolationNameIsAGuardOrProcess(t *testing.T) {
	for _, name := range isolationenv.Names {
		v, ok := envspec.Lookup(name)
		switch {
		case !ok || v.Family:
			t.Errorf("%s: internal/isolationenv reads it and no row names it", name)
		case v.Class != envspec.Guard && v.Class != envspec.Process:
			t.Errorf("%s: internal/isolationenv reads it and its class is %s, want guard or process", name, v.Class)
		}
	}
}

// textTypes are the types a reader taking the value as text may hold.
var textTypes = []envspec.Type{envspec.String, envspec.URL, envspec.Path, envspec.Enum, envspec.CSV}

// configLookups maps each typed reader of pkg/config to the row types its
// value may have.
var configLookups = map[string][]envspec.Type{
	"lookupInt":       {envspec.Int},
	"lookupUint64":    {envspec.Uint},
	"lookupUint32":    {envspec.Uint},
	"lookupUint8":     {envspec.Uint},
	"lookupDuration":  {envspec.Duration},
	"durationFromEnv": {envspec.Duration},
	"lookupBool":      {envspec.Bool},
	"lookupString":    textTypes,
	"lookup":          textTypes,
}

// configRead is one typed read pkg/config makes of a name.
type configRead struct {
	name, reader, at string
	types            []envspec.Type
}

// configReads parses pkg/config's non-test sources and returns every read of
// a name through its typed readers: the name a string literal, a package
// constant, or a key of the map literal a range loop hands the reader. A
// lookup whose value goes through splitCSV is a CSV read.
func configReads(t *testing.T) []configRead {
	t.Helper()
	const dir = "../config"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	consts := map[string]string{}
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".go" || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, id := range vs.Names {
					if i < len(vs.Values) {
						if s, ok := stringLit(vs.Values[i]); ok {
							consts[id.Name] = s
						}
					}
				}
			}
		}
	}
	var reads []configRead
	add := func(call *ast.CallExpr, name string, types []envspec.Type) {
		if strings.HasPrefix(name, "ITERION_") {
			reads = append(reads, configRead{name: name, reader: call.Fun.(*ast.Ident).Name, at: fset.Position(call.Pos()).String(), types: types})
		}
	}
	reader := func(n ast.Node) (*ast.CallExpr, []envspec.Type, bool) {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return nil, nil, false
		}
		id, ok := call.Fun.(*ast.Ident)
		if !ok {
			return nil, nil, false
		}
		types, ok := configLookups[id.Name]
		return call, types, ok
	}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.IfStmt:
				// if v, ok := lookup("NAME"); ok { … splitCSV(v) … }
				init, ok := n.Init.(*ast.AssignStmt)
				if !ok || len(init.Rhs) != 1 || len(init.Lhs) == 0 {
					return true
				}
				call, _, ok := reader(init.Rhs[0])
				if !ok || call.Fun.(*ast.Ident).Name != "lookup" {
					return true
				}
				value, _ := init.Lhs[0].(*ast.Ident)
				if value != nil && callsWith(n.Body, "splitCSV", value.Name) {
					if name, ok := stringLit(call.Args[0]); ok {
						add(call, name, []envspec.Type{envspec.CSV})
						call.Args[0] = ast.NewIdent("_")
					}
				}
			case *ast.RangeStmt:
				// for name, dst := range map[string]*T{"NAME": …} { reader(name, dst) }
				key, ok := n.Key.(*ast.Ident)
				table, tok := n.X.(*ast.CompositeLit)
				if !ok || !tok {
					return true
				}
				ast.Inspect(n.Body, func(m ast.Node) bool {
					call, types, ok := reader(m)
					if !ok {
						return true
					}
					if arg, ok := call.Args[0].(*ast.Ident); ok && arg.Name == key.Name {
						for _, elt := range table.Elts {
							if kv, ok := elt.(*ast.KeyValueExpr); ok {
								if name, ok := stringLit(kv.Key); ok {
									add(call, name, types)
								}
							}
						}
						call.Args[0] = ast.NewIdent("_")
					}
					return true
				})
			case *ast.CallExpr:
				call, types, ok := reader(n)
				if !ok {
					return true
				}
				if name, ok := stringLit(call.Args[0]); ok {
					add(call, name, types)
				} else if id, ok := call.Args[0].(*ast.Ident); ok {
					add(call, consts[id.Name], types)
				}
			}
			return true
		})
	}
	return reads
}

// stringLit is the value of a string literal.
func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

// callsWith reports whether node calls fn with the identifier arg.
func callsWith(node ast.Node, fn, arg string) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return !found
		}
		if id, ok := call.Fun.(*ast.Ident); ok && id.Name == fn {
			for _, a := range call.Args {
				if ai, ok := a.(*ast.Ident); ok && ai.Name == arg {
					found = true
				}
			}
		}
		return !found
	})
	return found
}

// Every name pkg/config reads through a typed reader has a row whose Type is
// what that reader parses.
func TestEveryConfigLookupAgreesWithItsRowType(t *testing.T) {
	reads := configReads(t)
	if len(reads) < 90 {
		t.Fatalf("found %d typed reads in pkg/config: the parse is not reading its loader", len(reads))
	}
	for _, r := range reads {
		v, ok := envspec.Lookup(r.name)
		switch {
		case !ok || v.Family:
			t.Errorf("%s: %s reads %s and no row names it", r.at, r.reader, r.name)
		case !slices.Contains(r.types, v.Type):
			t.Errorf("%s: %s reads %s as %v and its row's type is %s", r.at, r.reader, r.name, r.types, v.Type)
		}
	}
}
