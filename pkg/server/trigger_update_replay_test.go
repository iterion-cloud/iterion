package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

// A committed trigger update replays as done after a later edit, whichever
// credential-decision grant the original edit required: the grant lives in
// the keyed receipt binding, not in the stored row the later edit
// overwrote. Both grant variants are exercised in both orders.
func TestTriggerUpdateReplayAfterLaterEdit(t *testing.T) {
	for _, test := range []struct {
		name, original, later string
	}{
		{
			// The original edit toggles enabled only (Participate); the later
			// edit changes what the pinned subscription launches (Manage).
			name:     "participate recorded, manage derived now",
			original: `{"bot_id":"review-pr","match":{"kinds":["issue"]},"key_overrides":{"anthropic":"key-ai"},"enabled":false}`,
			later:    `{"bot_id":"review-pr","match":{"kinds":["pr"]},"key_overrides":{"anthropic":"key-ai"},"enabled":false}`,
		},
		{
			// The original edit changes what the pinned subscription launches
			// (Manage); the later edit toggles enabled only (Participate).
			name:     "manage recorded, participate derived now",
			original: `{"bot_id":"review-pr","match":{"kinds":["pr"]},"key_overrides":{"anthropic":"key-ai"},"enabled":true}`,
			later:    `{"bot_id":"review-pr","match":{"kinds":["pr"]},"key_overrides":{"anthropic":"key-ai"},"enabled":false}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			policyWitness(t, "trigger-update-replay", func(f *policyFixture) {
				doorTeamAdmin(f)
				keys := secrets.NewMemoryApiKeyStore()
				seedSweepKey(f.T, keys, "tx", "key-ai", secrets.ProviderAnthropic)
				subs := trigger.NewMemorySubscriptionStore()
				for _, s := range []*Server{f.a, f.b} {
					s.apiKeys = keys
					s.cfg.TriggerStore = subs
					s.registerTriggerRoutes()
				}
				access := f.member.AccessToken
				const list = "/api/v1/triggers"
				inTeam := func(key string) []string { return []string{"Idempotency-Key", key, tenantScopeHeader, "tx"} }
				create := `{"bot_id":"review-pr","match":{"kinds":["issue"]},"key_overrides":{"anthropic":"key-ai"}}`
				w := doorSend(f, f.a, access, "POST", list, create, inTeam(doorKey1)...)
				doorExpect(f, "create", w, 201)
				var created struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
					f.Fatalf("no id in %s", w.Body.String())
				}
				path := list + "/" + created.ID
				w = doorSend(f, f.a, access, "PUT", path, test.original, inTeam(doorKey4)...)
				doorExpect(f, "update", w, 200)
				w = doorSend(f, f.a, access, "PUT", path, test.later, inTeam(doorKey3)...)
				doorExpect(f, "later-edit", w, 200)
				w = doorSend(f, f.b, access, "PUT", path, test.original, inTeam(doorKey4)...)
				if w.Code != 200 || !strings.Contains(w.Body.String(), `"done":true`) {
					f.Fatalf("replay of a committed trigger update after a later edit answered %d (%s), want 200 done", w.Code, w.Body.String())
				}
			})
		})
	}
}
