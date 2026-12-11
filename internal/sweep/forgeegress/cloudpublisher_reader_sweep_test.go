package forgeegress

import (
	"fmt"
	"go/ast"
	"go/types"
	"sort"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
	"github.com/iterion-cloud/iterion/internal/sweepwalk"
)

const (
	cloudPublisherPkg = modulePath + "/pkg/server/cloudpublisher"
	runBundleType     = modulePath + "/pkg/secrets.RunBundle"
	// bundleSecretRead keys the plaintext reads of a run bundle's generic
	// secrets — RunBundle.GenericSecrets indexed or ranged for its values —
	// in the inventory beside the reader primitives.
	bundleSecretRead = "read of " + runBundleType + ".GenericSecrets values"
)

// cloudPublisherReaders are the functions of pkg/server/cloudpublisher that
// read a forge credential's plaintext, by reader primitive, as
// "file:function". The generic-secret walk resolves the workflow's declared
// secrets; the clone credential resolution resolves the run's forge token
// itself, under secrets.CloneCredentialNames, and the seal receives it from
// there — no site reads a forge token back out of the bundle's generic
// secrets. A new site is a decision, made here.
var cloudPublisherReaders = map[string][]string{
	modulePath + "/pkg/secrets.ResolveGenericWithBindingsReport": {
		"pkg/server/cloudpublisher/clone_credential.go:resolveCloneCredential",
		"pkg/server/cloudpublisher/publisher.go:resolveAndSealCredentials",
	},
	modulePath + "/pkg/secrets.ResolveGenericWithBindings": nil,
	modulePath + "/pkg/secrets.ResolveGeneric":             nil,
	modulePath + "/pkg/secrets.OpenGenericSecret":          nil,
	modulePath + "/pkg/connection.ForgeAdminToken":         nil,
	bundleSecretRead: nil,
}

// isBundleSecrets reports whether e selects the GenericSecrets field of a
// secrets.RunBundle.
func isBundleSecrets(info *types.Info, e ast.Expr) bool {
	sel, ok := unparen(e).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "GenericSecrets" {
		return false
	}
	s, ok := info.Selections[sel]
	if !ok || s.Kind() != types.FieldVal {
		return false
	}
	return typeKey(namedOf(s.Recv())) == runBundleType
}

// cloudPublisherReaderSites is, per primitive of cloudPublisherReaders, the
// non-test "file:function" sites of p that reference it (called or as a
// value), and for bundleSecretRead the sites that read a bundle's generic
// secret values: an index that is not the target of an assignment, or a
// range that binds the values.
func cloudPublisherReaderSites(p *modtypes.Package) map[string][]string {
	out := map[string][]string{}
	if p.Info == nil {
		return out
	}
	add := func(key, site string) {
		for _, s := range out[key] {
			if s == site {
				return
			}
		}
		out[key] = append(out[key], site)
	}
	for i, f := range p.Files {
		rel := p.FileRels[i]
		if strings.HasSuffix(rel, "_test.go") {
			continue
		}
		for _, decl := range f.Decls {
			name := "package-level declarations"
			if fd, ok := decl.(*ast.FuncDecl); ok {
				name = fd.Name.Name
			}
			site := rel + ":" + name
			written := map[ast.Expr]bool{}
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						written[unparen(lhs)] = true
					}
				case *ast.IndexExpr:
					if !written[n] && isBundleSecrets(p.Info, n.X) {
						add(bundleSecretRead, site)
					}
				case *ast.RangeStmt:
					if n.Value != nil && isBundleSecrets(p.Info, n.X) {
						add(bundleSecretRead, site)
					}
				case *ast.Ident:
					if fn, ok := p.Info.Uses[n].(*types.Func); ok {
						if _, tracked := cloudPublisherReaders[modtypes.Key(fn)]; tracked {
							add(modtypes.Key(fn), site)
						}
					}
				}
				return true
			})
		}
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

// TestOnlyTheInventoriedSitesOfTheCloudPublisherReadAForgeCredential: the
// cloud publisher resolves and re-reads the run's forge token only at its
// inventoried sites.
func TestOnlyTheInventoriedSitesOfTheCloudPublisherReadAForgeCredential(t *testing.T) {
	m, err := modtypes.Load(sweepwalk.ModuleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	p := m.Package(cloudPublisherPkg)
	if p == nil {
		t.Fatalf("modtypes read no package %s", cloudPublisherPkg)
	}
	got := cloudPublisherReaderSites(p)
	var bad []string
	for primitive, want := range cloudPublisherReaders {
		w := append([]string(nil), want...)
		sort.Strings(w)
		if strings.Join(got[primitive], ",") != strings.Join(w, ",") {
			bad = append(bad, fmt.Sprintf("%s read at %v, inventory %v", primitive, got[primitive], w))
		}
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Fatalf("cloud publisher forge credential readers drifted from the inventory — a new reader binds what it reads like sealCloneCredential, or is inventoried here with why:\n  %s", strings.Join(bad, "\n  "))
	}
}

// TestTheCloudPublisherReaderSweepCountsEveryReadShape: an indexed read, a
// ranged read and a primitive taken as a value are counted; a write into the
// map and a read of another struct's field are not.
func TestTheCloudPublisherReaderSweepCountsEveryReadShape(t *testing.T) {
	m, err := modtypes.Load(sweepwalk.ModuleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	const prelude = "package cloudpublisher\n\nimport sx \"github.com/iterion-cloud/iterion/pkg/secrets\"\n\nvar _ sx.RunBundle\n\ntype other struct{ GenericSecrets map[string]string }\n\n"
	check := func(t *testing.T, body string) map[string][]string {
		t.Helper()
		p, err := m.CheckSource(cloudPublisherPkg, "pkg/server/cloudpublisher/probe.go", prelude+body+"\n")
		if err != nil {
			t.Fatalf("probe does not type-check: %v", err)
		}
		return cloudPublisherReaderSites(p)
	}
	for name, body := range map[string]string{
		"an indexed read":          `func f(b sx.RunBundle) string { return b.GenericSecrets["forge_token"] }`,
		"a read through a pointer": `func f(b *sx.RunBundle) string { v := b.GenericSecrets["forge_token"]; return v }`,
		"a ranged read":            `func f(b sx.RunBundle) (s string) { for _, v := range b.GenericSecrets { s += v }; return }`,
	} {
		if got := check(t, body)[bundleSecretRead]; len(got) != 1 || got[0] != "pkg/server/cloudpublisher/probe.go:f" {
			t.Errorf("%s: sites %v, want probe.go:f", name, got)
		}
	}
	if got := check(t, `var open = sx.OpenGenericSecret`)[modulePath+"/pkg/secrets.OpenGenericSecret"]; len(got) != 1 {
		t.Errorf("a reader primitive taken as a value was not counted: %v", got)
	}
	for name, body := range map[string]string{
		"a write":                    `func f(b *sx.RunBundle, v string) { b.GenericSecrets["forge_token"] = v }`,
		"a range over the keys only": `func f(b sx.RunBundle) (n int) { for range b.GenericSecrets { n++ }; return }`,
		"another struct's field":     `func f(o other) string { return o.GenericSecrets["forge_token"] }`,
	} {
		if got := check(t, body)[bundleSecretRead]; len(got) != 0 {
			t.Errorf("%s was counted as a read: %v", name, got)
		}
	}
}
