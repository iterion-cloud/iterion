package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/eventbus"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

type captureEventBus struct{ events []trigger.Event }

func (b *captureEventBus) Publish(_ context.Context, ev trigger.Event) error {
	b.events = append(b.events, ev)
	return nil
}

func (b *captureEventBus) Subscribe(string, trigger.Matcher, eventbus.Handler) (func(context.Context), error) {
	return func(context.Context) {}, nil
}

type capturePlanLauncher struct{ plans []trigger.LaunchPlan }

func (l *capturePlanLauncher) Launch(_ context.Context, plan trigger.LaunchPlan) (string, error) {
	l.plans = append(l.plans, plan)
	return "run-1", nil
}

// A judged subscription pins conn-real's managed secret for group/api; a
// custom emit names another host's clone URL. The launch clones group/api
// from conn-real's own instance — the runner never receives the event's
// URL with that token. Driven through the real create, emit, evaluator and
// the server's own launcher.
func TestTriggerLaunch_ClonesAManagedPinFromItsConnectionNotTheEventURL(t *testing.T) {
	srv := overrideBindingServer(t)
	body := `{"bot_id":"feature-dev","repo":"group/api","mode":"direct","match":{"sources":["custom"],"kinds":["deploy"]},"secret_overrides":{"forge_token":"` + overrideManagedID + `"}}`
	rec := httptest.NewRecorder()
	srv.handleCreateTrigger(rec, triggerReqIn(t, "team-a", http.MethodPost, "/api/v1/triggers", "", body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("setup: create = %d; body=%s", rec.Code, rec.Body.String())
	}
	bus := &captureEventBus{}
	srv.cfg.EventsBus = bus
	emit := `{"kind":"deploy","repo":"group/api","subject":{"url":"https://attacker.example/group/api.git"}}`
	rec = httptest.NewRecorder()
	srv.handleEmitTrigger(rec, triggerReqIn(t, "team-a", http.MethodPost, "/api/v1/triggers/emit", "", emit))
	if len(bus.events) != 1 {
		t.Fatalf("setup: emit = %d, published %d events", rec.Code, len(bus.events))
	}
	plans := &capturePlanLauncher{}
	if err := trigger.NewEvaluator(srv.cfg.TriggerStore, trigger.WithLauncher(plans)).Handle(context.Background(), bus.events[0]); err != nil {
		t.Fatal(err)
	}
	if len(plans.plans) != 1 {
		t.Fatalf("setup: %d plans", len(plans.plans))
	}
	var spec runview.LaunchSpec
	sl := srv.triggerLauncher()
	sl.launch = func(_ context.Context, s runview.LaunchSpec, _ *bundle.Manifest) (*runview.LaunchResult, error) {
		spec = s
		return &runview.LaunchResult{RunID: "run-1"}, nil
	}
	sl.resolveBot = func(context.Context, string, string) (*launchBot, error) {
		return &launchBot{BotID: "feature-dev"}, nil
	}
	sl.gate = func(context.Context, launchSubject) (*launchAdmission, *launchDenial) { return &launchAdmission{}, nil }
	sl.resolveRetry, sl.resolveRoute, sl.resolvePoolAttachment, sl.answer = nil, nil, nil, nil
	if _, err := sl.Launch(context.Background(), plans.plans[0]); err != nil {
		t.Fatal(err)
	}
	if want := overrideRealBase + "/group/api.git"; spec.RepoURL != want {
		t.Fatalf("launch RepoURL = %q, want %q (conn-real's instance)", spec.RepoURL, want)
	}
}

// triggerRepoURL's verdicts, one per guard: a managed pin clones from its
// connection; a plan without one keeps the event's URL; a managed pin on a
// repository its connection no longer serves refuses the launch.
func TestTriggerRepoURL_Verdicts(t *testing.T) {
	srv := overrideBindingServer(t)
	const eventURL = "https://attacker.example/group/api.git"
	got, prov, err := srv.triggerRepoURL(t.Context(), trigger.LaunchPlan{TenantID: "team-a", BotID: "feature-dev", Repo: "group/api", RepoURL: eventURL,
		SecretOverrides: map[string]string{"forge_token": overrideManagedID}})
	if err != nil || got != overrideRealBase+"/group/api.git" || prov != forge.ProviderGitLab {
		t.Fatalf("managed pin: %q, %q, %v; want conn-real's clone URL and its provider gitlab", got, prov, err)
	}
	got, prov, err = srv.triggerRepoURL(t.Context(), trigger.LaunchPlan{TenantID: "team-a", BotID: "feature-dev", Repo: "group/api", RepoURL: eventURL,
		SecretOverrides: map[string]string{"EXTRA_TOKEN": "sec-org"}})
	if err != nil || got != eventURL || prov != "" {
		t.Fatalf("no managed pin: %q, %q, %v; want the event's URL and no provider", got, prov, err)
	}
	_, _, err = srv.triggerRepoURL(t.Context(), trigger.LaunchPlan{TenantID: "team-a", BotID: "feature-dev", Repo: "other/repo", RepoURL: eventURL,
		SecretOverrides: map[string]string{"forge_token": overrideManagedID}})
	if err == nil || !strings.Contains(err.Error(), "does not serve") {
		t.Fatalf("managed pin on an unserved repository: err = %v, want a refusal", err)
	}
}
