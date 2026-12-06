package authz

import "testing"

func TestObjectBoundaryAndDefaults(t *testing.T) {
	policy := BotPolicy()
	object := Resource{ID: "bot-1", TenantID: "team", Access: Access{OwnerID: "alice", Grants: []Grant{{UserID: "bob", Actions: []Action{BotUpdate}}, {Role: "viewer", Actions: []Action{BotSourceRead}}}}}
	cases := []struct {
		name    string
		subject Principal
		action  Action
		allowed bool
		reason  string
	}{
		{"owner edits", Principal{UserID: "alice", TenantID: "team", Member: true, Role: "member"}, BotUpdate, true, "owner"},
		{"owner shares", Principal{UserID: "alice", TenantID: "team", Member: true, Role: "member"}, BotShare, true, "owner"},
		{"removed owner", Principal{UserID: "alice", TenantID: "team", Role: "member"}, BotUpdate, false, "not_a_member"},
		{"foreign owner", Principal{UserID: "alice", TenantID: "other", Member: true}, BotUpdate, false, "tenant_boundary"},
		{"delegated edit", Principal{UserID: "bob", TenantID: "team", Member: true, Role: "member"}, BotUpdate, true, "object_grant"},
		{"edit includes source", Principal{UserID: "bob", TenantID: "team", Member: true, Role: "member"}, BotSourceRead, true, "object_grant"},
		{"editor cannot reshare", Principal{UserID: "bob", TenantID: "team", Member: true, Role: "member"}, BotShare, false, "not_granted"},
		{"role grant", Principal{UserID: "c", TenantID: "team", Member: true, Role: "viewer"}, BotSourceRead, true, "object_grant"},
		{"role grant not rank", Principal{UserID: "c", TenantID: "team", Member: true, Role: "member"}, BotSourceRead, false, "not_granted"},
		{"member runs", Principal{UserID: "c", TenantID: "team", Member: true, Role: "member"}, BotRun, true, "role_default"},
		{"viewer cannot run", Principal{UserID: "c", TenantID: "team", Member: true, Role: "viewer"}, BotRun, false, "not_granted"},
		{"editor cannot edit peers", Principal{UserID: "c", TenantID: "team", Member: true, Role: "config_editor"}, BotUpdate, false, "not_granted"},
		{"admin manages", Principal{UserID: "admin", TenantID: "team", Administrator: true}, BotShare, true, "administrator"},
		{"unknown denies admin", Principal{UserID: "admin", TenantID: "team", Administrator: true}, "bot.future", false, "unknown_action"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := policy.Decide(tc.subject, tc.action, object)
			if got.Allowed != tc.allowed || got.Reason != tc.reason {
				t.Fatalf("decision=%+v", got)
			}
		})
	}
}

func TestMalformedGrantCannotBroadenRights(t *testing.T) {
	p := BotPolicy()
	for _, g := range []Grant{
		{UserID: "alice", Role: "viewer", Actions: []Action{BotUpdate}},
		{Actions: []Action{BotUpdate}},
		{UserID: "alice", Actions: []Action{BotShare}},
		{Role: "viewer", Actions: []Action{"*"}},
	} {
		a := Access{OwnerID: "owner", Grants: []Grant{g}}
		if p.ValidateAccess(a) == nil {
			t.Fatalf("accepted malformed grant %+v", g)
		}
		if p.Decide(Principal{UserID: "alice", TenantID: "team", Role: "viewer", Member: true}, BotUpdate, Resource{ID: "one", TenantID: "team", Access: a}).Allowed {
			t.Fatalf("malformed grant admitted %+v", g)
		}
	}
}
