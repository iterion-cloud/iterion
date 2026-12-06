package authz

import (
	"context"
	"errors"
	"testing"
)

type brokenSettings struct{}

func (brokenSettings) Get(context.Context) (*Settings, error) { return nil, errors.New("offline") }
func TestSettingsReplaceDefaultsKeepOwnershipAndGrants(t *testing.T) {
	p, err := (Settings{Overrides: map[string][]Action{"member": {}, "viewer": {KeyUse, BotUpdate}}}).Apply(KeyPolicy())
	if err != nil {
		t.Fatal(err)
	}
	obj := Resource{ID: "key", TenantID: "team", Access: Access{OwnerID: "creator"}}
	subject := Principal{UserID: "peer", TenantID: "team", Role: "member", Member: true}
	if p.Decide(subject, KeyUse, obj).Allowed {
		t.Fatal("empty override retained member use")
	}
	subject.Role = "viewer"
	if !p.Decide(subject, KeyUse, obj).Allowed || !p.Decide(subject, KeyRead, obj).Allowed {
		t.Fatal("role use must imply metadata")
	}
	subject.UserID = "creator"
	subject.Role = "member"
	if !p.Decide(subject, KeyShare, obj).Allowed {
		t.Fatal("role override removed ownership")
	}
	subject.UserID = "peer"
	obj.Access.Grants = []Grant{{UserID: "peer", Actions: []Action{KeyUse}}}
	if !p.Decide(subject, KeyUse, obj).Allowed {
		t.Fatal("role override removed explicit grant")
	}
	subject.Member = false
	if p.Decide(subject, KeyUse, obj).Allowed {
		t.Fatal("grant crossed membership")
	}
	inherited, _ := (Settings{}).Apply(BotPolicy())
	if !inherited.LegacyTeamEditor {
		t.Fatal("missing settings lost compatibility")
	}
	configured, _ := (Settings{Overrides: map[string][]Action{"config_editor": {BotRead}}}).Apply(BotPolicy())
	if configured.LegacyTeamEditor {
		t.Fatal("legacy bypass survives explicit role override")
	}
}
func TestSettingsValidationAndReadFailure(t *testing.T) {
	for _, rec := range []Settings{{Overrides: map[string][]Action{"owner": {KeyUse}}}, {Overrides: map[string][]Action{"viewer": {KeyShare}}}, {Overrides: map[string][]Action{"viewer": {BotRun}}}, {Overrides: map[string][]Action{"viewer": {"key.reveal"}}}, {Overrides: map[string][]Action{"viewer": {KeyUse, KeyUse}}}} {
		if rec.Validate() == nil {
			t.Fatalf("accepted invalid settings: %#v", rec)
		}
	}
	if _, err := Resolve(context.Background(), brokenSettings{}, KeyPolicy()); err == nil {
		t.Fatal("read failure silently restored broad defaults")
	}
}
