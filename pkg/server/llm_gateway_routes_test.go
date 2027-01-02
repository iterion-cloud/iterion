package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/audit"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
)

// wants makes a request and reads its answer, which must have this status and,
// unless it is empty, this error code.
func (f *gatewayFixture) wants(status int, code, who, method, path, body string) *httptest.ResponseRecorder {
	f.Helper()
	w := f.ask(f.bearers[who], method, path, body)
	var refused struct {
		Code string `json:"error_code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &refused)
	if w.Code != status || refused.Code != code {
		f.Fatalf("%s %s by %s: %d %s, want %d %q", method, path, who, w.Code, w.Body, status, code)
	}
	return w
}

func (f *gatewayFixture) budget(w *httptest.ResponseRecorder) gatewayadmin.GatewayBudgetView {
	f.Helper()
	return policyResult[gatewayadmin.GatewayBudgetView](f.T, w)
}

func (f *gatewayFixture) holder(id ledger.HolderID) ledger.Holder {
	f.Helper()
	found, err := f.books.Store.Holders(f.Context(), []ledger.HolderID{id})
	f.ok(err)
	return found[id]
}

// rows are the audit's, of the platform and of an organization or a team.
func (f *gatewayFixture) rows(tenant, action string) []audit.Event {
	f.Helper()
	synctest.Wait()
	list := f.audit.ListPlatform
	if tenant != "" {
		list = func(ctx context.Context, p audit.Page) ([]audit.Event, error) {
			return f.audit.ListByTenant(ctx, tenant, p)
		}
	}
	rows, err := list(f.Context(), audit.Page{Action: action})
	f.ok(err)
	return rows
}

// Every budget takes the same three gestures, at the revision its administrator
// saw.
func TestABudgetTakesItsGesturesAtTheRevisionThatWasSeen(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		k, _ := f.key("tx", "", "r1")
		for path, budget := range map[string]struct {
			who string
			id  ledger.HolderID
		}{
			"/api/gateway":                                        {"platform", ledger.Global},
			"/api/gateway/orgs/ox":                                {"platform", ledger.Org("ox")},
			"/api/orgs/ox/gateway/teams/tx":                       {"orggateway", ledger.Team("tx")},
			"/api/teams/tx/gateway/members/" + f.ids["teamadmin"]: {"teamadmin", ledger.Member("tx", f.ids["teamadmin"])},
			"/api/teams/tx/gateway/keys/" + k.ID:                  {"teamadmin", ledger.Key(k.ID)},
		} {
			rev := f.holder(budget.id).Rev
			do := func(status int, code, what, body string) *httptest.ResponseRecorder {
				t.Helper()
				return f.wants(status, code, budget.who, "PUT", path+"/"+what, body)
			}
			v := f.budget(do(200, "", "limits", fmt.Sprintf(`{"rev":%d,"limits":{"month":700,"total":0},"models":["m"]}`, rev)))
			h := f.holder(budget.id)
			if h.Limits[ledger.Month] != 700 || len(h.Limits) != 2 || len(h.Models) != 1 || v.Rev != h.Rev || v.State != gatewayadmin.StateOpen || v.Limits[ledger.Month] != 700 {
				t.Errorf("%s: limits: %+v, answered %+v", path, h, v)
			}
			do(409, "gateway_conflict", "limits", fmt.Sprintf(`{"rev":%d,"limits":{}}`, rev))
			// A client that does not know the quotas leaves them as they are.
			do(400, "gateway_invalid", "limits", fmt.Sprintf(`{"rev":%d,"limits":{},"quotas":{"calls_hour":1}}`, v.Rev))
			// One that says quotas alone removes no limit by its silence.
			do(400, "gateway_invalid", "limits", fmt.Sprintf(`{"rev":%d,"quotas":{"calls_minute":1}}`, v.Rev))
			for _, c := range []struct {
				sent string
				want []gatewayadmin.GatewayQuotaView
			}{
				{`,"quotas":{"calls_minute":6,"searches_day":0}`, []gatewayadmin.GatewayQuotaView{{Quota: ledger.CallsPerMinute, Most: 6}, {Quota: ledger.SearchesPerDay}}},
				{``, []gatewayadmin.GatewayQuotaView{{Quota: ledger.CallsPerMinute, Most: 6}, {Quota: ledger.SearchesPerDay}}},
				{`,"quotas":{}`, []gatewayadmin.GatewayQuotaView{}},
			} {
				v = f.budget(do(200, "", "limits", fmt.Sprintf(`{"rev":%d,"limits":{"month":700,"total":0},"models":["m"]%s}`, v.Rev, c.sent)))
				for i := range v.Quotas {
					if v.Quotas[i].ResetsAt.IsZero() {
						t.Errorf("%s: %s starts again at no time", path, v.Quotas[i].Quota)
					}
					v.Quotas[i].ResetsAt = time.Time{}
				}
				if !slices.Equal(v.Quotas, c.want) || v.Quotas == nil {
					t.Errorf("%s: with %q the quotas are %+v, want %+v", path, c.sent, v.Quotas, c.want)
				}
			}
			rev = v.Rev - 1
			do(400, "gateway_invalid", "limits", fmt.Sprintf(`{"rev":%d,"limits":{"year":1}}`, v.Rev))

			month := v.Windows[2]
			if month.Period != ledger.Month || *month.Limit != 700 || *month.Available != 700 || month.ResetsAt == nil || v.Windows[1].Limit != nil {
				t.Errorf("%s: windows %+v", path, v.Windows)
			}
			top := func(rev int64, period, window string, amount int) string {
				return fmt.Sprintf(`{"rev":%d,"period":%q,"window":%q,"amount":%d}`, rev, period, window, amount)
			}
			do(409, "gateway_window_over", "top-up", top(v.Rev, "month", "m199901", 5))
			do(400, "gateway_invalid", "top-up", top(v.Rev, "week", v.Windows[1].Window, 5))
			do(400, "gateway_invalid", "top-up", top(v.Rev, "month", month.Window, -5))
			do(409, "gateway_conflict", "top-up", top(rev, "month", month.Window, 5))
			v = f.budget(do(200, "", "top-up", top(v.Rev, "month", month.Window, 50)))
			if got := v.Windows[2]; *got.Limit != 750 || got.TopUp != 50 || v.Limits[ledger.Month] != 700 {
				t.Errorf("%s: after the top-up: %+v", path, v)
			}

			seen := v.Rev
			v = f.budget(do(200, "", "pause", `{"paused":true}`))
			if v.State != gatewayadmin.StatePaused || len(v.Stops) != 1 || v.Stops[0].By != f.ids[budget.who] {
				t.Errorf("%s: paused: %+v", path, v)
			}
			do(409, "gateway_conflict", "pause", fmt.Sprintf(`{"paused":false,"rev":%d}`, seen))
			if v = f.budget(do(200, "", "pause", fmt.Sprintf(`{"paused":false,"rev":%d}`, v.Rev))); v.State != gatewayadmin.StateOpen {
				t.Errorf("%s: resumed: %+v", path, v)
			}
		}
	})
}

// Only what iterion has, and does not hold back, takes a budget.
func TestABudgetIsOpenedForWhoIsActiveInIterion(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		open := `{"rev":0,"limits":{}}`
		f.wants(409, "gateway_not_active", "root", "PUT", "/api/gateway/orgs/none/limits", open)
		f.wants(409, "gateway_not_active", "root", "PUT", "/api/gateway/orgs/none/pause", `{"paused":true}`)
		f.wants(404, "not_found", "root", "PUT", "/api/orgs/oy/gateway/teams/tx/limits", open)
		f.wants(404, "", "root", "PUT", "/api/orgs/none/gateway/teams/tx/limits", open)
		f.wants(404, "not_found", "root", "PUT", "/api/orgs/ox/gateway/teams/none/limits", open)
		f.wants(409, "gateway_not_active", "root", "PUT", "/api/teams/tx/gateway/members/"+f.ids["stranger"]+"/limits", open)
		seedOrg(t, f.a, "oz", "org-z")
		seedTeamInOrg(t, f.a, "tzz", "oz")
		if v := f.budget(f.wants(200, "", "root", "PUT", "/api/gateway/orgs/oz/limits", open)); v.State != gatewayadmin.StateOpen || v.Rev != 1 {
			t.Errorf("a new organization: %+v", v)
		}
		// A team's administrator does not open it: its organization does.
		f.wants(409, "gateway_not_open", "root", "PUT", "/api/teams/tzz/gateway/member-keys", `{"rev":0,"member_keys":true}`)
		f.wants(409, "gateway_not_open", "root", "PUT", "/api/teams/tzz/gateway/member-limits", `{"rev":0,"member_limits":{"month":1}}`)
		if h := f.holder(ledger.Team("tzz")); h.Rev != 0 {
			t.Errorf("a team was opened by its settings: %+v", h)
		}
		status := identity.TeamStatusSuspended
		_, err := f.a.authStore().PatchTeam(f.Context(), "tzz", identity.TeamPatch{Status: &status})
		f.ok(err)
		f.wants(409, "gateway_not_active", "root", "PUT", "/api/orgs/oz/gateway/teams/tzz/limits", open)
	})
}

// A key's secret is in the answer that issues it, and nowhere else.
func TestAGatewayKeyIsShownOnce(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		keys := "/api/teams/tx/gateway/keys"
		w := f.wants(200, "", "teamadmin", "POST", keys, `{"request":"r1","name":"ci","bot":"seki","limits":{"month":9},"quotas":{"calls_minute":6}}`)
		issued := policyResult[gatewayadmin.GatewayIssuedView](t, w)
		if w.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(issued.Secret, "itgw_") || issued.Key.Bot != "seki" || issued.Key.State != gatewayadmin.KeyActive || issued.Key.Budget.Limits[ledger.Month] != 9 || len(issued.Key.Budget.Quotas) != 1 || issued.Key.Budget.Quotas[0].Most != 6 {
			t.Errorf("issued %+v", issued.Key)
		}
		secrets := []string{issued.Secret}
		if w := f.wants(409, "gateway_key_exists", "teamadmin", "POST", keys, `{"request":"r1","name":"ci","bot":"seki"}`); !strings.Contains(w.Body.String(), issued.Key.ID) {
			t.Errorf("the key issued before is not named: %s", w.Body)
		}
		one := keys + "/" + issued.Key.ID
		f.wants(409, "gateway_conflict", "teamadmin", "POST", one+"/rotate", `{"rev":9}`)
		f.wants(400, "gateway_invalid", "teamadmin", "POST", one+"/rotate", `{"rev":1,"overlap_seconds":2592001}`)
		rotated := policyResult[gatewayadmin.GatewayIssuedView](t, f.wants(200, "", "teamadmin", "POST", one+"/rotate", `{"rev":1,"overlap_seconds":3600}`))
		if rotated.Secret == issued.Secret || rotated.Key.FormerUntil == nil || rotated.Key.Last4 == issued.Key.Last4 {
			t.Errorf("rotated %+v", rotated.Key)
		}
		secrets = append(secrets, rotated.Secret)
		ended := policyResult[gatewayadmin.GatewayKeyView](t, f.wants(200, "", "teamadmin", "POST", one+"/end-overlap", fmt.Sprintf(`{"rev":%d}`, rotated.Key.Rev)))
		if ended.FormerUntil != nil {
			t.Errorf("the former secret still works: %+v", ended)
		}
		end := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		edited := policyResult[gatewayadmin.GatewayKeyView](t, f.wants(200, "", "teamadmin", "PATCH", one, fmt.Sprintf(`{"rev":%d,"name":"nightly","expires_at":%q}`, ended.Rev, end)))
		if edited.Name != "nightly" || edited.ExpiresAt == nil || edited.ExpiresAt.Format(time.RFC3339) != end {
			t.Errorf("edited %+v", edited)
		}
		f.wants(400, "gateway_invalid", "teamadmin", "PATCH", one, fmt.Sprintf(`{"rev":%d,"name":" x"}`, edited.Rev))
		list := f.wants(200, "", "teamadmin", "GET", keys, "")
		if got := policyResult[gatewayadmin.GatewayKeysView](t, list).Keys; len(got) != 1 || got[0].ID != issued.Key.ID || got[0].Name != "nightly" {
			t.Errorf("listed %+v", got)
		}
		f.ok(f.gateway.Catalog.StopKey(f.Context(), issued.Key.ID, ledger.Mark{By: "ann", At: time.Now()}, false))
		disabled, err := f.gateway.Catalog.Key(f.Context(), issued.Key.ID)
		f.ok(err)
		f.wants(409, "gateway_key_disabled", "teamadmin", "POST", one+"/rotate", fmt.Sprintf(`{"rev":%d}`, disabled.Rev))
		revoked := policyResult[gatewayadmin.GatewayKeyView](t, f.wants(200, "", "teamadmin", "DELETE", one, ""))
		if revoked.State != gatewayadmin.KeyRevoked {
			t.Errorf("revoked %+v", revoked)
		}
		f.wants(409, "gateway_key_revoked", "teamadmin", "POST", one+"/rotate", fmt.Sprintf(`{"rev":%d}`, revoked.Rev))
		f.wants(404, "not_found", "teamadmin", "PATCH", keys+"/k9", `{"rev":1}`)
		other, _ := f.key("ty", "", "r1")
		f.wants(404, "not_found", "root", "PATCH", keys+"/"+other.ID, `{"rev":1}`)

		// Neither the secrets nor what the catalog knows them by.
		all := list.Body.String()
		for _, action := range []string{"key_create", "key_rotate", "key_end_overlap", "key_edit", "key_revoke"} {
			rows := f.rows("tx", "llm_gateway."+action)
			if len(rows) == 0 || rows[0].ActorID != f.ids["teamadmin"] {
				t.Errorf("%s has no row of who did it: %+v", action, rows)
			}
			raw, err := json.Marshal(rows)
			f.ok(err)
			all += string(raw)
		}
		for _, secret := range secrets {
			sum, _ := catalog.SecretDigest(secret)
			if strings.Contains(all, secret) || strings.Contains(all, sum) {
				t.Error("a secret, or its digest, is in a list or in the audit")
			}
		}
		if !strings.Contains(all, issued.Key.ID) {
			t.Error("no row names the key that was issued")
		}
	})
}

// A member has their own keys, if the team lets them, and nothing of the others'.
func TestAMemberIssuesTheirOwnKeyWhenTheTeamLetsThem(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		keys, own := "/api/teams/tx/gateway/keys", `{"request":"r1","name":"mine"}`
		f.wants(403, "gateway_member_keys_off", "member", "POST", keys, own)
		rev := f.holder(ledger.Team("tx")).Rev
		f.wants(200, "", "teamadmin", "PUT", "/api/teams/tx/gateway/member-keys", fmt.Sprintf(`{"rev":%d,"member_keys":true}`, rev))
		if h := f.holder(ledger.Team("tx")); !h.MemberKeys || h.Limits[ledger.Month] != 1e6 {
			t.Fatalf("the team's settings are %+v", h.Settings)
		}
		// Its organization's gestures leave the team's own choice.
		f.wants(200, "", "orgadmin", "PUT", "/api/orgs/ox/gateway/teams/tx/limits", fmt.Sprintf(`{"rev":%d,"limits":{"month":5}}`, rev+1))
		if h := f.holder(ledger.Team("tx")); !h.MemberKeys {
			t.Error("a change of the team's limits took its members' keys away")
		}
		for _, body := range []string{
			`{"request":"r2","member":"` + f.ids["teamadmin"] + `"}`, `{"request":"r2","bot":"seki"}`,
			`{"request":"r2","limits":{"month":1}}`, `{"request":"r2","models":["m"]}`, `{"request":"r2","quotas":{"calls_minute":1}}`,
		} {
			f.wants(403, "gateway_admin_required", "member", "POST", keys, body)
		}
		f.wants(403, "gateway_admin_required", "viewer", "POST", keys, own)
		mine := policyResult[gatewayadmin.GatewayIssuedView](t, f.wants(200, "", "member", "POST", keys, own))
		if mine.Key.Member != f.ids["member"] || mine.Key.CreatedBy != f.ids["member"] {
			t.Errorf("issued %+v", mine.Key)
		}
		theirs, _ := f.key("tx", f.ids["teamadmin"], "r3")
		team, _ := f.key("tx", "", "r4")
		for _, k := range []string{theirs.ID, team.ID} {
			f.wants(404, "not_found", "member", "DELETE", keys+"/"+k, "")
			f.wants(404, "not_found", "member", "POST", keys+"/"+k+"/rotate", `{"rev":1}`)
		}
		one := keys + "/" + mine.Key.ID
		f.wants(403, "gateway_admin_required", "member", "PUT", one+"/limits", `{"rev":1,"limits":{}}`)
		f.wants(403, "gateway_admin_required", "member", "PATCH", one, `{"rev":1,"name":"x"}`)
		f.wants(200, "", "member", "POST", one+"/rotate", `{"rev":1}`)

		view := policyResult[gatewayadmin.GatewayMyView](t, f.wants(200, "", "member", "GET", "/api/me/gateway", ""))
		if len(view.Teams) != 1 || view.Teams[0].TeamID != "tx" || !view.Teams[0].MemberKeys || len(view.Teams[0].Keys) != 1 || view.Teams[0].Keys[0].ID != mine.Key.ID || view.Teams[0].Budget.Limits[ledger.Month] != 1e6 {
			t.Errorf("the member reads %+v", view)
		}
		if v := policyResult[gatewayadmin.GatewayMyView](t, f.wants(200, "", "outsider", "GET", "/api/me/gateway", "")); len(v.Teams) != 0 {
			t.Errorf("the outsider reads %+v", v)
		}
		f.wants(200, "", "member", "DELETE", one, "")
	})
}

// A team says what its new members start with. Nobody else's limits move, and the
// organization's own gestures leave it.
func TestANewMemberStartsWithTheLimitsOfTheTeam(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		const url = "/api/teams/tx/gateway/member-limits"
		team, limits := ledger.Team("tx"), map[ledger.Period]ledger.Micros{ledger.Month: 50e6, ledger.Day: 0}
		rev := f.holder(team).Rev
		f.wants(400, "gateway_invalid", "teamadmin", "PUT", url, fmt.Sprintf(`{"rev":%d,"member_limits":{"year":1}}`, rev))
		f.wants(400, "gateway_invalid", "teamadmin", "PUT", url, fmt.Sprintf(`{"rev":%d,"member_quotas":{"searches_day":1}}`, rev))
		f.wants(409, "gateway_conflict", "teamadmin", "PUT", url, fmt.Sprintf(`{"rev":%d,"member_limits":{"month":1}}`, rev+7))
		f.wants(200, "", "teamadmin", "PUT", url, fmt.Sprintf(`{"rev":%d,"member_limits":{"month":50000000,"day":0},"member_quotas":{"searches_day":40}}`, rev))
		if rows := f.rows("tx", "llm_gateway.member_limits"); len(rows) != 1 || rows[0].ActorID != f.ids["teamadmin"] || !strings.Contains(fmt.Sprint(rows[0].Meta["asked"]), "member_quotas:map[searches_day:40]") {
			t.Errorf("the audit has %+v", rows)
		}
		f.wants(200, "", "orgadmin", "PUT", "/api/orgs/ox/gateway/teams/tx/limits", fmt.Sprintf(`{"rev":%d,"limits":{"month":5}}`, rev+1))
		quotas := map[ledger.Quota]int64{ledger.SearchesPerDay: 40}
		if h := f.holder(team); !maps.Equal(h.MemberLimits, limits) || !maps.Equal(h.MemberQuotas, quotas) || h.Limits[ledger.Month] != 5 {
			t.Fatalf("the team's settings are %+v", h.Settings)
		}

		read := func() (gatewayadmin.GatewayTeamView, map[string]gatewayadmin.GatewayBudgetView) {
			v := policyResult[gatewayadmin.GatewayTeamView](t, f.wants(200, "", "teamadmin", "GET", "/api/teams/tx/gateway", ""))
			budgets := map[string]gatewayadmin.GatewayBudgetView{}
			for _, m := range v.Members {
				budgets[m.UserID] = m.Budget
			}
			return v, budgets
		}
		v, before := read()
		if !maps.Equal(v.MemberLimits, limits) || !maps.Equal(v.MemberQuotas, quotas) {
			t.Errorf("the team reads %v for its new members", v.MemberLimits)
		}
		// The one who has a budget keeps it; the other is told what theirs will be.
		if b := before[f.ids["member"]]; b.State != gatewayadmin.StateOpen || b.Limits[ledger.Month] != 1e6 {
			t.Errorf("the member who had a budget has %+v", b)
		}
		if b := before[f.ids["viewer"]]; b.State != gatewayadmin.StateUnopened || b.Rev != 0 || !maps.Equal(b.Limits, limits) || len(b.Quotas) != 1 || b.Quotas[0].Most != 40 {
			t.Errorf("the member to come reads %+v", b)
		}
		// A pause of somebody who had nothing opens nothing, and its answer says the same.
		pause := "/api/teams/tx/gateway/members/" + f.ids["viewer"] + "/pause"
		if b := f.budget(f.wants(200, "", "teamadmin", "PUT", pause, `{"paused":true}`)); b.State != gatewayadmin.StateUnopened || !maps.Equal(b.Limits, limits) {
			t.Errorf("the answer of a pause is %+v", b)
		} else {
			f.wants(200, "", "teamadmin", "PUT", pause, fmt.Sprintf(`{"paused":false,"rev":%d}`, b.Rev))
		}
		mine := policyResult[gatewayadmin.GatewayMyView](t, f.wants(200, "", "viewer", "GET", "/api/me/gateway", ""))
		if len(mine.Teams) != 1 || mine.Teams[0].Budget.State != gatewayadmin.StateUnopened || !maps.Equal(mine.Teams[0].Budget.Limits, limits) {
			t.Errorf("the member to come reads of theirs %+v", mine.Teams)
		}
		f.wants(200, "", "teamadmin", "POST", "/api/teams/tx/gateway/keys", `{"request":"r1","name":"n","member":"`+f.ids["viewer"]+`"}`)
		if h := f.holder(ledger.Member("tx", f.ids["viewer"])); !maps.Equal(h.Limits, limits) || !maps.Equal(h.Quotas, quotas) || len(h.MemberLimits)+len(h.MemberQuotas) != 0 {
			t.Errorf("the new member starts with %+v", h.Settings)
		}
		// Taken away, it leaves everybody where they are.
		f.wants(200, "", "teamadmin", "PUT", url, fmt.Sprintf(`{"rev":%d,"member_limits":{}}`, rev+2))
		if h := f.holder(team); !maps.Equal(h.MemberQuotas, quotas) {
			t.Errorf("a client that does not know the quotas left %v", h.MemberQuotas)
		}
		f.wants(200, "", "teamadmin", "PUT", url, fmt.Sprintf(`{"rev":%d,"member_limits":{},"member_quotas":{}}`, rev+3))
		if v, after := read(); len(v.MemberQuotas) != 0 || v.MemberLimits == nil || len(v.MemberLimits) != 0 || !maps.Equal(after[f.ids["viewer"]].Limits, limits) {
			t.Errorf("without a default, the team reads %v and its member %+v", v.MemberLimits, after[f.ids["viewer"]])
		}
	})
}

// The views tell each level what is under it, and of what is above only whether it
// lets a call leave.
func TestTheViewsOfEachLevel(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		f.wants(200, "", "root", "PUT", "/api/gateway/pause", `{"paused":true}`)
		all := policyResult[gatewayadmin.GatewayPlatformView](t, f.wants(200, "", "platform", "GET", "/api/gateway", ""))
		if all.Budget.State != gatewayadmin.StatePaused || len(all.Orgs) != 2 || all.Orgs[0].OrgID != "ox" || all.Orgs[0].Name != "ox" || all.Orgs[0].Budget.State != gatewayadmin.StateOpen || all.Next != "" {
			t.Errorf("the platform reads %+v", all)
		}
		org := policyResult[gatewayadmin.GatewayOrgView](t, f.wants(200, "", "orggateway", "GET", "/api/orgs/ox/gateway", ""))
		if org.Above.Platform != gatewayadmin.StatePaused || org.Budget.State != gatewayadmin.StateOpen || len(org.Teams) != 2 {
			t.Errorf("the organization reads %+v", org)
		}
		team := policyResult[gatewayadmin.GatewayTeamView](t, f.wants(200, "", "teamadmin", "GET", "/api/teams/tx/gateway", ""))
		states := map[string]string{}
		for _, m := range team.Members {
			states[m.UserID] = m.Budget.State
		}
		if team.Above != (gatewayadmin.GatewayAbove{Platform: gatewayadmin.StatePaused, Org: gatewayadmin.StateOpen}) || team.OrgID != "ox" || states[f.ids["member"]] != gatewayadmin.StateOpen || states[f.ids["viewer"]] != gatewayadmin.StateUnopened {
			t.Errorf("the team reads %+v", team)
		}
		// One above that has nothing left says so, and not how much it had.
		f.wants(200, "", "root", "PUT", "/api/gateway/pause", fmt.Sprintf(`{"paused":false,"rev":%d}`, all.Budget.Rev))
		above := func(who, path string) (out gatewayadmin.GatewayAbove) {
			w := f.wants(200, "", who, "GET", path, "")
			if path == "/api/me/gateway" {
				return policyResult[gatewayadmin.GatewayMyView](t, w).Teams[0].Above
			}
			return policyResult[struct{ Above gatewayadmin.GatewayAbove }](t, w).Above
		}
		const open, out = gatewayadmin.StateOpen, gatewayadmin.StateExhausted
		for id, want := range map[ledger.HolderID]gatewayadmin.GatewayAbove{
			ledger.Global: {Platform: out, Org: open, Team: open}, ledger.Org("ox"): {Platform: open, Org: out, Team: open}, ledger.Team("tx"): {Platform: open, Org: open, Team: out},
		} {
			h := f.holder(id)
			spent := h.Settings
			spent.Limits = map[ledger.Period]ledger.Micros{ledger.Day: 0}
			f.ok(f.books.Configure(f.Context(), id, h.Rev, spent))
			if got := above("member", "/api/me/gateway"); got != want {
				t.Errorf("with nothing left for %s, the member reads %+v", id, got)
			}
			if got := above("teamadmin", "/api/teams/tx/gateway"); got.Platform != want.Platform || got.Org != want.Org {
				t.Errorf("with nothing left for %s, the team reads %+v", id, got)
			}
			if got := above("orgadmin", "/api/orgs/ox/gateway"); got.Platform != want.Platform {
				t.Errorf("with nothing left for %s, the organization reads %+v", id, got)
			}
			f.ok(f.books.Configure(f.Context(), id, h.Rev+1, h.Settings))
		}
		// A token bound to a team reads no other through its organization.
		w := f.ask(f.mint(f.bearers["orgadmin"], "tx").Token, "GET", "/api/orgs/ox/gateway", "")
		if v := policyResult[gatewayadmin.GatewayOrgView](t, w); w.Code != 200 || len(v.Teams) != 1 || v.Teams[0].TeamID != "tx" {
			t.Errorf("a bound token reads %d %+v", w.Code, v)
		}
		if w := f.ask(f.mint(f.bearers["orgadmin"], "tx").Token, "PUT", "/api/orgs/ox/gateway/teams/tz/pause", `{"paused":true}`); w.Code != 404 {
			t.Errorf("a bound token paused another team: %d %s", w.Code, w.Body)
		}
	})
}

// Who decides first on a member may not know what the team gives its new members:
// what the request does not say stays, and the audit says what it does.
func TestAFirstDecisionOnAMemberStartsFromTheTeams(t *testing.T) {
	for name, c := range map[string]struct {
		quotas string
		paused bool
		want   map[ledger.Quota]int64
	}{
		"a client that does not know the quotas": {"", false, map[ledger.Quota]int64{ledger.CallsPerMinute: 30}},
		"the same, on a member paused before":    {"", true, map[ledger.Quota]int64{ledger.CallsPerMinute: 30}},
		"one that removes them":                  {`,"quotas":{}`, false, nil},
		"one that says others":                   {`,"quotas":{"searches_day":2}`, true, map[ledger.Quota]int64{ledger.SearchesPerDay: 2}},
	} {
		t.Run(name, func(t *testing.T) {
			gatewayScenario(t, func(f *gatewayFixture) {
				team, member := f.holder(ledger.Team("tx")), ledger.Member("tx", f.ids["viewer"])
				f.wants(200, "", "teamadmin", "PUT", "/api/teams/tx/gateway/member-limits", fmt.Sprintf(`{"rev":%d,"member_limits":{"month":50,"day":9},"member_quotas":{"calls_minute":30}}`, team.Rev))
				one := "/api/teams/tx/gateway/members/" + f.ids["viewer"]
				if c.paused {
					f.wants(200, "", "teamadmin", "PUT", one+"/pause", `{"rev":0,"paused":true}`)
				}
				f.wants(200, "", "teamadmin", "PUT", one+"/limits", fmt.Sprintf(`{"rev":%d,"limits":{"month":60}%s}`, f.holder(member).Rev, c.quotas))
				if h := f.holder(member); !maps.Equal(h.Quotas, c.want) || !maps.Equal(h.Limits, map[ledger.Period]ledger.Micros{ledger.Month: 60}) {
					t.Errorf("the member starts with %+v", h.Settings)
				}
				if rows := f.rows("tx", "llm_gateway.limits"); len(rows) != 1 || strings.Contains(fmt.Sprint(rows[0].Meta["asked"]), "quotas:") != (c.quotas != "") {
					t.Errorf("the audit has %+v", rows)
				}
			})
		})
	}
}

// The platform's list of organizations goes a page at a time.
func TestTheOrganizationsOfTheGatewayComeInPages(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		for i := range gatewayPage {
			f.ok(f.books.Configure(f.Context(), ledger.Org(fmt.Sprintf("p%03d", i)), 0, ledger.Settings{}))
		}
		seen := map[string]bool{}
		for after := ""; ; {
			v := policyResult[gatewayadmin.GatewayPlatformView](t, f.wants(200, "", "root", "GET", "/api/gateway?after="+after, ""))
			for _, o := range v.Orgs {
				if seen[o.OrgID] {
					t.Fatalf("%s twice", o.OrgID)
				}
				seen[o.OrgID] = true
			}
			if after = v.Next; after == "" {
				break
			}
		}
		if len(seen) != gatewayPage+2 {
			t.Errorf("%d organizations", len(seen))
		}
	})
}

// A member's own keys come a page at a time, like their team's.
func TestTheKeysOfAMemberComeInPages(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		for i := range gatewayPage + 1 {
			f.key("tx", f.ids["member"], fmt.Sprintf("r%d", i))
		}
		f.key("tx", f.ids["teamadmin"], "other")
		seedTeamGrant(t, f.a, f.ids["member"], "tz", identity.RoleMember)
		seen := map[string]bool{}
		for path := "/api/me/gateway"; path != ""; {
			v := policyResult[gatewayadmin.GatewayMyView](t, f.wants(200, "", "member", "GET", path, ""))
			if want := 2 - min(1, len(seen)); len(v.Teams) != want {
				t.Fatalf("%s: %d teams", path, len(v.Teams))
			}
			path = ""
			for _, team := range v.Teams {
				if len(team.Keys) > gatewayPage || team.TeamID != "tx" && len(team.Keys) > 0 {
					t.Fatalf("team %s has %d keys", team.TeamID, len(team.Keys))
				}
				for _, k := range team.Keys {
					seen[k.ID] = true
				}
				if team.Next != "" {
					path = "/api/me/gateway?team_id=" + team.TeamID + "&after=" + team.Next
				}
			}
		}
		if len(seen) != gatewayPage+1 {
			t.Errorf("%d keys", len(seen))
		}
	})
}

// An administrator who loses their right between the request and the write writes
// nothing: the right is read once more right before.
func TestTheRightIsReadAgainRightBeforeTheWrite(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		for name, c := range map[string]struct {
			who, path string
			loses     func() error
		}{
			"the platform's role": {"platform", "/api/gateway/pause", func() error {
				no := false
				_, err := f.b.authStore().PatchUser(f.Context(), f.ids["platform"], identity.UserPatch{GatewayAdmin: &no})
				return err
			}},
			"an organization's role": {"orggateway", "/api/orgs/ox/gateway/teams/tx/pause", func() error {
				return f.b.authStore().SetOrgGatewayAdmin(f.Context(), f.ids["orggateway"], "ox", false)
			}},
			"the membership": {"orgadmin", "/api/orgs/ox/gateway/teams/tx/pause", func() error {
				return f.b.authStore().DeleteOrgMembership(f.Context(), f.ids["orgadmin"], "ox")
			}},
		} {
			lost := false
			f.books.reading = func() {
				if !lost {
					lost = true
					f.ok(c.loses())
				}
			}
			w := f.ask(f.bearers[c.who], "PUT", c.path, `{"paused":true}`)
			f.books.reading = nil
			if !lost || w.Code != 403 {
				t.Errorf("%s was lost (%v), answered %d %s", name, lost, w.Code, w.Body)
			}
			for _, id := range []ledger.HolderID{ledger.Global, ledger.Team("tx")} {
				if h := f.holder(id); len(h.Stops) > 0 {
					t.Errorf("%s was lost, and %s is paused", name, id)
				}
			}
		}
	})
}

// An iterion that keeps no records of second factors asks the right twice too.
func TestTheGatewayWithoutSecondFactors(t *testing.T) {
	books := &hookedLedger{Store: ledger.NewMemory()}
	led, err := ledger.New(books, ledger.Options{Location: time.UTC})
	if err != nil {
		t.Fatal(err)
	}
	admin := &gatewayadmin.Admin{Ledger: books, Books: led, Catalog: catalog.NewMemory(), Feeds: pricefeed.NewMemoryConfigStore(), Usage: usage.NewMemory(books, led.Kept(), time.UTC), Log: iterlog.Nop()}
	link := gatewayadmin.LinkForTest(admin, platformcfg.LLMGatewayMark{Store: platformcfg.NewMemoryStore[platformcfg.LLMGateway]()})
	f := newAuthRouteFixtureWith(t, func(c *Config) { c.LLMGateway = link })
	admin.Directory = gatewayadmin.Identities{Store: f.ids}
	if f.svc.RecordsEnabled() {
		t.Fatal("this iterion has records")
	}
	pause := func() int {
		r := httptest.NewRequestWithContext(t.Context(), "PUT", "/api/orgs/o1/gateway/teams/ta/pause", strings.NewReader(`{"paused":true}`))
		r.Header.Set("Authorization", "Bearer "+f.user.AccessToken)
		w := httptest.NewRecorder()
		f.s.authMiddleware(f.s.mux).ServeHTTP(w, r)
		return w.Code
	}
	books.reading = func() {
		books.reading = nil
		if err := f.ids.DeleteOrgMembership(t.Context(), f.user.User.ID, "o1"); err != nil {
			t.Error(err)
		}
	}
	if got := pause(); got != http.StatusForbidden {
		t.Errorf("the right was lost before the write: %d", got)
	}
	if h, err := books.Holders(t.Context(), []ledger.HolderID{ledger.Team("ta")}); err != nil || len(h) != 0 {
		t.Errorf("it wrote %+v, %v", h, err)
	}
	grantOrgTree(t, f.s, f.user.User.ID)
	if got := pause(); got != http.StatusOK {
		t.Errorf("an administrator: %d", got)
	}
	// Nor does it let a token, or anybody but a super-admin, give the role.
	for _, c := range []struct {
		actor auth.Identity
		gives bool
	}{
		{auth.Identity{UserID: "root", Credential: auth.CredentialAccessToken}, false},
		{auth.Identity{UserID: "root", Credential: auth.CredentialPAT, IsSuperAdmin: true}, false},
		{auth.Identity{UserID: "root", Credential: auth.CredentialAccessToken, IsSuperAdmin: true}, true},
	} {
		_, err := f.svc.SetGatewayAdmin(t.Context(), c.actor, f.user.User, "", true)
		if (err == nil) != c.gives {
			t.Errorf("%+v: %v", c.actor, err)
		}
		if u, err := f.ids.GetUser(t.Context(), f.user.User.ID); err != nil || u.GatewayAdmin != c.gives {
			t.Errorf("%+v: the role is given: %v, %v", c.actor, u.GatewayAdmin, err)
		}
	}
}

// The role is a super-admin's to give, from a session, and ends with what it was
// given for.
func TestTheRoleThatAdministersTheGateway(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		member := "/api/admin/users/" + f.ids["member"] + "/gateway-admin"
		orgs, all := "/api/orgs/ox/gateway", "/api/gateway"
		f.wants(403, "gateway_admin_required", "member", "GET", orgs, "")
		f.wants(404, "not_a_member", "root", "PUT", member+"?org_id=oy", "")
		f.wants(204, "", "root", "PUT", member+"?org_id=ox", "")
		f.wants(200, "", "member", "GET", orgs, "")
		f.wants(403, "gateway_admin_required", "member", "GET", all, "")
		f.wants(404, "not_found", "member", "GET", "/api/orgs/oy/gateway", "")
		// Its organization's budget is not its own to raise, and it gives no other role.
		f.wants(403, "gateway_admin_required", "member", "PUT", "/api/gateway/orgs/ox/limits", `{"rev":1,"limits":{}}`)
		for _, path := range []string{"/api/admin/users", "/api/admin/orgs", "/api/admin/orgs/ox"} {
			if w := f.ask(f.bearers["platform"], "GET", path, ""); w.Code != 403 {
				t.Errorf("the gateway's administrator reads %s: %d", path, w.Code)
			}
		}
		if w := f.ask(f.bearers["member"], "PATCH", "/api/orgs/ox/members/"+f.ids["viewer"], `{"role":"admin"}`); w.Code != 403 {
			t.Errorf("the gateway's administrator changes a member: %d", w.Code)
		}
		if w := f.ask(f.mint(f.bearers["root"], "tx").Token, "PUT", member, ""); w.Code != 403 {
			t.Errorf("a personal token gave the role: %d %s", w.Code, w.Body)
		}
		// A change of role in the organization keeps it. Leaving ends it, for good.
		f.wants(200, "", "root", "PATCH", "/api/orgs/ox/members/"+f.ids["member"], `{"role":"admin"}`)
		f.wants(200, "", "root", "PATCH", "/api/orgs/ox/members/"+f.ids["member"], `{"role":"member"}`)
		f.wants(200, "", "member", "GET", orgs, "")
		f.ok(f.a.authStore().DeleteOrgMembership(f.Context(), f.ids["member"], "ox"))
		if w := f.ask(f.bearers["member"], "GET", orgs, ""); w.Code != 404 && w.Code != 403 {
			t.Errorf("the role outlived the membership: %d", w.Code)
		}
		seedOrgRow(t, f.a, f.ids["member"], "ox", identity.OrgRoleMember)
		f.wants(403, "gateway_admin_required", "member", "GET", orgs, "")

		f.wants(204, "", "root", "PUT", member, "")
		f.wants(200, "", "member", "GET", all, "")
		// It takes no team.
		f.wants(204, "", "root", "PUT", "/api/admin/users/"+f.ids["outsider"]+"/gateway-admin", "")
		f.wants(200, "", "outsider", "GET", all, "")
		f.wants(204, "", "root", "DELETE", member, "")
		f.wants(403, "gateway_admin_required", "member", "GET", all, "")
		for _, action := range []string{"admin_granted", "admin_revoked"} {
			if rows := f.rows("", "llm_gateway."+action); len(rows) == 0 || rows[0].TargetID != f.ids["member"] {
				t.Errorf("%s: %+v", action, rows)
			}
		}
		if rows := f.rows("ox", "llm_gateway.admin_granted"); len(rows) != 1 {
			t.Errorf("the organization reads %+v", rows)
		}
	})
}

// The role answers one question: may this account administer the gateway there. For
// every other right, whoever has it is who they were without it.
func TestTheGatewaysRoleGivesNoOtherRight(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		ctx, svc := f.Context(), f.a.authSvc
		grants := []string{"", mfa.Manage, mfa.ManageOrg, mfa.View, mfa.Participate, mfa.Own, mfa.PinnedMember, mfa.EditConfig, mfa.EditBots, mfa.AcceptInvitation, mfa.RequirePlatform, mfa.ManageGateway}
		scopes := []mfa.Scope{mfa.PlatformScope()}
		for org, team := range map[string]string{"ox": "tx", "oy": "ty"} {
			scopes = append(scopes, mfa.ScopeForOrg(org), mfa.ScopeForTeam(org, team))
		}
		rights := func(who string) map[string]bool {
			id, err := f.a.signer.Verify(f.login(who))
			f.ok(err)
			has := map[string]bool{}
			for _, grant := range grants {
				for _, at := range scopes {
					err := svc.GatewayRight(ctx, id, at, grant)
					if err != nil && !errors.Is(err, auth.ErrNotDerivable) {
						t.Fatalf("%s for %q at %+v: %v", who, grant, at, err)
					}
					if err == nil {
						has[fmt.Sprintf("%s at %s", grant, at.PolicyKey())] = true
					}
				}
			}
			return has
		}
		no := false
		for who, c := range map[string]struct {
			gains []string
			take  func() error
		}{
			"platform": {[]string{"manage_gateway at platform", "manage_gateway at org:ox", "manage_gateway at team:tx", "manage_gateway at org:oy", "manage_gateway at team:ty"}, func() error {
				_, err := f.a.authStore().PatchUser(ctx, f.ids["platform"], identity.UserPatch{GatewayAdmin: &no})
				return err
			}},
			"orggateway": {[]string{"manage_gateway at org:ox", "manage_gateway at team:tx"}, func() error {
				return f.a.authStore().SetOrgGatewayAdmin(ctx, f.ids["orggateway"], "ox", false)
			}},
		} {
			with := rights(who)
			f.ok(c.take())
			without := rights(who)
			for _, right := range c.gains {
				if !with[right] || without[right] {
					t.Errorf("%s: %s with the role %v, without it %v", who, right, with[right], without[right])
				}
				delete(with, right)
			}
			if !maps.Equal(with, without) || len(without) == 0 {
				t.Errorf("%s has %v, and without the role %v", who, with, without)
			}
		}
		// Only a session and a personal token have an account's rights. A workstation
		// without accounts has its own flag.
		root := f.ids["root"]
		for _, c := range []struct {
			id  auth.Identity
			has bool
		}{
			{auth.Identity{UserID: root, IsSuperAdmin: true, Credential: auth.CredentialAccessToken}, true},
			{auth.Identity{UserID: root, IsSuperAdmin: true, Credential: auth.CredentialPAT}, true},
			{auth.Identity{UserID: root, IsSuperAdmin: true, Credential: auth.CredentialWSTicket}, false},
			{auth.Identity{UserID: root, IsSuperAdmin: true}, false},
			{auth.Identity{IsSuperAdmin: true, Credential: auth.CredentialDevMode}, true},
			{auth.Identity{Credential: auth.CredentialDevMode}, false},
		} {
			if err := svc.GatewayRight(ctx, c.id, mfa.PlatformScope(), mfa.ManageGateway); (err == nil) != c.has {
				t.Errorf("%+v: %v", c.id, err)
			}
		}
		// An account that is disabled has none, whatever its session says.
		id, err := f.a.signer.Verify(f.bearers["orgadmin"])
		f.ok(err)
		f.ok(svc.GatewayRight(ctx, id, mfa.ScopeForOrg("ox"), mfa.ManageGateway))
		status := identity.UserStatusDisabled
		_, err = f.a.authStore().PatchUser(ctx, f.ids["orgadmin"], identity.UserPatch{Status: &status})
		f.ok(err)
		if err := svc.GatewayRight(ctx, id, mfa.ScopeForOrg("ox"), mfa.ManageGateway); !errors.Is(err, auth.ErrNotDerivable) {
			t.Errorf("a disabled account: %v", err)
		}
	})
}

// Whoever administers the gateway owes for each gesture the second factor that the
// same gesture elsewhere at this level owes.
func TestAGestureOnTheGatewayOwesASecondFactor(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}},"categories":{"platform":{"minimum":"aal2"},"org_settings":{"minimum":"aal2"},"credentials":{"minimum":"aal2"}}}`)
		armStoredRoutes(f.policyFixture)
		before := f.everything()
		for _, c := range []struct{ who, path, category string }{
			{"platform", "/api/gateway/pause", "platform"},
			{"platform", "/api/gateway/providers", "platform"},
			{"platform", "/api/gateway/models/enabled", "platform"},
			{"platform", "/api/orgs/ox/gateway/teams/tx/pause", "platform"},
			{"orggateway", "/api/orgs/ox/gateway/teams/tx/pause", "org_settings"},
			{"teamadmin", "/api/teams/tx/gateway/members/" + f.ids["member"] + "/pause", "credentials"},
		} {
			w := f.ask(f.bearers[c.who], "PUT", c.path, `{"paused":true,"id":"scw","name":"mistral/deep:v4"}`)
			var step struct {
				Code     string `json:"error_code"`
				Category string `json:"category"`
			}
			f.ok(json.Unmarshal(w.Body.Bytes(), &step))
			if w.Code != 403 || step.Code != "step_up_required" || step.Category != c.category {
				t.Errorf("%s by %s: %d %s, want a proof for %s", c.path, c.who, w.Code, w.Body, c.category)
			}
		}
		if !reflect.DeepEqual(before, f.everything()) {
			t.Error("a gesture without its second factor changed the gateway")
		}
	})
}

