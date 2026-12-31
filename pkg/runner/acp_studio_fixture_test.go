package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/cost"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// acpStudioFixtureEnv, set to 1, rewrites the committed Studio fixtures
// from the run this test performs instead of checking them.
const acpStudioFixtureEnv = "ITERION_WRITE_ACP_STUDIO_FIXTURES"

const acpStudioRegenerate = acpStudioFixtureEnv + "=1 go test -mod=vendor ./pkg/runner -run TestACPStudioFixtures"

// acpStudioFingerprint is a synthetic audit fingerprint: the fixtures
// commit it, so it must never name a real credential.
const acpStudioFingerprint = "fp-acp-studio-fixture"

type acpStudioPair struct {
	name, model, effort string
	slot                secrets.Provider
	channel             credroute.Channel
}

// One pair declares an effort and one does not, so the fixtures carry both
// shapes of llm_request.
var acpStudioPairs = []acpStudioPair{
	{"claude", acprunnertest.ClaudeModel, "high", secrets.ProviderAnthropic, credroute.ChannelRunKey},
	{"codex", acprunnertest.CodexModel, "", secrets.ProviderOpenAI, credroute.ChannelPinnedKey},
}

// acpStudioHeaderKeys are the run header fields the Studio projections under
// test read. The rest of the header carries paths, ids and clocks of this
// machine and stays out of the committed fixture.
var acpStudioHeaderKeys = []string{"id", "workflow_name", "status", "nodes_served", "backends_used", "fallbacks_used", "cred_fingerprints", "credential_tiers"}

// TestACPStudioFixtures runs each qualified ACP pair through the runner's
// real pickup — sealed bundle, launcher funding, acp.Host — with the
// in-memory pinned peer and an in-memory vendor, checks the values Studio
// reads on the persisted events and the served snapshot, and holds the
// committed Studio fixtures (studio/src/components/Runs/__fixtures__) to
// every value this run emits once clocks, durations and the attempt id are
// normalised: the emission is otherwise deterministic.
func TestACPStudioFixtures(t *testing.T) {
	for _, tc := range acpStudioPairs {
		t.Run(tc.name, func(t *testing.T) {
			events, snap := runACPStudioPair(t, tc)
			fixture := acpStudioFixture(t, tc, events, snap)
			assertACPStudioValues(t, "emitted run", tc, fixture)
			path := filepath.Join("..", "..", "studio", "src", "components", "Runs", "__fixtures__", "acpRun."+tc.name+".json")
			if os.Getenv(acpStudioFixtureEnv) == "1" {
				data, err := json.MarshalIndent(fixture, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
					t.Fatal(err)
				}
				t.Logf("wrote %s", path)
				return
			}
			raw, err := os.ReadFile(path) // #nosec G304 -- the committed fixture this test owns
			if err != nil {
				t.Fatalf("read the committed fixture (regenerate with `%s`): %v", acpStudioRegenerate, err)
			}
			var committed map[string]any
			if err := json.Unmarshal(raw, &committed); err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			var emitted map[string]any
			roundTrip(t, fixture, &emitted)
			if diffs := acpStudioDiff(emitted, committed, ""); len(diffs) > 0 {
				t.Errorf("%s no longer matches what an ACP run emits; regenerate with `%s`\n  %s",
					path, acpStudioRegenerate, strings.Join(diffs, "\n  "))
			}
			assertACPStudioValues(t, path, tc, committed)
			assertACPStudioKeys(t, path, committed)
		})
	}
}

