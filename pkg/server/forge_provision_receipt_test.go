package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
)

// A second service commits once the first has read the receipt history
// but before it can read the queued approval.
type decisionDuringLookup struct {
	forge.ProvisionApprovalStore
	decide func()
}

func (s *decisionDuringLookup) Get(ctx context.Context, id string) (forge.ProvisionApproval, error) {
	if s.decide != nil {
		call := s.decide
		s.decide = nil
		call()
	}
	return s.ProvisionApprovalStore.Get(ctx, id)
}

var provisionReceiptCases = []string{"approve", "reject", "refused", "overlap", "enable", "update", "trigger", "park"}

func TestForgeProvisionReceipts(t *testing.T) {
	for _, name := range provisionReceiptCases {
		policyWitness(t, name, func(f *policyFixture) {
			checkProvisionReceipt(f, nil, name)
		})
	}
}

func TestMongoForgeProvisionReceipts(t *testing.T) {
	uri := matrixMongoURI(t)
	for _, name := range provisionReceiptCases {
		t.Run(name, func(t *testing.T) {
			client, err := mongo.Connect(options.Client().ApplyURI(uri))
			if err != nil {
				t.Fatal("cannot connect to test database")
			}
			db := client.Database("iterion_provision_receipt_" + bson.NewObjectID().Hex())
			t.Cleanup(func() {
				ctx, cancel := mongotest.TeardownCtx()
				defer cancel()
				if db.Drop(ctx) != nil || client.Disconnect(ctx) != nil {
					t.Error("test database cleanup")
				}
			})
			f := mongoProvisionPods(t, db)
			seedOrg(t, f.a, "oy", "org-y")
			seedOrgRow(t, f.a, f.admin.User.ID, "oy", identity.OrgRoleAdmin)
			checkProvisionReceipt(f, db, name)
		})
	}
}

func checkProvisionReceipt(f *policyFixture, db *mongo.Database, name string) {
	q := provisionFixture{policyFixture: f}
	q.seed(db, false)
	const header = "Idempotency-Key"
	key := strings.Repeat("d", 32)
	if name == "approve" || name == "reject" || name == "refused" || name == "overlap" || name == "park" {
		require := true
		if _, err := q.b.authStore().PatchOrg(q.Context(), "ox", identity.OrgPatch{RequireProvisionApproval: &require}); err != nil {
			f.Fatal("approval setup")
		}
	}

	var method, path, body, access string
	first, retry := 200, 200
	switch name {
	case "approve", "reject", "refused", "overlap":
		parked := provisionBody
		if name == "refused" {
			parked = strings.Replace(parked, "review-pr", "no-forge-events", 1)
			first, retry = 409, 409
		}
		q.do(q.a, q.member.AccessToken, "POST", provisionPath, parked, 202)
		list, err := q.b.provisionApprovals.ListByOrg(q.Context(), "ox")
		if err != nil || len(list) != 1 {
			f.Fatal("request not parked")
		}
		op := "approve"
		if name == "reject" {
			op, body, first = "reject", `{"reason":"review needed"}`, 204
		}
		method, path, access = "POST", "/api/orgs/ox/provision-approvals/"+list[0].ID+"/"+op, q.admin.AccessToken
	default:
		method, path, access = "POST", provisionPath, q.member.AccessToken
		vars := `{"gate_context":"original","opaque":"one"}`
		if name == "update" || name == "trigger" {
			q.do(q.a, access, "POST", path, provisionBody, 200)
			integration, err := q.active()
			if err != nil {
				f.Fatal("initial integration missing")
			}
			method, path = "PATCH", provisionPath+"/"+integration.ID
			body = `{"launch_vars":` + vars + `}`
			if name == "trigger" {
				body = `{"bot_triggers":{"review-pr":{"launch_vars":` + vars + `}}}`
			}
		} else {
			body = strings.TrimSuffix(provisionBody, "}") + `,"launch_vars":` + vars + `}`
			if name == "park" {
				first = 202
			}
		}
	}

	count := -1
	decide := func() {
		q.do(q.a, access, method, path, body, first, header, key)
		count = len(q.trace)
	}
	if name == "overlap" {
		q.b.provisionApprovals = &decisionDuringLookup{q.b.provisionApprovals, decide}
	} else {
		decide()
	}
	replay := q.do(q.b, access, method, path, body, retry, header, key)
	if retry == 200 {
		reply := policyResult[map[string]any](f.T, replay)
		if len(reply) != 2 || reply["done"] != true || reply["act_id"] != key || replay.Header().Get("Cache-Control") != "no-store" {
			f.Fatal("expected only a non-cacheable completion receipt")
		}
	} else if strings.Contains(replay.Body.String(), "done") {
		f.Fatal("a refused request did not activate an integration")
	}
	mismatch := func(path, body, access string) {
		f.Helper()
		q.code(q.do(q.b, access, method, path, body, 422, header, key), "idempotency_key_mismatch")
	}
	switch name {
	case "approve", "reject", "refused", "overlap":
		list, err := q.b.provisionApprovals.ListByOrg(q.Context(), "ox")
		if err != nil || len(list) != 0 {
			f.Fatal("decision left a parked request")
		}
		mismatch(strings.Replace(path, "/ox/", "/oy/", 1), body, access)
		mismatch(strings.Replace(path, "/provision-approvals/", "/provision-approvals/other-", 1), body, access)
		if name == "reject" {
			mismatch(path, `{"reason":"different"}`, access)
			mismatch(strings.TrimSuffix(path, "reject")+"approve", "", access)
		} else {
			mismatch(strings.TrimSuffix(path, "approve")+"reject", "", access)
		}
		if db == nil && name == "approve" {
			// A PAT belonging to the very same approver cannot approve.
			pat := q.mint(access, "tx")
			q.do(q.b, pat.Token, method, path, body, 403, header, key)
		}
		seedOrgRow(f.T, q.a, q.member.User.ID, "ox", identity.OrgRoleAdmin)
		mismatch(path, body, q.member.AccessToken)
		q.signOut(q.admin.User.ID)
		q.do(q.b, access, method, path, body, 401, header, key)
	default:
		mismatch(path, strings.Replace(body, "original", "changed", 1), access)
		// The name is public, but an opaque operator input can hold a credential.
		again := q.do(q.b, access, method, path, strings.Replace(body, "one", "two", 1), 200, header, key)
		if !strings.Contains(again.Body.String(), `"done":true`) {
			f.Fatal("a private value participated in the receipt")
		}
		if name == "park" {
			list, err := q.b.provisionApprovals.ListByOrg(q.Context(), "ox")
			if err != nil || len(list) != 1 || list[0].LaunchVars["gate_context"] != "original" {
				f.Fatal("retry replaced the parked request")
			}
		} else {
			integration, err := q.active()
			vars := integration.LaunchVars
			if name == "trigger" {
				vars = integration.BotTriggers["review-pr"].LaunchVars
			}
			if err != nil || vars["gate_context"] != "original" || vars["opaque"] != "one" {
				f.Fatal("retry changed stored launch settings")
			}
		}
	}
	if len(q.trace) != count {
		f.Fatal("retry made another forge call")
	}
}

