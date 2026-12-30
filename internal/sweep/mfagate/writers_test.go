package mfagate

import (
	_ "embed"
	"go/ast"
	"go/types"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
)

// The first column is the complete protected method set. The second names
// reads, usage stamps (checked separately) and maintenance methods that
// cannot grant access. A new method has no implicit classification, even
// before there is a caller. The receiver is part of the decision.
var protectedStores = map[string]struct{ writes, other string }{
	"identity.Store": {"CreateUser UpdateUser PatchUser MarkUserErased EraseUser WriteCredential CreateOrg UpdateOrg PatchOrg DeleteOrg CreateTeam UpdateTeam PatchTeam DeleteTeam UpsertOrgMembership DeleteOrgMembership UpsertMembership DeleteMembership CreateInvitation UpdateInvitation DeleteInvitation DeleteInvitationsByEmail DeleteInvitationsByInviter DeletePendingSessionInvitations UpsertOIDCLink DeleteOIDCLink DeleteSessionOIDCLinks RestoreOIDCLink SetOrgGatewayAdmin",
		"GrantHasRole AccessGone DurableErasure AccountDisabled GetUser GetUserByEmail GetUserHoldingEmail GetUsersByIDs ListUsers UserCount RecordFailedLogin GetOrg GetOrgBySlug GetOrgsByIDs ListOrgs ListOrgsPendingPurge GetTeam GetTeamBySlug GetTeamByRunnerPool GetTeamsByIDs ListTeams ListTeamsByOrg GetOrgMembership IdentifyOrgMembership ListOrgMembershipsByUser ListOrgMembershipsByOrg GetMembership ListMembershipsByUser ListMembershipsByTeam GetInvitation GetInvitationByTokenHash ListInvitationsByTeam ListPendingInvitationsMintedWith GetOIDCLink ListOIDCLinksByUser ListLinkedAccounts LinkedAccounts"},
	"identity.ProvenanceStore":      {"AnnotateMembership AnnotateOrgMembership AnnotateInvitation AnnotateOIDCLink", "MembershipsGrantedBy PendingByInviter"},
	"auth/mfa.PolicyStore":          {"CommitPolicy FencePolicy SaveTimeline EraseTimeline PurgePolicies", "PolicySnapshot ReadTimeline DueWarnings Sequence"},
	"auth/mfa.TrustLog":             {"CommitTrustChange", "TrustChanges"},
	"auth/mfa.TrustStore":           {"EnsureOff Put AdvanceLinkSeq MaterializeBinding", "Get ProviderEverOn Generation"},
	"auth/mfa.Store":                {"RemoveFactor RemoveRecovery Invalidate DeleteByUser putFactor putRecovery putFlow consumeFlow verifyFlow moveReceipts putMailed endMailed claimMailedCode", "Factors Recovery Visit getFlow listReceipts"},
	"auth/orgsso.Store":             {"Create Update Delete", "Get ListByTenant ListByTenantKind FindGitHubGrantingOrgs GitHubGatingActive MarkUsed"},
	"auth/orgsso.DomainStore":       {"Create Update Delete", "Get ListByTenant IsVerifiedForTenant TenantsForDomain"},
	"auth.PATRemover":               {"Revoke Disable EndAccess", "AccessEnded"},
	"auth.DeviceRevoker":            {"RevokeAllByUser RevokeByUserInOrg", ""},
	"agora/devicetoken.Store":       {"PutGrant TakeGrant Create Renew Revoke Discard DeleteByUser", "Get GetByTokenHash ListByUser MarkUsed"},
	"pat.Store":                     {"Touch Create Revoke RevokeIfLive RevokeAllByUser EraseProofs Disable Enable EnableAtFloor Purge", "GetByTokenHash Get ListByUser MarkUsed"},
	"secrets.ApiKeyStore":           {"Create Patch Delete DeleteByScopeUser ClearDefault", "Get GetOwned GetForLend ListByTeam CountByTeam ListByUser MarkUsed MarkFingerprintUsed"},
	"secrets.GenericSecretStore":    {"Create Update Delete DeleteByScopeUser", "Get ListByTeam ListByUser MarkUsed"},
	"secrets.OAuthStore":            {"Upsert Delete SetAccountLabel UpdateTokens ClaimRefresh ReleaseRefreshClaim", "Get GetByID ListByUser DueForRefresh MarkUsed"},
	"secrets.OAuthPendingStore":     {"Put TakeIf DeleteByUser FinishIf", "Inspect"},
	"secrets.BotSecretBindingStore": {"Create Update Delete", "Get ListByTenantBot ListByTenant MarkDegraded ClearDegraded"},
	"connection.Store":              {"Create Update Delete", "Get ByAlias List MarkUsed"},
	"connection.ForgeStore":         {"FenceProvision Create Update RecordAppSlug RevokeIfPayload Delete", "Get ListByTenant ExpiringBefore ListByOAuthApp MarkUsed"},
	"forge.OAuthAppStore":           {"Create Update Delete FencePublication", "Get ListByTenant ListByInstance GetByInstance MarkUsed"},
	"forge.ProvisionApprovalStore":  {"Create Delete", "Get ListByOrg ListByTenant"},
	"forge.BoardBindingStore":       {"Upsert Delete", "GetByTenant ListAll DueBindings ClaimSync ReleaseSync SaveStatusVocabulary MarkDegraded ClearDegraded MarkSyncConflict ClearSyncConflict"},
	"forge.RepoIntegrationStore":    {"Create Update WithProvisionVersion StampForgeRouting RecordProjectBot Delete", "Get GetProvision GetProvisionByConnRepo StampSubscriptionSync StampSynced GetByConnRepo ListByTenant ListByConnection ListProvisionsByConnection ListByWebhook ListSyncEnabled ListSyncEnabledForRepo ListProjectBotsExpiringBefore"},
	"webhooks.ConfigStore":          {"Create Update DisableProvision ClearCredentialPins Delete", "Get ListByTenant MarkUsed"},
	"configshare.Store":             {"Create Update Delete", "GetByID ListByTenant Touch RecordDelivery ListDeliveries ScrubActor"},
	"pluginsource.Store":            {"Create Update Delete", "Get ListEnabledByTenant ListByTenant MarkDegraded ClearDegraded"},
	"botsource.Store":               {"FencePublication RunLocal Create PurgeHistory Update Delete", "LaunchSpellings Get GetBySlug GetByVersion GetVersionAtOrBefore ListByTenant"},
	"credpool.PoolStore":            {"Upsert Patch Delete", "GetByOrg Get ListEnabled ListAll"},
	"credpool.AttachmentStore":      {"Put PutIfAbsent PutIfUnchanged DeleteIfUnchanged Delete", "Get List"},
	"credpool.PledgeStore":          {"Upsert Delete", "Get ListByPool ListByUser TouchLastServed"},
	"credpool.LeaseStore":           {"ClearHeld", "Put Get GetOpenByRun ListOpenByRun HasServedAttempt Close Reopen AddCost SetSupersededByPublication ListByRun StampSupersededReport LiveCommitment ListExpired ListByDonor LiveCommitmentByAttachment"},
	"trigger.SubscriptionStore":     {"Create Update Delete ClearCredentialPins EnsureDerived Tombstone ClearTombstone", "Get MarkLaunchError MarkRunOutcome ListByTenant ListByRepo ListByBot ListByOrigin ListCandidates ListByForgeBinding"},
	"connector/poller.Store":        {"Ensure Reserve", "Get List ListDue Acquire Wake Complete Seen MarkSeen PruneSeen"},
	"cloudsched.Store":              {"Create Update Delete DeleteByIntegration", "WithSchedule ListIntentSchedules ClaimScheduleIntents PutIntent ClaimIntents PrepareIntent FinishIntent Get ListByIntegration ListByTenant ListDue ListEnabled ClaimTick MarkLaunchError MarkRunOutcome"},
	"platformcfg.Store":             {"Put", "Get"},
	"platformcfg.CASStore":          {"PutIfUnchanged", ""},
	"platformcfg.CASDeleter":        {"DeleteIfUnchanged", ""},
	"platformcfg.Deleter":           {"Delete", ""},
	"pricefeed.ConfigStore":         {"Put PutIfUnchanged DeleteIfUnchanged", "Get List"},
	"pricefeed.StateStore":          {"Put PutIfUnchanged DeleteIfUnchanged", "Get List"},
	"marketplace.Store":             {"Upsert UpsertGuarded SetStatus Delete", "List Get IncrementInstalls ListForModeration"},
}

