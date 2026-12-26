package mfagate

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

// The sole direct callers of each last-used stamp. The layered local
// adapter forwards to a file store. The runner's separate fingerprint
// throttle must wrap the actual call, even if a dummy Record remains.
const stampSites = `
stamp pkg/auth/orgsso.UseMarker pkg/auth/orgsso.Store.MarkUsed 1
stamp pkg/connection.ConnectionUseMarker pkg/connection.Store.MarkUsed 1
stamp pkg/connection.ForgeConnUseMarker pkg/connection.ForgeStore.MarkUsed 1
stamp pkg/forge.OAuthAppUseMarker pkg/forge.OAuthAppStore.MarkUsed 1
stamp pkg/runner.Runner.markCredFingerprintsUsed pkg/secrets.ApiKeyStore.MarkFingerprintUsed 1
stamp pkg/secrets.ApiKeyUseMarker pkg/secrets.ApiKeyStore.MarkUsed 1
stamp pkg/secrets.GenericSecretUseMarker pkg/secrets.GenericSecretStore.MarkUsed 1
stamp pkg/secrets.LayeredGenericSecretStore.MarkUsed pkg/secrets.FileGenericSecretStore.MarkUsed 2
stamp pkg/secrets.OAuthUseMarker pkg/secrets.OAuthStore.MarkUsed 1
stamp pkg/server.agoraUseMarker pkg/agora/devicetoken.Store.MarkUsed 1
stamp pkg/server.patUseMarker pkg/pat.Store.MarkUsed 1
stamp pkg/server.webhookUseMarker pkg/webhooks.ConfigStore.MarkUsed 1
throttle pkg/runner.Runner.markCredFingerprintsUsed fingerprint 1
throttle pkg/secrets.UseLedger.RecordUse ledger 1
`

func stamps(p *modtypes.Package, sites refs) {
	walk(p, func(from string, body ast.Node) {
		ast.Inspect(body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if x.Name == "MarkUsed" || x.Name == "MarkFingerprintUsed" {
					if fn, ok := p.Info.Uses[x].(*types.Func); ok {
						sites.add("stamp", from, symbol(fn))
					}
				}
			case *ast.CallExpr:
				if len(x.Args) != 3 {
					return true
				}
				fn := callee(p.Info, x.Fun)
				if fn == nil || symbol(fn) != "pkg/secrets.UseThrottle.Record" {
					return true
				}
				lit, ok := ast.Unparen(x.Args[2]).(*ast.FuncLit)
				if !ok {
					return true
				}
				ast.Inspect(lit.Body, func(n ast.Node) bool {
					switch c := n.(type) {
					case *ast.FuncLit:
						return false
					case *ast.CallExpr:
						if f := callee(p.Info, c.Fun); f != nil && symbol(f) == "pkg/secrets.ApiKeyStore.MarkFingerprintUsed" {
							sites.add("throttle", from, "fingerprint")
						}
						if typeName(p.Info.TypeOf(c.Fun)) == module+"pkg/secrets.UseMarker" {
							sites.add("throttle", from, "ledger")
						}
					}
					return true
				})
			}
			return true
		})
	})
}

// A filter may name a credential or tenant. None of those keys may
// appear in the update, even if a separate last_used_at key remains.
func onlyStampKey(info *types.Info, expr ast.Expr, key string) bool {
	lit, ok := ast.Unparen(expr).(*ast.CompositeLit)
	if !ok || len(lit.Elts) != 1 {
		return false
	}
	kv, ok := lit.Elts[0].(*ast.KeyValueExpr)
	if !ok {
		return false
	}
	k := info.Types[kv.Key].Value
	if k == nil || k.Kind() != constant.String || constant.StringVal(k) != key {
		return false
	}
	return key != "$set" || onlyStampKey(info, kv.Value, "last_used_at")
}