// Whoever administers the gateway owes, on every request, the second factor of the
// role they stand in for: a super-admin's over the platform, an administrator's in
// an organization.
func TestTheGatewaysRoleOwesTheSecondFactorOfTheRoleItStandsInFor(t *testing.T) {
	paths := map[string]string{"platform": "/api/gateway", "org": "/api/orgs/ox/gateway", "team": "/api/teams/tx/gateway"}
	owes := func(f *gatewayFixture, who, level string, restricted bool) {
		f.Helper()
		if restricted {
			f.wants(403, "restricted_session", who, "GET", paths[level], "")
			return
		}
		f.wants(200, "", who, "GET", paths[level], "")
	}
	gatewayScenario(t, func(f *gatewayFixture) {
		login, err := f.a.authSvc.Login(f.Context(), "platform@example.test", fixturePassword, "ua", "ip")
		f.ok(err)
		f.admin = f.enrollAccount(f.admin, false) // who writes the policy
		f.put(policyPlatform, `{"grace_seconds":0}`)
		armStoredRoutes(f.policyFixture)
		owes(f, "platform", "platform", true)
		owes(f, "platform", "org", true)
		owes(f, "orggateway", "org", false)
		owes(f, "orgadmin", "org", false)
		full := f.enrollAccount(login, true)
		f.bearers["platform"] = full.AccessToken
		owes(f, "platform", "platform", false)
		f.wants(200, "", "platform", "PUT", "/api/orgs/ox/gateway/teams/tx/pause", `{"paused":true}`)

		// Its proof stops counting: the session is asked for another there, and
		// stands once it is given.
		_, current := f.addTOTP(f.b, full, false, mfa.TransportClassical)
		f.put(policyPlatform, `{"grace_seconds":0,"broken":["symmetric_legacy"]}`)
		time.Sleep(time.Minute)
		pending := policyResult[stepUpResponse](t, f.wants(403, "step_up_required", "platform", "GET", paths["platform"], ""))
		if pending.Challenge == nil {
			t.Fatal("no challenge")
		}
		got := policyResult[AuthSessionResponse](t, f.do(f.a, full.AccessToken, "POST", stepUpVerify, stepBody(t, *pending.Challenge, mfa.KindTOTP, current()), 200))
		f.bearers["platform"] = got.AccessToken
		owes(f, "platform", "platform", false)
	})
	gatewayScenario(t, func(f *gatewayFixture) {
		f.put(policyPlatform, `{"grace_seconds":0,"roles":{"super_admin":{"required":false}}}`)
		f.put("/api/orgs/ox/mfa/policy", `{"roles":{"org:admin":{"required":true,"minimum":"aal2"}}}`)
		armStoredRoutes(f.policyFixture)
		owes(f, "orggateway", "org", true)
		owes(f, "orgadmin", "org", true)
		owes(f, "teamadmin", "team", false)
		owes(f, "platform", "org", false)

		// Over the platform, the platform's policy judges: not the one of the
		// organization where the session is.
		in := policyResult[AuthSessionResponse](t, f.wants(200, "", "platform", "POST", "/api/auth/me/team/ty", ""))
		f.bearers["platform"] = in.AccessToken
		f.put("/api/orgs/oy/mfa/policy", `{"roles":{"org:member":{"required":true,"minimum":"aal2"}}}`)
		owes(f, "platform", "platform", false)
		f.wants(403, "restricted_session", "platform", "GET", "/api/orgs/oy/gateway", "")
	})
}