func takesTransaction(fn *types.Func) bool {
	p := fn.Signature().Params()
	if p.Len() == 0 {
		return false
	}
	typ := typeName(p.At(0).Type())
	return typ == "context.Context" || transactionHandle(typ)
}

func TestProtectedStoreContracts(t *testing.T) {
	m := load(t)
	for name, contract := range protectedStores {
		path, typ, _ := strings.Cut(name, ".")
		p := m.Package(module + "pkg/" + path)
		if p == nil || p.Types.Scope().Lookup(typ) == nil {
			t.Errorf("missing store %s", name)
			continue
		}
		it, ok := p.Types.Scope().Lookup(typ).Type().Underlying().(*types.Interface)
		if !ok {
			t.Errorf("missing interface %s", name)
			continue
		}
		// Embedded declarations have their own row, in their defining store.
		for j := 0; j < it.NumEmbeddeds(); j++ {
			embedded := strings.TrimPrefix(typeName(it.EmbeddedType(j)), module+"pkg/")
			if _, known := protectedStores[embedded]; !known {
				t.Errorf("unclassified embedded store %s in %s", embedded, name)
			}
		}
		methods := map[string]bool{}
		for _, n := range strings.Fields(contract.writes) {
			methods[n] = true
		}
		for _, n := range strings.Fields(contract.other) {
			if methods[n] {
				t.Errorf("conflicting method classification %s.%s", name, n)
			}
			methods[n] = false
		}
		for j := 0; j < it.NumExplicitMethods(); j++ {
			fn := it.ExplicitMethod(j)
			gated, known := methods[fn.Name()]
			if !known {
				t.Errorf("unclassified method %s", symbol(fn))
			}
			if gated && !takesTransaction(fn) {
				t.Errorf("no transaction argument %s", symbol(fn))
			}
			delete(methods, fn.Name())
		}
		for n := range methods {
			t.Errorf("missing method %s.%s", name, n)
		}
	}
}

