package server

import (
	"context"
	"crypto/rand"
	"encoding/csv"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
)

// endedCall is the record of a call to the model of stockGateway, made at at.
func endedCall(books *ledger.Ledger, at time.Time, amount ledger.Micros, holders ...ledger.HolderID) ledger.Attempt {
	at = at.UTC().Truncate(time.Millisecond)
	return ledger.Attempt{
		ID: rand.Text(), State: ledger.Closed, At: at, Due: at.Add(books.Kept()),
		Holders: append([]ledger.HolderID{ledger.Global}, holders...), Windows: ledger.WindowsAt(at, books.Zone()), Model: "mistral/deep:v4",
		Amount: amount, Status: 200, Usage: &ledger.Usage{Input: 10, Cached: 4, Output: 2}, Terms: ledger.Terms{Provider: "scw"},
	}
}

// called records a call that ended.
func (f *gatewayFixture) called(at time.Time, amount ledger.Micros, holders ...ledger.HolderID) {
	f.Helper()
	f.ok(f.books.Insert(f.Context(), endedCall(f.gateway.Books, at, amount, holders...)))
}

func (f *gatewayFixture) usage(who, path string) gatewayadmin.GatewayUsageView {
	f.Helper()
	return policyResult[gatewayadmin.GatewayUsageView](f.T, f.wants(200, "", who, "GET", path, ""))
}

// usedGateway is a month of the gateway: the member of tx spent 100 with a key of
// their own, the team 20 with its bot's, tz 3, and ty of the other organization 5000.
// The team tx was in oy before, where it spent 700.
func usedGateway(f *gatewayFixture) (own, bot string) {
	f.Helper()
	ctx := f.Context()
	now := time.Now()
	k, _ := f.key("tx", f.ids["member"], "r1")
	b, _, err := f.gateway.CreateKey(ctx, gatewayadmin.NewKey{Request: "r2", Team: "tx", Bot: "reviewer", Name: "=services/reviewer/tx", Settings: ledger.Settings{Limits: map[ledger.Period]ledger.Micros{ledger.Month: 1e6}}}, "root")
	f.ok(err)
	f.called(now, 100, k.Holders()...)
	f.called(now, 20, b.Holders()...)
	f.called(now, 3, ledger.Org("ox"), ledger.Team("tz"), ledger.Key("kz"))
	f.called(now, 5000, ledger.Org("oy"), ledger.Team("ty"), ledger.Member("ty", f.ids["stranger"]), ledger.Key("ky"))
	f.called(now, 700, ledger.Org("oy"), ledger.Team("tx"), ledger.Member("tx", f.ids["member"]), ledger.Key("kx"))
	f.ok(f.gateway.Count(ctx))
	return k.ID, b.ID
}

func TestEachLevelReadsWhatWasUsedUnderIt(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		usedGateway(f)
		for _, c := range []struct {
			who, path string
			spent     ledger.Micros
		}{
			{"platform", "/api/gateway/usage", 5823},
			{"root", "/api/gateway/usage", 5823},
			{"orgadmin", "/api/orgs/ox/gateway/usage", 123},
			{"stranger", "/api/orgs/oy/gateway/usage", 5700},
			{"teamadmin", "/api/teams/tx/gateway/usage", 120},
			{"orgadmin", "/api/teams/tz/gateway/usage", 3},
			{"member", "/api/me/gateway/usage?team_id=tx", 100},
			{"stranger", "/api/me/gateway/usage?team_id=ty", 5000},
			{"teamadmin", "/api/me/gateway/usage?team_id=tx", 0},
		} {
			v := f.usage(c.who, c.path)
			if v.Total.Amount != c.spent || v.TeamID != "" {
				t.Errorf("%s reads %d of %s at %s, want %d", c.who, v.Total.Amount, v.TeamID, c.path, c.spent)
			}
		}
		// Nobody reads another's as their own, and a team is to be named.
		for who, path := range map[string]string{
			"member":   "/api/me/gateway/usage?team_id=ty",
			"stranger": "/api/me/gateway/usage?team_id=tx",
			"outsider": "/api/me/gateway/usage?team_id=tx",
			"viewer":   "/api/me/gateway/usage",
		} {
			f.wants(404, "not_found", who, "GET", path, "")
		}
		if w := f.ask("", "GET", "/api/me/gateway/usage?team_id=tx", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("without a session: %d", w.Code)
		}
	})
}

// movedTeam is an identity store where a team is moved to another organization after it
// was read for times.
type movedTeam struct {
	identity.Store
	team, to string
	reads    int
}

