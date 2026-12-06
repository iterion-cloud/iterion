package trigger

import "testing"

func TestTriggerCredentialDelegateComesFromSubscription(t *testing.T) {
	e := &Evaluator{}
	sub := Subscription{BotID: "bot", CreatedBy: "stored-author", Vars: map[string]string{"credential_user_id": "forged-var"}}
	plan := e.buildPlan(sub, Event{Payload: map[string]any{"credential_user_id": "forged-event"}})
	if plan.CredentialUserID != "stored-author" {
		t.Fatal("event or vars changed the stored credential author")
	}
}
