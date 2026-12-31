package auth

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// Starter is the durable part of an action's admission. It cannot grant an
// operation. A session binds its original expiry even after a refresh. A PAT
// binds its own row and the owner's authority, independently of browser logout.
type Starter struct {
	Version         int
	UserID          string
	Credential      CredentialKind
	Root            string
	Generation      int64
	ExpiresAt       time.Time
	StandingStamp   int64
	Platform        bool
	TeamPin, OrgPin string
	Action          mfa.Action
}

func (b Starter) Clone() Starter {
	b.Action = b.Action.Clone()
	return b
}

func (b Starter) actor() Identity {
	id := Identity{UserID: b.UserID, Credential: b.Credential, ExpiresAt: b.ExpiresAt, IsSuperAdmin: b.Platform, TeamPin: b.TeamPin, OrgPin: b.OrgPin}
	if b.Credential == CredentialPAT {
		id.CredentialID = b.Root
	} else {
		id.SessionLineage = b.Root
		id.SessionGeneration = b.Generation
	}
	return id
}

func (b Starter) Matches(id Identity) bool {
	if b.Version != 1 || b.UserID == "" || b.Root == "" || id.UserID != b.UserID || id.Credential != b.Credential ||
		id.IsSynthetic() || id.IsMachine() {
		return false
	}
	switch b.Credential {
	case CredentialPAT:
		return b.Generation == 0 && b.StandingStamp == 0 && id.CredentialID == b.Root && b.TeamPin == id.TeamPin && b.OrgPin == id.OrgPin
	case CredentialAccessToken:
		return b.Generation >= 0 && id.SessionLineage == b.Root && b.Generation == id.SessionGeneration
	default:
		return false
	}
}

type proofNeeded struct{ action mfa.Action }

func (e proofNeeded) Error() string { return ErrStepUp.Error() }
func (e proofNeeded) Unwrap() error { return categoryError{e.action.Category} }

func StepUpAction(err error) (mfa.Action, bool) {
	var e proofNeeded
	if !errors.As(err, &e) {
		return mfa.Action{}, false
	}
	return e.action.Clone(), true
}

// The closest adequate grant wins. A failure to read a grant must not
// silently select an override. The same choice is required on every retry.
func (s *Service) selectAuthority(ctx context.Context, id Identity, u identity.User, dest mfa.Scope, grant string) (string, mfa.Anchors, error) {
	if !dest.Valid() || dest.TeamID != "" && id.PinRefusesTeam(dest.TeamID) ||
		dest.OrgID != "" && id.PinRefusesOrg(dest.OrgID) {
		return "", nil, ErrNotDerivable
	}
	if err := s.verifyLanding(ctx, dest); err != nil {
		return "", nil, err
	}
	if dest == mfa.AccountScope() && grant == "" {
		return "account", nil, nil
	}
	if grant == mfa.RequirePlatform || dest == mfa.PlatformScope() && (grant == "" || grant == mfa.ManageGateway) {
		return platformAuthority(id, u, grant)
	}
	if dest.Kind != mfa.ScopeTeam && dest.Kind != mfa.ScopeOrg {
		return "", nil, ErrNotDerivable
	}
	switch grant {
	case mfa.AcceptInvitation:
		if id.Credential != CredentialAccessToken {
			return "", nil, ErrNotDerivable
		}
		return "invitation", nil, nil
	case mfa.Manage, mfa.ManageOrg, mfa.View, mfa.Participate, mfa.Own, mfa.ManageGateway:
	case mfa.EditConfig, mfa.EditBots, mfa.PinnedMember:
		if dest.TeamID == "" {
			return "", nil, ErrNotDerivable
		}
	default:
		return "", nil, ErrNotDerivable
	}
	writers, err := s.writerEpoch()
	if err != nil {
		return "", nil, err
	}
	if dest.TeamID != "" && grant != mfa.ManageOrg {
		g, err := s.store.GetMembership(ctx, u.ID, dest.TeamID)
		if err != nil && !errors.Is(err, identity.ErrNotFound) {
			return "", nil, err
		}
		role := identity.RoleAdmin
		switch grant {
		case mfa.Own:
			role = identity.RoleOwner
		case mfa.View:
			role = identity.RoleViewer
		case mfa.Participate:
			role = identity.RoleMember
		}
		editor := grant == mfa.EditConfig && g.Role.IsConfigOnly() || grant == mfa.EditBots && g.Role == identity.RoleConfigEditor
		if err == nil && (grant == mfa.PinnedMember || g.Role.AtLeast(role) || editor) {
			return "team", writers.grant(g.Provenance).Resolve(string(g.Role), nil), nil
		}
		if grant == mfa.PinnedMember {
			return "", nil, ErrNotDerivable
		}
	}
	if dest.OrgID != "" {
		g, err := s.store.GetOrgMembership(ctx, u.ID, dest.OrgID)
		if err != nil && !errors.Is(err, identity.ErrNotFound) {
			return "", nil, err
		}
		role := identity.OrgRoleAdmin
		if grant == mfa.Own {
			role = identity.OrgRoleOwner
		}
		if dest.TeamID == "" && (grant == mfa.View || grant == mfa.Participate) {
			role = identity.OrgRoleMember
		}
		if err == nil && (g.Role.AtLeast(role) || grant == mfa.ManageGateway && g.GatewayAdmin) {
			return "org", writers.grant(g.Provenance).Resolve(string(g.Role), nil), nil
		}
	}
	return platformAuthority(id, u, grant)
}

