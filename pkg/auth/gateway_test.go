package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// recordingGateway notes what it was asked, and whether what it names had an
// access in iterion then.
type recordingGateway struct {
	t     *testing.T
	store identity.Store
	calls []string
	by    []string
	// refuses is what Ending answers, slow makes it wait for its context.
	refuses error
	slow    bool
	// ends are those that Ending began and Settle did not finish.
	ends map[string]bool
}

func (g *recordingGateway) state(ctx context.Context, h ledger.HolderID) string {
	kind, name, _ := strings.Cut(string(h), ":")
	open := false
	switch kind {
	case "member":
		team, user, _ := strings.Cut(name, "/")
		_, err := g.store.GetMembership(ctx, user, team)
		u, uerr := g.store.GetUser(ctx, user)
		open = err == nil && uerr == nil && !u.Status.SignInRefused()
	case "team":
		v, err := g.store.GetTeam(ctx, name)
		open = err == nil && v.EffectiveStatus() == identity.TeamStatusActive
	case "org":
		v, err := g.store.GetOrg(ctx, name)
		open = err == nil && v.EffectiveStatus() == identity.TeamStatusActive
	}
	if open {
		return "open"
	}
	return "ended"
}

func (g *recordingGateway) hears(ctx context.Context, what string, holders []ledger.HolderID) {
	for _, h := range holders {
		g.calls = append(g.calls, what+" "+string(h)+", "+g.state(ctx, h))
	}
}

func (g *recordingGateway) Ending(ctx context.Context, end string, holders []ledger.HolderID, by string) error {
	if end == "" || g.ends[end] {
		g.t.Errorf("the end %q is not one of its own", end)
	}
	if g.ends == nil {
		g.ends = map[string]bool{}
	}
	g.ends[end] = true
	if g.slow {
		<-ctx.Done()
		return ctx.Err()
	}
	g.hears(ctx, "ending", holders)
	g.by = append(g.by, by)
	return g.refuses
}

func (g *recordingGateway) Settle(ctx context.Context, end string, holders []ledger.HolderID) error {
	if end != "" && !g.ends[end] {
		g.t.Errorf("settled the end %q, which never began", end)
	}
	delete(g.ends, end)
	if credentialtx.InTransaction(ctx) {
		g.t.Error("settled inside the transaction")
	}
	g.hears(ctx, "settle", holders)
	return nil
}

func (g *recordingGateway) told() []string {
	calls := g.calls
	g.calls, g.by = nil, nil
	return calls
}

// guarded is a guard over a member u of team t in organization o, all open.
func guarded(t *testing.T, coord *credentialtx.Memory) (grantGuard, *recordingGateway) {
	t.Helper()
	ctx, store, now := t.Context(), identity.NewMemoryStoreWithCoordinator(coord), time.Now().UTC()
	_, err := store.CreateUser(ctx, identity.User{ID: "u", Email: "u@example.org", Status: identity.UserStatusActive, CreatedAt: now})
	checkRecord(t, err)
	_, err = store.CreateOrg(ctx, identity.Org{ID: "o", Name: "O", Slug: "o", Status: identity.TeamStatusActive, CreatedAt: now})
	checkRecord(t, err)
	_, err = store.CreateTeam(ctx, identity.Team{ID: "t", OrgID: "o", Name: "T", Slug: "t", Status: identity.TeamStatusActive, CreatedAt: now})
	checkRecord(t, err)
	checkRecord(t, store.UpsertMembership(ctx, identity.Membership{UserID: "u", TeamID: "t", Role: identity.RoleMember, JoinedAt: now}))
	g := &recordingGateway{t: t, store: store}
	return grantGuard{Store: store, gateway: &gatewayEnds{gateway: g}}, g
}

type gatewayWrite struct {
	method, what string
	who          string // empty: the gateway hears nothing of it
	write        func(context.Context, identity.Store) error
	// back is a write that gives the access back; waits is one that the gateway
	// can hold up.
	back, waits bool
}

