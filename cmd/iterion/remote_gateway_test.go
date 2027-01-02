package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
)

// gatewayInstance answers like an instance whose organization o1 has the team t1,
// its member u1 and 101 keys, and keeps the writes it is asked.
type gatewayInstance struct {
	*testing.T
	writes []string
}

func gatewayBudgetAt(rev int64) gatewayadmin.GatewayBudgetView {
	limit, left := ledger.Micros(50e6), ledger.Micros(12_345_678)
	ends := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	return gatewayadmin.GatewayBudgetView{
		Rev: rev, State: gatewayadmin.StateOpen, Limits: map[ledger.Period]ledger.Micros{ledger.Month: limit, ledger.Day: 7}, Models: []string{"m"},
		Windows: []gatewayadmin.GatewayWindowView{
			{Period: ledger.Week, Window: "w20261228"},
			{Period: ledger.Month, Window: "m202612", Limit: &limit, Available: &left, Spent: 37_654_322, ResetsAt: &ends},
		},
		Quotas: []gatewayadmin.GatewayQuotaView{{Quota: ledger.CallsPerMinute, Most: 6, Made: 4, ResetsAt: ends}},
	}
}

func (g *gatewayInstance) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	answer := func(v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			g.Error(err)
		}
	}
	ends := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	key := func(n int) gatewayadmin.GatewayKeyView {
		return gatewayadmin.GatewayKeyView{ID: fmt.Sprintf("k%03d", n), Rev: 40, Name: "ci", Last4: "wxyz", State: gatewayadmin.KeyActive, ExpiresAt: &ends, Budget: gatewayBudgetAt(5)}
	}
	if r.Method != http.MethodGet {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			g.Error(err)
		}
		g.writes = append(g.writes, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		switch {
		case r.URL.Path == "/api/teams/t1/gateway/keys/provision":
			answer(map[string]string{"key_id": "k0123456789abcdef0123456789abcdef", "credential_id": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"})
		case r.URL.Path == "/api/teams/refused/gateway/keys/provision":
			http.Error(w, "private-server-detail", http.StatusForbidden)
		case r.URL.Path == "/api/teams/unexpected/gateway/keys/provision":
			answer(map[string]string{"key_id": "private-server-detail", "credential_id": "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"})
		case r.URL.Path == "/api/gateway":
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/keys/") && r.Method != http.MethodPut:
			answer(key(100))
		default:
			answer(gatewayBudgetAt(99))
		}
		return
	}
	switch r.URL.Path {
	case "/api/gateway":
		if r.URL.Query().Get("after") == "" {
			answer(gatewayadmin.GatewayPlatformView{Budget: gatewayBudgetAt(1), Orgs: []gatewayadmin.GatewayOrgLine{{OrgID: "o1", Budget: gatewayBudgetAt(2)}}, Next: "org:o1"})
		} else {
			answer(gatewayadmin.GatewayPlatformView{Budget: gatewayBudgetAt(1), Orgs: []gatewayadmin.GatewayOrgLine{{OrgID: "o2", Budget: gatewayBudgetAt(2)}}})
		}
	case "/api/orgs/o1/gateway":
		answer(gatewayadmin.GatewayOrgView{OrgID: "o1", Above: gatewayadmin.GatewayAbove{Platform: gatewayadmin.StatePaused}, Budget: gatewayBudgetAt(2)})
	case "/api/orgs/shut/gateway":
		b := gatewayBudgetAt(2)
		b.Quotas[0].Most = 0
		answer(gatewayadmin.GatewayOrgView{OrgID: "shut", Budget: b})
	case "/api/orgs/old/gateway": // an instance from before the quotas
		b := gatewayBudgetAt(2)
		b.Quotas = nil
		answer(gatewayadmin.GatewayOrgView{OrgID: "old", Budget: b})
	case "/api/teams/old/gateway":
		answer(gatewayadmin.GatewayTeamView{TeamID: "old", MemberLimits: map[ledger.Period]ledger.Micros{}, Budget: gatewayBudgetAt(3)})
	case "/api/teams/t1/gateway":
		answer(gatewayadmin.GatewayTeamView{TeamID: "t1", OrgID: "o1", MemberLimits: map[ledger.Period]ledger.Micros{ledger.Month: 50e6, ledger.Total: 900e6}, MemberQuotas: map[ledger.Quota]int64{ledger.SearchesPerDay: 40}, Budget: gatewayBudgetAt(3), Members: []gatewayadmin.GatewayMemberLine{{UserID: "u0", Budget: gatewayadmin.GatewayBudgetView{State: gatewayadmin.StateUnopened, Limits: map[ledger.Period]ledger.Micros{ledger.Month: 30e6}, Quotas: []gatewayadmin.GatewayQuotaView{{Quota: ledger.CallsPerMinute, Most: 30}}}}, {UserID: "u1", Budget: gatewayBudgetAt(4)}}})
	case "/api/teams/t1/gateway/keys":
		if after := r.URL.Query().Get("after"); after == "" {
			page := gatewayadmin.GatewayKeysView{Next: "k099"}
			for n := range 100 {
				page.Keys = append(page.Keys, key(n))
			}
			answer(page)
		} else {
			answer(gatewayadmin.GatewayKeysView{Keys: []gatewayadmin.GatewayKeyView{key(100)}})
		}
	case "/api/me/gateway":
		mine := gatewayadmin.GatewayMyTeamView{TeamID: "t1", Name: "Team", OrgID: "o1", Above: gatewayadmin.GatewayAbove{Platform: gatewayadmin.StateOpen, Org: gatewayadmin.StateExhausted}, Budget: gatewayBudgetAt(4), Keys: []gatewayadmin.GatewayKeyView{key(1)}, Next: "k001"}
		if r.URL.RawQuery == "team_id=t1&after=k001" {
			mine.Keys, mine.Next = []gatewayadmin.GatewayKeyView{key(2)}, ""
		}
		answer(gatewayadmin.GatewayMyView{Teams: []gatewayadmin.GatewayMyTeamView{mine}})
	case "/api/gateway/usage", "/api/orgs/o1/gateway/usage", "/api/teams/t1/gateway/usage", "/api/me/gateway/usage":
		g.usage(w, r)
	default:
		g.Errorf("unexpected GET %s", r.URL)
	}
}

func runRemoteGateway(t *testing.T, args ...string) (writes []string, out string, err error) {
	t.Helper()
	g := &gatewayInstance{T: t}
	ts := httptest.NewServer(g)
	defer ts.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_REMOTE_URL", ts.URL)
	t.Setenv("ITERION_REMOTE_TOKEN", "test-gateway-token")
	t.Setenv("ITERION_REMOTE_TEAM", "")
	root := &cobra.Command{Use: "remote", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(newRemoteGatewayCmd())
	root.SetArgs(append([]string{"gateway"}, args...))
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	out = captureStdoutAllowingError(t, func() error { err = root.Execute(); return err })
	return g.writes, out, err
}

// Each budget has its route, and each gesture carries the revision and the window
// that were read just before.
func TestRemoteGateway_AGestureIsOnTheBudgetThatWasRead(t *testing.T) {
	for _, c := range []struct {
		args string
		want string
	}{
		{"pause --platform", `PUT /api/gateway/pause {"paused":true,"rev":1}`},
		{"resume --org o1", `PUT /api/gateway/orgs/o1/pause {"paused":false,"rev":2}`},
		{"pause --team t1", `PUT /api/orgs/o1/gateway/teams/t1/pause {"paused":true,"rev":3}`},
		{"pause --team t1 --member u1", `PUT /api/teams/t1/gateway/members/u1/pause {"paused":true,"rev":4}`},
		{"resume --team t1 --key k100", `PUT /api/teams/t1/gateway/keys/k100/pause {"paused":false,"rev":5}`},
		{"top-up --org o1 --amount 2.5", `PUT /api/gateway/orgs/o1/top-up {"rev":2,"period":"month","window":"m202612","amount":2500000}`},
		{"limits --org o1 --week 10 --month none", `PUT /api/gateway/orgs/o1/limits {"rev":2,"limits":{"day":7,"week":10000000},"models":["m"]}`},
		{"limits --org o1 --day 0 --models a,b", `PUT /api/gateway/orgs/o1/limits {"rev":2,"limits":{"day":0,"month":50000000},"models":["a","b"]}`},
		{"limits --org o1 --models=", `PUT /api/gateway/orgs/o1/limits {"rev":2,"limits":{"day":7,"month":50000000},"models":[]}`},
		{"limits --org o1 --searches-per-day 9", `PUT /api/gateway/orgs/o1/limits {"rev":2,"limits":{"day":7,"month":50000000},"models":["m"],"quotas":{"calls_minute":6,"searches_day":9}}`},
		{"limits --org o1 --calls-per-minute none --searches-per-day 0", `PUT /api/gateway/orgs/o1/limits {"rev":2,"limits":{"day":7,"month":50000000},"models":["m"],"quotas":{"searches_day":0}}`},
		{"limits --org o1 --calls-per-minute none", `PUT /api/gateway/orgs/o1/limits {"rev":2,"limits":{"day":7,"month":50000000},"models":["m"],"quotas":{}}`},
		{"member-limits --team t1 --calls-per-minute 30", `PUT /api/teams/t1/gateway/member-limits {"rev":3,"member_limits":{"month":50000000,"total":900000000},"member_quotas":{"calls_minute":30,"searches_day":40}}`},
		{"reopen --team t1 --member u1", `POST /api/teams/t1/gateway/members/u1/reopen {"rev":4}`},
		{"member-keys on --team t1", `PUT /api/teams/t1/gateway/member-keys {"rev":3,"member_keys":true}`},
		{"member-limits --team t1 --day 2.5 --total none", `PUT /api/teams/t1/gateway/member-limits {"rev":3,"member_limits":{"day":2500000,"month":50000000}}`},
		{"keys revoke k100 --team t1", `DELETE /api/teams/t1/gateway/keys/k100 `},
		{"keys end-overlap k100 --team t1", `POST /api/teams/t1/gateway/keys/k100/end-overlap {"rev":40}`},
		{"keys edit k100 --team t1 --name nightly", `PATCH /api/teams/t1/gateway/keys/k100 {"rev":40,"name":"nightly","expires_at":"2027-02-01T00:00:00Z"}`},
		{"keys edit k100 --team t1 --expires never", `PATCH /api/teams/t1/gateway/keys/k100 {"rev":40,"name":"ci"}`},
		{"remove", `DELETE /api/gateway `},
		{"remove --lost", `DELETE /api/gateway?lost=true `},
	} {
		writes, _, err := runRemoteGateway(t, strings.Fields(c.args)...)
		if err != nil || len(writes) != 1 || writes[0] != c.want {
			t.Errorf("%s: %q, %v\nwant %q", c.args, writes, err, c.want)
		}
	}
}

func TestRemoteGateway_WhatIsNotClearWritesNothing(t *testing.T) {
	for _, args := range []string{
		"pause", "pause --platform --org o1", "pause --member u1", "pause --team t1 --member u1 --key k1", "pause --org o1 --key k1",
		"pause --team t1 --member u9", "pause --team t1 --key k9", "top-up --org o1 --period week --amount 1", "top-up --org o1 --period year --amount 1",
		"top-up --org o1", "top-up --org o1 --amount -1", "limits --org o1 --day lots", "limits --org o1 --day 0.0000001", "limits --org o1 --day 2000000000",
		"limits --org o1 --calls-per-minute lots", "limits --org old --calls-per-minute 5", "member-limits --team old --calls-per-minute 5", "limits --org o1 --searches-per-day -1", "member-limits --team t1 --searches-per-day 1.5",
		"keys edit k100 --team t1 --expires tomorrow", "keys revoke k9 --team t1", "keys list", "member-keys perhaps --team t1", "member-limits --team t1", "member-limits --month 5", "member-limits --team t1 --month lots", "show --platform --org o1",
	} {
		if writes, _, err := runRemoteGateway(t, strings.Fields(args)...); err == nil || len(writes) > 0 {
			t.Errorf("%s: %q, %v", args, writes, err)
		}
	}
}

func TestRemoteGateway_Show(t *testing.T) {
	for args, want := range map[string][]string{
		"show":            {"exhausted: only free calls leave", "team Team (t1)", "50.00 €", "12.345678 €", "37.654322 €", "k001", "k002", "…wxyz"},
		"show --platform": {"o1", "o2"},
		"member-limits --team t1 --month none --total none --week 7": {"New members start with", "7.00 € per week"},
		"show --org o1":              {"The platform", "paused: no call leaves", "Calls per minute", "4 of 6, starts again at"},
		"show --team t1":             {"u1", "unopened", "starts with 30.00 € per month; calls per minute: 30", "12.345678 € this month; calls per minute: 6", "Members' own keys", "50.00 € per month, 900.00 € in total; web searches per day: 40"},
		"show --org shut":            {"0: none leaves"},
		"keys list --team t1":        {"k000", "k100"},
		"limits --platform --day 20": {"50.00 €"},
	} {
		_, out, err := runRemoteGateway(t, strings.Fields(args)...)
		if err != nil {
			t.Errorf("%s: %v", args, err)
		}
		for _, text := range want {
			if !strings.Contains(out, text) {
				t.Errorf("%s does not say %q:\n%s", args, text, out)
			}
		}
	}
	jsonOutput = true
	t.Cleanup(func() { jsonOutput = false })
	for _, args := range []string{"show", "show --platform", "show --org o1", "show --team t1", "keys list --team t1", "pause --platform"} {
		if _, out, err := runRemoteGateway(t, strings.Fields(args)...); err != nil || !json.Valid([]byte(out)) {
			t.Errorf("%s: %v, not JSON:\n%s", args, err, out)
		}
	}
}

// A budget without a limit is not free to call when a quota holds it back.
func TestRemoteGateway_ALineSaysItsQuotas(t *testing.T) {
	shut := []gatewayadmin.GatewayQuotaView{{Quota: ledger.CallsPerMinute}}
	for _, c := range []struct {
		b    gatewayadmin.GatewayBudgetView
		want string
	}{
		{gatewayadmin.GatewayBudgetView{State: gatewayadmin.StateOpen, Quotas: shut}, "calls per minute: 0"},
		{gatewayadmin.GatewayBudgetView{State: gatewayadmin.StateOpen}, "no limit"},
		{gatewayadmin.GatewayBudgetView{State: gatewayadmin.StateUnopened, Quotas: shut}, "starts with no limit of their own; calls per minute: 0"},
		{gatewayadmin.GatewayBudgetView{State: gatewayadmin.StateUnopened}, ""},
	} {
		if got := gatewayLine(c.b)[2]; got != c.want {
			t.Errorf("%+v is said %q, want %q", c.b, got, c.want)
		}
	}
}

func TestEuros(t *testing.T) {
	for s, want := range map[string]ledger.Micros{"0": 0, "12.5": 12_500_000, "0.000001": 1, "1000000000": ledger.MaxLimit} {
		if got, err := parseEuros(s); err != nil || got != want {
			t.Errorf("%s: %d, %v", s, got, err)
		}
	}
	for _, s := range []string{"", "-1", "1e3", "0x10", "1/2", "1_000", "12,50", "0.0000001", "1000000000.000001", "99999999999999999999"} {
		if got, err := parseEuros(s); err == nil {
			t.Errorf("%q was read as %d", s, got)
		}
	}
	for m, want := range map[ledger.Micros]string{0: "0.00 €", 1: "0.000001 €", 12_500_000: "12.50 €", 1_230_000: "1.23 €", 1_234_500: "1.2345 €"} {
		if got := euros(m); got != want {
			t.Errorf("%d: %q, want %q", m, got, want)
		}
	}
}

func TestRemoteGatewayProvision(t *testing.T) {
	args := []string{"keys", "provision", "--request-id", "r1", "--name", "nightly", "--bot", "digest", "--repo", "org/news", "--model", "reader", "--team", "t1"}
	writes, out, err := runRemoteGateway(t, args...)
	if err != nil || len(writes) != 1 || writes[0] != `POST /api/teams/t1/gateway/keys/provision {"request_id":"r1","name":"nightly","bot":"digest","repo":"org/news","model":"reader"}` {
		t.Fatalf("writes=%v err=%v", writes, err)
	}
	if !strings.Contains(out, "k0123456789abcdef0123456789abcdef") || !strings.Contains(out, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee") {
		t.Fatal("missing human IDs")
	}
	old := jsonOutput
	t.Cleanup(func() { jsonOutput = old })
	jsonOutput = true
	_, out, err = runRemoteGateway(t, args...)
	var ids map[string]string
	if err != nil || json.Unmarshal([]byte(out), &ids) != nil || len(ids) != 2 || ids["key_id"] != "k0123456789abcdef0123456789abcdef" || ids["credential_id"] != "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee" {
		t.Fatal("expected only the two IDs in JSON")
	}
	for _, team := range []string{"refused", "unexpected"} {
		args[len(args)-1] = team
		_, out, err = runRemoteGateway(t, args...)
		if err == nil || out != "" || strings.Contains(err.Error(), "private-server-detail") {
			t.Errorf("unsafe CLI failure for %s", team)
		}
	}
	if writes, _, err := runRemoteGateway(t, args[:len(args)-2]...); err == nil || len(writes) != 0 {
		t.Fatal("missing team reached the instance")
	}
}
