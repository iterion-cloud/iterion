package server

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
	"github.com/iterion-cloud/iterion/pkg/secure/seal"
)

// gatewayFixture is an iterion with an LLM gateway, open to the organizations ox
// and oy, to the teams tx and tz of ox and to ty of oy.
type gatewayFixture struct {
	*policyFixture
	gateway *gatewayadmin.Admin
	books   *hookedLedger
	mark    platformcfg.LLMGatewayMark
	// ids and bearers are of each account of the suite, by its name.
	ids, bearers map[string]string
}

// hookedLedger runs a function before the holders are read, and may lose the answer
// of a stop.
type hookedLedger struct {
	ledger.Store
	reading func()
	unclear error
}

func (h *hookedLedger) Stop(ctx context.Context, id ledger.HolderID, s ledger.Stop, m ledger.Mark) error {
	return errors.Join(h.Store.Stop(ctx, id, s, m), h.unclear)
}

func (h *hookedLedger) Holders(ctx context.Context, ids []ledger.HolderID) (map[ledger.HolderID]ledger.Holder, error) {
	if h.reading != nil {
		h.reading()
	}
	return h.Store.Holders(ctx, ids)
}

// The accounts of the suite, and what each has. Everybody but the outsider has a
// team, which a token is bound to.
var gatewayPeople = []struct {
	name, org, team string
	orgRole         identity.OrgRole
	role            identity.Role
	platform, inOrg bool // administers the gateway
}{
	{name: "platform", org: "oy", team: "ty", orgRole: identity.OrgRoleMember, role: identity.RoleViewer, platform: true},
	{name: "orgadmin", org: "ox", team: "tx", orgRole: identity.OrgRoleAdmin, role: identity.RoleViewer},
	{name: "orggateway", org: "ox", team: "tx", orgRole: identity.OrgRoleMember, role: identity.RoleViewer, inOrg: true},
	{name: "teamadmin", org: "ox", team: "tx", orgRole: identity.OrgRoleMember, role: identity.RoleAdmin},
	{name: "member", org: "ox", team: "tx", orgRole: identity.OrgRoleMember, role: identity.RoleMember},
	{name: "viewer", org: "ox", team: "tx", orgRole: identity.OrgRoleMember, role: identity.RoleViewer},
	{name: "sibling", org: "ox", team: "tz", orgRole: identity.OrgRoleMember, role: identity.RoleAdmin},
	{name: "stranger", org: "oy", team: "ty", orgRole: identity.OrgRoleOwner, role: identity.RoleOwner, inOrg: true},
	{name: "outsider"},
}

func gatewayScenario(t *testing.T, run func(*gatewayFixture)) {
	t.Helper()
	policyWitness(t, "gateway", func(f *policyFixture) { run(newGatewayFixture(f)) })
}

func newGatewayFixture(p *policyFixture) *gatewayFixture {
	p.Helper()
	ctx := p.Context()
	f := &gatewayFixture{policyFixture: p, ids: map[string]string{}, bearers: map[string]string{}, books: &hookedLedger{},
		mark: platformcfg.LLMGatewayMark{Store: platformcfg.NewMemoryStore[platformcfg.LLMGateway]()}}
	books, err := ledger.New(f.books, ledger.Options{Location: time.UTC})
	f.ok(err)
	sealer, err := seal.NewAESGCMSealer(bytes.Repeat([]byte{7}, 32))
	f.ok(err)
	f.gateway = &gatewayadmin.Admin{Ledger: f.books, Books: books, Directory: gatewayadmin.Identities{Store: p.a.authStore()},
		Sealer: sealer, Transport: nobodyAnswers{}, Log: iterlog.Nop()}
	link := gatewayadmin.LinkForTest(f.gateway, f.mark)
	for _, s := range []*Server{p.a, p.b} {
		s.cfg.LLMGateway = link
		s.registerLLMGatewayRoutes()
	}
	seedTeamInOrg(p.T, p.a, "tz", "ox")
	f.ids["root"], f.bearers["root"] = p.admin.User.ID, p.admin.AccessToken
	for _, who := range gatewayPeople {
		login, err := p.a.authSvc.Register(ctx, who.name+"@example.test", fixturePassword, who.name, "", "ua", "ip")
		f.ok(err)
		user := login.User.ID
		if who.team != "" {
			seedOrgRow(p.T, p.a, user, who.org, who.orgRole)
			seedTeamGrant(p.T, p.a, user, who.team, who.role)
		}
		if who.inOrg {
			f.ok(p.a.authStore().SetOrgGatewayAdmin(ctx, user, who.org, true))
		}
		if who.platform {
			_, err := p.a.authStore().PatchUser(ctx, user, identity.UserPatch{GatewayAdmin: &who.platform})
			f.ok(err)
		}
		f.ids[who.name], f.bearers[who.name] = user, f.login(who.name)
	}
	f.fresh()
	return f
}