func gatewayWrites() []gatewayWrite {
	disabled, active := identity.UserStatusDisabled, identity.UserStatusActive
	suspended, readOnly, open := identity.TeamStatusSuspended, identity.TeamStatusReadOnly, identity.TeamStatusActive
	name := "another"
	user := func(p identity.UserPatch) func(context.Context, identity.Store) error {
		return func(ctx context.Context, s identity.Store) error { _, err := s.PatchUser(ctx, "u", p); return err }
	}
	team := func(p identity.TeamPatch) func(context.Context, identity.Store) error {
		return func(ctx context.Context, s identity.Store) error { _, err := s.PatchTeam(ctx, "t", p); return err }
	}
	org := func(st identity.TeamStatus) func(context.Context, identity.Store) error {
		return func(ctx context.Context, s identity.Store) error {
			v, err := s.GetOrg(ctx, "o")
			if err != nil {
				return err
			}
			v.Status = st
			return s.UpdateOrg(ctx, v)
		}
	}
	return []gatewayWrite{
		{"DeleteMembership", "", "member:t/u", func(ctx context.Context, s identity.Store) error { return s.DeleteMembership(ctx, "u", "t") }, false, true},
		{"PatchUser", "disabled", "member:t/u", user(identity.UserPatch{Status: &disabled}), false, true},
		{"PatchUser", "active", "member:t/u", user(identity.UserPatch{Status: &active}), true, false},
		{"PatchUser", "renamed", "", user(identity.UserPatch{Name: &name}), true, false},
		{"MarkUserErased", "", "member:t/u", func(ctx context.Context, s identity.Store) error { _, err := s.MarkUserErased(ctx, "u"); return err }, false, false},
		{"PatchTeam", "suspended", "team:t", team(identity.TeamPatch{Status: &suspended}), false, true},
		{"PatchTeam", "read-only", "team:t", team(identity.TeamPatch{Status: &readOnly}), false, true},
		{"PatchTeam", "active", "team:t", team(identity.TeamPatch{Status: &open}), true, false},
		{"PatchTeam", "renamed", "", team(identity.TeamPatch{Name: &name}), true, false},
		{"DeleteTeam", "", "team:t", func(ctx context.Context, s identity.Store) error { return s.DeleteTeam(ctx, "t") }, false, true},
		{"UpdateOrg", "pending deletion", "org:o", org(identity.TeamStatusPendingDeletion), false, true},
		{"UpdateOrg", "active", "org:o", org(open), true, false},
		{"UpdateOrg", "no status", "org:o", org(""), true, false},
		{"DeleteOrg", "", "org:o", func(ctx context.Context, s identity.Store) error { return s.DeleteOrg(ctx, "o") }, false, true},
	}
}

// Every write of iterion that ends an access closes it at the gateway first and
// settles once it is made; one that gives it back settles only.
func TestTheGatewayHearsOfEveryEndOfAnAccess(t *testing.T) {
	for _, w := range gatewayWrites() {
		var want []string
		switch {
		case w.who == "":
		case w.back:
			want = []string{"settle " + w.who + ", open"}
		default:
			want = []string{"ending " + w.who + ", open", "settle " + w.who + ", ended"}
		}
		run := func(name string, do func(*credentialtx.Memory, func(context.Context) error) error, want []string, fails error) {
			t.Run(strings.TrimSpace(w.method+" "+w.what)+"/"+name, func(t *testing.T) {
				coord := credentialtx.NewMemory()
				guard, g := guarded(t, coord)
				err := do(coord, func(ctx context.Context) error { return w.write(WithIdentity(ctx, Identity{UserID: "admin"}), guard) })
				if !errors.Is(err, fails) {
					t.Fatalf("answered %v, want %v", err, fails)
				}
				if slices.ContainsFunc(g.by, func(by string) bool { return by != "admin" }) {
					t.Errorf("made by %v", g.by)
				}
				if got := g.told(); !slices.Equal(got, want) {
					t.Fatalf("the gateway heard %q\nwant %q", got, want)
				}
			})
		}
		run("alone", func(_ *credentialtx.Memory, write func(context.Context) error) error { return write(t.Context()) }, want, nil)
		run("in a transaction", func(c *credentialtx.Memory, write func(context.Context) error) error {
			return c.Run(t.Context(), write)
		}, want, nil)
		// What was closed opens again.
		aborted := slices.Clone(want)
		for i := range aborted {
			aborted[i] = strings.Replace(aborted[i], ", ended", ", open", 1)
		}
		run("in one that fails", func(c *credentialtx.Memory, write func(context.Context) error) error {
			return c.Run(t.Context(), func(tx context.Context) error { return errors.Join(write(tx), credentialtx.ErrConflict) })
		}, aborted, credentialtx.ErrConflict)
	}
}