// gatewayAuthority is the platform's authority over the LLM gateway, and over
// nothing else.
const gatewayAuthority = "gateway"

// platformAuthority is what an account has over the whole platform for grant. A
// token bound to a team has none of the gateway's.
func platformAuthority(id Identity, u identity.User, grant string) (string, mfa.Anchors, error) {
	switch {
	case id.IsSuperAdmin && u.IsSuperAdmin:
		return "platform", nil, nil
	case grant == mfa.ManageGateway && u.GatewayAdmin && id.TeamPin == "":
		return gatewayAuthority, nil, nil
	}
	return "", nil, ErrNotDerivable
}

// Scoped edits without a protected change still hold the exact grant
// through commit. The bot paths compare both credential projections.
// A platform override always upgrades Check to StepUp.
func scopedCheck(a mfa.Action) bool {
	if a.Use != mfa.Check || a.Category != "" || a.Act != "" || a.Always {
		return false
	}
	if a.Operation == "marketplace.submit" {
		return a.Scope == mfa.AccountScope() && a.Grant == "" || a.Scope.Kind == mfa.ScopeTeam && a.Grant == mfa.PinnedMember
	}
	if a.Operation == "price-feeds.put" || a.Operation == "price-feeds.sync" || a.Operation == "run-policy.put" {
		return a.Scope.Kind == mfa.ScopeTeam && a.Grant == mfa.Manage || a.Scope.Kind == mfa.ScopeOrg && a.Grant == mfa.ManageOrg
	}
	if a.Scope.Kind != mfa.ScopeTeam {
		return false
	}
	if a.Grant == mfa.Manage {
		return a.Operation == "marketplace.moderate"
	}
	if a.Grant == mfa.EditConfig {
		return a.Operation == "config-editor.patch" || a.Operation == "config-editor.approve"
	}
	if a.Grant != mfa.EditBots {
		return false
	}
	switch a.Operation {
	case "bot-source-put", "bot-source-file-put", "bot-source-file-delete", "bot-source-delete", "bot-source-import", "bot-source-fork", "bot-source-scaffold", "bot-source-authoring":
		return true
	}
	return false
}

func resolveActionTarget(a mfa.Action) bool {
	if a.Operation == "" || a.Target == "" || !a.Scope.Valid() || a.Operation == mfa.MeetBinding {
		return false
	}
	switch a.Category {
	case "":
		return scopedCheck(a)
	case mfa.Platform:
		return a.Scope == mfa.PlatformScope() || a.Grant == mfa.RequirePlatform
	case mfa.AccountSecurity:
		return a.Scope == mfa.AccountScope()
	case mfa.OrgSettings:
		return a.Scope.Kind == mfa.ScopeOrg
	case mfa.SignInConfig, mfa.Members:
		return a.Scope.Kind == mfa.ScopeOrg || a.Scope.Kind == mfa.ScopeTeam
	case mfa.Credentials:
		return a.Scope != mfa.PlatformScope()
	}
	return false
}