// Compare methods by receiver and signature too, so a call through the
// concrete memory or Mongo store is inventoried alongside its interface.
// Same-named methods in unrelated packages grant nothing.
func protectedWriter(fn *types.Func) bool {
	if fn.Pkg() == nil || fn.Signature().Recv() == nil {
		return false
	}
	pkg := strings.TrimPrefix(fn.Pkg().Path(), module+"pkg/")
	if pkg == fn.Pkg().Path() {
		return false
	}
	for owner, contract := range protectedStores {
		path, n, _ := strings.Cut(owner, ".")
		if path != pkg || !strings.Contains(" "+contract.writes+" ", " "+fn.Name()+" ") {
			continue
		}
		if typeName(fn.Signature().Recv().Type()) == fn.Pkg().Path()+"."+n {
			return true
		}
		if obj := fn.Pkg().Scope().Lookup(n); obj != nil {
			method, _, _ := types.LookupFieldOrMethod(obj.Type(), false, fn.Pkg(), fn.Name())
			if method != nil && types.Identical(fn.Type(), method.Type()) {
				if it, ok := obj.Type().Underlying().(*types.Interface); ok && types.Implements(fn.Signature().Recv().Type(), it) {
					return true
				}
			}
		}
	}
	return false
}

// A caller can narrow a store to a local interface, e.g. one accepting
// only Create. Resolve that interface against the stores the package uses.
// The importing package owns this type universe, including in fixtures.
func narrowStores(p *modtypes.Package) map[string][]types.Type {
	out := map[string][]types.Type{}
	index := func(pkg *types.Package) {
		path, ok := strings.CutPrefix(pkg.Path(), module+"pkg/")
		if !ok {
			return
		}
		for owner, c := range protectedStores {
			typ, match := strings.CutPrefix(owner, path+".")
			if !match {
				continue
			}
			obj := pkg.Scope().Lookup(typ)
			if obj == nil {
				continue
			}
			for _, name := range strings.Fields(c.writes) {
				out[name] = append(out[name], obj.Type())
			}
		}
	}
	index(p.Types)
	for _, pkg := range p.Types.Imports() {
		index(pkg)
	}
	return out
}

