package mfagate

import (
	"go/ast"
	"go/types"
	"slices"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

// Track both the store method values and the injected reader, including
// references through local interfaces and package-level method expressions.
func linkReaders(p *modtypes.Package) []string {
	var sites []string
	for _, f := range p.Files {
		for _, d := range f.Decls {
			scope, body := declScope(p, d)
			if body == nil {
				continue
			}
			ast.Inspect(body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "LinkEvidence" && sel.Sel.Name != "Hints") {
					return true
				}
				s := p.Info.Selections[sel]
				if s == nil {
					return true
				}
				sig, ok := s.Obj().Type().Underlying().(*types.Signature)
				if !ok || sig.Results().Len() != 2 {
					return true
				}
				rows, ok := sig.Results().At(0).Type().Underlying().(*types.Map)
				if ok && typeName(rows.Elem()) == mfa+".LinkEvidence" {
					sites = append(sites, scope+":"+sel.Sel.Name)
				}
				return true
			})
		}
	}
	return sites
}

func TestLinkEvidenceReadSingleSite(t *testing.T) {
	m := load(t)
	var got []string
	for _, p := range m.Packages {
		got = append(got, linkReaders(p)...)
	}
	// Each constructor checks and sets the reader. Only plan checks and calls it.
	want := []string{
		"auth.Backfill.configure:Hints", "auth.Backfill.configure:Hints", "auth.Backfill.configure:LinkEvidence",
		"auth.Backfill.plan:Hints", "auth.Backfill.plan:Hints",
		"auth.NewRecords:Hints", "auth.NewRecords:Hints", "auth.NewRecords:LinkEvidence",
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("link evidence readers: got %v, want %v", got, want)
	}
	fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import (
	"context"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
)
var read = mfa.EvidenceStore.LinkEvidence
type reader interface { LinkEvidence(context.Context, string) (map[string]mfa.LinkEvidence, error) }
func extra(r reader) { _ = r.LinkEvidence }
`)
	if err != nil {
		t.Fatal(err)
	}
	if sites := linkReaders(fixture); !slices.Equal(sites, []string{"auth.package-level:LinkEvidence", "auth.extra:LinkEvidence"}) {
		t.Fatalf("unexpected fixture readers: %v", sites)
	}
}

// Inventory method references too: a stored method value can write outside
// the service. Only a watermark advance may bypass the policy transition.
func linkWriteSites(p *modtypes.Package) []string {
	var sites []string
	walkDecls(p, func(_ string, scope string, n ast.Node, _ map[ast.Expr]bool) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || p.Info.Selections[sel] == nil {
			return true
		}
		switch sel.Sel.Name {
		case "RecordLinkEvidence", "ObserveLinkEvidence":
			sites = append(sites, scope+":"+sel.Sel.Name)
		case "beforeFactsChange", "WriteCredential", "afterChange":
			if scope == "auth.Service.writeLinkEvidence" {
				sites = append(sites, scope+":"+sel.Sel.Name)
			}
		}
		return true
	})
	return sites
}

func TestLinkEvidenceWritesBracketed(t *testing.T) {
	m := load(t)
	var sites []string
	for _, p := range m.Packages {
		sites = append(sites, linkWriteSites(p)...)
	}
	const write = "auth.Service.writeLinkEvidence:"
	want := []string{write + "RecordLinkEvidence", write + "beforeFactsChange", write + "RecordLinkEvidence", write + "WriteCredential", write + "afterChange", "auth.Service.recordCallbackEvidence:ObserveLinkEvidence"}
	if !slices.Equal(sites, want) {
		t.Errorf("unexpected link evidence write sites: %v", sites)
	}
	fixture, err := m.CheckSource(authPackage, "fixture.go", `package auth
import "github.com/iterion-cloud/iterion/pkg/auth/mfa"
var stray=mfa.EvidenceStore.RecordLinkEvidence
func another(s mfa.EvidenceStore) { _ = s.ObserveLinkEvidence }
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := linkWriteSites(fixture); !slices.Equal(got, []string{"auth.package-level:RecordLinkEvidence", "auth.another:ObserveLinkEvidence"}) {
		t.Fatalf("unexpected fixture write sites: %v", got)
	}
}

// watermarkHandle is the link evidence store's write-one handle: a
// watermark waiting for a majority would hold every sign-in on a degraded
// set, and a content change through it could be lost.
var watermarkHandle = handleRule{store: "MongoStore", method: "ObserveLinkEvidence", field: "watermark", built: "primary and w:1",
	options: map[string]string{"SetReadPreference": "readpref.Primary", "SetWriteConcern": "writeconcern.W1"}}

// TestLinkEvidenceObserveHandle: a watermark advances through one handle at
// w:1 on the primary, and nothing else writes through it. A shape guard:
// the conformance and the PSA witnesses prove the behaviour.
func TestLinkEvidenceObserveHandle(t *testing.T) {
	m := load(t)
	p := m.Package(mfa)
	if p == nil {
		t.Fatal("no pkg/auth/mfa")
	}
	for _, v := range watermarkHandle.violations(p) {
		t.Error(v)
	}
	const fixtureHead = `package mfa
import (
	"context"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)
type MongoStore struct{ linkEvidence, watermark *mongo.Collection }
func New(db *mongo.Database) *MongoStore {
	majority := options.Collection().SetReadPreference(readpref.Primary()).SetWriteConcern(writeconcern.Majority())
	w1 := options.Collection().SetReadPreference(readpref.Primary()).SetWriteConcern(writeconcern.W1())
	_, _ = majority, w1
`
	const build = `	return &MongoStore{linkEvidence: db.Collection("e", majority), watermark: db.Collection("e", w1)}
}
`
	const observe = `func (m *MongoStore) ObserveLinkEvidence(ctx context.Context) error {
	_, err := m.watermark.UpdateOne(ctx, bson.M{}, bson.M{})
	return err
}
`
	cases := map[string]struct{ src, want string }{
		"Conforms": {build + observe, ""},
		"MajorityHandle": {`	return &MongoStore{linkEvidence: db.Collection("e", majority), watermark: db.Collection("e", majority)}
}
` + observe, "fixture.go: New assigns the watermark handle from a collection not built at primary and w:1"},
		"MajorityWrite": {build + `func (m *MongoStore) ObserveLinkEvidence(ctx context.Context) error {
	_, err := m.linkEvidence.UpdateOne(ctx, bson.M{}, bson.M{})
	return err
}
`, "fixture.go: MongoStore.ObserveLinkEvidence uses linkEvidence, not the watermark handle"},
		"ContentWrite": {build + observe + `func (m *MongoStore) RecordLinkEvidence(ctx context.Context) error {
	_, err := m.watermark.InsertOne(ctx, bson.M{})
	return err
}
`, "fixture.go: RecordLinkEvidence uses the watermark handle"},
		"Unassigned": {`	return &MongoStore{linkEvidence: db.Collection("e", majority)}
}
` + observe, "the watermark handle is assigned 0 times, want once"},
	}
	for name, tc := range cases {
		t.Run("SelfCheck/"+name, func(t *testing.T) {
			fixture, err := m.CheckSource(mfa, "fixture.go", fixtureHead+tc.src)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(watermarkHandle.violations(fixture), "\n"); got != tc.want {
				t.Fatalf("census answered:\n%s\nwant: %s", got, tc.want)
			}
		})
	}
}
