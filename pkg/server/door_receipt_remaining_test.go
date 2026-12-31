package server

// The doors the first receipt fixture does not mount. Each receipt names
// the request as sent, is asked before the target is read, and answers
// the retry of a committed act after a later edit or a deletion (ADR-191
// §8; plan §4: bind the public inputs, check a matching receipt before
// any fresh conflict).

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/pluginsource"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
)

func TestDoorReceiptsOfTheRemainingDoors(t *testing.T) {
	policyWitness(t, "webhook-rotate-after-delete", func(f *policyFixture) {
		doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/webhooks"
		w := doorSend(f, f.a, access, "POST", list, `{"name":"w","provider":"gitlab","bot_ids":["b"]}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		id := doorWebhookID(f, w)
		w = doorSend(f, f.a, access, "POST", list+"/"+id+"/rotate", "", doorKey(doorKey3)...)
		doorExpect(f, "rotate", w, 200)
		w = doorSend(f, f.a, access, "DELETE", list+"/"+id, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		w = doorSend(f, f.b, access, "POST", list+"/"+id+"/rotate", "", doorKey(doorKey3)...)
		doorExpect(f, "rotate-replay-after-delete", w, 200)
		if body := w.Body.String(); doorCode(w) != "" || len(body) > 120 {
			f.Errorf("DOOR rotate-replay-after-delete: the replay discloses a one-time value: %s", body)
		}
	})
	policyWitness(t, "share-rotate-after-delete", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/config-shares"
		create := `{"bot_id":"feed","repo_url":"https://github.com/o/r","repo_ref":"main","config_path":"settings.json","allowed_paths":["categories.a11y.editorial"]}`
		w := doorSend(f, f.a, access, "POST", list, create, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 201)
		rows, err := d.shares.ListByTenant(f.Context(), "tx")
		if err != nil || len(rows) != 1 {
			f.Fatalf("DOOR share-rotate: %d rows (%v)", len(rows), err)
		}
		w = doorSend(f, f.a, access, "POST", list+"/"+rows[0].ID+"/rotate", "", doorKey(doorKey3)...)
		doorExpect(f, "rotate", w, 200)
		w = doorSend(f, f.a, access, "DELETE", list+"/"+rows[0].ID, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		w = doorSend(f, f.b, access, "POST", list+"/"+rows[0].ID+"/rotate", "", doorKey(doorKey3)...)
		doorExpect(f, "rotate-replay-after-delete", w, 200)
		if body := w.Body.String(); len(body) > 120 {
			f.Errorf("DOOR rotate-replay-after-delete: the replay discloses a one-time value: %s", body)
		}
	})
	policyWitness(t, "bot-binding-update", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		binding := secrets.BotSecretBinding{ID: "bd1", TenantID: "tx", BotID: "b", Kind: secrets.BindingKindSecret, SecretID: "s1", SecretNameForWorkflow: "TOKEN"}
		if err := binding.Validate(); err != nil {
			f.Fatal(err)
		}
		if err := d.bindings.Create(store.WithTenant(f.Context(), "tx"), binding); err != nil {
			f.Fatal(err)
		}
		const path = "/api/teams/tx/bots/b/bindings/bd1"
		first := `{"allowed_hosts":["a.example.test"]}`
		w := doorSend(f, f.a, access, "PATCH", path, first, doorKey(doorKey4)...)
		doorExpect(f, "update", w, 200)
		// The same id, another patch: not this intent.
		w = doorSend(f, f.a, access, "PATCH", path, `{"allowed_hosts":["b.example.test"]}`, doorKey(doorKey4)...)
		doorExpect(f, "update-mismatch", w, 422)
		// A later editor's change does not turn the identical retry into a mismatch.
		w = doorSend(f, f.b, d.owner.AccessToken, "PATCH", path, `{"secret_name_for_workflow":"OTHER"}`, doorKey(doorKey1)...)
		doorExpect(f, "later-edit", w, 200)
		w = doorSend(f, f.b, access, "PATCH", path, first, doorKey(doorKey4)...)
		doorExpect(f, "update-replay-after-later-edit", w, 200)
	})
	policyWitness(t, "plugin-source-update", func(f *policyFixture) {
		d := doorMount(f)
		doorTeamAdmin(f)
		access := f.member.AccessToken
		source := pluginsource.PluginSource{ID: "ps1", TenantID: "tx", Name: "deploy", GitURL: "https://git.example.test/deploy.git", Ref: "v1", Enabled: true, CreatedAt: time.Now(), UpdatedAt: time.Now()}
		if err := d.plugins.Create(store.WithTenant(f.Context(), "tx"), source); err != nil {
			f.Fatal(err)
		}
		const path = "/api/teams/tx/plugin-sources/ps1"
		// Disabling a healthy source verifies nothing: no clone is needed.
		first := `{"enabled":false}`
		w := doorSend(f, f.a, access, "PATCH", path, first, doorKey(doorKey4)...)
		doorExpect(f, "update", w, 200)
		w = doorSend(f, f.a, access, "PATCH", path, `{"enabled":false,"name":"other"}`, doorKey(doorKey4)...)
		doorExpect(f, "update-mismatch", w, 422)
		w = doorSend(f, f.b, d.owner.AccessToken, "PATCH", path, `{"enabled":true}`, doorKey(doorKey1)...)
		doorExpect(f, "later-edit", w, 200)
		w = doorSend(f, f.b, access, "PATCH", path, first, doorKey(doorKey4)...)
		doorExpect(f, "update-replay-after-later-edit", w, 200)
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 200)
		w = doorSend(f, f.b, access, "PATCH", path, first, doorKey(doorKey4)...)
		doorExpect(f, "update-replay-after-delete", w, 200)
	})
	policyWitness(t, "connection-patch", func(f *policyFixture) {
		d := doorMount(f)
		connections := connection.NewMemoryStore()
		for _, s := range []*Server{f.a, f.b} {
			s.connectorCatalog = connection.BakedCatalog()
			s.connectionStore = connections
			s.registerConnectionRoutes()
		}
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/teams/tx/connections"
		w := doorSend(f, f.a, access, "POST", list, `{"connector":"forgejo","alias":"main","base_url":"https://git.example.com","scheme_id":"token","token":"probe-token"}`, doorKey(doorKey1)...)
		doorExpect(f, "create", w, 200)
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
			f.Fatalf("DOOR connection create: no id in %s", w.Body.String())
		}
		// The identical create under the same id answers the receipt alone.
		w = doorSend(f, f.b, access, "POST", list, `{"connector":"forgejo","alias":"main","base_url":"https://git.example.com","scheme_id":"token","token":"probe-token"}`, doorKey(doorKey1)...)
		doorExpect(f, "create-replay", w, 200)
		if body := w.Body.String(); len(body) > 120 {
			f.Errorf("DOOR connection create-replay: the replay discloses the connection: %s", body)
		}
		path := list + "/" + created.ID
		first := `{"display_name":"Renamed"}`
		w = doorSend(f, f.a, access, "PATCH", path, first, doorKey(doorKey4)...)
		doorExpect(f, "update", w, 200)
		w = doorSend(f, f.a, access, "PATCH", path, `{"display_name":"Renamed","capabilities":["trigger"]}`, doorKey(doorKey4)...)
		doorExpect(f, "update-mismatch", w, 422)
		w = doorSend(f, f.b, d.owner.AccessToken, "PATCH", path, `{"display_name":"Owner"}`, "Idempotency-Key", doorKey3, tenantScopeHeader, "tx")
		doorExpect(f, "later-edit", w, 200)
		w = doorSend(f, f.b, access, "PATCH", path, first, doorKey(doorKey4)...)
		doorExpect(f, "update-replay-after-later-edit", w, 200)
		w = doorSend(f, f.a, access, "DELETE", path, "", doorKey(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		w = doorSend(f, f.b, access, "PATCH", path, first, doorKey(doorKey4)...)
		doorExpect(f, "update-replay-after-delete", w, 200)
	})
	policyWitness(t, "trigger", func(f *policyFixture) {
		doorMount(f)
		subscriptions := trigger.NewMemorySubscriptionStore()
		for _, s := range []*Server{f.a, f.b} {
			s.cfg.TriggerStore = subscriptions
			s.registerTriggerRoutes()
		}
		doorTeamAdmin(f)
		access := f.member.AccessToken
		const list = "/api/v1/triggers"
		inTeam := func(key string) []string { return []string{"Idempotency-Key", key, tenantScopeHeader, "tx"} }
		first := `{"bot_id":"review-pr","match":{"kinds":["issue"]}}`
		w := doorSend(f, f.a, access, "POST", list, first, inTeam(doorKey1)...)
		doorExpect(f, "create", w, 201)
		if w.Code != 201 {
			f.Errorf("DOOR trigger create: %s", w.Body.String())
			return
		}
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
			f.Fatalf("DOOR trigger create: no id in %s", w.Body.String())
		}
		w = doorSend(f, f.b, access, "POST", list, first, inTeam(doorKey1)...)
		doorExpect(f, "create-replay", w, 200)
		w = doorSend(f, f.b, access, "POST", list, `{"bot_id":"review-pr","match":{"kinds":["pr"]}}`, inTeam(doorKey1)...)
		doorExpect(f, "create-mismatch", w, 422)
		path := list + "/" + created.ID
		edit := `{"bot_id":"review-pr","match":{"kinds":["issue"]},"enabled":false}`
		w = doorSend(f, f.a, access, "PUT", path, edit, inTeam(doorKey4)...)
		doorExpect(f, "update", w, 200)
		w = doorSend(f, f.a, access, "PUT", path, `{"bot_id":"review-pr","match":{"kinds":["issue"]},"enabled":true}`, inTeam(doorKey4)...)
		doorExpect(f, "update-mismatch", w, 422)
		w = doorSend(f, f.b, access, "DELETE", path, "", inTeam(doorKey2)...)
		doorExpect(f, "delete", w, 204)
		w = doorSend(f, f.a, access, "DELETE", path, "", inTeam(doorKey2)...)
		doorExpect(f, "delete-replay", w, 200)
		w = doorSend(f, f.b, access, "PUT", path, edit, inTeam(doorKey4)...)
		doorExpect(f, "update-replay-after-delete", w, 200)
	})
}