// bindAction resolves the parent and the grant on the primary. Version zero
// on an existing user is valid. An absent binding lacks the authority and
// destination, and cannot pass this comparison.
func (s *Service) bindAction(ctx context.Context, id Identity, u identity.User, a mfa.Action) (mfa.Action, mfa.Anchors, error) {
	dest := a.Scope
	bound := a.Authority != ""
	if bound {
		dest = a.Destination
	}
	if !dest.Valid() {
		return a, nil, ErrNotDerivable
	}
	if !bound && dest.Kind == mfa.ScopeTeam && dest.OrgID == "" {
		team, err := s.store.GetTeam(ctx, dest.TeamID)
		if err != nil {
			return a, nil, err
		}
		dest.OrgID = team.OrgID
	}
	authority, anchors, err := s.selectAuthority(ctx, id, u, dest, a.Grant)
	if err != nil {
		return a, nil, err
	}
	versions := u.Grants(dest.OrgID, dest.TeamID)
	if before, ok := ctx.Value(admissionKey{}).(admission); ok && before.id == u.ID &&
		(before.grantsFor(dest.OrgID, dest.TeamID) != versions || before.status != u.Status || before.authority != u.AuthorityVersion) {
		return a, nil, ErrNotDerivable
	}
	if a.Category == mfa.SignInConfig && slices.ContainsFunc(a.ExcludeAnchors, anchors.Contains) {
		return a, nil, ErrAdminThroughProvider
	}
	if authority == "platform" || a.Untainted {
		own, err := s.providerGrants(ctx, u, a.ExcludeAnchors)
		if err != nil {
			return a, nil, err
		}
		if own.changes && !a.Untainted {
			return a, nil, ErrAdminThroughProvider
		}
		anchors = mfa.Union(anchors, own.anchors)
	}
	if a.Untainted && len(anchors) > 0 {
		return a, nil, superAdminRefusal{a.Category, ErrWideningTaintedGrant}
	}
	resolved := a.Clone()
	resolved.Scope = dest
	resolved.Destination = dest
	resolved.Authority = authority
	resolved.TeamVersion = versions.Team
	resolved.OrgVersion = versions.Org
	resolved.AuthorityVersion = u.AuthorityVersion
	if authority == "platform" || authority == gatewayAuthority {
		resolved.Scope = mfa.PlatformScope()
		resolved.Category = mfa.Platform
		if scopedCheck(a) {
			resolved.Use = mfa.StepUp
		}
	}
	if resolved.Use == "" {
		resolved.Use = mfa.StepUp
	}
	if !resolveActionTarget(resolved) || bound && !a.Equal(resolved) {
		return a, nil, ErrNotDerivable
	}
	return resolved, anchors, nil
}

// providerGrant is what an actor's own grant in an org makes of its act on
// the org's provider, whichever authority selects the act: the platform's
// shows no grant.
type providerGrant struct {
	// anchors taint the act: it widens nothing and ends no protection
	// (ADR-191 §2 Rule 3, §3).
	anchors mfa.Anchors
	// changes: the grant administers the org and carries the provider's own
	// anchor, so it never changes that provider (ADR-191 §3).
	changes bool
}

