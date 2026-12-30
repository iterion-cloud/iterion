package mfagate

import (
	"go/ast"
	"go/constant"
	"go/types"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/modtypes"
	"github.com/iterion-cloud/iterion/internal/sweepwalk"
)

const module = "github.com/iterion-cloud/iterion/"
const auth = module + "pkg/auth"
const server = module + "pkg/server"
const identity = module + "pkg/identity"
const mfa = auth + "/mfa"

func load(t *testing.T) *modtypes.Module {
	t.Helper()
	m, err := modtypes.Load(sweepwalk.ModuleRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func typeName(t types.Type) string {
	if t == nil {
		return ""
	}
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, ok := t.(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return ""
	}
	return n.Obj().Pkg().Path() + "." + n.Obj().Name()
}
func symbol(fn *types.Func) string {
	name := modtypes.Key(fn)
	name = strings.ReplaceAll(name, module, "")
	name = strings.TrimPrefix(name, "(*")
	name = strings.TrimPrefix(name, "(")
	name = strings.ReplaceAll(name, ").", ".")
	return strings.ReplaceAll(name, " ", "")
}

type refs map[string]int

func (r refs) add(group, from, to string) {
	if group != "" {
		r[group+" "+from+" "+to]++
	}
}
func (r refs) lines() []string {
	var lines []string
	for k, n := range r {
		lines = append(lines, k+" "+strconv.Itoa(n))
	}
	slices.Sort(lines)
	return lines
}

func fieldGroup(owner string, field string) string {
	switch owner {
	case auth + ".Identity", identity + ".User", identity + ".UserPatch":
		if field == "IsSuperAdmin" || field == "GatewayAdmin" {
			return "authority"
		}
		if field == "PasswordHash" {
			return "password"
		}
	case identity + ".OrgMembership":
		if field == "GatewayAdmin" {
			return "authority"
		}
	case identity + ".CredentialWrite":
		return "transition"
	}
	return ""
}

func group(fn *types.Func) string {
	if fn.Pkg() == nil {
		return ""
	}
	pkg, name := fn.Pkg().Path(), fn.Name()
	switch pkg {
	case identity, auth:
		switch name {
		case "IssueSession", "writeSuccessor", "CreateSession", "signLogin", "IssueAccess", "IssueAccessUntil", "OpenSessionForTest":
			return "sign"
		case "UpsertMembership", "UpsertOrgMembership", "SetOrgGatewayAdmin", "DeleteMembership", "DeleteOrgMembership", "DeleteTeam", "DeleteOrg", "DeleteOrgCascade", "PatchOrg", "CreateOrg", "CreateTeam", "PatchTeam", "CreateInvitation", "UpdateInvitation", "DeleteInvitation", "DeleteInvitationsByEmail", "DeleteInvitationsByInviter", "DeletePendingSessionInvitations", "EraseUser", "MarkUserErased", "WriteCredential", "PatchUser", "UpdateUser", "CreateUser", "UpsertOIDCLink", "DeleteOIDCLink", "DeleteSessionOIDCLinks", "RestoreOIDCLink", "AnnotateOIDCLink", "AnnotateInvitation", "AnnotateMembership", "AnnotateOrgMembership":
			return "write"
		case "HasPlatformRole":
			return "authority"
		case "HasRole", "HasOrgRole", "GetMembership", "GetOrgMembership", "IdentifyOrgMembership", "ListOrgMembershipsByOrg", "ListOrgMembershipsByUser", "ListMembershipsByUser", "ListMembershipsByTeam":
			return "scope"
		case "GatewayRight", "PlanAction", "CheckStarter", "CheckStarterTarget", "WriteStarter", "writeStarter", "StarterReplay", "selectAuthority", "bindAction", "actionRequest", "readStarter", "checkStarter", "evaluateAction", "authorizeAction", "platformAction", "grantAuthority", "authorizePolicyWrite", "StandingSession", "StandingOfOpenSocket", "StepUpArmed", "IssueStepUp", "VerifyStepUp", "commitStep", "replaceProvingSession", "stepSnapshot", "authorizeRequest", "requireLinkProofs", "consumeLinkProofs", "linkProofRequest", "BeginLinkProof", "CheckLinkProof", "FinishLinkProof", "BeginStepUpLink", "CheckStepUpLink", "FinishStepUpLink", "deferStepUpLink", "redeemStepUpLink", "DispatchEffect", "ReserveOAuthRefresh", "CompleteOAuthRefresh", "OAuthRefreshReplay":
			return "action"
		case "verifyLanding", "PurgeTeamPolicy", "RunMFAWarnings", "SetPATLister", "StandingAt", "AdmissionStanding", "WithLanding", "MFAAvailable", "policyAuthority", "policyRead", "policyDecision", "resolvePolicy", "policyAct", "PutMFAPolicy", "GetMFAPolicy", "MyMFAPolicy", "GetMFAExemption", "PutMFAExemption", "OfflineMFAPolicy",
			"StandingWrite", "GrantMutation", "PlatformReplay", "CheckPlatformDispatch", "DispatchPlatform", "dispatchStanding", "dispatchBegin", "dispatchFinish", "DispatchStatus", "standingWrite", "PATWrite", "RemovePAT", "Rescope", "StandingFor", "CheckStanding", "CheckDerivation", "CheckPlatform", "CheckScope", "RedeemDesktopLogin", "VerifySecondFactor", "PlatformAuthority", "ExercisePlatformAuthority", "presentation", "presentOperation", "presentationRequest", "carry", "rescope", "opening", "raiseInTransaction", "adminAct", "replaceSession", "touch", "RemoveFlowSSOLink", "RemoveSessionSSOLinks", "removeReusedSSOLinks", "UnlinkExternal", "LinkExternalToUser", "ResetAccount", "ChangeAccount", "SetGatewayAdmin", "OfflineReset", "PurgeOrg", "EndOtherSessions", "adminAuthority", "factorAuthority":
			return "admit"
		}
		if strings.HasPrefix(name, "IssueAccess") {
			return "sign"
		}
		if pkg == auth {
			switch symbol(fn) {
			case "pkg/auth.CredentialActs.run", "pkg/auth.Write.Context", "pkg/auth.Write.Account", "pkg/auth.Write.Assurance":
				return "transaction"
			}
		}
	case server:
		switch name {
		case "gatewayWrite", "decideGateway", "changeGatewayKey", "attachmentWrite", "saveTrigger", "doorMutation", "commitDoor", "commitDoorWithOutcome", "teamDoor", "prepareDoor", "prepareTeamDoor", "writeStored", "deleteStored", "storedAction", "sweepMissingStored", "beginBotSource", "publishBotSource", "prepareConfigEdit", "privilegedLaunch", "dispatchIntent", "sendLaunchEffect", "launchEffect", "planForgeEffect", "sendForgeEffect", "retireForge", "applyProvision":
			return "action"
		case "startForgeFlow", "commitForgeFlow", "resumeForgeFlow", "completeForgeFlow", "writeForgeConnection", "forgeFlowCommitted", "checkForgeFlow", "checkForgeResource", "validStart", "oauthMutation", "oauthStarter", "oauthAdmit", "bindOAuthStart", "openOAuthStart", "checkOAuthStart", "checkOAuthRevision", "oauthStands", "oauthCommitted", "refreshOAuthConnection":
			return "flow"
		case "platformAuthority", "platformAuthorityStands", "requireSuperAdmin", "platformWrite", "platformCAS", "poolWrite", "mayExercisePlatform", "isSuperAdmin", "platformBranch", "platformMutation", "memberWrite", "memberMutation", "withdrawInvitation", "writeMembership", "removeMembership", "patchTeam":
			return "platform"
		case "put", "take":
			if strings.Contains(symbol(fn), "forgeState") || strings.Contains(symbol(fn), "ForgeState") {
				return "flow"
			}
		case "gatewayRight", "enterGateway", "enterTeamGateway", "gatewayKey", "landingTeam", "requestLanding", "teamLanding", "requestedTeam", "teamGrantFor", "resourceGrant", "socketGrant", "resolveTenantScope", "canViewTeam", "canViewTeamOrFail", "canEditConfigShares", "canEditConfiguration", "canEditBots", "canManageTeam", "canManageTeamOrFail", "teamRoleOrFail", "orgAdminOfTeam", "orgAdminOfTeamOrFail", "canViewOrg", "canManageOrg", "canManageOrgOrFail", "requireRankToInvite", "confirmTeamGrantAfterMint", "confirmOrgStandingAfterMint", "requireOrgStandingToWriteOrgRole", "ownOrgStanding", "readOwnOrgStanding", "requireRankOverMember", "requireRankOverTeamMembers", "readTeamGrantRole", "applyExplicitTeamScope":
			return "resolve"
		case "admitPledges", "admitLanding", "runSocketAdmission", "admissionPolicy", "prepareRequest", "readRequestBody", "pluginChange", "readRequestBodyBeforeStanding", "targetAdmission", "requireAuth", "authMiddleware", "isPublicPath", "isPublicMarketplaceRead", "requestPolicy", "accessTokenAdmission", "record", "gateDerivation", "accessTokenStanding":
			return "admission"
		}
	case mfa:
		switch name {
		case "CommitPolicy", "FencePolicy", "SaveTimeline", "EraseTimeline", "PurgePolicies", "PolicySnapshot", "ReadTimeline":
			return "policy"
		case "putFactor", "putRecovery", "RemoveRecovery", "DeleteByUser", "Invalidate", "consumeFlow", "verifyFlow", "moveReceipts", "Decide", "Evaluate", "decision", "judge", "Valid", "ValidFor", "ValidAction", "ValidGeneration", "Allows", "Authority", "Restricted", "Authorize", "Verify", "Enroll", "InsertFactor", "UpdateFactor", "DeleteFactor", "ReplaceRecoveryCodes", "IssueRecoveryCodes", "RemoveFactor", "RemoveFactors", "PurgeAccount", "RevokeAll":
			return "factor"
		}
	case module + "pkg/forge":
		switch name {
		case "ProvisionAuthorized", "Provision", "reserveHookIdentity", "applyProjectAvatar", "undoLostProvision", "SetRoutingWith", "Retire", "Disconnect", "FinishRetirement", "SetAvatar":
			return "forge"
		}
		if strings.HasPrefix(symbol(fn), "pkg/forge.provisionGuard.") || strings.HasPrefix(symbol(fn), "pkg/forge.ProvisionAuthority.") {
			return "forge"
		}
		if name == "FencePublication" {
			return "transaction"
		}
	case auth + "/oidc":
		if name == "Put" || name == "Take" {
			return "flow"
		}
	case module + "pkg/secrets", module + "pkg/botsource":
		switch name {
		case "InStoredWrite", "InOAuthWrite", "InPublication", "FencePublication", "RunLocal":
			return "transaction"
		case "ClaimRefreshRecord", "CommitClaimedRefresh":
			return "flow"
		}
	case module + "pkg/internal/credentialtx":
		switch name {
		case "Run", "InTransaction":
			return "transaction"
		}
	case auth + "/passwordseal":
		switch name {
		case "Seal", "Reseal", "Rebind", "Apply":
			return "password"
		}
	case auth + "/orgsso":
		switch name {
		case "Delete", "Create", "Update", "Upsert", "DeleteProvider", "CreateProvider", "UpdateProvider", "UpsertProvider", "DeleteByOrg", "PurgeOrg":
			return "provider"
		}
	case module + "pkg/agora/devicetoken":
		switch name {
		case "MarkUsed":
			return "stamp"
		case "PutGrant", "TakeGrant", "Create", "Renew", "Revoke", "Discard", "DeleteByUser":
			return "device"
		}
	case module + "pkg/pat":
		if name == "MarkUsed" {
			return "stamp"
		}
		switch name {
		case "Create", "Update", "Purge", "Enable", "Disable", "Revoke", "Patch", "Regenerate", "Touch":
			return "pat"
		}
	}
	return ""
}

// walk includes package initializers and nested functions. Field names in
// keyed literals are *uses* too, but have no entry in Info.Selections.
func walk(p *modtypes.Package, visit func(string, ast.Node)) {
	if p.Info == nil {
		return
	}
	for _, f := range p.Files {
		for _, d := range f.Decls {
			switch decl := d.(type) {
			case *ast.FuncDecl:
				fn, _ := p.Info.Defs[decl.Name].(*types.Func)
				if fn != nil && decl.Body != nil {
					visit(symbol(fn), decl.Body)
				}
			case *ast.GenDecl:
				for _, s := range decl.Specs {
					v, ok := s.(*ast.ValueSpec)
					if !ok || len(v.Names) == 0 {
						continue
					}
					for _, e := range v.Values {
						visit(p.Rel+".var."+v.Names[0].Name, e)
					}
				}
			}
		}
	}
}

func inventory(p *modtypes.Package, r refs) {
	walk(p, func(from string, body ast.Node) {
		ast.Inspect(body, func(n ast.Node) bool {
			switch e := n.(type) {
			case *ast.Ident:
				if obj, ok := p.Info.Uses[e].(*types.Const); ok && obj.Pkg() != nil && (p.ImportPath == server || p.ImportPath == auth) {
					if obj.Pkg().Path() == mfa && (typeName(obj.Type()) == mfa+".Category" || slices.Contains([]string{"RequirePlatform", "ManageGateway"}, obj.Name())) ||
						obj.Pkg().Path() == auth && (typeName(obj.Type()) == auth+".Effect" || obj.Name() == "ExercisePlatformAuthority") {
						r.add("branch", from, obj.Name())
					}
				}
				if fn, ok := p.Info.Uses[e].(*types.Func); ok {
					r.add(group(fn), from, symbol(fn))
				}
			case *ast.SelectorExpr:
				if sel := p.Info.Selections[e]; sel != nil && sel.Kind() == types.FieldVal {
					owner := typeName(sel.Recv())
					r.add(fieldGroup(owner, e.Sel.Name), from, strings.TrimPrefix(owner, module)+"."+e.Sel.Name)
				}
			case *ast.CompositeLit:
				owner := typeName(p.Info.TypeOf(e))
				switch owner {
				case auth + ".Identity":
					if len(e.Elts) > 0 {
						r.add("identity", from, "construct")
					}
				case mfa + ".Verdict":
					if len(e.Elts) > 0 {
						r.add("factor", from, "construct-verdict")
					}
				case auth + ".Write", module + "pkg/secrets.StoredWrite", module + "pkg/secrets.OAuthWrite", module + "pkg/botsource.Publication":
					r.add("transaction", from, "construct-"+strings.TrimPrefix(owner, module))
				case mfa + ".Action", auth + ".Starter", auth + ".GrantChange":
					if len(e.Elts) > 0 {
						r.add("action", from, "construct-"+strings.TrimPrefix(owner, module))
					}
				}
				for _, field := range e.Elts {
					kv, ok := field.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					if k, ok := kv.Key.(*ast.Ident); ok {
						r.add(fieldGroup(owner, k.Name), from, "set-"+strings.TrimPrefix(owner, module)+"."+k.Name)
					}
				}
			}
			return true
		})
	})
}

func route(p *modtypes.Package, call *ast.CallExpr) (string, []string, bool) {
	if len(call.Args) != 2 {
		return "", nil, false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Handle" && sel.Sel.Name != "HandleFunc" {
		return "", nil, false
	}
	fn, ok := p.Info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != server && fn.Pkg().Path() != "net/http" {
		return "", nil, false
	}
	v := p.Info.Types[call.Args[0]].Value
	if v == nil || v.Kind() != constant.String {
		return "", nil, true
	}
	pattern := constant.StringVal(v)
	var handlers []string
	ast.Inspect(call.Args[1], func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if f, ok := p.Info.Uses[id].(*types.Func); ok && f.Pkg() != nil && f.Pkg().Path() == server {
				handlers = append(handlers, symbol(f))
			}
		}
		return true
	})
	return pattern, handlers, true
}

func routes(p *modtypes.Package, r refs) {
	walk(p, func(from string, body ast.Node) {
		ast.Inspect(body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			pattern, handlers, ok := route(p, call)
			if !ok {
				return true
			}
			if pattern == "" {
				r.add("dynamic", from, "pattern")
				return true
			}
			_, url, found := strings.Cut(pattern, " ")
			if !found {
				url = pattern
			}
			if !strings.HasPrefix(url, "/api/") && !strings.HasPrefix(url, "/v1/") {
				return true
			}
			if len(handlers) == 0 {
				handlers = []string{from}
			}
			r.add("route", pattern, strings.Join(handlers, ","))
			return true
		})
	})
}