// The audit has each gesture, with what was there before it.
func TestTheAuditOfABudgetSaysWhatChanged(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		f.wants(200, "", "platform", "PUT", "/api/gateway/orgs/ox/limits", `{"rev":1,"limits":{"month":42}}`)
		f.wants(200, "", "orgadmin", "PUT", "/api/orgs/ox/gateway/teams/tx/limits", `{"rev":1,"limits":{"month":43}}`)
		for tenant, want := range map[string]struct{ who, target, asked string }{
			"":   {"platform", "org:ox", "42"},
			"ox": {"orgadmin", "team:tx", "43"},
		} {
			rows := f.rows(tenant, "llm_gateway.limits")
			if len(rows) != 1 || rows[0].ActorID != f.ids[want.who] || rows[0].TargetID != want.target {
				t.Fatalf("rows of %q: %+v", tenant, rows)
			}
			before, asked := fmt.Sprint(rows[0].Meta["before"]), fmt.Sprint(rows[0].Meta["asked"])
			if !strings.Contains(before, "month:1000000") || !strings.Contains(asked, "month:"+want.asked) {
				t.Errorf("before %s, asked %s", before, asked)
			}
		}
		// A refusal changed nothing, and has none.
		f.wants(409, "gateway_conflict", "platform", "PUT", "/api/gateway/orgs/ox/limits", `{"rev":1,"limits":{"month":44}}`)
		if rows := f.rows("", "llm_gateway.limits"); len(rows) != 1 {
			t.Errorf("a refusal is audited: %+v", rows)
		}
		// A write whose end nobody knows has its row too.
		f.books.unclear = errors.New("mongodb://iterion:password@gateway-db down")
		w := f.wants(503, "llm_gateway_unavailable", "platform", "PUT", "/api/gateway/pause", `{"paused":true}`)
		if strings.Contains(w.Body.String(), "mongodb") || strings.Contains(w.Body.String(), "gateway-db") {
			t.Errorf("the caller reads the database's address: %s", w.Body)
		}
		if rows := f.rows("", "llm_gateway.pause"); len(rows) != 1 || rows[0].Meta["unclear"] != true || strings.Contains(fmt.Sprint(rows), "mongodb") {
			t.Errorf("the row of a write that may have been made: %+v", rows)
		}
	})
}