func (m *movedTeam) GetTeam(ctx context.Context, id string) (identity.Team, error) {
	t, err := m.Store.GetTeam(ctx, id)
	if id == m.team {
		if m.reads--; m.reads < 0 {
			t.OrgID = m.to
		}
	}
	return t, err
}

// The team moves while its report is asked for: whenever that is, who decided in the
// organization it leaves reads nothing of what it used in the other one.
func TestATeamThatMovesTakesItsUsageWithIt(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		usedGateway(f)
		real := f.a.authStore()
		defer f.a.authSvc.SetStoreForTest(real)
		answers := map[int]int{}
		for reads := range 20 {
			f.a.authSvc.SetStoreForTest(&movedTeam{Store: real, team: "tx", to: "oy", reads: reads})
			w := f.ask(f.bearers["orgadmin"], "GET", "/api/teams/tx/gateway/usage", "")
			answers[w.Code]++
			if w.Code != http.StatusOK {
				continue
			}
			if v := policyResult[gatewayadmin.GatewayUsageView](t, w); v.Total.Amount != 120 {
				t.Errorf("moved after %d reads: %d, want 120", reads, v.Total.Amount)
			}
		}
		if answers[200] == 0 || answers[200] == 20 {
			t.Errorf("the team never moved before the end, or always did: %v", answers)
		}
	})
}

// A token that is bound to a team reads this team's part, the total included, and
// the answer says so.
func TestATokenOfOneTeamReadsItsPartOfTheOrganization(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		usedGateway(f)
		token := f.mint(f.bearers["orgadmin"], "tx").Token
		read := func(path string) gatewayadmin.GatewayUsageView {
			f.Helper()
			w := f.ask(token, "GET", path, "")
			if w.Code != 200 {
				t.Fatalf("%s: %d %s", path, w.Code, w.Body)
			}
			return policyResult[gatewayadmin.GatewayUsageView](t, w)
		}
		v := read("/api/orgs/ox/gateway/usage?by=team")
		if v.TeamID != "tx" || v.Total.Amount != 120 || len(v.Lines) != 1 {
			t.Errorf("%+v", v)
		}
		if w := f.ask(token, "GET", "/api/orgs/ox/gateway/usage?by=team&format=csv", ""); w.Code != 200 || strings.Contains(w.Body.String(), "tz") {
			t.Errorf("the file: %d %s", w.Code, w.Body)
		}
		if v := read("/api/teams/tx/gateway/usage"); v.TeamID != "" || v.Total.Amount != 120 {
			t.Errorf("its team: %+v", v)
		}
		// A member of both teams, with a token of one.
		seedTeamGrant(t, f.a, f.ids["member"], "tz", identity.RoleMember)
		if v := f.usage("member", "/api/me/gateway/usage?team_id=tz"); v.Total.Amount != 0 {
			t.Errorf("the keys of the team are not theirs: %+v", v.Total)
		}
		other := f.mint(f.bearers["member"], "tx").Token
		if w := f.ask(other, "GET", "/api/me/gateway/usage?team_id=tz", ""); w.Code != 404 {
			t.Errorf("another team: %d %s", w.Code, w.Body)
		}
	})
}