// providerGrants reads u's grants in the orgs of the providers excluded names.
func (s *Service) providerGrants(ctx context.Context, u identity.User, excluded mfa.Anchors) (providerGrant, error) {
	var out providerGrant
	if len(excluded) == 0 {
		return out, nil
	}
	writers, err := s.writerEpoch()
	if err != nil {
		return out, err
	}
	for _, anchor := range excluded {
		org, _, deployment, ok := mfa.ProviderKey(anchor).Parse()
		if !ok || deployment {
			return out, ErrNotDerivable
		}
		g, err := s.store.GetOrgMembership(ctx, u.ID, org)
		if errors.Is(err, identity.ErrNotFound) {
			continue
		}
		if err != nil {
			return out, err
		}
		own := writers.grant(g.Provenance).Resolve(string(g.Role), nil)
		out.anchors = mfa.Union(out.anchors, own)
		out.changes = out.changes || g.Role.AtLeast(identity.OrgRoleAdmin) && own.Contains(anchor)
	}
	return out, nil
}

// actionRequest rechecks standing and resolves the effective category
// inside the caller's primary read or write transaction.
func (s *Service) actionRequest(ctx context.Context, id Identity, a mfa.Action) (identity.User, mfa.Request, mfa.Action, mfa.Anchors, error) {
	var empty mfa.Request
	if s.records == nil || id.IsSynthetic() || id.IsMachine() || (id.Credential != CredentialAccessToken && id.Credential != CredentialPAT) {
		return identity.User{}, empty, a, nil, ErrNotDerivable
	}
	u, r, err := s.presentationRequest(ctx, id, a.Scope, mfa.Check)
	if err != nil {
		return u, empty, a, nil, err
	}
	if a.Operation == mfa.MeetBinding {
		// The gateway's platform routes land there as a super-admin's do.
		_, _, platform := platformAuthority(id, u, mfa.ManageGateway)
		if a.Authority != "use" || a.Use != mfa.StepUp || a.Category != "" || a.Act != "" || a.Destination != a.Scope || a.Target != u.ID || a.AuthorityVersion != u.AuthorityVersion || a.Scope == mfa.PlatformScope() && platform != nil {
			return u, empty, a, nil, ErrNotDerivable
		}
		versions := u.Grants(a.Scope.OrgID, a.Scope.TeamID)
		if a.TeamVersion != versions.Team || a.OrgVersion != versions.Org {
			return u, empty, a, nil, ErrNotDerivable
		}
		r.Action = a.Clone()
		r.Use = mfa.StepUp
		_, err = s.resolvePolicy(ctx, u, &r)
		return u, r, a, nil, err
	}
	a, anchors, err := s.bindAction(ctx, id, u, a)
	if err != nil {
		return u, empty, a, nil, err
	}
	r.Scope, r.Use, r.Category, r.Act = a.Scope, a.Use, a.Category, a.Act
	r.ExcludeProviders, r.ExcludeAnchors = a.ExcludeProviders, a.ExcludeAnchors
	r.Untainted, r.TakesOthers = a.Untainted, a.TakesOthers
	if a.Use != mfa.StepUp && a.Use != mfa.Enroll && !scopedCheck(a) {
		return u, empty, a, nil, ErrNotDerivable
	}
	if a.Act == mfa.AdminReset {
		target, err := s.store.GetUser(ctx, a.Target)
		if err != nil {
			return u, empty, a, nil, err
		}
		r.TargetAdmin = s.effectiveTarget(target).HasPlatformRole()
		factors, err := s.factorView().Credentials(ctx, a.Target)
		if err != nil {
			return u, empty, a, nil, err
		}
		r.TargetEnrolled = len(factors) > 0
	}
	if _, err = s.resolvePolicy(ctx, u, &r); err != nil {
		return u, empty, a, nil, err
	}
	r.Action = a.Clone()
	if !r.StepUpArmed && a.Act == "" && a.Use != mfa.Enroll && !a.Always {
		r.Use, r.Category = mfa.Check, ""
		r.Action.Use, r.Action.Category = r.Use, r.Category
	}
	if r.PAT && a.Always {
		return u, empty, a, nil, ErrPATPolicy
	}
	return u, r, a, anchors, nil
}