func narrowWriter(stores map[string][]types.Type, f *types.Func) bool {
	recv := f.Signature().Recv()
	if recv == nil || len(stores[f.Name()]) == 0 {
		return false
	}
	it, ok := recv.Type().Underlying().(*types.Interface)
	if !ok {
		return false
	}
	for _, store := range stores[f.Name()] {
		if types.Implements(store, it) {
			return true
		}
	}
	return false
}

//go:embed testdata/other-writes.txt
var otherWrites string

// An authority row alone is insufficient. Every use of a protected
// primitive must also be either bound to this callback's transaction or
// accounted for by name in a separate list of non-callback writers. Never
// subtract by count: two identical calls, one detached, are distinct sites.
func (c *callbacks) otherWriters(p *modtypes.Package, r refs) {
	if p.Info == nil {
		return
	}
	stores := narrowStores(p)
	seen := map[*types.Func]bool{}
	walk(p, func(from string, body ast.Node) {
		origins := map[*ast.Ident]string{}
		ast.Inspect(body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && len(call.Args) > 0 {
				if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
					origins[sel.Sel] = contextOrigin(p.Info, call.Args[0])
				}
			}
			if id, ok := n.(*ast.Ident); ok && !c.bound[id] {
				if fn, ok := p.Info.Uses[id].(*types.Func); ok {
					if _, known := seen[fn]; !known {
						seen[fn] = protectedWriter(fn) || narrowWriter(stores, fn)
					}
					if seen[fn] {
						origin := origins[id]
						if origin == "" {
							origin = "value"
						}
						r.add("writer", from+" via "+strings.TrimPrefix(origin, module), symbol(fn))
					}
				}
			}
			return true
		})
	})
}

// Negative controls exercise the classifier on typed sources. They don't
// replace the production mutations of the authority checks themselves.
func TestProtectedInventoryRefusesUnclassifiedSites(t *testing.T) {
	m := load(t)
	p := fixture(t, m, `package server
import(
 "context"
 "github.com/iterion-cloud/iterion/pkg/auth"
 "github.com/iterion-cloud/iterion/pkg/auth/mfa"
 "github.com/iterion-cloud/iterion/pkg/connection"
 "github.com/iterion-cloud/iterion/pkg/secrets"
)
type Server struct{}
type narrow interface { Create(context.Context, connection.ForgeConnection) error }
func(*Server) completeForgeFlow(f func(context.Context)error){}
func(s *Server) test(db connection.ForgeStore, keys secrets.ApiKeyStore,outer context.Context, id auth.Identity) {
 s.completeForgeFlow(func(tx context.Context)error{return db.Create(tx,connection.ForgeConnection{})})
 s.completeForgeFlow(func(tx context.Context)error{return db.Create(outer,connection.ForgeConnection{})})
 _=db.Create
 var subset narrow=db
 _=subset.Create
 _=keys.MarkFingerprintUsed
 if id.IsSuperAdmin { _=mfa.Action{Grant:mfa.RequirePlatform} }
}
`)
	c := callbacks{observed: refs{}, sinks: map[string]bool{}}
	c.check(p)
	if len(c.violations) != 2 || !strings.HasSuffix(c.violations[0], "unbound context") {
		t.Fatalf("unbound callback not refused: %v", c.violations)
	}
	r := refs{}
	c.otherWriters(p, r)
	inventory(p, r)
	stamps(p, r)
	for site, n := range map[string]int{
		"writer pkg/server.Server.test via value pkg/connection.ForgeStore.Create": 1,
		"writer pkg/server.Server.test via value pkg/server.narrow.Create":         1,
		"writer pkg/server.Server.test via outer pkg/connection.ForgeStore.Create": 1,
		"stamp pkg/server.Server.test pkg/secrets.ApiKeyStore.MarkFingerprintUsed": 1,
		"authority pkg/server.Server.test pkg/auth.Identity.IsSuperAdmin":          1,
		"branch pkg/server.Server.test RequirePlatform":                            1,
	} {
		if r[site] != n {
			t.Errorf("unclassified site %s", site)
		}
	}
}