// A gateway that cannot close an access keeps the end from being written, but
// for an erasure.
func TestAnEndWaitsForTheGateway(t *testing.T) {
	down := errors.New("the gateway's database is down")
	for _, w := range gatewayWrites() {
		if w.who == "" || w.back {
			continue
		}
		t.Run(strings.TrimSpace(w.method+" "+w.what), func(t *testing.T) {
			guard, g := guarded(t, credentialtx.NewMemory())
			g.refuses = down
			err := w.write(t.Context(), guard)
			got := g.told()
			if w.waits {
				if !errors.Is(err, ErrGatewayAccess) || !errors.Is(err, down) {
					t.Fatalf("answered %v", err)
				}
				if strings.Contains(err.Error(), down.Error()) {
					t.Errorf("the caller reads %q", err)
				}
				// It may have closed a part of it.
				if want := []string{"ending " + w.who + ", open", "settle " + w.who + ", open"}; !slices.Equal(got, want) {
					t.Fatalf("the gateway heard %q\nwant %q", got, want)
				}
				return
			}
			if err != nil || !slices.Equal(got, []string{"ending " + w.who + ", open"}) {
				t.Fatalf("an erasure waited for the gateway: %v, %q", err, got)
			}
			if u, err := guard.GetUser(t.Context(), "u"); err != nil || !u.Status.SignInRefused() {
				t.Fatalf("the account is not erased: %v, %v", u.Status, err)
			}
		})
	}
}

func TestAnEndDoesNotWaitForeverForTheGateway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		guard, g := guarded(t, credentialtx.NewMemory())
		g.slow = true
		start := time.Now()
		if err := guard.DeleteMembership(t.Context(), "u", "t"); !errors.Is(err, ErrGatewayAccess) {
			t.Fatalf("answered %v", err)
		}
		if waited := time.Since(start); waited != endingTimeout {
			t.Fatalf("waited %s", waited)
		}
	})
}

// A new write of the store is a new way to end an access, or it is not: say so.
func TestEveryWriteOfTheStoreIsJudgedForTheGateway(t *testing.T) {
	heard := map[string]bool{}
	for _, w := range gatewayWrites() {
		heard[w.method] = true
	}
	const nothing = "ends no access to the gateway"
	silent := map[string]string{
		"UpdateUser":                      "has no production caller, by TestUpdateUserHasNoProductionCallers",
		"UpdateTeam":                      "has no production caller, by TestUpdateTeamHasNoProductionCallers",
		"DeleteOrgMembership":             "a key is a team's, and the team memberships go each by DeleteMembership",
		"EraseUser":                       "the mark before it closed the account, and its memberships are gone",
		"UpsertMembership":                "a role changes no access, and an access is opened by an administrator",
		"UpsertOrgMembership":             nothing,
		"SetOrgGatewayAdmin":              "the role administers the gateway, and gives no access to call through it",
		"PatchOrg":                        "carries no status",
		"WriteCredential":                 "carries no status",
		"CreateUser":                      nothing,
		"CreateOrg":                       nothing,
		"CreateTeam":                      nothing,
		"RecordFailedLogin":               "a locked account keeps its keys, as it keeps its sessions",
		"CreateInvitation":                nothing,
		"UpdateInvitation":                nothing,
		"DeleteInvitation":                nothing,
		"DeleteInvitationsByEmail":        nothing,
		"DeleteInvitationsByInviter":      nothing,
		"DeletePendingSessionInvitations": nothing,
		"UpsertOIDCLink":                  nothing,
		"DeleteOIDCLink":                  nothing,
		"DeleteSessionOIDCLinks":          nothing,
		"RestoreOIDCLink":                 nothing,
		"AnnotateMembership":              nothing,
		"AnnotateOrgMembership":           nothing,
		"AnnotateInvitation":              nothing,
		"AnnotateOIDCLink":                nothing,
	}
	store := reflect.TypeFor[identity.Store]()
	for i := range store.NumMethod() {
		name := store.Method(i).Name
		reads := slices.ContainsFunc([]string{"Get", "List", "Identify", "PendingByInviter", "MembershipsGrantedBy", "GrantHasRole", "AccessGone", "DurableErasure", "AccountDisabled", "UserCount"},
			func(prefix string) bool { return strings.HasPrefix(name, prefix) })
		switch {
		case reads && !heard[name]:
		case heard[name] == (silent[name] != ""):
			t.Errorf("identity.Store.%s: put it in gatewayWrites, or say here why the gateway hears nothing of it", name)
		}
		delete(silent, name)
	}
	if len(silent) > 0 {
		t.Errorf("not in identity.Store any more: %v", silent)
	}
}