// stepRequest evaluates action a for session id, and answers with the
// account it was evaluated on.
func (s *Service) stepRequest(ctx context.Context, id Identity, a mfa.Action) (identity.User, mfa.Request, error) {
	if id.Credential != CredentialAccessToken || a.Authority == "" {
		return identity.User{}, mfa.Request{}, ErrNotDerivable
	}
	u, r, _, _, err := s.actionRequest(ctx, id, a)
	if err != nil {
		return identity.User{}, mfa.Request{}, err
	}
	if !r.Action.Equal(a) {
		return identity.User{}, mfa.Request{}, ErrNotDerivable
	}
	return u, r, nil
}

func evaluateAction(r mfa.Request) (mfa.Verdict, error) {
	d := mfa.Evaluate(r)
	if d.Outcome == mfa.StepUpRequired && !r.PAT {
		if r.Use == mfa.Check {
			// A Use challenge has no category. Carry the grant versions into a
			// binding challenge, never issue a Check action as a StepUp action.
			a := r.Action
			return mfa.Verdict{}, proofNeeded{mfa.Action{Operation: mfa.MeetBinding, Target: r.AccountID, Scope: r.Scope, Destination: r.Scope, Authority: "use", Use: mfa.StepUp, AuthorityVersion: a.AuthorityVersion, TeamVersion: a.TeamVersion, OrgVersion: a.OrgVersion}}
		}
		return mfa.Verdict{}, proofNeeded{r.Action.Clone()}
	}
	if r.PAT && d.Outcome != mfa.Full {
		return mfa.Verdict{}, ErrPATPolicy
	}
	v := d.Verdict
	if !v.ValidFor(r.AccountID, r.Root, r.Use, r.Scope) || !v.ValidGeneration(r.Generation) || !v.ValidAction(r.Action) {
		return mfa.Verdict{}, ErrNotDerivable
	}
	if v.Restricted() && r.Use != mfa.Enroll {
		return mfa.Verdict{}, restrictedAt{r.Scope}
	}
	if r.Category != "" && !v.Authority().Met {
		return mfa.Verdict{}, ErrNotDerivable
	}
	return v, nil
}

// PlanAction captures only a fully authorized start. A stored version never
// replaces the primary reads required at the write.
func (s *Service) PlanAction(ctx context.Context, id Identity, a mfa.Action) (Starter, error) {
	if !s.RecordsEnabled() || !resolveActionTarget(a) || a.Authority != "" {
		return Starter{}, ErrNotDerivable
	}
	var out Starter
	err := s.policyRead(ctx, func(tx context.Context) error {
		u, r, bound, _, err := s.actionRequest(tx, id, a)
		if err != nil {
			return err
		}
		if _, err = evaluateAction(r); err != nil {
			return err
		}
		out = Starter{Version: 1, UserID: u.ID, Credential: id.Credential, Root: r.Root, Generation: r.Generation, ExpiresAt: id.ExpiresAt, Platform: id.IsSuperAdmin && u.IsSuperAdmin, TeamPin: id.TeamPin, OrgPin: id.OrgPin, Action: bound}
		if !r.PAT {
			out.StandingStamp = u.StandingStamp
		}
		return nil
	})
	if err != nil {
		return Starter{}, err
	}
	return out, nil
}

func (s *Service) readStarter(ctx context.Context, b Starter) (identity.User, mfa.Verdict, mfa.Anchors, error) {
	id := b.actor()
	if !b.Matches(id) || !resolveActionTarget(b.Action) || b.Action.Authority == "" || !b.Action.Destination.Valid() {
		return identity.User{}, mfa.Verdict{}, nil, ErrNotDerivable
	}
	u, r, _, anchors, err := s.actionRequest(ctx, id, b.Action)
	if err != nil {
		return u, mfa.Verdict{}, nil, err
	}
	if id.Credential == CredentialAccessToken && b.StandingStamp != u.StandingStamp {
		return u, mfa.Verdict{}, nil, ErrSessionRevoked
	}
	v, err := evaluateAction(r)
	return u, v, anchors, err
}

func (s *Service) checkStarter(ctx context.Context, b Starter) (identity.User, mfa.Verdict, error) {
	u, v, _, err := s.readStarter(ctx, b)
	return u, v, err
}