// fresh gives the gateway a new database, as the fixture says.
func (f *gatewayFixture) fresh() {
	f.Helper()
	ctx := f.Context()
	f.ok(f.mark.Install(ctx))
	f.settled()
	f.books.Store, f.gateway.Catalog, f.gateway.Feeds = ledger.NewMemory(), catalog.NewMemory(), pricefeed.NewMemoryConfigStore()
	for _, h := range []ledger.HolderID{
		ledger.Global, ledger.Org("ox"), ledger.Org("oy"), ledger.Team("tx"), ledger.Team("ty"), ledger.Team("tz"),
		ledger.Member("tx", f.ids["member"]), ledger.Member("ty", f.ids["stranger"]),
	} {
		f.ok(f.books.Configure(ctx, h, 0, ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Month: 1e6}}))
	}
	f.ok(stockGateway(ctx, f.gateway, false))
	f.gateway.Usage = usage.NewMemory(f.books, f.gateway.Books.Kept(), time.UTC)
}

// stockGateway gives a gateway one provider and one model, which passed its
// certification: both are at the revision one.
func stockGateway(ctx context.Context, a *gatewayadmin.Admin, on bool) error {
	price := ledger.Micros(400_000)
	p := catalog.Provider{ID: "scw", BaseURL: "https://api.example.org", Enabled: true}
	m := catalog.Model{Name: "mistral/deep:v4", Enabled: on, Targets: []catalog.Target{{Provider: "scw", Upstream: "deep-v4", Window: 4000, MaxOutput: 1000, Output: catalog.MaxTokens,
		Efforts: []string{"low"}, Allowance: catalog.Allowance{Base: 100}, Prices: catalog.Prices{Input: &price, Cached: &price, Output: &price}}}}
	m.Targets[0].Certified, m.Targets[0].CertifiedAt = m.Targets[0].Digest(p.BaseURL), time.Now().UTC().Truncate(time.Millisecond)
	if err := p.Seal(a.Sealer, "scw-secret-0042"); err != nil {
		return err
	}
	return errors.Join(a.Catalog.PutProvider(ctx, p), a.Catalog.PutModel(ctx, m), a.Catalog.PutRate(ctx, catalog.Rate{USD: 1_170_000, At: time.Now()}))
}

// settled waits for the certifications that a request started: they go on once it
// is answered, and read the stores until their record says how they ended.
func (f *gatewayFixture) settled() {
	f.Helper()
	if f.gateway.Catalog == nil {
		return // the first database
	}
	for limit := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		all, err := f.gateway.Catalog.Certifications(f.Context())
		f.ok(err)
		if !slices.ContainsFunc(all, func(c catalog.Certification) bool { return c.State == catalog.CertificationRuns }) {
			return
		}
		if time.Now().After(limit) {
			f.Fatalf("a certification does not end: %+v", all)
		}
	}
}

// nobodyAnswers is a network without a provider.
type nobodyAnswers struct{}

func (nobodyAnswers) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no route to host")
}

func (f *gatewayFixture) ok(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *gatewayFixture) login(name string) string {
	f.Helper()
	login, err := f.a.authSvc.Login(f.Context(), name+"@example.test", fixturePassword, "ua", "ip")
	f.ok(err)
	return login.AccessToken
}

