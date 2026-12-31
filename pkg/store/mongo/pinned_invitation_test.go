package mongo

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// Invitations are written as the service would persist them. No delivery
// leaves the test. The opening and step-up are synthetic verified proofs.
func TestW146W2600PinnedInvitationUsesTheWholeProofAndCurrentRow(t *testing.T) {
	db, _, _ := psaWithoutItsSecondary(t)
	ctx := t.Context()
	var log bytes.Buffer
	ring, signer := accessFixtureKeys(t)
	svc, other, rows := accessFixtureOwner(t, db, &log, ring, signer, steadyActBudget)
	psaPATReader(svc, rows)
	st := svc.Store()
	u, err := st.GetUser(ctx, other.UserID)
	if err != nil {
		t.Fatal(err)
	}
	org, team := u.DefaultOrgID, u.DefaultTeamID
	anchor := mfa.ProviderAnchor(org, "p")
	opened, err := svc.Login(ctx, u.Email, "only-a-synthetic-fixture", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	browser, err := signer.Verify(opened.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	mint := func(actor auth.Identity, id string) auth.Identity {
		t.Helper()
		_, err := svc.PATWrite(ctx, actor, team, "new_pat", []string{id}, func(w auth.Write) error {
			now := time.Now().UTC()
			a := mfa.Assurance{Version: mfa.AssuranceVersion, Proofs: []mfa.Proof{
				{FactorID: "L", FactorVersion: 1, Method: mfa.KindLink, Level: mfa.AAL1, At: now, Opening: true, Challenge: 1, Provider: "p", ProviderAnchor: anchor, Anchors: mfa.Anchors{anchor}},
				{FactorID: "T", FactorVersion: 1, Method: mfa.KindTOTP, Level: mfa.AAL2, Class: mfa.Symmetric, Algorithm: mfa.SHA512, Transport: mfa.TransportClassical, At: now, Challenge: 2, Anchors: mfa.Anchors{}},
			}}
			return rows.Create(w.Context(), pat.Token{ID: id, Name: id, TokenHash: "synthetic-" + id, TeamID: team, UserID: u.ID, CreatedAt: now, Assurance: &a, ProofStamp: identity.StampProvenance(now, "pat", u.ID, id)})
		})
		if err != nil {
			t.Fatalf("pin: %v", err)
		}
		return auth.Identity{Credential: auth.CredentialPAT, CredentialID: id, UserID: u.ID, TeamID: team, TeamPin: team, OrgID: org, OrgPin: org, Role: identity.RoleOwner}
	}
	admit := func(pin auth.Identity) context.Context {
		t.Helper()
		live, err := svc.CheckStanding(ctx, pin)
		if err != nil {
			t.Fatalf("admission: %v", err)
		}
		return auth.WithAdmission(auth.WithIdentity(ctx, pin), live)
	}
	invite := func(r context.Context, pin auth.Identity, name string, allowed bool, between func()) {
		t.Helper()
		change := auth.GrantChange{Kind: "mint_invitation", OrgID: org, TeamID: team, BindingFields: []string{name, "admin", pin.CredentialID}}
		_, err := svc.GrantMutation(r, pin, change, func(tx context.Context) error {
			if between != nil {
				fn := between
				between = nil
				fn()
			}
			return st.CreateInvitation(tx, identity.Invitation{
				ID: name, TeamID: team, Role: identity.RoleAdmin, Email: name + "@example.test", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), InvitedBy: u.ID, MintedWith: pin.CredentialID, TokenHash: "inv-" + name,
			})
		})
		row, readErr := st.GetInvitation(ctx, name)
		if !allowed {
			if err == nil || !errors.Is(readErr, identity.ErrNotFound) || between != nil {
				t.Fatalf("stale %s: write=%v read=%v", name, err, readErr)
			}
			return
		}
		if err != nil || readErr != nil || row.Provenance == nil || !row.Provenance.Anchors.Contains(anchor) {
			t.Fatalf("invitation %s lost an opening proof: write=%v read=%v", name, err, readErr)
		}
	}
	revoke := func(actor, pin auth.Identity) {
		t.Helper()
		if _, err := svc.RemovePAT(ctx, rows, actor, u.ID, pin.CredentialID, false); err != nil {
			t.Fatal(err)
		}
	}
	pin := mint(browser, "one-pin")
	held := admit(pin)
	revoke(other, pin)
	invite(held, pin, "revoked", false, nil)

	pin = mint(browser, "two-pin")
	if err := svc.Logout(ctx, opened.RefreshToken); err != nil {
		t.Fatal(err)
	}
	invite(admit(pin), pin, "browser-closed", true, nil)
	updated, err := svc.ChangePassword(auth.WithAdmission(auth.WithIdentity(ctx, other), u), u.ID, "only-a-synthetic-fixture", "a-different-synthetic-fixture", "ua", "ip")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := signer.Verify(updated.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	invite(admit(pin), pin, "after-password", true, nil)
	invite(admit(pin), pin, "revoked-inside", false, func() { revoke(actor, pin) })
	pin = mint(actor, "three-pin")
	held = admit(pin)
	if _, err := svc.EndSessionsAndWhatTheyMinted(auth.WithIdentity(ctx, actor), u.ID, rows); err != nil {
		t.Fatal(err)
	}
	invite(held, pin, "after-signout", false, nil)
}