// runACPStudioPair runs one qualified ACP pair and returns the run's
// persisted events and the snapshot the server serves for it.
func runACPStudioPair(t *testing.T, tc acpStudioPair) ([]*store.Event, *runview.RunSnapshot) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_HOME", t.TempDir())
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	effort := ""
	if tc.effort != "" {
		effort = "  reasoning_effort: " + tc.effort + "\n"
	}
	src := `prompt p:
  Check.
agent work:
  backend: claw
  model: "acp/` + tc.model + `"
` + effort + `  system: p
  user: p
  tools: []
workflow main:
  entry: work
  worktree: none
  work -> done
`
	parsed := parsertest.Parse("main.bot", src)
	if parsed.ErrorCount > 0 {
		t.Fatalf("invalid fixture: %d parse errors", parsed.ErrorCount)
	}
	body, err := ast.MarshalFile(parsed.File)
	if err != nil {
		t.Fatal(err)
	}
	const tenant, runID, key = "team-acp", "run-acp", "synthetic-key-for-studio"
	ctx, cancel := context.WithTimeout(store.WithLeaseIdentity(store.WithIdentity(t.Context(), tenant, "owner"), tenant, ""), time.Minute)
	defer cancel()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(ctx, runID, "main", nil); err != nil {
		t.Fatal(err)
	}
	secretsStore := secrets.NewMemoryRunSecretsStore()
	b := secrets.RunBundle{AmbientLLMRefused: true, APIKeyFingerprints: map[secrets.Provider]string{tc.slot: acpStudioFingerprint}}
	if tc.channel == credroute.ChannelRunKey {
		b.APIKeys = map[secrets.Provider]string{tc.slot: key}
	} else {
		b.PinnedAPIKeys = map[secrets.Provider]string{tc.slot: key}
	}
	sealed, dek := sealDekFixture(t, tenant, runID, b)
	if err := secretsStore.Put(ctx, secrets.RunSecretsRecord{ID: "ref", TenantID: tenant, RunID: runID, KeyID: secrets.DEKKeyID, SealedBundle: sealed, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	host := &acp.Host{Provision: acptest.PinnedProvision(t), RelayMaxCalls: 2, Transport: acprunnertest.Transport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return acprunnertest.Response(200, acprunnertest.VendorResponse(tc.model, `{"text":"verified"}`)), nil
	})}
	runner := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), RunSecrets: secretsStore, Logger: iterlog.Nop(), ACPHost: host}}
	msg := &queue.RunMessage{RunID: runID, TenantID: tenant, OwnerID: "owner", WorkflowName: "main", IRCompiled: body, SecretsRef: "ref", BundleDEK: dek}
	var usage *metricsEmitter
	if err := runner.executeRun(ctx, msg, &usage, nil); err != nil || calls.Load() != 1 {
		t.Fatalf("run error=%v vendor calls=%d", err, calls.Load())
	}
	events, err := st.LoadEvents(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := runview.BuildSnapshot(ctx, st, runID)
	if err != nil {
		t.Fatal(err)
	}
	return events, snap
}