// key issues a key the way an administrator does, without a request.
func (f *gatewayFixture) key(team, member, request string) (catalog.Key, string) {
	f.Helper()
	k, secret, err := f.gateway.CreateKey(f.Context(), gatewayadmin.NewKey{Request: request, Team: team, Member: member, Settings: ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Month: 1e6}}}, "root")
	f.ok(err)
	return k, secret
}

// everything is all that the gateway's database holds.
func (f *gatewayFixture) everything() any {
	f.Helper()
	var all []ledger.Holder
	for _, prefix := range []string{"global", "org:", "team:", "member:", "key:"} {
		page, err := f.books.HoldersFrom(f.Context(), prefix, "", 1000)
		f.ok(err)
		all = append(all, page...)
	}
	keys, err := f.gateway.Catalog.Keys(f.Context(), catalog.Owner{}, "", 0)
	f.ok(err)
	installed, err := f.mark.Installed(f.Context())
	f.ok(err)
	providers, err := f.gateway.Catalog.Providers(f.Context())
	f.ok(err)
	models, err := f.gateway.Catalog.Models(f.Context())
	f.ok(err)
	certifications, err := f.gateway.Catalog.Certifications(f.Context())
	f.ok(err)
	rate, err := f.gateway.Catalog.Rate(f.Context())
	f.ok(err)
	feeds, err := f.gateway.Feeds.List(f.Context())
	f.ok(err)
	return []any{all, keys, installed, providers, models, certifications, rate, feeds}
}

// gatewayRoute is one route, and who decides there.
type gatewayRoute struct {
	level string // platform, org, team, own (or the member of the key), super
	body  string
	mints bool // from a session only
}