// An erasure closes the account in every team, its own organization's and a shared
// one's, then the organization that is its own, once each and without waiting:
// with the account's records and without.
func TestAnErasureClosesTheAccountAndItsOwnOrganization(t *testing.T) {
	for name, pod := range map[string]func(*testing.T) (*Service, context.Context, string){
		"without records": func(t *testing.T) (*Service, context.Context, string) {
			svc := newTestServiceOn(t, identity.NewMemoryStore(), NewMemorySessionStore())
			ivy, err := svc.Register(t.Context(), "ivy@example.org", "correcthorse", "Ivy", "", "ua", "ip")
			checkRecord(t, err)
			return svc, t.Context(), ivy.User.ID
		},
		"with records": func(t *testing.T) (*Service, context.Context, string) {
			svc, _, admin, u := memoryActPods(t)
			return svc, WithIdentity(t.Context(), admin), u.ID
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, ctx, user := pod(t)
			store, now := svc.Store().(grantGuard).Store, time.Now().UTC()
			own, err := store.ListOrgMembershipsByUser(ctx, user)
			checkRecord(t, err)
			_, err = store.CreateOrg(ctx, identity.Org{ID: "shared", Name: "S", Slug: "shared", Status: identity.TeamStatusActive, CreatedAt: now})
			checkRecord(t, err)
			_, err = store.CreateTeam(ctx, identity.Team{ID: "team", OrgID: "shared", Name: "T", Slug: "team", Status: identity.TeamStatusActive, CreatedAt: now})
			checkRecord(t, err)
			checkRecord(t, store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: user, OrgID: "shared", Role: identity.OrgRoleMember, JoinedAt: now}))
			checkRecord(t, store.UpsertMembership(ctx, identity.Membership{UserID: user, TeamID: "team", Role: identity.RoleMember, JoinedAt: now}))
			teams, err := store.ListMembershipsByUser(ctx, user)
			checkRecord(t, err)
			if len(own) != 1 || len(teams) != 2 {
				t.Fatalf("%d organizations, %d teams", len(own), len(teams))
			}
			g := &recordingGateway{t: t, store: store}
			svc.SetGateway(g)
			if _, err := svc.EraseUser(ctx, user, EraseOptions{PersonalOrgGrace: time.Hour}); err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, m := range teams {
				h := string(ledger.Member(m.TeamID, user))
				want = append(want, "ending "+h+", open", "settle "+h+", ended")
			}
			org := string(ledger.Org(own[0].OrgID))
			want = append(want, "ending "+org+", open", "settle "+org+", ended")
			got := g.told()
			if len(got) != 6 || got[4] != want[4] || got[5] != want[5] {
				t.Errorf("the organization was not the last to end: %q", got)
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("the gateway heard %q\nwant %q", got, want)
			}
		})
	}
}

// roomy adds teams to the organization o of guarded, u a member of each, and a
// team of another organization.
func roomy(t *testing.T) (*Service, *recordingGateway, []string) {
	t.Helper()
	ctx, now := t.Context(), time.Now().UTC()
	guard, g := guarded(t, credentialtx.NewMemory())
	teams := []string{"t", "t2", "t3"}
	for _, team := range []identity.Team{{ID: "t2", OrgID: "o"}, {ID: "t3", OrgID: "o"}, {ID: "far", OrgID: "o2"}} {
		team.Name, team.Slug, team.CreatedAt = team.ID, team.ID, now
		_, err := g.store.CreateTeam(ctx, team)
		checkRecord(t, err)
		checkRecord(t, g.store.UpsertMembership(ctx, identity.Membership{UserID: "u", TeamID: team.ID, Role: identity.RoleMember, JoinedAt: now}))
	}
	svc := newTestServiceOn(t, guard.Store, NewMemorySessionStore())
	svc.SetGateway(g)
	return svc, g, teams
}