func (s *Service) CheckStarter(ctx context.Context, b Starter) (mfa.Verdict, error) {
	var v mfa.Verdict
	err := s.policyRead(ctx, func(tx context.Context) error {
		var err error
		_, v, err = s.checkStarter(tx, b)
		return err
	})
	if err != nil {
		return mfa.Verdict{}, err
	}
	return v, nil
}

// RemovalScope keeps only server-resolved identifiers needed to re-authorize
// a receipt after the resource is gone. Each is already part of the keyed
// binding. Never persist request bodies or credential contents here.
type RemovalScope struct {
	Destination mfa.Scope `bson:"destination"`
	OwnerID     string    `bson:"owner_id,omitempty"`
	PoolID      string    `bson:"pool_id,omitempty"`
	PledgeID    string    `bson:"pledge_id,omitempty"`
}

func (b Starter) binding(inputs []string, dispatch *dispatchRecord) actBinding {
	a := b.Action
	fields := []string{string(a.Destination.Kind), a.Destination.OrgID, a.Destination.TeamID, a.Target, string(a.Category), a.Grant, a.Authority}
	binding := actBinding{actor: b.UserID, target: b.UserID, kind: a.Operation, inputs: append(fields, inputs...), dispatch: dispatch}
	scope := RemovalScope{Destination: a.Destination}
	switch a.Operation {
	case "key-delete", "generic-delete", "key-pin-sweep", "generic-pin-sweep":
		if len(inputs) > 0 {
			scope.OwnerID = inputs[0]
			binding.removal = &scope
		}
	case "withdraw-pledge":
		if len(inputs) > 0 {
			scope.PoolID, scope.PledgeID = inputs[0], a.Target
			binding.removal = &scope
		}
	case "platform-pool-delete", "platform-entry-delete", "forge-approve", "forge-reject", "forge-approval-refused":
		binding.removal = &scope
	}
	return binding
}

var errNoRemovalScope = errors.New("auth: no original removal scope")

// ReplayRemoval consults the original destination before a caller selects
// a replacement row. The route reconstructs the action from the current
// request and the stored scope. Neither the scope nor absence grants access.
func (s *Service) ReplayRemoval(ctx context.Context, actor Identity, operations []string, plan func(context.Context, string, RemovalScope) (Starter, []string, error)) (bool, error) {
	if !s.RecordsEnabled() || plan == nil {
		return false, ErrNotDerivable
	}
	if ActID(ctx) == "" {
		return false, nil
	}
	acts := s.records.acts
	ctx, cancel := acts.bounded(ctx)
	defer cancel()
	if _, err := s.CheckStanding(ctx, actor); err != nil {
		return false, err
	}
	done, err := acts.priorBound(ctx, func(record actRecord) (actBinding, error) {
		if record.Actor != actor.UserID || record.UserID != actor.UserID || !slices.Contains(operations, record.Kind) {
			return actBinding{}, ErrIdempotencyKeyMismatch
		}
		if record.Removal == nil {
			return actBinding{}, errNoRemovalScope
		}
		b, inputs, err := plan(ctx, record.Kind, *record.Removal)
		if err != nil {
			return actBinding{}, err
		}
		binding := b.binding(inputs, nil)
		if !b.Matches(actor) || binding.removal == nil || *binding.removal != *record.Removal {
			return actBinding{}, ErrIdempotencyKeyMismatch
		}
		binding.recheck = func(ctx context.Context) error {
			_, err := s.CheckStarter(ctx, b)
			return err
		}
		return binding, nil
	})
	// Older records have no locator. The normal write path still checks
	// their binding against the live resource before calling any writer.
	if errors.Is(err, errNoRemovalScope) {
		return false, nil
	}
	return done, err
}

func (s *Service) StarterReplay(ctx context.Context, b Starter, inputs []string) (bool, error) {
	if !s.RecordsEnabled() {
		return false, ErrNotDerivable
	}
	ctx, cancel := s.records.acts.bounded(ctx)
	defer cancel()
	if _, err := s.CheckStarter(ctx, b); err != nil {
		return false, err
	}
	if ActID(ctx) == "" {
		return false, nil
	}
	return s.records.acts.prior(ctx, b.binding(inputs, nil))
}