// The paths name the organization ox, its team tx, that team's member and the key
// issued to them, whose revisions are one.
var gatewayRoutes = map[string]gatewayRoute{
	"GET /api/gateway":                                       {level: "platform"},
	"PUT /api/gateway/limits":                                {level: "platform", body: `{"rev":1,"limits":{"day":5}}`},
	"PUT /api/gateway/pause":                                 {level: "platform", body: `{"paused":true}`},
	"PUT /api/gateway/top-up":                                {level: "platform", body: `{"rev":1,"period":"month","window":"@","amount":5}`},
	"DELETE /api/gateway":                                    {level: "super"},
	"GET /api/gateway/catalog":                               {level: "platform"},
	"PUT /api/gateway/rate":                                  {level: "platform", body: `{"rev":1,"usd":1100000}`},
	"PUT /api/gateway/providers":                             {level: "platform", body: `{"id":"scw","rev":1,"base_url":"https://api.example.org","all_orgs":true}`},
	"PUT /api/gateway/models":                                {level: "platform", body: `{"name":"m","rev":0,"provider":"scw","upstream":"u","window":4000,"max_output":100,"output_field":"max_tokens"}`},
	"PUT /api/gateway/models/enabled":                        {level: "platform", body: `{"name":"mistral/deep:v4","rev":1,"enabled":true}`},
	"POST /api/gateway/models/certify":                       {level: "platform", body: `{"name":"mistral/deep:v4","rev":1,"most":1000000}`},
	"POST /api/gateway/models/unsuspend":                     {level: "platform", body: `{"name":"mistral/deep:v4","rev":1}`},
	"PUT /api/gateway/orgs/{id}/limits":                      {level: "platform", body: `{"rev":1,"limits":{"day":5}}`},
	"PUT /api/gateway/orgs/{id}/pause":                       {level: "platform", body: `{"paused":true}`},
	"PUT /api/gateway/orgs/{id}/top-up":                      {level: "platform", body: `{"rev":1,"period":"month","window":"@","amount":5}`},
	"PUT /api/admin/users/{id}/gateway-admin":                {level: "super", mints: true},
	"DELETE /api/admin/users/{id}/gateway-admin":             {level: "super", mints: true},
	"GET /api/orgs/{id}/gateway":                             {level: "org"},
	"PUT /api/orgs/{id}/gateway/teams/{team_id}/limits":      {level: "org", body: `{"rev":1,"limits":{"day":5}}`},
	"PUT /api/orgs/{id}/gateway/teams/{team_id}/pause":       {level: "org", body: `{"paused":true}`},
	"PUT /api/orgs/{id}/gateway/teams/{team_id}/top-up":      {level: "org", body: `{"rev":1,"period":"month","window":"@","amount":5}`},
	"GET /api/teams/{id}/gateway":                            {level: "team"},
	"PUT /api/teams/{id}/gateway/member-keys":                {level: "team", body: `{"rev":1,"member_keys":true}`},
	"PUT /api/teams/{id}/gateway/member-limits":              {level: "team", body: `{"rev":1,"member_limits":{"day":5}}`},
	"PUT /api/teams/{id}/gateway/members/{user_id}/limits":   {level: "team", body: `{"rev":1,"limits":{"day":5}}`},
	"PUT /api/teams/{id}/gateway/members/{user_id}/pause":    {level: "team", body: `{"paused":true}`},
	"PUT /api/teams/{id}/gateway/members/{user_id}/top-up":   {level: "team", body: `{"rev":1,"period":"month","window":"@","amount":5}`},
	"POST /api/teams/{id}/gateway/members/{user_id}/reopen":  {level: "team", body: `{"rev":1}`},
	"GET /api/teams/{id}/gateway/keys":                       {level: "team"},
	"GET /api/gateway/usage":                                 {level: "platform"},
	"GET /api/orgs/{id}/gateway/usage":                       {level: "org"},
	"GET /api/teams/{id}/gateway/usage":                      {level: "team"},
	"POST /api/teams/{id}/gateway/keys/provision":            {level: "provision", body: `{"request_id":"r2","name":"services/nightly/test","bot":"nightly","repo":"org/repo","model":"test"}`, mints: true},
	"POST /api/teams/{id}/gateway/keys":                      {level: "team", body: `{"request":"r2","name":"n","limits":{"day":5}}`, mints: true},
	"PATCH /api/teams/{id}/gateway/keys/{key_id}":            {level: "team", body: `{"rev":1,"name":"n"}`},
	"PUT /api/teams/{id}/gateway/keys/{key_id}/limits":       {level: "team", body: `{"rev":1,"limits":{"day":5}}`},
	"PUT /api/teams/{id}/gateway/keys/{key_id}/pause":        {level: "team", body: `{"paused":true}`},
	"PUT /api/teams/{id}/gateway/keys/{key_id}/top-up":       {level: "team", body: `{"rev":1,"period":"month","window":"@","amount":5}`},
	"DELETE /api/teams/{id}/gateway/keys/{key_id}":           {level: "own"},
	"POST /api/teams/{id}/gateway/keys/{key_id}/end-overlap": {level: "own", body: `{"rev":1}`},
	"POST /api/teams/{id}/gateway/keys/{key_id}/rotate":      {level: "own", body: `{"rev":1}`, mints: true},
}

// gatewayAnswers is what each account gets at each level, from a session: 200
// admits it. A 404 is for whoever does not see the organization or the team.
var gatewayAnswers = map[string]map[string]int{
	//             super-admin   the gateway's, everywhere
	"platform":  {"root": 200, "platform": 200, "orgadmin": 403, "orggateway": 403, "teamadmin": 403, "member": 403, "viewer": 403, "sibling": 403, "stranger": 403, "outsider": 403},
	"super":     {"root": 200, "platform": 403, "orgadmin": 403, "orggateway": 403, "teamadmin": 403, "member": 403, "viewer": 403, "sibling": 403, "stranger": 403, "outsider": 403},
	"org":       {"root": 200, "platform": 200, "orgadmin": 200, "orggateway": 200, "teamadmin": 403, "member": 403, "viewer": 403, "sibling": 403, "stranger": 404, "outsider": 404},
	"provision": {"root": 200, "platform": 403, "orgadmin": 200, "orggateway": 403, "teamadmin": 200, "member": 403, "viewer": 403, "sibling": 404, "stranger": 404, "outsider": 404},
	"team":      {"root": 200, "platform": 200, "orgadmin": 200, "orggateway": 200, "teamadmin": 200, "member": 403, "viewer": 403, "sibling": 404, "stranger": 404, "outsider": 404},
	"own":       {"root": 200, "platform": 200, "orgadmin": 200, "orggateway": 200, "teamadmin": 200, "member": 200, "viewer": 403, "sibling": 404, "stranger": 404, "outsider": 404},
}