// Whoever leaves an organization loses every access there before the first
// membership goes, and none if one cannot be closed.
func TestLeavingAnOrganizationClosesEveryTeamFirst(t *testing.T) {
	svc, g, teams := roomy(t)
	ctx := t.Context()
	remove := func(ctx context.Context) error {
		for _, team := range teams {
			if err := svc.Store().DeleteMembership(ctx, "u", team); err != nil {
				return err
			}
		}
		return nil
	}
	g.refuses = errors.New("down")
	if err := svc.EndOrgMember(ctx, "o", "u", remove); !errors.Is(err, ErrGatewayAccess) {
		t.Fatalf("answered %v", err)
	}
	if held, err := g.store.ListMembershipsByUser(ctx, "u"); err != nil || len(held) != 4 {
		t.Fatalf("%d memberships left of 4, %v", len(held), err)
	}
	g.told()
	g.refuses = nil
	checkRecord(t, svc.EndOrgMember(ctx, "o", "u", remove))
	want := []string{
		"ending member:t/u, open", "ending member:t2/u, open", "ending member:t3/u, open",
		"settle member:t/u, ended", "settle member:t2/u, ended", "settle member:t3/u, ended",
	}
	got := g.told()
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("the gateway heard %q\nwant %q", got, want)
	}
}

// A team that the member joins during the removal is one more end: no list of
// theirs names it, before or after.
func TestAGrantMadeDuringARemovalIsClosedToo(t *testing.T) {
	svc, g, _ := roomy(t)
	late := identity.Membership{UserID: "u", TeamID: "t3", Role: identity.RoleMember, JoinedAt: time.Now().UTC()}
	checkRecord(t, g.store.DeleteMembership(t.Context(), "u", "t3"))
	checkRecord(t, svc.EndOrgMember(t.Context(), "o", "u", func(ctx context.Context) error {
		checkRecord(t, g.store.UpsertMembership(ctx, late))
		for _, team := range []string{"t", "t2", "t3"} {
			checkRecord(t, svc.Store().DeleteMembership(ctx, "u", team))
		}
		return nil
	}))
	got := g.told()
	for _, want := range []string{"ending member:t3/u, open", "settle member:t3/u, ended"} {
		if !slices.Contains(got, want) {
			t.Errorf("the gateway heard %q, not %q", got, want)
		}
	}
	if len(got) != 6 || len(g.ends) != 0 {
		t.Errorf("the gateway heard %q, and waits for %v", got, g.ends)
	}
}

// The end of a team is one, however many members it has.
func TestADeletedTeamIsOneEnd(t *testing.T) {
	svc, g, _ := roomy(t)
	checkRecord(t, svc.EndTeam(t.Context(), "t", func(ctx context.Context) error {
		if err := svc.Store().DeleteMembership(ctx, "u", "t"); err != nil {
			return err
		}
		return svc.Store().DeleteTeam(ctx, "t")
	}))
	if got, want := g.told(), []string{"ending team:t, open", "settle team:t, ended"}; !slices.Equal(got, want) {
		t.Fatalf("the gateway heard %q\nwant %q", got, want)
	}
}

// An account that joins a team while it is disabled is settled there too.
func TestAnAccountIsSettledInTheTeamItJoinedMeanwhile(t *testing.T) {
	svc, g, _ := roomy(t)
	guard := svc.Store().(grantGuard)
	joins := &joining{Store: guard.Store}
	guard.Store = joins
	disabled := identity.UserStatusDisabled
	_, err := guard.PatchUser(t.Context(), "u", identity.UserPatch{Status: &disabled})
	checkRecord(t, err)
	if got := g.told(); !slices.Contains(got, "settle member:late/u, ended") || slices.Contains(got, "ending member:late/u, open") {
		t.Fatalf("the gateway heard %q", got)
	}
	// Iterion's own failure is not the gateway's.
	joins.err = errors.New("no primary")
	if _, err := guard.PatchUser(t.Context(), "u", identity.UserPatch{Status: &disabled}); !errors.Is(err, joins.err) || errors.Is(err, ErrGatewayAccess) {
		t.Fatalf("answered %v", err)
	}
}