func TestAReportNamesWhatItTellsApart(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		own, bot := usedGateway(f)
		today := time.Now().UTC().Format("2006-01-02")
		v := f.usage("platform", "/api/gateway/usage?by=key,provider,model")
		sums := func(amount ledger.Micros) gatewayadmin.GatewayUsageSums {
			return gatewayadmin.GatewayUsageSums{Calls: 1, InputTokens: 10, CachedTokens: 4, OutputTokens: 2, Amount: amount}
		}
		keys, err := f.gateway.Catalog.KeysByID(f.Context(), []string{own, bot, "none"})
		f.ok(err)
		member, stranger := f.ids["member"], f.ids["stranger"]
		teams, err := f.a.authStore().GetTeamsByIDs(f.Context(), []string{"tx", "ty", "tz"})
		f.ok(err)
		orgs, err := f.a.authStore().GetOrgsByIDs(f.Context(), []string{"ox", "oy"})
		f.ok(err)
		line := func(org, team, user, name, key string, amount ledger.Micros) gatewayadmin.GatewayUsageLine {
			l := gatewayadmin.GatewayUsageLine{OrgID: org, OrgName: orgs[org].Name, TeamID: team, UserID: user, UserName: name, KeyID: key, KeyName: keys[key].Name, KeyLast4: keys[key].Last4, Bot: keys[key].Bot,
				Model: "mistral/deep:v4", Provider: "scw", GatewayUsageSums: sums(amount)}
			l.TeamName = teams[team].Name
			return l
		}
		want := []gatewayadmin.GatewayUsageLine{
			line("oy", "ty", stranger, "stranger", "ky", 5000),
			line("oy", "tx", member, "member", "kx", 700), // a team that left the organization
			line("ox", "tx", member, "member", own, 100),
			line("ox", "tx", "", "", bot, 20),
			line("ox", "tz", "", "", "kz", 3),
		}
		if !slices.Equal(v.Lines, want) {
			t.Errorf("the lines:\n got %+v\nwant %+v", v.Lines, want)
		}
		if teams["tx"].Name == "" || orgs["ox"].Name == "" || want[2].TeamName == "" || want[3].Bot != "reviewer" {
			t.Errorf("the fixture names nothing: %+v", want)
		}
		// The organization that the team left keeps what was used, by ids alone.
		left := gatewayadmin.GatewayUsageLine{OrgID: "oy", OrgName: orgs["oy"].Name, TeamID: "tx", UserID: member, KeyID: "kx", GatewayUsageSums: sums(700)}
		for _, by := range []string{"key", "member"} {
			if by == "member" {
				left.KeyID = ""
			}
			if v := f.usage("stranger", "/api/orgs/oy/gateway/usage?by="+by); len(v.Lines) != 2 || v.Lines[1] != left || v.Lines[0].UserName != "stranger" || v.Lines[0].TeamName == "" {
				t.Errorf("by %s, for the organization that the team left: %+v", by, v.Lines)
			}
		}
		if !slices.Equal(v.By, []usage.Dimension{"org", "team", "member", "key", "model", "provider"}) || v.From != today[:8]+"01" || v.To != today || v.Today != today || v.Zone != "UTC" || v.CountedAt == nil {
			t.Errorf("%+v", v)
		}
		// An account without a name.
		empty := ""
		_, err = f.a.authStore().PatchUser(f.Context(), stranger, identity.UserPatch{Name: &empty})
		f.ok(err)
		if v := f.usage("platform", "/api/gateway/usage?by=member"); v.Lines[0].UserName != "stranger@example.test" {
			t.Errorf("without a name: %+v", v.Lines[0])
		}
		_, err = f.a.authStore().PatchUser(f.Context(), member, identity.UserPatch{Name: &empty})
		f.ok(err)
		f.ok(f.a.authStore().DeleteMembership(f.Context(), member, "tx"))
		if v := f.usage("teamadmin", "/api/teams/tx/gateway/usage?by=member"); v.Lines[0].UserID != member || v.Lines[0].UserName != "" {
			t.Errorf("without a name nor the team: %+v", v.Lines[0])
		}
		if w := f.wants(200, "", "platform", "GET", "/api/gateway/usage?by=member&format=csv", ""); strings.Contains(w.Body.String(), "@") {
			t.Errorf("the file has an address: %s", w.Body)
		}
	})
}

func TestAReportHasTheDaysThatWereAskedFor(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		time.Sleep(3 * 24 * time.Hour) // the fourth day of the month
		f.bearers["teamadmin"] = f.login("teamadmin")
		now := time.Now().UTC()
		day := func(ago int) string { return now.AddDate(0, 0, -ago).Format("2006-01-02") }
		holders := []ledger.HolderID{ledger.Org("ox"), ledger.Team("tx"), ledger.Key("k1")}
		if v := f.usage("teamadmin", "/api/teams/tx/gateway/usage?by=day"); v.CountedAt != nil || v.Lines == nil || len(v.Lines) != 0 {
			t.Errorf("before the first count: %+v", v)
		}
		f.called(now, 1, holders...)
		f.called(now.AddDate(0, 0, -1), 10, holders...)
		f.called(now.AddDate(0, 0, -2), 100, holders...)
		f.ok(f.gateway.Count(f.Context()))
		if v := f.usage("teamadmin", "/api/teams/tx/gateway/usage"); v.From != day(3) || v.To != day(0) || v.Total.Amount != 111 {
			t.Errorf("this month: %+v", v)
		}
		v := f.usage("teamadmin", "/api/teams/tx/gateway/usage?by=day&from="+day(1)+"&to="+day(1))
		if v.Total.Amount != 10 || len(v.Lines) != 1 || v.Lines[0].Day != day(1) || v.From != day(1) || v.To != day(1) || v.Today != day(0) {
			t.Errorf("%+v", v)
		}
		for _, ask := range []string{"from=" + day(1), "to=" + day(1), "from=" + day(0) + "&to=" + day(1), "from=2020-01-01&to=2026-01-01", "by=secret", "format=pdf"} {
			f.wants(400, "gateway_invalid", "teamadmin", "GET", "/api/teams/tx/gateway/usage?"+ask, "")
		}
	})
}

