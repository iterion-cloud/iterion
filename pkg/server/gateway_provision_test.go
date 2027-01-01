package server

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/botsource"
	"github.com/iterion-cloud/iterion/pkg/llmgateway/catalog"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const gatewayProvisionPath = "/api/teams/tx/gateway/keys/provision"
const gatewayProvisionBody = `{"name":"services/nightly/test","bot":"nightly","model":"mistral/deep:v4","request_id":"first","repo":"org/repo"}`

func TestGatewayProvisionRejectsInvalidScope(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		before := f.everything()
		for _, body := range []string{
			strings.Replace(gatewayProvisionBody, "nightly\",\"model", "\",\"model", 1),
			strings.Replace(gatewayProvisionBody, "org/repo", "", 1),
			strings.Replace(gatewayProvisionBody, "org/repo", "org/*", 1),
			strings.Replace(gatewayProvisionBody, "org/repo", "Org/News", 1),
			strings.Replace(gatewayProvisionBody, "mistral/deep:v4", "", 1),
			strings.Replace(gatewayProvisionBody, "first", "", 1),
			strings.Replace(gatewayProvisionBody, "{", `{"base_url":"https://other.invalid",`, 1),
		} {
			f.wants(400, "gateway_invalid", "teamadmin", "POST", gatewayProvisionPath, body)
		}
		f.wants(409, "gateway_bot_unavailable", "teamadmin", "POST", gatewayProvisionPath, gatewayProvisionBody)
		if !reflect.DeepEqual(before, f.everything()) {
			f.Fatal("rejected request changed gateway")
		}
	})
}

func TestGatewayProvisionDedicatedToken(t *testing.T) {
	gatewayScenario(t, func(f *gatewayFixture) {
		ctx := f.Context()
		vault, _ := provisionStores(f.T)
		f.a.sealer, f.a.apiKeys = vault.sealer, vault.apiKeys
		f.a.botSources = botsource.NewMemoryStore()
		_, err := f.a.botSources.Create(store.WithTenant(ctx, "tx"), botsource.BotSource{TenantID: "tx", Slug: "nightly", Files: map[string]string{botsource.MainBotFile: "workflow nightly"}})
		f.ok(err)
		f.wants(409, "gateway_model_unavailable", "teamadmin", "POST", gatewayProvisionPath, gatewayProvisionBody)
		f.gateway.Catalog = catalog.NewMemory()
		f.ok(stockGateway(ctx, f.gateway, true))
		w := f.do(f.a, f.bearers["teamadmin"], "POST", "/api/me/gateway-provision-tokens", `{"name":"agent","team_id":"tx"}`, 201)
		token := policyResult[patCreatedView](f.T, w).Token
		if token == "" {
			f.Fatal("no token issued")
		}
		var first GatewayProvisionResult
		for i := range 2 {
			w = f.ask(token, "POST", gatewayProvisionPath, gatewayProvisionBody)
			var result GatewayProvisionResult
			var fields map[string]any
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || json.Unmarshal(w.Body.Bytes(), &fields) != nil || len(fields) != 2 || result.CredentialID == "" || result.KeyID == "" {
				f.Fatalf("provision: status %d, expected exactly two identifiers", w.Code)
			}
			if i == 0 {
				first = result
			} else if first != result {
				f.Fatal("replay returned different identifiers")
			}
		}
		row, err := f.a.apiKeys.Get(teamTenantCtx(ctx, "tx"), first.CredentialID)
		f.ok(err)
		if row.ScopeTeamID != "tx" || !reflect.DeepEqual(row.Repos, []string{"org/repo"}) || !reflect.DeepEqual(row.Bots, []string{"nightly"}) {
			f.Fatal("wrong stored credential audience")
		}
		if len(f.rows("tx", "llm_gateway.provision_bot")) == 0 {
			f.Fatal("missing provisioning audit")
		}
	})
}
