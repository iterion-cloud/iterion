package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	gatewayadmin "github.com/iterion-cloud/iterion/pkg/llmgateway/admin"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/usage"
)

// usage answers with two lines, and tells of the request in the model of the first.
func (g *gatewayInstance) usage(w http.ResponseWriter, r *http.Request) {
	ask := r.URL.Query()
	if ask.Get("format") == "csv" {
		w.Header().Set("Content-Type", "text/csv")
		_, _ = io.WriteString(w, "asked\n"+r.URL.RequestURI()+"\n")
		return
	}
	at := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	v := gatewayadmin.GatewayUsageView{
		From: "2026-12-01", To: "2026-12-31", Zone: "UTC", CountedAt: &at, More: 7,
		By:    []usage.Dimension{usage.ByOrg, usage.ByTeam, usage.ByMember, usage.ByModel},
		Total: gatewayadmin.GatewayUsageSums{Calls: 12, Amount: 3_500_000, EstimatedCalls: 2, EstimatedAmount: 1_000_000, Corrected: -250_000},
		Lines: []gatewayadmin.GatewayUsageLine{
			{OrgID: "o1", TeamID: "t1", TeamName: "Pilots", UserID: "u1", UserName: "Ada", Model: r.URL.RequestURI(), GatewayUsageSums: gatewayadmin.GatewayUsageSums{Calls: 9, InputTokens: 100, CachedTokens: 40, OutputTokens: 5, Amount: 3_000_000}},
			{OrgID: "o1", TeamID: "t1", TeamName: "Pilots", Model: "deep", GatewayUsageSums: gatewayadmin.GatewayUsageSums{Calls: 3, Amount: 500_000}},
		},
		Certifications: []gatewayadmin.GatewayUsageTrial{{Day: "2026-12-30", Model: "deep", Calls: 5, Amount: 40_000}},
	}
	if ask.Get("from") == "2020-06-01" {
		v.More = 49_999
	}
	if ask.Get("from") == "2020-01-01" {
		v = gatewayadmin.GatewayUsageView{From: "2020-01-01", To: "2020-01-02", Zone: "UTC", TeamID: "t1"}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		g.Error(err)
	}
}

func TestRemoteGateway_TheUsageIsReadAtTheLevelThatIsNamed(t *testing.T) {
	for args, want := range map[string]string{
		"--platform":       "/api/gateway/usage?by=org",
		"--org o1":         "/api/orgs/o1/gateway/usage?by=team",
		"--team t1":        "/api/teams/t1/gateway/usage?by=member",
		"--team t1 --mine": "/api/me/gateway/usage?by=key&team_id=t1",
		"--team t1 --by day,model --from 2026-12-01 --to 2026-12-02": "/api/teams/t1/gateway/usage?by=day%2Cmodel&from=2026-12-01&to=2026-12-02",
	} {
		_, out, err := runRemoteGateway(t, append([]string{"usage"}, strings.Fields(args)...)...)
		if err != nil || !strings.Contains(out, want+" ") {
			t.Errorf("%s asked: %s, %v, want %s", args, out, err, want)
		}
	}
	for _, args := range []string{"", "--mine", "--platform --org o1", "--org o1 --team t1", "--platform --mine", "--team t1 --from 2026-12-01"} {
		if _, out, err := runRemoteGateway(t, append([]string{"usage"}, strings.Fields(args)...)...); err == nil {
			t.Errorf("%q answered %s", args, out)
		}
	}
}

func TestRemoteGateway_TheUsageSaysWhatItLeavesOut(t *testing.T) {
	_, out, err := runRemoteGateway(t, "usage", "--team", "t1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PERSON", "Ada", "(team and bot keys)", "3.00 €", "3.50 €, 12 calls", "1.00 €, 2 calls", "-0.25 €", "7 more lines, which cost less, are in the total alone: --csv has them", "Certification of deep", "0.04 €", "it did not end"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing from:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ORGANIZATION") || strings.Contains(out, "Pilots") {
		t.Errorf("each line repeats the team that was named:\n%s", out)
	}
	_, out, err = runRemoteGateway(t, "usage", "--team", "t1", "--from", "2020-01-01", "--to", "2020-01-02")
	if err != nil || !strings.Contains(out, "not yet") || !strings.Contains(out, "reaches no other") || strings.Contains(out, "0.00") {
		t.Errorf("before the first count: %s, %v", out, err)
	}
	_, out, err = runRemoteGateway(t, "usage", "--team", "t1", "--from", "2020-06-01", "--to", "2020-12-01")
	if err != nil || strings.Contains(out, "--csv") || !strings.Contains(out, "ask for fewer days") {
		t.Errorf("more than a file has: %s, %v", out, err)
	}
	_, out, err = runRemoteGateway(t, "usage", "--org", "o1", "--csv")
	if err != nil || out != "asked\n/api/orgs/o1/gateway/usage?by=team&format=csv\n" {
		t.Errorf("the file: %q, %v", out, err)
	}
}