// joining adds the account to one more team just before it is written.
type joining struct {
	identity.Store
	err error
}

func (j *joining) ListMembershipsByUser(ctx context.Context, user string) ([]identity.Membership, error) {
	if j.err != nil {
		return nil, j.err
	}
	return j.Store.ListMembershipsByUser(ctx, user)
}

func (j *joining) PatchUser(ctx context.Context, id string, p identity.UserPatch) (identity.User, error) {
	if err := j.UpsertMembership(ctx, identity.Membership{UserID: id, TeamID: "late", Role: identity.RoleMember, JoinedAt: time.Now().UTC()}); err != nil {
		return identity.User{}, err
	}
	return j.Store.PatchUser(ctx, id, p)
}

// The rows of an organization that was purged at the gateway tell it nothing:
// closing a holder would make it again.
func TestTheCascadeOfAnOrganizationTellsTheGatewayNothing(t *testing.T) {
	ctx := t.Context()
	store := identity.NewMemoryStore()
	svc := newTestServiceOn(t, store, NewMemorySessionStore())
	ivy, err := svc.Register(ctx, "ivy@example.org", "correcthorse", "Ivy", "", "ua", "ip")
	checkRecord(t, err)
	orgs, err := store.ListOrgMembershipsByUser(ctx, ivy.User.ID)
	checkRecord(t, err)
	g := &recordingGateway{t: t, store: store}
	svc.SetGateway(g)
	checkRecord(t, svc.DeleteOrgCascade(ctx, orgs[0].OrgID))
	if _, err := store.GetOrg(ctx, orgs[0].OrgID); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("the organization stands: %v", err)
	}
	if got := g.told(); len(got) != 0 {
		t.Fatalf("the gateway heard %q", got)
	}
}

// A grant that an erasure overtook is taken back without the gateway.
func TestAGrantIsTakenBackWithoutTheGateway(t *testing.T) {
	guard, g := guarded(t, credentialtx.NewMemory())
	g.refuses = errors.New("down")
	store := &markAfterGrantStore{MemoryStore: guard.Store.(*identity.MemoryStore), userID: "u"}
	guard.Store = store
	err := guard.UpsertMembership(t.Context(), identity.Membership{UserID: "u", TeamID: "t", Role: identity.RoleAdmin, JoinedAt: time.Now().UTC()})
	if !errors.Is(err, ErrGrantRefused) || errors.Is(err, ErrGatewayAccess) {
		t.Fatalf("answered %v", err)
	}
	if _, err := store.GetMembership(t.Context(), "u", "t"); !errors.Is(err, identity.ErrNotFound) {
		t.Fatalf("the grant stands: %v", err)
	}
}

// What a failed creation made is taken back without the gateway.
func TestAnUndoGoesOnWithoutTheGateway(t *testing.T) {
	store := &markAfterGrantStore{MemoryStore: identity.NewMemoryStore()}
	svc := newTestServiceOn(t, store, NewMemorySessionStore())
	ivy, err := svc.Register(t.Context(), "ivy@example.org", "correcthorse", "Ivy", "", "ua", "ip")
	checkRecord(t, err)
	before, err := store.ListOrgs(t.Context(), identity.Page{})
	checkRecord(t, err)
	store.userID = ivy.User.ID
	svc.SetGateway(&recordingGateway{t: t, store: store, refuses: errors.New("down")})
	if _, err := svc.CreateOrgFor(t.Context(), ivy.User.ID, "Second", "second"); !errors.Is(err, ErrGrantRefused) {
		t.Fatalf("answered %v, want ErrGrantRefused", err)
	}
	after, err := store.ListOrgs(t.Context(), identity.Page{})
	checkRecord(t, err)
	if len(after) != len(before) {
		t.Fatalf("%d organizations, want the %d there were", len(after), len(before))
	}
}