// Every route, from every account, with a session and with a personal token: it is
// admitted where it decides, and elsewhere changes nothing.
func TestTheGatewayIsAdministeredByWhoDecidesAtEachLevel(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		mounted := map[string]bool{}
		for _, r := range f.a.mux.Routes() {
			if key := r.Method + " " + r.Pattern; strings.Contains(r.Pattern, "/gateway") && !strings.Contains(r.Pattern, "/llm/") && !strings.HasPrefix(r.Pattern, "/api/me/") {
				mounted[key] = true
				if _, tried := gatewayRoutes[key]; !tried {
					t.Errorf("%s is not in the suite: say who decides there", key)
				}
			}
		}
		if len(mounted) != len(gatewayRoutes) {
			t.Errorf("%d routes are mounted, the suite has %d", len(mounted), len(gatewayRoutes))
		}
		window := ledger.WindowsAt(time.Now(), time.UTC)[2].Key
		type caller struct {
			name  string
			token bool // a personal one, bound to the account's team
		}
		var callers []caller
		tokens := map[string]string{}
		for _, name := range append([]string{"root"}, gatewayNames()...) {
			callers = append(callers, caller{name: name})
			if name == "outsider" {
				continue
			}
			team := "tx"
			for _, who := range gatewayPeople {
				if who.name == name {
					team = who.team
				}
			}
			tokens[name] = f.mint(f.bearers[name], team).Token
			callers = append(callers, caller{name, true})
		}
		for _, route := range slices.Sorted(maps.Keys(gatewayRoutes)) {
			about := gatewayRoutes[route]
			method, pattern, _ := strings.Cut(route, " ")
			for _, c := range callers {
				want, bearer, by := gatewayAnswers[about.level][c.name], f.bearers[c.name], c.name
				if c.token {
					by, bearer = by+"'s token", tokens[c.name]
					// It reaches its own team and no other, whatever is there; nothing of
					// the platform but a super-admin's; and it issues no secret.
					if want == 404 || about.mints || c.name == "platform" {
						want = 403
					}
				}
				f.fresh()
				k, _ := f.key("tx", f.ids["member"], "r1")
				path := strings.NewReplacer("/api/admin/users/{id}", "/api/admin/users/"+f.member.User.ID, "orgs/{id}", "orgs/ox", "teams/{id}", "teams/tx",
					"{team_id}", "tx", "{user_id}", f.ids["member"], "{key_id}", k.ID).Replace(pattern)
				before := f.everything()
				w := f.ask(bearer, method, path, strings.ReplaceAll(about.body, "@", window))
				// A state that does not allow the gesture is the answer of whoever may make it.
				got := w.Code
				if got < 300 || got == http.StatusConflict {
					got = 200
				}
				if got != want {
					t.Errorf("%s by %s: %d %s, want %d", route, by, w.Code, w.Body, want)
				}
				if got != 200 && !reflect.DeepEqual(before, f.everything()) {
					t.Errorf("%s by %s was refused, and changed the gateway", route, by)
				}
			}
		}
	})
}

func gatewayNames() []string {
	var names []string
	for _, who := range gatewayPeople {
		names = append(names, who.name)
	}
	return names
}

func (f *gatewayFixture) ask(bearer, method, path, body string) *httptest.ResponseRecorder {
	f.Helper()
	r := httptest.NewRequestWithContext(f.Context(), method, path, bytes.NewBufferString(body))
	r.Header.Set("Authorization", "Bearer "+bearer)
	w := httptest.NewRecorder()
	f.a.authMiddleware(f.a.mux).ServeHTTP(w, r)
	return w
}