func TestThePlatformAloneReadsWhatTheCertificationsCost(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		today := time.Now().UTC().Format("2006-01-02")
		f.ok(f.gateway.Usage.PutTrial(f.Context(), usage.Trial{ID: "one", Model: "m", Provider: "scw", Day: today, Calls: 7, Spent: 9, Over: true}))
		want := []gatewayadmin.GatewayUsageTrial{{Day: today, Model: "m", Provider: "scw", Calls: 7, Amount: 9, Ended: true}}
		if v := f.usage("platform", "/api/gateway/usage"); !slices.Equal(v.Certifications, want) || v.Total.Amount != 0 {
			t.Errorf("%+v", v)
		}
		if v := f.usage("platform", "/api/gateway/usage?from=2020-01-01&to=2020-01-02"); len(v.Certifications) != 0 {
			t.Errorf("another time: %+v", v)
		}
		for who, path := range map[string]string{"orgadmin": "/api/orgs/ox/gateway/usage", "teamadmin": "/api/teams/tx/gateway/usage", "member": "/api/me/gateway/usage?team_id=tx"} {
			if v := f.usage(who, path); len(v.Certifications) != 0 {
				t.Errorf("%s reads %+v", who, v.Certifications)
			}
		}
	})
}

func TestTheUsageOpensInASpreadsheet(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		own, bot := usedGateway(f)
		w := f.wants(200, "", "teamadmin", "GET", "/api/teams/tx/gateway/usage?by=key&format=csv", "")
		today := time.Now().UTC().Format("2006-01-02")
		for name, want := range map[string]string{
			"Content-Type": "text/csv; charset=utf-8", "Cache-Control": "no-store",
			"Content-Disposition": `attachment; filename="llm-gateway-usage-` + today[:8] + "01-" + today + `.csv"`,
		} {
			if got := w.Header().Get(name); got != want {
				t.Errorf("%s: %q, want %q", name, got, want)
			}
		}
		rows, err := csv.NewReader(w.Body).ReadAll()
		f.ok(err)
		org, err := f.a.authStore().GetOrg(f.Context(), "ox")
		f.ok(err)
		team, err := f.a.authStore().GetTeam(f.Context(), "tx")
		f.ok(err)
		want := [][]string{
			{"organization_id", "organization", "team_id", "team", "person_id", "person", "key_id", "key", "bot", "calls", "failed_calls", "input_tokens", "cached_tokens", "output_tokens", "euros_before_tax", "estimated_calls", "estimated_euros", "corrected_euros"},
			{"ox", org.Name, "tx", team.Name, f.ids["member"], "member", own, "", "", "1", "0", "10", "4", "2", "0.000100", "0", "0.000000", "0.000000"},
			{"ox", org.Name, "tx", team.Name, "", "", bot, "'=services/reviewer/tx", "reviewer", "1", "0", "10", "4", "2", "0.000020", "0", "0.000000", "0.000000"},
		}
		if len(rows) != len(want) {
			t.Fatalf("%q", rows)
		}
		for i := range want {
			if !slices.Equal(rows[i], want[i]) {
				t.Errorf("line %d:\n got %q\nwant %q", i, rows[i], want[i])
			}
		}
		f.wants(200, "", "orgadmin", "GET", "/api/orgs/ox/gateway/usage?format=csv", "")
		f.wants(200, "", "platform", "GET", "/api/gateway/usage?format=csv", "")
		for tenant, target := range map[string]string{"tx": "team:tx", "ox": "org:ox", "": "global"} {
			if rows := f.rows(tenant, "llm_gateway.usage_export"); len(rows) != 1 || rows[0].TargetID != target {
				t.Errorf("the audit of %q: %+v", tenant, rows)
			}
		}
		if rows := f.rows("tx", "llm_gateway.usage_export"); rows[0].Meta["by"] != "key" || rows[0].Meta["lines"] == nil {
			t.Errorf("the audit row: %+v", rows[0])
		}
	})
}

func TestAnAmountIsWrittenToTheMicroEuro(t *testing.T) {
	for m, want := range map[ledger.Micros]string{0: "0.000000", 1: "0.000001", 1_234_567: "1.234567", -40: "-0.000040", -2_000_001: "-2.000001"} {
		if got := decimalEuros(m); got != want {
			t.Errorf("%d: %s, want %s", m, got, want)
		}
	}
}