func (s *Service) WriteStarter(ctx context.Context, b Starter, inputs []string, fn func(Write) error) (bool, error) {
	return s.writeStarter(ctx, b, inputs, nil, fn)
}

func (s *Service) writeStarter(ctx context.Context, b Starter, inputs []string, dispatch *dispatchRecord, fn func(Write) error) (bool, error) {
	if !s.RecordsEnabled() {
		return false, ErrNotDerivable
	}
	b = b.Clone()
	binding := b.binding(inputs, dispatch)
	return s.records.acts.run(ctx, func(attempt context.Context) (actBinding, prepareAct, error) {
		if _, err := s.CheckStarter(attempt, b); err != nil {
			return binding, nil, err
		}
		return binding, func(context.Context) (func(context.Context) error, error) {
			return func(tx context.Context) error {
				u, v, anchors, err := s.readStarter(tx, b)
				if err != nil {
					return err
				}
				proof := mfa.Union(anchors, mfa.ProofAnchors(v.Authority().Proofs))
				w := Write{ctx: withGrantProofs(tx, proof), actor: u, verdict: v}
				if err = fn(w); err != nil {
					return err
				}
				if !b.ExpiresAt.IsZero() && !s.now().Before(b.ExpiresAt) {
					return ErrTokenExpired
				}
				return s.touch(tx, b.actor(), identity.CredentialWrite{})
			}, nil
		}, nil
	})
}

// authorizeAction uses the caller's primary snapshot in a transaction.
func (s *Service) authorizeAction(ctx context.Context, id Identity, a mfa.Action) (identity.User, mfa.Verdict, error) {
	u, _, v, err := s.authorizeRequest(ctx, id, a)
	return u, v, err
}

// authorizeRequest is authorizeAction with the request it evaluated.
func (s *Service) authorizeRequest(ctx context.Context, id Identity, a mfa.Action) (identity.User, mfa.Request, mfa.Verdict, error) {
	var u identity.User
	var r mfa.Request
	var v mfa.Verdict
	err := s.policyRead(ctx, func(tx context.Context) error {
		var err error
		u, r, _, _, err = s.actionRequest(tx, id, a)
		if err != nil {
			return err
		}
		v, err = evaluateAction(r)
		return err
	})
	if err != nil {
		return identity.User{}, mfa.Request{}, mfa.Verdict{}, err
	}
	return u, r, v, nil
}

func (s *Service) platformAction(ctx context.Context, id Identity, kind, target string) (identity.User, mfa.Verdict, error) {
	return s.authorizeAction(ctx, id, platformActionOf(kind, target))
}

func platformActionOf(kind, target string) mfa.Action {
	return mfa.Action{Operation: kind, Target: target, Scope: mfa.PlatformScope(), Category: mfa.Platform}
}

func accountAction(kind, target string) mfa.Action {
	return mfa.Action{Operation: kind, Target: target, Scope: mfa.AccountScope(), Category: mfa.AccountSecurity}
}

// Removing a link excludes both direct use of the provider and every
// other proof relying on the provider's anchor.
func excludeLink(a *mfa.Action, account mfa.Account, provider string) {
	a.Exclude(provider, "")
	for _, c := range account.Credentials {
		if c.Provider == provider {
			a.Exclude(provider, c.ProviderAnchor)
		}
	}
}

// CheckStarterTarget reads both the authority and the selected resource
// on a single primary snapshot. The callback must perform store reads only.
// The resource read is the slow step, so the authority is judged after it:
// access expiry and proof age are clock readings and must not pass the
// moment the resource was read. A refusal of either keeps its own answer.
func (s *Service) CheckStarterTarget(ctx context.Context, b Starter, read func(context.Context) error) error {
	if !s.RecordsEnabled() || read == nil {
		return ErrNotDerivable
	}
	return s.policyRead(ctx, func(tx context.Context) error {
		resource := read(tx)
		if _, _, err := s.checkStarter(tx, b); err != nil {
			return err
		}
		return resource
	})
}