// An iterion without a gateway says so, and one that cannot reach its own does not
// say that there is none.
func TestTheGatewayThatIsNotThere(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		link, err := gatewayadmin.NewLink(gatewayadmin.LinkOptions{Installation: f.mark, Log: iterlog.Nop()})
		f.ok(err)
		f.a.cfg.LLMGateway = link
		for _, path := range []string{"/api/gateway", "/api/orgs/ox/gateway", "/api/teams/tx/gateway", "/api/me/gateway"} {
			f.wants(503, "llm_gateway_unavailable", "root", "GET", path, "")
		}
		f.wants(503, "llm_gateway_unavailable", "root", "DELETE", "/api/gateway", "")
		f.wants(204, "", "root", "DELETE", "/api/gateway?lost=true", "")
		for _, path := range []string{"/api/gateway", "/api/orgs/ox/gateway", "/api/teams/tx/gateway", "/api/me/gateway"} {
			f.wants(404, "gateway_not_configured", "root", "GET", path, "")
		}
		f.a.cfg.LLMGateway = nil
		f.wants(404, "gateway_not_configured", "member", "GET", "/api/gateway", "")
		f.wants(404, "gateway_not_configured", "root", "DELETE", "/api/gateway", "")
		if w := f.ask("", "GET", "/api/me/gateway", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("without a credential: %d", w.Code)
		}
	})
}

