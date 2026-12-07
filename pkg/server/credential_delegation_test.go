package server

import (
	"encoding/json"
	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/cloudsched"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/trigger"
	"github.com/SocialGouv/iterion/pkg/webhooks"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublicLaunchCannotChooseCredentialDelegate(t *testing.T) {
	f := newLaunchSourceFixture(t, "cloud")
	w := postLaunch(t, f.s, f.member, `{"bot_id":"probe-bot","credential_user_id":"forged-administrator","CredentialUserID":"forged-administrator"}`)
	if w.Code != 400 || len(f.cap.all()) != 0 {
		t.Fatalf("forged delegate accepted: status=%d", w.Code)
	}
	w = postLaunch(t, f.s, f.member, `{"bot_id":"probe-bot"}`)
	if w.Code != 202 {
		t.Fatalf("ordinary launch=%d %s", w.Code, w.Body.String())
	}
	if got := f.cap.only(t).spec.CredentialUserID; got != "" {
		t.Fatalf("public launch chose delegate %q", got)
	}
}
func TestScheduleCredentialDelegateComesFromStoredCreator(t *testing.T) {
	spec := buildScheduledLaunchSpec(cloudsched.ScheduledBot{ID: "schedule", CreatedBy: "stored-creator", Vars: map[string]string{"credential_user_id": "forged-administrator"}}, "", "", nil, nil)
	if spec.CredentialUserID != "stored-creator" {
		t.Fatal("schedule delegate was not taken from stored creator")
	}
}

func TestTriggerCreatorCannotBeChosenByPublicPayload(t *testing.T) {
	s := newTriggerTestServer(t)
	body := `{"bot_id":"feature-dev","invocation":"board","mode":"board","created_by":"forged-administrator","credential_user_id":"forged-administrator"}`
	r := httptest.NewRequest("POST", "/api/v1/triggers", strings.NewReader(body)).WithContext(auth.WithIdentity(t.Context(), auth.Identity{UserID: "authenticated-author"}))
	w := httptest.NewRecorder()
	s.handleCreateTrigger(w, r)
	if w.Code != 201 {
		t.Fatalf("create=%d %s", w.Code, w.Body.String())
	}
	var sub trigger.Subscription
	if err := json.Unmarshal(w.Body.Bytes(), &sub); err != nil {
		t.Fatal(err)
	}
	if sub.CreatedBy != "authenticated-author" {
		t.Fatalf("creator=%q", sub.CreatedBy)
	}
	stored, err := s.cfg.TriggerStore.Get(r.Context(), sub.ID)
	if err != nil || stored.CreatedBy != sub.CreatedBy {
		t.Fatal("trusted author not persisted")
	}
}

func TestAutomationCredentialDelegateDoesNotChangeRunOwner(t *testing.T) {
	for _, lane := range []string{"subscription", "schedule", "webhook"} {
		t.Run(lane, func(t *testing.T) {
			pub := &spinePublisher{}
			s := newGatedSpineServer(t, gateSpec{id: "t1"}, pub)
			var err error
			switch lane {
			case "subscription":
				plan := spinePlan("t1")
				plan.CredentialUserID = "stored-author"
				_, err = s.triggerLauncher().Launch(spineCtx(t), plan)
			case "schedule":
				sb := cloudsched.ScheduledBot{ID: "schedule", TenantID: "t1", BotID: "probe", CreatedBy: "stored-author"}
				err = s.launchScheduledBot(spineCtx(t), sb)
			case "webhook":
				_, err = s.launchWebhookBot(store.WithIdentity(spineCtx(t), "t1", webhookActor("webhook")), webhookLaunch(nil, ""), webhooks.Config{ID: "webhook", TenantID: "t1", CreatedBy: "stored-author"}, "probe", nil, "", "", "", nil, nil, store.RunTrustDefault, "", "", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			if pub.lastSpec().CredentialUserID != "stored-author" {
				t.Fatal("stored author not propagated")
			}
			if pub.owner == "stored-author" || pub.owner == "" {
				t.Fatalf("delegation changed machine run owner %q", pub.owner)
			}
		})
	}
}
