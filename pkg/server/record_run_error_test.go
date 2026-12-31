package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/cloudsched"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// Schedules, trigger subscriptions, webhook deliveries and board cards each
// keep a copy of their last run's Error (LastRunError). A copy stamped by a
// runner that named a capped key in a capacity park, or restored from a
// backup, still carries the key; the record carries no credential stamp to
// judge a reader by, so every surface serving it reads the sentence unnamed —
// a super-admin included (the run's snapshot is where the key is judged).

const recordParkKey = "fp-record-capped"

// recordParkError is the run Error a runner wrote when a capacity park lost
// its place, in the form that named the key.
const recordParkError = "parked: the capacity place its admission reserved on " + recordParkKey +
	" was taken while the queue redelivered it — the run resumes by itself once a slot frees"

// wantRecordUnnamed fails unless body carries the park's sentence without
// its key.
func wantRecordUnnamed(t *testing.T, surface string, body []byte) {
	t.Helper()
	if strings.Contains(string(body), recordParkKey) {
		t.Fatalf("%s serves the capped key %q from a stored run error copy: %s", surface, recordParkKey, body)
	}
	if !strings.Contains(string(body), legacyParkUnnamed) {
		t.Fatalf("%s no longer serves the park's sentence: %s", surface, body)
	}
}

func TestRecordRunError_ScheduleRoutesServeItUnnamed(t *testing.T) {
	s := newScheduleTestServer(t)
	ctx := superAdminCtx()
	w := httptest.NewRecorder()
	s.handleCreateSchedule(w, scheduleReq(ctx, "POST", "/api/teams/t1/schedules", `{"bot_id":"a","cron":"0 * * * *"}`, "t1", ""))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created cloudsched.ScheduledBot
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.ScheduledBots.MarkRunOutcome(context.Background(), created.ID, "run-1", string(store.RunStatusFailedResumable), recordParkError, "CRED_SLOT_WAIT", time.Now()); err != nil {
		t.Fatalf("stamp the legacy outcome: %v", err)
	}

	t.Run("list", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.handleListSchedules(w, scheduleReq(ctx, "GET", "/api/teams/t1/schedules", "", "t1", ""))
		if w.Code != http.StatusOK {
			t.Fatalf("list: %d %s", w.Code, w.Body.String())
		}
		wantRecordUnnamed(t, "GET /api/teams/{id}/schedules", w.Body.Bytes())
	})
	t.Run("patch", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.handleUpdateSchedule(w, scheduleReq(ctx, "PATCH", "/api/teams/t1/schedules/"+created.ID, `{"disabled":true}`, "t1", created.ID))
		if w.Code != http.StatusOK {
			t.Fatalf("patch: %d %s", w.Code, w.Body.String())
		}
		wantRecordUnnamed(t, "PATCH /api/teams/{id}/schedules/{sid}", w.Body.Bytes())
	})

	stored, err := s.cfg.ScheduledBots.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastRunError != recordParkError {
		t.Fatalf("a read rewrote the stored copy: %q", stored.LastRunError)
	}
}