func TestProtectedViewsCannotBorrowAuthority(t *testing.T) {
	m := load(t)
	for _, tc := range []struct {
		name, expr string
		valid      bool
	}{
		{"same", "tx.Delete(id)", true},
		{"substitute", "outer.Delete(id)", false},
		{"replace", "func()error{tx=outer;return tx.Delete(id)}()", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixture(t, m, `package server
import "github.com/iterion-cloud/iterion/pkg/secrets"
type Server struct{}
func(*Server) oauthMutation(f func(secrets.OAuthWrite)error){}
func(s *Server) run(id string, outer secrets.OAuthWrite) {
    s.oauthMutation(func(tx secrets.OAuthWrite)error{return `+tc.expr+`})
}`)
			c := callbacks{observed: refs{}, sinks: map[string]bool{}}
			c.check(p)
			if (len(c.violations) == 0) != tc.valid {
				t.Fatalf("invalid store view judgment %v", c.violations)
			}
		})
	}
}

// Preserve the provenance of the context in each named exception. This
// distinguishes an explicit local-mode branch from a transaction parameter
// even when both branches reach the same method in the same declaration.
func contextOrigin(info *types.Info, expr ast.Expr) string {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return e.Name
	case *ast.CallExpr:
		if f := callee(info, e.Fun); f != nil {
			if len(e.Args) > 0 && typeName(info.TypeOf(e.Args[0])) == "context.Context" {
				return symbol(f) + "(" + contextOrigin(info, e.Args[0]) + ")"
			}
			return symbol(f)
		}
	case *ast.SelectorExpr:
		return typeName(info.TypeOf(e.X)) + "." + e.Sel.Name
	}
	return "indirect"
}

// A scoped writer must never pair a typed store view with a context
// captured before the transaction. Publication carries its context as a
// private field. The other views check liveness in their Context method.
func viewContext(info *types.Info, recv types.Object, expr ast.Expr) bool {
	e := ast.Unparen(expr)
	if typeName(recv.Type()) == module+"pkg/botsource.Publication" {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "ctx" {
			return false
		}
		e = sel.X
	} else {
		call, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Context" {
			return false
		}
		e = sel.X
	}
	id, ok := ast.Unparen(e).(*ast.Ident)
	return ok && info.Uses[id] == recv
}

func TestProtectedViewsUseTheirOwnTransaction(t *testing.T) {
	m := load(t)
	for _, path := range []string{"pkg/secrets", "pkg/botsource"} {
		p := m.Package(module + path)
		for _, file := range p.Files {
			for _, decl := range file.Decls {
				d, ok := decl.(*ast.FuncDecl)
				if !ok || d.Recv == nil {
					continue
				}
				fn := p.Info.Defs[d.Name].(*types.Func)
				recv := fn.Signature().Recv()
				if !transactionHandle(typeName(recv.Type())) {
					continue
				}
				ast.Inspect(d.Body, func(n ast.Node) bool {
					c, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					writer := callee(p.Info, c.Fun)
					if writer != nil && protectedWriter(writer) && (len(c.Args) == 0 || !viewContext(p.Info, recv, c.Args[0])) {
						t.Errorf("unbound store view %s -> %s", symbol(fn), symbol(writer))
					}
					return true
				})
			}
		}
	}
}
