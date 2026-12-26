package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/pricefeed"
	natsq "github.com/iterion-cloud/iterion/pkg/queue/nats"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func dispatchContext(t *testing.T, actor auth.Identity) context.Context {
	t.Helper()
	ctx, err := auth.WithActID(auth.WithIdentity(t.Context(), actor), "")
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

type parkedQueue struct {
	*fakeDLQQueue
	before      func()
	failCleanup bool
}

func (q *parkedQueue) RepublishParked(ctx context.Context, pool string, want natsq.DLQMessage) (string, error) {
	if q.before != nil {
		q.before()
	}
	if q.failCleanup {
		q.republished = append(q.republished, want.RunID)
		return want.RunID, errors.New("cleanup unavailable")
	}
	return q.fakeDLQQueue.RepublishParked(ctx, pool, want)
}

func TestDispatchDLQ(t *testing.T) {
	for _, scenario := range []string{"normal", "swap", "demoted", "cleanup", "lost"} {
		t.Run(scenario, func(t *testing.T) {
			a, b, id, demote := platformReplicas(t)
			ctx := dispatchContext(t, id)
			fs, err := store.New(filepath.Join(t.TempDir(), "store"))
			if err != nil {
				t.Fatal(err)
			}
			a.cfg.Store, b.cfg.Store = fs, fs
			q := &parkedQueue{fakeDLQQueue: newFakeDLQQueue()}
			a.queue, b.queue = q, q
			world := dlqWorld{q: q.fakeDLQQueue, runs: fs}
			world.park(t, 7, "run-private", "failure")
			switch scenario {
			case "swap":
				q.before = func() { q.park(7, "replacement", "failure") }
			case "demoted":
				q.before = demote
			case "cleanup":
				q.failCleanup = true
			case "lost":
				q.failReplay = errors.New("no reply")
			}
			call := func(s *Server, ctx context.Context, discard bool) *httptest.ResponseRecorder {
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/admin/dlq/7", nil)
				r.SetPathValue("seq", "7")
				w := httptest.NewRecorder()
				if discard {
					s.handleDLQDiscard(w, r)
				} else {
					s.handleDLQReplay(w, r)
				}
				return w
			}
			first := call(a, ctx, false)
			again := call(b, ctx, false)
			if scenario == "normal" && (!strings.Contains(first.Body.String(), auth.ActID(ctx)) || !strings.Contains(again.Body.String(), auth.ActID(ctx))) {
				t.Error("missing DLQ receipt")
			}
			if strings.Contains(again.Body.String(), "run-private") {
				t.Fatal("protected result repeated")
			}

			switch scenario {
			case "swap", "lost":
				if first.Code != 409 || again.Code != 409 || len(q.republished) != 0 {
					t.Fatalf("unconfirmed replay %d %d", first.Code, again.Code)
				}
				if scenario == "lost" {
					q.failReplay = nil
					if retry := call(b, dispatchContext(t, id), false); retry.Code != 409 || len(q.republished) != 0 {
						t.Fatal("lost publication repeated")
					}
				}
			case "demoted":
				if first.Code < 400 || again.Code < 400 || strings.Contains(first.Body.String(), "run-private") || len(q.republished) != 1 {
					t.Fatalf("result disclosure %d %d", first.Code, again.Code)
				}
			case "cleanup":
				if first.Code != 409 || !strings.Contains(first.Body.String(), string(auth.DispatchCleanup)) || again.Code != 409 || call(b, dispatchContext(t, id), false).Code != 409 {
					t.Fatalf("cleanup %d %d", first.Code, again.Code)
				}
				discard := dispatchContext(t, id)
				if call(b, discard, true).Code != 204 || call(a, discard, true).Code != 200 || len(q.discarded) != 1 || len(q.republished) != 1 {
					t.Fatal("cleanup failed or published twice")
				}
			default:
				if first.Code != 200 || again.Code != 200 || len(q.republished) != 1 {
					t.Fatalf("normal replay %d %d", first.Code, again.Code)
				}
			}
		})
	}
}

func TestDispatchWebhook(t *testing.T) {
	a, b, id, _ := platformReplicas(t)
	fixture := newWebhookTestServer(t)
	_, d := failedDurableWebhook(t, fixture)
	team, err := fixture.authStore().GetTeam(t.Context(), d.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.authStore().CreateTeam(t.Context(), team); err != nil {
		t.Fatal(err)
	}
	a.cfg.WorkDir, b.cfg.WorkDir = fixture.cfg.WorkDir, fixture.cfg.WorkDir
	a.webhookCounter, b.webhookCounter = fixture.webhookCounter, fixture.webhookCounter
	a.webhookConfigs, b.webhookConfigs = fixture.webhookConfigs, fixture.webhookConfigs
	a.webhookDeliveries, b.webhookDeliveries = fixture.webhookDeliveries, fixture.webhookDeliveries
	calls := 0
	launch := func(ctx context.Context, _ string, _ map[string]string, _, _, _ string, _, _ map[string]string) (string, error) {
		actual, _ := auth.FromContext(ctx)
		if actual.IsSuperAdmin || actual.TeamID != d.TenantID || actual.Kind != auth.KindWebhook {
			t.Fatal("operator authority leaked to webhook")
		}
		held, err := b.authSvc.WebhookRetryHeld(ctx, d.ID)
		if err != nil || !held {
			t.Fatal("automatic retry not fenced")
		}
		calls++
		return "one-run", nil
	}
	a.webhookLaunchBot, b.webhookLaunchBot = launch, launch
	ctx := dispatchContext(t, id)
	call := func(s *Server) int {
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/webhooks/deliveries/"+d.ID+"/retry", nil)
		r.SetPathValue("id", d.ID)
		s.handleRetryWebhookDelivery(w, r)
		return w.Code
	}
	first, repeat := call(a), call(b)
	row, err := a.webhookDeliveries.Get(ctx, d.ID)
	if first != 202 || repeat != 200 || calls != 1 || err != nil || row.Attempts != d.Attempts+1 || row.RunID != "one-run" {
		t.Fatalf("retry %d %d, calls %d, attempts %d -> %d status %s", first, repeat, calls, d.Attempts, row.Attempts, row.Status)
	}
}

func TestDispatchExecPriceFeed(t *testing.T) {
	a, b, id, _ := platformReplicas(t)
	t.Setenv(priceFeedExecEnv, "1")
	if !priceFeedExecAllowed() {
		t.Fatal("fixture deployment switch not set")
	}
	configs, states := pricefeed.NewMemoryConfigStore(), pricefeed.NewMemoryStateStore()
	a.priceFeedConfigs, b.priceFeedConfigs = configs, configs
	a.priceFeedStates, b.priceFeedStates = states, states
	ctx := dispatchContext(t, id)
	const doc = pricefeed.PlatformConfigDocID
	path := writeTariffScript(t, 1, 2)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, append(original, []byte("\nprintf x >> \"$0.calls\"\n")...), 0700); err != nil {
		t.Fatal(err)
	}
	if err = configs.Put(ctx, doc, &pricefeed.ConfigRecord{Feeds: []pricefeed.FeedConfig{priceFeedFeed(path)}}); err != nil {
		t.Fatal(err)
	}
	call := func(s *Server) int {
		w := httptest.NewRecorder()
		s.handleSyncPlatformPriceFeeds(w, priceFeedReq(ctx, "POST", "/api/admin/price-feeds/sync", "{}"))
		return w.Code
	}
	first, repeat := call(a), call(b)
	calls, err := os.ReadFile(path + ".calls")
	row, getErr := states.Get(ctx, pricefeed.StateDocID(doc, "scw"))
	if first != 200 || repeat != 200 || err != nil || string(calls) != "x" || getErr != nil || row == nil || row.Status != pricefeed.StateOK {
		t.Fatalf("exec %d %d, calls %d, state written %v", first, repeat, len(calls), row != nil)
	}
}
