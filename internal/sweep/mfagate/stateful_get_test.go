package mfagate

import (
	"go/ast"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
	"github.com/iterion-cloud/iterion/internal/sweepwalk"
)

// readStepUpClasses reads the reviewed ADR-191 route table the server's
// step-up inventory is checked against: every pattern under a class is
// classified by name, and every mounted GET/OPTIONS must carry a row. The
// server's own test owns the table's syntax and refuses an unlisted route;
// this census reads the same lines to cross the classification with what
// each read handler reaches.
func readStepUpClasses(t *testing.T, root string) map[string]string {
	t.Helper()
	path := filepath.Join(root, "pkg", "server", "testdata", "step_up_routes.txt")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read step-up route table: %v", err)
	}
	out := map[string]string{}
	var class string
	for _, line := range strings.Split(string(raw), "\n") {
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			class = line[1 : len(line)-1]
		default:
			if class == "" || out[line] != "" {
				t.Fatalf("step-up route table: missing or duplicate class for %q", line)
			}
			out[line] = class
		}
	}
	return out
}

// moduleEdges maps each function symbol of the loaded module to the function
// symbols its body references, directly or through a package-level variable
// (a dispatch table such as runWSMutatingTypes). Interface methods have no
// body and stay leaves: Interface dispatch and dynamically built handlers are
// outside this graph, which is why the table row per mounted route — refused
// when absent — remains the authoritative guard; this graph is the census's
// defence in depth for writers reached through named calls.
func moduleEdges(m *modtypes.Module) map[string]map[string]bool {
	edges := map[string]map[string]bool{}
	add := func(from, to string) {
		if edges[from] == nil {
			edges[from] = map[string]bool{}
		}
		edges[from][to] = true
	}
	varKeys := map[*types.Var]string{}
	for _, p := range m.Packages {
		for _, f := range p.Files {
			for _, d := range f.Decls {
				gd, ok := d.(*ast.GenDecl)
				if !ok {
					continue
				}
				for _, sp := range gd.Specs {
					vs, ok := sp.(*ast.ValueSpec)
					if !ok || len(vs.Names) == 0 {
						continue
					}
					// walk() labels a declaration by its first name; map every
					// name of the declaration to the same node.
					for _, name := range vs.Names {
						if v, ok := p.Info.Defs[name].(*types.Var); ok {
							varKeys[v] = p.Rel + ".var." + vs.Names[0].Name
						}
					}
				}
			}
		}
		walk(p, func(from string, body ast.Node) {
			ast.Inspect(body, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				if fn, ok := p.Info.Uses[id].(*types.Func); ok {
					add(from, symbol(fn))
					return true
				}
				if v, ok := p.Info.Uses[id].(*types.Var); ok && varKeys[v] != "" && from != varKeys[v] {
					add(from, varKeys[v])
				}
				return true
			})
		})
	}
	return edges
}

// stateChangingGETsOutsideWriteClasses reports the read-method routes whose
// handler reaches a write, sign or flow site (directly or through named
// calls) while the table does not classify the route as a write. Classes
// whose GET the policy treats as a read — ordinary reads, catalogue listings
// and the platform-admin reads — do not qualify. The returned routes are
// sorted.
func stateChangingGETsOutsideWriteClasses(r refs, edges map[string]map[string]bool, classes map[string]string) []string {
	roots := map[string]bool{}
	for line := range r {
		fields := strings.Fields(line)
		if len(fields) >= 4 && (fields[0] == "write" || fields[0] == "sign" || fields[0] == "flow") {
			roots[fields[2]] = true
		}
	}
	stateChanging := func(start string) bool {
		seen := map[string]bool{}
		var reaches func(sym string) bool
		reaches = func(sym string) bool {
			if seen[sym] {
				return false
			}
			seen[sym] = true
			if roots[sym] {
				return true
			}
			for next := range edges[sym] {
				if reaches(next) {
					return true
				}
			}
			return false
		}
		return reaches(start)
	}
	var out []string
	for line := range r {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[0] != "route" {
			continue
		}
		method, pattern, handlers := fields[1], fields[2], fields[3]
		if method != "GET" && method != "HEAD" && method != "OPTIONS" {
			continue
		}
		writes := false
		for _, h := range strings.Split(handlers, ",") {
			if stateChanging(h) {
				writes = true
				break
			}
		}
		if !writes {
			continue
		}
		key := method + " " + pattern
		class := classes[key]
		if class == "" || class == "read" || class == "platform-admin" || class == "catalogue" {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// A GET registering a handler that quietly writes or drives a flow must be
// named under a write class of pkg/server/testdata/step_up_routes.txt: under
// a read class the policy would admit it as an ordinary read (and its
// automatic HEAD too). Unlisted GETs are refused by the server's own
// inventory, whatever their registration style; this census refuses a listed
// read whose handler reaches a protected writer through named calls.
func TestStateChangingGETRoutesAreClassified(t *testing.T) {
	m := load(t)
	r := refs{}
	for _, p := range m.Packages {
		inventory(p, r)
		if p.ImportPath == server {
			routes(p, r)
		}
	}
	classes := readStepUpClasses(t, sweepwalk.ModuleRoot(t))
	for _, key := range stateChangingGETsOutsideWriteClasses(r, moduleEdges(m), classes) {
		t.Errorf("state-changing GET route %s is not classified as a write in pkg/server/testdata/step_up_routes.txt", key)
	}
}

func TestStateChangingGETClassificationControl(t *testing.T) {
	edges := map[string]map[string]bool{
		"pkg/server.handleX":      {"pkg/server.handleHelper": true},
		"pkg/server.handleHelper": {"pkg/identity.Store.PatchUser": true},
		"pkg/server.handleVar":    {"pkg/server.var.dispatch": true},
		"pkg/server.var.dispatch": {"pkg/server.handleHelper": true},
	}
	r := refs{
		"route GET /api/x pkg/server.handleX 1":                        1,
		"route GET /api/var pkg/server.handleVar 1":                    1,
		"write pkg/server.handleHelper pkg/identity.Store.PatchUser 1": 1,
		"route GET /api/read pkg/server.handleRead 1":                  1,
		"read pkg/server.handleRead pkg/identity.Store.GetUser 1":      1,
	}
	want := []string{"GET /api/var", "GET /api/x"}
	if got := stateChangingGETsOutsideWriteClasses(r, edges, map[string]string{"GET /api/x": "read", "GET /api/var": "read"}); !slices.Equal(got, want) {
		t.Fatalf("helper-hop or table-dispatch writing GET not reported: %v", got)
	}
	for _, class := range []string{"catalogue", "platform-admin", "read"} {
		classes := map[string]string{"GET /api/x": class, "GET /api/var": class}
		if got := stateChangingGETsOutsideWriteClasses(r, edges, classes); !slices.Equal(got, want) {
			t.Fatalf("writing GET under the read class %s was accepted: %v", class, got)
		}
	}
	clean := map[string]string{"GET /api/x": "pending-state", "GET /api/var": "pending-state"}
	if got := stateChangingGETsOutsideWriteClasses(r, edges, clean); len(got) != 0 {
		t.Fatalf("classified writing GET reported: %v", got)
	}
}
