package runner

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/cost"
	"github.com/iterion-cloud/iterion/pkg/credusage"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/orgusage"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/server"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// acpSpend is what one key spent answering a call.
type acpSpend struct {
	model            string
	in, out          int64
	cached, uncached int // tokens read from and written to the vendor's cache
}

func (s acpSpend) usd(t *testing.T) float64 {
	t.Helper()
	usd, known := cost.EstimateUsageKnownInEnv(t.Context(), "acp/"+s.model, int(s.in), int(s.out), s.cached, s.uncached)
	if !known || usd <= 0 {
		t.Fatalf("%s has no price", s.model)
	}
	return usd
}

// The bill of acpSpendAnswer. The ledgers count in thousandths of a dollar.
var (
	claudeSpend = acpSpend{acprunnertest.ClaudeModel, 10000, 3000, 2000, 1000}
	codexSpend  = acpSpend{acprunnertest.CodexModel, 9000, 5000, 2000, 0}
)

// acpSpendAnswer is a vendor's answer that bills a thousand times the tokens of
// the shared fixture.
func acpSpendAnswer(model, text string) string {
	return regexp.MustCompile(`(_tokens":\d+)`).ReplaceAllString(acprunnertest.VendorResponse(model, text), "${1}000")
}

// TestACPSpendReachesTheCloudLedgers runs an `acp/` node as a runner pod takes a
// queued message, then reads what the cloud says was spent: per key, for the
// team, for the org, and in the run statistics. Each key is charged once for the
// calls it answered, on the tier that lent it: also when the node falls back from
// one pair to the other, and when no route served it.
func TestACPSpendReachesTheCloudLedgers(t *testing.T) {
	const claudeKey, codexKey = "fp-claude", "fp-codex"
	slots := map[string]string{claudeKey: "anthropic", codexKey: "openai"}
	for _, tc := range []struct {
		name  string
		tier  credusage.Tier
		first string // the model of the node, before its fallback
		bad   int    // answers the node cannot use, from the first call on
		want  map[string]acpSpend
		fails bool
	}{
		{"claude, the team's key", credusage.TierTeam, acprunnertest.ClaudeModel, 0, map[string]acpSpend{claudeKey: claudeSpend}, false},
		{"codex, the team's key", credusage.TierTeam, acprunnertest.CodexModel, 0, map[string]acpSpend{codexKey: codexSpend}, false},
		{"claude, the org's key", credusage.TierOrg, acprunnertest.ClaudeModel, 0, map[string]acpSpend{claudeKey: claudeSpend}, false},
		{"codex, the platform's key", credusage.TierPlatform, acprunnertest.CodexModel, 0, map[string]acpSpend{codexKey: codexSpend}, false},
		{"claude, a lent key", credusage.TierPool, acprunnertest.ClaudeModel, 0, map[string]acpSpend{claudeKey: claudeSpend}, false},
		{"claude falls back on codex", credusage.TierTeam, acprunnertest.ClaudeModel, 1, map[string]acpSpend{claudeKey: claudeSpend, codexKey: codexSpend}, false},
		{"no route answers", credusage.TierTeam, acprunnertest.CodexModel, 2, map[string]acpSpend{claudeKey: claudeSpend, codexKey: codexSpend}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("ITERION_HOME", t.TempDir())
			t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
			const tenant, org, runID = "team-acp", "org-acp", "run-acp"
			second := acprunnertest.CodexModel
			if tc.first == second {
				second = acprunnertest.ClaudeModel
			}
			body, err := ast.MarshalFile(parsertest.Parse("main.bot", `prompt p:
  Check.
agent work:
  backend: claw
  model: "acp/`+tc.first+`"
  fallbacks:
    other:
      backend: claw
      model: "acp/`+second+`"
  system: p
  user: p
  tools: []
workflow main:
  entry: work
  worktree: none
  work -> done
`).File)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(store.WithLeaseIdentity(store.WithIdentity(t.Context(), tenant, "owner"), tenant, ""), time.Minute)
			defer cancel()
			root := t.TempDir()
			st, err := store.New(root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateRun(ctx, runID, "main", nil); err != nil {
				t.Fatal(err)
			}
			lent := map[string]bool{"anthropic": true, "openai": true}
			bundle := secrets.RunBundle{AmbientLLMRefused: true,
				APIKeys:            map[secrets.Provider]string{secrets.ProviderAnthropic: "synthetic-a", secrets.ProviderOpenAI: "synthetic-b"},
				APIKeyFingerprints: map[secrets.Provider]string{secrets.ProviderAnthropic: claudeKey, secrets.ProviderOpenAI: codexKey}}
			switch tc.tier {
			case credusage.TierOrg:
				bundle.OrgSourced = lent
			case credusage.TierPlatform:
				bundle.PlatformSourced = lent
			case credusage.TierPool:
				bundle.PoolSourced = lent
			}
			bundles := secrets.NewMemoryRunSecretsStore()
			sealed, dek := sealDekFixture(t, tenant, runID, bundle)
			if err := bundles.Put(ctx, secrets.RunSecretsRecord{ID: "ref", TenantID: tenant, RunID: runID, KeyID: secrets.DEKKeyID, SealedBundle: sealed, CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			bad := tc.bad
			host := &acp.Host{Provision: acptest.PinnedProvision(t), Transport: acprunnertest.Transport(func(r *http.Request) (*http.Response, error) {
				served := acprunnertest.CodexModel
				if r.URL.Host == "api.anthropic.com" {
					served = acprunnertest.ClaudeModel
				}
				answer := `{"text":"verified"}`
				if bad > 0 {
					bad--
					answer = `{"unrecognized":"bad decision"}`
				}
				return acprunnertest.Response(200, acpSpendAnswer(served, answer)), nil
			})}
			keys, orgs := credusage.NewMemoryCounter(), orgusage.NewMemoryCounter()
			r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), RunSecrets: bundles, Logger: iterlog.Nop(), ACPHost: host, CredUsage: keys, OrgUsage: orgs}}
			msg := &queue.RunMessage{RunID: runID, TenantID: tenant, OrgID: org, OwnerID: "owner", WorkflowName: "main", IRCompiled: body, SecretsRef: "ref", BundleDEK: dek}
			if err := r.executeRun(ctx, msg, nil, nil); (err != nil) != tc.fails {
				t.Fatalf("the run ends with %v", err)
			}

			var total float64
			var in, out int64
			for _, s := range tc.want {
				total += s.usd(t)
				in += s.in
				out += s.out
			}
			near := func(got, want float64) bool { return math.Abs(got-want) <= 0.0005 }

			rows, err := keys.List(ctx, time.Now().UTC(), tenant)
			if err != nil || len(rows) != len(tc.want) {
				t.Errorf("%d keys are charged, %v; want %d", len(rows), err, len(tc.want))
			}
			for _, row := range rows {
				want := tc.want[row.Fingerprint]
				if want.model == "" {
					t.Errorf("a key that answered nothing is charged: %+v", row)
					continue
				}
				if !near(row.CostUSD, want.usd(t)) || row.InputTokens != want.in || row.OutputTokens != want.out || row.AggregateTokens != 0 ||
					row.Provider != slots[row.Fingerprint] || row.Tier != tc.tier || row.Nature != credusage.NatureMetered || !slices.Equal(row.Backends, []string{"claw"}) {
					t.Errorf("%+v, want $%g for %d in and %d out on the %s tier", row, want.usd(t), want.in, want.out, tc.tier)
				}
			}

			team, _ := orgusage.TeamSubject(org, tenant)
			for _, subject := range []orgusage.Subject{orgusage.OrgSubject(org), team} {
				got, err := orgs.Usage(ctx, subject, time.Now().UTC())
				if err != nil || !near(got.CostUSD, total) || got.InputTokens != in || got.OutputTokens != out || got.AggregateTokens != 0 {
					t.Errorf("%s is charged %+v, %v; want $%g for %d in and %d out", subject, got, err, total, in, out)
				}
			}

			snap, err := runview.BuildSnapshot(ctx, st, runID)
			if err != nil {
				t.Fatal(err)
			}
			if other := []runview.FallbackUsage{{NodeID: "work", ServedBy: "other", Backend: "claw", Model: "acp/" + second}}; !tc.fails && tc.bad > 0 && !slices.Equal(snap.Run.FallbacksUsed, other) {
				t.Errorf("the run's header names the fallbacks %+v, want %+v", snap.Run.FallbacksUsed, other)
			}
			if tc.fails {
				// The statistics add up finished nodes, whichever backend ran them.
				return
			}
			srv := httptest.NewServer(server.New(server.Config{StoreDir: root, WorkDir: t.TempDir(), Bind: "127.0.0.1", SkipProjectRegistration: true,
				DisableAuth: true, RecoveryPassive: true}, iterlog.Nop()).Handler())
			defer srv.Close()
			var stats server.StatsResponse
			readJSON(t, srv.URL+"/api/v1/runs/stats", &stats)
			if stats.TotalRuns != 1 || math.Abs(stats.TotalCostUSD-total) > 1e-12 || stats.PartialCostRuns != 0 || len(stats.Workflows) != 1 || stats.Workflows[0].TotalCostUSD != stats.TotalCostUSD {
				t.Errorf("the statistics say %+v, want one run at $%g", stats, total)
			}
		})
	}
}

func readJSON(t *testing.T, url string, out any) {
	t.Helper()
	resp, err := http.Get(url) // #nosec G107 -- the test's own server
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(body, out) != nil {
		t.Fatalf("GET %s: %d %s, %v", url, resp.StatusCode, body, err)
	}
}