func TestForgeApprovalReceiptStanding(t *testing.T) {
	policyWitness(t, "expired", func(f *policyFixture) {
		q := provisionFixture{policyFixture: f}
		q.seed(nil, false)
		q.put(policyX, `{"categories":{"credentials":{"max_age_seconds":1}}}`)
		q.arm()
		for _, s := range []*Server{q.a, q.b} {
			s.authSvc.SetStepUpObserver(func() (time.Time, time.Time, bool) { return q.claim, q.armed, q.known })
		}
		require := true
		if _, err := q.a.authStore().PatchOrg(q.Context(), "ox", identity.OrgPatch{RequireProvisionApproval: &require}); err != nil {
			f.Fatal("approval setup")
		}
		q.do(q.a, q.member.AccessToken, "POST", provisionPath, provisionBody, 202)
		list, err := q.b.provisionApprovals.ListByOrg(q.Context(), "ox")
		if err != nil || len(list) != 1 {
			f.Fatal("request missing")
		}
		path := "/api/orgs/ox/provision-approvals/" + list[0].ID + "/approve"
		key := strings.Repeat("e", 32)
		q.do(q.a, q.admin.AccessToken, "POST", path, "", 200, "Idempotency-Key", key)
		time.Sleep(5*time.Minute + time.Second)
		prompt := policyResult[stepUpResponse](f.T, q.do(q.b, q.admin.AccessToken, "POST", path, "", 403, "Idempotency-Key", key))
		if prompt.ErrorCode != "step_up_required" || prompt.Scope != mfa.ScopeForTeam("ox", "tx") || prompt.Category != mfa.Credentials {
			f.Fatal("receipt did not use the original team's current policy")
		}
	})
}

func TestForgeProvisionPublicSettings(t *testing.T) {
	intent := func(vars map[string]string, triggers map[string]forge.BotTrigger) string {
		return provisionIntent(nil, nil, nil, vars, false, "", nil, nil, nil, triggers, nil, false, nil, false)[0]
	}
	if intent(nil, nil) == intent(map[string]string{}, nil) {
		t.Fatal("clearing the pins must differ from omitting them")
	}
	for _, field := range []string{"gate_context", "gate_enabled", "gate_severity", "arm_automerge", "forge_publish_mutations", "review_tier", "pr_review_mode", "post_to_board", "fixer_hint", "plan_review", "reviewers", "policy_path", "mode"} {
		t.Run(field, func(t *testing.T) {
			a, b := map[string]string{field: "first"}, map[string]string{field: "second"}
			if intent(a, nil) == intent(b, nil) {
				t.Fatal("repo setting missing from the act binding")
			}
			if intent(nil, map[string]forge.BotTrigger{"review-pr": {LaunchVars: a}}) == intent(nil, map[string]forge.BotTrigger{"review-pr": {LaunchVars: b}}) {
				t.Fatal("bot setting missing from the act binding")
			}
		})
	}
	opaque := map[string]string{"opaque": "fixture-private"}
	if strings.Contains(intent(opaque, map[string]forge.BotTrigger{"review-pr": {LaunchVars: opaque}}), "fixture-private") || intent(opaque, nil) == intent(map[string]string{"different": "fixture-private"}, nil) {
		t.Fatal("opaque operator inputs must contribute their names only")
	}
}