// assertACPStudioValues checks, on the fixture form of a run (emitted or
// committed), the values the Studio projections read: one event of each
// kind for the ACP node; the credential provenance of every step and
// delegate event; the request's model and effort (declared for Claude,
// absent for Codex); the node's served model and backend; the header's
// backends_used row; and that cost and tokens are counted once. Studio
// totals node_finished (flat _cost_usd for metrics and the report, nested
// _tokens for metrics, flat _tokens for the report, nested for the node
// detail), so on every node_finished flat and nested agree, the
// delegate_finished repeat agrees, and the sums equal the price and token
// count of the llm_step_finished events alone.
func assertACPStudioValues(t *testing.T, label string, tc acpStudioPair, fixture map[string]any) {
	t.Helper()
	spec := "acp/" + tc.model
	if fixture["spec"] != spec {
		t.Errorf("%s: spec = %v, want %s", label, fixture["spec"], spec)
	}
	want := credroute.Spend{Channel: tc.channel, Slot: string(tc.slot), Fingerprint: acpStudioFingerprint}
	counts := map[string]int{}
	var nodeCost, nodeTokens, stepCost, stepTokens, delegateCost, delegateTokens float64
	events, _ := fixture["events"].([]any)
	for _, raw := range events {
		e, _ := raw.(map[string]any)
		typ, _ := e["type"].(string)
		data, _ := e["data"].(map[string]any)
		if typ == string(store.EventNodeFinished) {
			output, _ := data["output"].(map[string]any)
			flatCost, flatTokens := number(data["_cost_usd"]), number(data["_tokens"])
			if flatCost != number(output["_cost_usd"]) || flatTokens != number(output["_tokens"]) {
				t.Errorf("%s: node_finished %v flat cost/tokens %v/%v, nested %v/%v", label, e["node_id"], data["_cost_usd"], data["_tokens"], output["_cost_usd"], output["_tokens"])
			}
			nodeCost += flatCost
			nodeTokens += flatTokens
		}
		if e["node_id"] != "work" {
			continue
		}
		counts[typ]++
		switch store.EventType(typ) {
		case store.EventLLMStepFinished:
			if got, ok := credroute.SpendFromEvent(data); !ok || got != want {
				t.Errorf("%s: %s credential provenance = %+v (stamped=%t), want %+v", label, typ, got, ok, want)
			}
			in, out := int(number(data["input_tokens"])), int(number(data["output_tokens"]))
			price, known := cost.EstimateUsageKnownInEnv(t.Context(), spec, in, out, int(number(data["cache_read_tokens"])), int(number(data["cache_write_tokens"])))
			if !known || price <= 0 || in <= 0 || out <= 0 {
				t.Errorf("%s: llm_step_finished prices %v (known=%t) for %d in / %d out", label, price, known, in, out)
			}
			stepCost += price
			stepTokens += float64(in + out)
		case store.EventDelegateFinished:
			if got, ok := credroute.SpendFromEvent(data); !ok || got != want {
				t.Errorf("%s: %s credential provenance = %+v (stamped=%t), want %+v", label, typ, got, ok, want)
			}
			if data["backend"] != delegate.BackendClaw || data["effective_model"] != spec {
				t.Errorf("%s: delegate_finished backend=%v effective_model=%v, want %s and %s", label, data["backend"], data["effective_model"], delegate.BackendClaw, spec)
			}
			delegateCost += number(data["cost_usd"])
			delegateTokens += number(data["tokens"])
		case store.EventLLMRequest:
			effort, declared := data["reasoning_effort"]
			if data["model"] != spec || (tc.effort == "") == declared || declared && effort != tc.effort {
				t.Errorf("%s: llm_request model=%v reasoning_effort=%v (declared=%t), want %s and %q", label, data["model"], effort, declared, spec, tc.effort)
			}
		case store.EventNodeFinished:
			output, _ := data["output"].(map[string]any)
			if output["_model"] != spec || output[delegate.BackendNameKey] != delegate.BackendClaw {
				t.Errorf("%s: node_finished model=%v backend=%v, want %s and %s", label, output["_model"], output[delegate.BackendNameKey], spec, delegate.BackendClaw)
			}
		}
	}
	for _, typ := range []store.EventType{store.EventLLMRequest, store.EventLLMStepFinished, store.EventDelegateFinished, store.EventNodeFinished} {
		if counts[string(typ)] != 1 {
			t.Errorf("%s: %d %s events for the ACP node, want 1", label, counts[string(typ)], typ)
		}
	}
	// Exact equality: one step priced by the same function the runtime
	// annotates with, so a counted-twice cost or token total cannot hide in
	// a tolerance.
	if nodeCost != stepCost || delegateCost != stepCost {
		t.Errorf("%s: cost node_finished=%v delegate_finished=%v, want the steps' price %v counted once", label, nodeCost, delegateCost, stepCost)
	}
	if nodeTokens != stepTokens || delegateTokens != stepTokens {
		t.Errorf("%s: tokens node_finished=%v delegate_finished=%v, want the steps' input+output %v counted once", label, nodeTokens, delegateTokens, stepTokens)
	}
	var wantBackends, gotBackends any
	roundTrip(t, []runview.BackendUsage{{Backend: delegate.BackendClaw, Model: spec, NodeCount: 1}}, &wantBackends)
	run, _ := fixture["run"].(map[string]any)
	roundTrip(t, run["backends_used"], &gotBackends)
	if !reflect.DeepEqual(gotBackends, wantBackends) {
		t.Errorf("%s: backends_used = %v, want %v", label, gotBackends, wantBackends)
	}
}

// number reads a JSON number of the fixture form; anything else is 0.
func number(v any) float64 {
	f, _ := v.(float64)
	return f
}

// acpStudioFixture is the committed form of the run: the events as stored,
// with clocks, durations and the attempt id normalised, and the header
// fields the projections read. Stored events are the view the API serves a
// viewer allowed every identity (the local operator or a super-admin); other
// viewers receive them without credential_fingerprint.
func acpStudioFixture(t *testing.T, tc acpStudioPair, events []*store.Event, snap *runview.RunSnapshot) map[string]any {
	t.Helper()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var served []any
	roundTrip(t, events, &served)
	for _, raw := range served {
		e := raw.(map[string]any)
		seq, _ := e["seq"].(float64)
		e["timestamp"] = base.Add(time.Duration(seq) * time.Second).Format(time.RFC3339)
		normaliseACPStudioValues(e, base)
	}
	var header map[string]any
	roundTrip(t, snap.Run, &header)
	run := map[string]any{}
	for _, k := range acpStudioHeaderKeys {
		if v, ok := header[k]; ok {
			run[k] = v
		}
	}
	return map[string]any{
		"_generated_by": acpStudioRegenerate,
		"spec":          "acp/" + tc.model,
		"events":        served,
		"run":           run,
	}
}