func TestRecordRunError_TriggerRoutesServeItUnnamed(t *testing.T) {
	srv := newTriggerTestServer(t)
	body := `{"bot_id":"feature-dev","invocation":"board","mode":"board","match":{"sources":["board"]}}`
	rec := httptest.NewRecorder()
	srv.handleCreateTrigger(rec, httptest.NewRequest(http.MethodPost, "/api/v1/triggers", bytes.NewBufferString(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created trigger.Subscription
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if err := srv.cfg.TriggerStore.MarkRunOutcome(context.Background(), created.ID, "run-1", string(store.RunStatusFailedResumable), recordParkError, "CRED_SLOT_WAIT", time.Now()); err != nil {
		t.Fatalf("stamp the legacy outcome: %v", err)
	}

	t.Run("list", func(t *testing.T) {
		rec := httptest.NewRecorder()
		srv.handleListTriggers(rec, httptest.NewRequest(http.MethodGet, "/api/v1/triggers", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
		}
		wantRecordUnnamed(t, "GET /api/v1/triggers", rec.Body.Bytes())
	})
	t.Run("get", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/triggers/"+created.ID, nil)
		req.SetPathValue("id", created.ID)
		rec := httptest.NewRecorder()
		srv.handleGetTrigger(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
		}
		wantRecordUnnamed(t, "GET /api/v1/triggers/{id}", rec.Body.Bytes())
	})
	t.Run("put", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/triggers/"+created.ID, bytes.NewBufferString(body))
		req.SetPathValue("id", created.ID)
		rec := httptest.NewRecorder()
		srv.handleUpdateTrigger(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("put: %d %s", rec.Code, rec.Body.String())
		}
		wantRecordUnnamed(t, "PUT /api/v1/triggers/{id}", rec.Body.Bytes())
	})

	stored, err := srv.cfg.TriggerStore.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastRunError != recordParkError {
		t.Fatalf("a read rewrote the stored copy: %q", stored.LastRunError)
	}
}

func TestRecordRunError_WebhookDeliveriesServeItUnnamed(t *testing.T) {
	s := newOrgTestServer(t)
	s.webhookConfigs = webhooks.NewMemoryConfigStore()
	s.webhookDeliveries = webhooks.NewMemoryDeliveryStore()
	ctx := context.Background()
	if err := s.webhookConfigs.Create(ctx, webhooks.Config{ID: "wh-1", TenantID: "t1", Name: "gl", Provider: webhooks.ProviderGitLab, Enabled: true, BotIDs: []string{"review-pr"}}); err != nil {
		t.Fatalf("seed webhook: %v", err)
	}
	if err := s.webhookDeliveries.Insert(ctx, webhooks.Delivery{ID: "dl-1", TenantID: "t1", WebhookID: "wh-1", Status: webhooks.StatusLaunched, RunID: "run-1", ReceivedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("seed delivery: %v", err)
	}
	if err := s.webhookDeliveries.MarkRunOutcome(ctx, "dl-1", "run-1", string(store.RunStatusFailedResumable), recordParkError, "CRED_SLOT_WAIT", time.Now()); err != nil {
		t.Fatalf("stamp the legacy outcome: %v", err)
	}

	r := httptest.NewRequest(http.MethodGet, "/api/teams/t1/webhooks/wh-1/deliveries", nil).WithContext(superAdminCtx())
	r.SetPathValue("id", "t1")
	r.SetPathValue("webhook_id", "wh-1")
	w := httptest.NewRecorder()
	s.handleListWebhookDeliveries(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	wantRecordUnnamed(t, "GET /api/teams/{id}/webhooks/{webhook_id}/deliveries", w.Body.Bytes())

	stored, err := s.webhookDeliveries.Get(ctx, "dl-1")
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastRunError != recordParkError {
		t.Fatalf("a read rewrote the stored copy: %q", stored.LastRunError)
	}
}

// The pipeline board's upsert answers with the card it updated, through its
// own encoder: the card's copy is read unnamed there too.
func TestRecordRunError_PipelineUpsertServesItUnnamed(t *testing.T) {
	env := newPipelineBoardTestEnv(t)
	body := `{"bot":"review","title":"Asset fort","bot_args":{"input_path":"requests/fort.json"},"upsert":true}`
	resp, err := http.Post(env.http.URL+"/api/v1/pipeline-board/tasks", "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	var first native.Issue
	err = json.NewDecoder(resp.Body).Decode(&first)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: status %d, decode %v", resp.StatusCode, err)
	}
	if err := env.board.SetLastRun(first.ID, "run-1", ""); err != nil {
		t.Fatalf("SetLastRun: %v", err)
	}
	if err := env.board.SetRunOutcome(first.ID, "run-1", string(store.RunStatusFailedResumable), recordParkError, "CRED_SLOT_WAIT", time.Now()); err != nil {
		t.Fatalf("stamp the legacy outcome: %v", err)
	}

	resp, err = http.Post(env.http.URL+"/api/v1/pipeline-board/tasks", "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upsert status = %d, want 200", resp.StatusCode)
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	wantRecordUnnamed(t, "POST /api/v1/pipeline-board/tasks (upsert)", buf.Bytes())

	stored, err := env.board.Get(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastRunError != recordParkError {
		t.Fatalf("a read rewrote the stored copy: %q", stored.LastRunError)
	}
}