// Inspect concrete writers too. Memory/file implementations update a
// single record field, Mongo uses one $set with that field. Reject unknown
// update keys and field writes instead of relying on the method name.
func stampFields(p *modtypes.Package, body ast.Node) bool {
	valid := true
	stamped := map[types.Object]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				switch field := ast.Unparen(lhs).(type) {
				case *ast.Ident:
					// Locals, including the status of an acknowledged write.
				case *ast.SelectorExpr:
					id, ok := ast.Unparen(field.X).(*ast.Ident)
					if !ok || field.Sel.Name != "LastUsedAt" {
						valid = false
						return false
					}
					stamped[p.Info.Uses[id]] = true
				case *ast.IndexExpr:
					// The Mongo fingerprint filter is scoped before use.
					if k := p.Info.Types[field.Index].Value; k != nil && k.Kind() == constant.String && constant.StringVal(k) == "tenant_id" {
						continue
					}
					if len(x.Rhs) != 1 {
						valid = false
						return false
					}
					id, ok := ast.Unparen(x.Rhs[0]).(*ast.Ident)
					if !ok || !stamped[p.Info.Uses[id]] {
						valid = false
						return false
					}
				default:
					valid = false
					return false
				}
			}
		case *ast.CallExpr:
			if f, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr); ok {
				i, key := -1, "$set"
				switch f.Sel.Name {
				case "UpdateOneChecked":
					i = 3
				case "UpdateOne", "UpdateMany":
					i = 2
				case "SetAny":
					i, key = 2, "last_used_at"
				}
				if i >= 0 && (i >= len(x.Args) || !onlyStampKey(p.Info, x.Args[i], key)) {
					valid = false
					return false
				}
			}
		case *ast.IncDecStmt:
			valid = false
		case *ast.KeyValueExpr:
			v := p.Info.Types[x.Key].Value
			if v == nil || v.Kind() != constant.String {
				valid = false
				break
			}
			switch constant.StringVal(v) {
			case "_id", "fingerprint", "tenant_id", "$set", "last_used_at":
			default:
				valid = false
			}
		}
		return valid
	})
	return valid
}

func TestStampInventory(t *testing.T) {
	sites := refs{}
	for _, p := range load(t).Packages {
		stamps(p, sites)
		walk(p, func(from string, body ast.Node) {
			if (strings.HasSuffix(from, ".MarkUsed") || strings.HasSuffix(from, ".MarkFingerprintUsed")) && !stampFields(p, body) {
				t.Errorf("stamp %s writes an unreviewed field", from)
			}
		})
	}
	compare(t, stampSites, sites.lines())
}

func TestStampFieldsRejectAuthorityChanges(t *testing.T) {
	m := load(t)
	for _, tc := range []struct {
		name, code string
		valid      bool
	}{
		{"record", "r.LastUsedAt=1;rows[id]=r", true},
		{"change-owner", "r.LastUsedAt=1;r.TenantID=id;rows[id]=r", false},
		{"replace-record", "r.LastUsedAt=1;rows[id]=other", false},
		{"replace-pointer", "*r= *other", false},
		{"mongo", `db.UpdateOne(0,M{"tenant_id":id},M{"$set":M{"last_used_at":1}})`, true},
		{"change-filter-field", `db.UpdateOne(0,M{"tenant_id":id},M{"$set":M{"last_used_at":1,"tenant_id":id}})`, false},
		{"rename", `db.UpdateOne(0,M{"tenant_id":id},M{"$rename":M{"tenant_id":id}})`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixture(t, m, `package server
type record struct { LastUsedAt, TenantID int }
type M map[string]any
type store interface{ UpdateOne(int,M,M) }
func test(db store, r,other *record,id int,rows map[int]*record){`+tc.code+`}`)
			seen := false
			walk(p, func(from string, body ast.Node) {
				if from == "pkg/server.test" {
					seen = true
					if stampFields(p, body) != tc.valid {
						t.Error("wrong stamp decision")
					}
				}
			})
			if !seen {
				t.Error("missing stamp fixture")
			}
		})
	}
}