func roundTrip(t *testing.T, in, out any) {
	t.Helper()
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatal(err)
	}
}

func normaliseACPStudioValues(v any, base time.Time) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			switch k {
			case "started_at":
				x[k] = base.Format(time.RFC3339)
			case "_duration_ms", "duration_ms":
				x[k] = 0
			default:
				normaliseACPStudioValues(child, base)
			}
		}
		if attempt, ok := x["attempt"].(map[string]any); ok {
			if _, ok := attempt["id"].(string); ok {
				attempt["id"] = "attempt-1"
			}
		}
	case []any:
		for _, child := range x {
			normaliseACPStudioValues(child, base)
		}
	}
}

// acpStudioDiff lists the paths where the emitted and committed fixtures
// differ, with both values: a renamed or dropped key shows as absent on
// one side, a changed value as the two values.
func acpStudioDiff(emitted, committed any, path string) []string {
	switch e := emitted.(type) {
	case map[string]any:
		c, ok := committed.(map[string]any)
		if !ok {
			break
		}
		keys := map[string]bool{}
		for k := range e {
			keys[k] = true
		}
		for k := range c {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		var out []string
		for _, k := range sorted {
			ev, inE := e[k]
			cv, inC := c[k]
			switch {
			case !inE:
				out = append(out, fmt.Sprintf("%s.%s: emitted <absent>, committed %v", path, k, cv))
			case !inC:
				out = append(out, fmt.Sprintf("%s.%s: emitted %v, committed <absent>", path, k, ev))
			default:
				out = append(out, acpStudioDiff(ev, cv, path+"."+k)...)
			}
		}
		return out
	case []any:
		c, ok := committed.([]any)
		if !ok {
			break
		}
		var out []string
		for i := range max(len(e), len(c)) {
			p := fmt.Sprintf("%s[%d]", path, i)
			switch {
			case i >= len(e):
				out = append(out, fmt.Sprintf("%s: emitted <absent>, committed %v", p, c[i]))
			case i >= len(c):
				out = append(out, fmt.Sprintf("%s: emitted %v, committed <absent>", p, e[i]))
			default:
				out = append(out, acpStudioDiff(e[i], c[i], p)...)
			}
		}
		return out
	}
	if !reflect.DeepEqual(emitted, committed) {
		return []string{fmt.Sprintf("%s: emitted %v, committed %v", path, emitted, committed)}
	}
	return nil
}

// assertACPStudioKeys names the keys the Studio projections read through the
// constants that define them: credroute's event keys on the step and
// delegate events, and on the node output the backend stamp and the keys of
// the cost.Annotate convention. The value comparison above covers the
// writers that spell those keys as literals.
func assertACPStudioKeys(t *testing.T, path string, committed map[string]any) {
	t.Helper()
	annotated := map[string]any{}
	cost.Annotate(annotated, "acp/"+acprunnertest.ClaudeModel, 10, 3)
	outputKeys := []string{delegate.BackendNameKey}
	for k := range annotated {
		outputKeys = append(outputKeys, k)
	}
	credentialKeys := []string{credroute.EventKeyChannel, credroute.EventKeySlot, credroute.EventKeyFingerprint}
	events, _ := committed["events"].([]any)
	seen := map[string]bool{}
	for _, raw := range events {
		e, _ := raw.(map[string]any)
		typ, _ := e["type"].(string)
		data, _ := e["data"].(map[string]any)
		if e["node_id"] != "work" {
			continue
		}
		switch store.EventType(typ) {
		case store.EventLLMStepFinished, store.EventDelegateFinished:
			for _, k := range credentialKeys {
				if _, ok := data[k]; !ok {
					t.Errorf("%s: %s carries no %s", path, typ, k)
				}
			}
			seen[typ] = true
		case store.EventNodeFinished:
			output, _ := data["output"].(map[string]any)
			for _, k := range outputKeys {
				if _, ok := output[k]; !ok {
					t.Errorf("%s: node_finished output carries no %s", path, k)
				}
			}
			seen[typ] = true
		}
	}
	for _, typ := range []store.EventType{store.EventLLMStepFinished, store.EventDelegateFinished, store.EventNodeFinished} {
		if !seen[string(typ)] {
			t.Errorf("%s: no %s event for the ACP node", path, typ)
		}
	}
}