// What a super-admin does to the account of an administrator of the gateway asks
// for the fresh proof that a super-admin's own account asks for, whether or not
// the platform asks for one anywhere else.
func TestTheAccountOfAGatewayAdministratorIsAPrivilegedOne(t *testing.T) {
	for _, on := range []bool{true, false} {
		s, u := passwordFixture(t, false)
		ctx := t.Context()
		actor := signInForAct(t, s, u, initialPassword)
		now := s.now()
		s.now = func() time.Time { return now }
		address := "new@example.org"
		disabled, active := identity.UserStatusDisabled, identity.UserStatusActive
		change := func(p identity.UserPatch) func(identity.User) error {
			return func(target identity.User) error { _, _, err := s.ChangeAccount(ctx, actor, target, p); return err }
		}
		for name, act := range map[string]func(identity.User) error{
			"its address":    change(identity.UserPatch{Email: &address}),
			"its status":     change(identity.UserPatch{Status: &active}),
			"disabling it":   change(identity.UserPatch{Status: &disabled}),
			"its credential": func(target identity.User) error { _, err := s.ResetAccount(ctx, actor, target); return err },
			"its erasure": func(target identity.User) error {
				_, err := s.beginErasure(WithIdentity(ctx, actor), target, &EraseResult{})
				return err
			},
		} {
			now = time.Now()
			opened, err := s.Register(ctx, rand.Text()+"@example.org", replacementPassword, "target", "", "ua", "ip")
			checkRecord(t, err)
			target, err := s.store.PatchUser(ctx, opened.User.ID, identity.UserPatch{GatewayAdmin: &on})
			checkRecord(t, err)
			now = now.Add(72 * time.Hour)
			actor.ExpiresAt = now.Add(time.Hour)
			address = rand.Text() + "@example.org"
			if err := act(target); errors.Is(err, ErrStepUp) != on || !on && err != nil {
				t.Errorf("%s, an administrator of the gateway %v: %v", name, on, err)
			}
			if after, err := s.store.GetUser(ctx, target.ID); err != nil || on && (after.Email != target.Email || after.Status != target.Status || after.CredentialVersion != target.CredentialVersion) {
				t.Errorf("%s was refused, and touched the account: %+v, %v", name, after, err)
			}
		}
	}
}

// The role is given and taken with the fresh proof that a platform role takes,
// whether or not the platform asks for one anywhere else.
func TestTheGatewaysRoleIsGivenWithAFreshProof(t *testing.T) {
	s, u := passwordFixture(t, false)
	ctx := t.Context()
	actor := signInForAct(t, s, u, initialPassword)
	now := s.now()
	s.now = func() time.Time { return now }
	opened, err := s.Register(ctx, "target@example.org", replacementPassword, "target", "", "ua", "ip")
	checkRecord(t, err)
	_, err = s.store.CreateOrg(ctx, identity.Org{ID: "o", Slug: "o"})
	checkRecord(t, err)
	checkRecord(t, s.store.UpsertOrgMembership(ctx, identity.OrgMembership{UserID: opened.User.ID, OrgID: "o", Role: identity.OrgRoleMember, JoinedAt: now}))
	has := func(org string) bool {
		t.Helper()
		target, err := s.store.GetUser(ctx, opened.User.ID)
		checkRecord(t, err)
		if org == "" {
			return target.GatewayAdmin
		}
		m, err := s.store.GetOrgMembership(ctx, target.ID, org)
		checkRecord(t, err)
		return m.GatewayAdmin
	}
	gives := func(when string, want error) {
		t.Helper()
		for _, org := range []string{"", "o"} {
			for _, on := range []bool{true, false} {
				if _, err := s.SetGatewayAdmin(ctx, actor, opened.User, org, on); !errors.Is(err, want) || has(org) != (on == (want == nil)) {
					t.Errorf("%s, organization %q, %v: %v, and the account has the role: %v", when, org, on, err, has(org))
				}
				// What the next one is to take, or to give.
				checkRecord(t, s.store.SetOrgGatewayAdmin(ctx, opened.User.ID, "o", on))
				_, err := s.store.PatchUser(ctx, opened.User.ID, identity.UserPatch{GatewayAdmin: &on})
				checkRecord(t, err)
			}
		}
	}
	gives("with a fresh proof", nil)
	now = now.Add(72 * time.Hour)
	actor.ExpiresAt = now.Add(time.Hour)
	gives("with an old proof", ErrStepUp)
}