func TestTheGatewayIsRemovedOnceNothingLeavesThroughIt(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		f.wants(409, "gateway_open", "root", "DELETE", "/api/gateway", "")
		f.wants(200, "", "root", "PUT", "/api/gateway/pause", `{"paused":true}`)
		f.wants(204, "", "root", "DELETE", "/api/gateway", "")
		if there, err := f.mark.Installed(f.Context()); err != nil || there {
			t.Errorf("iterion still has a gateway: %v, %v", there, err)
		}
		// It opens again: iterion has one again.
		f.wants(200, "", "root", "PUT", "/api/gateway/pause", fmt.Sprintf(`{"paused":false,"rev":%d}`, f.holder(ledger.Global).Rev))
		if there, err := f.mark.Installed(f.Context()); err != nil || !there {
			t.Errorf("the gateway is open and iterion forgot it: %v, %v", there, err)
		}
	})
}

// The studio has its pages only where there is a gateway, and whoever gets a key
// reads where to use it.
func TestTheStudioIsToldOfTheGateway(t *testing.T) {
	info := func(s *Server) bool {
		w := httptest.NewRecorder()
		s.handleServerInfo(w, httptest.NewRequestWithContext(t.Context(), "GET", "/api/server/info", nil))
		return policyResult[serverInfoResponse](t, w).LLMGatewayEnabled
	}
	gatewayScenario(t, func(f *gatewayFixture) {
		if !info(f.a) {
			t.Error("the studio does not know of the gateway")
		}
		const base = "https://llm.example.org/v1"
		if v := policyResult[gatewayadmin.GatewayMyView](t, f.wants(200, "", "member", "GET", "/api/me/gateway", "")); v.BaseURL != base {
			t.Errorf("a member reads %q", v.BaseURL)
		}
		if v := policyResult[gatewayadmin.GatewayTeamView](t, f.wants(200, "", "teamadmin", "GET", "/api/teams/tx/gateway", "")); v.BaseURL != base {
			t.Errorf("an administrator reads %q", v.BaseURL)
		}
		elsewhere, err := gatewayadmin.NewLink(gatewayadmin.LinkOptions{Installation: f.mark, Log: iterlog.Nop()})
		f.ok(err)
		for _, link := range []*gatewayadmin.Link{nil, elsewhere} {
			f.a.cfg.LLMGateway = link
			if info(f.a) {
				t.Error("the studio has pages for a gateway this server does not know")
			}
		}
	})
}
