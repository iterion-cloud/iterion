package server

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/auth/mfa"
	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/auth/orgsso"
	"github.com/iterion-cloud/iterion/pkg/deeplink"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

const orgProvider = "/api/orgs/ox/sso/providers/p"

var providerSlugP = (orgsso.OrgSSOProvider{ID: "p"}).OIDCSlug()

// connects links login's account to ox's provider p, as its callback does.
func (w *trustRoutes) connects(login auth.LoginResult) {
	w.Helper()
	id := w.actor(login)
	start, err := w.a.authSvc.StartLink(w.Context(), id, providerSlugP)
	if err != nil {
		w.Fatal(err)
	}
	ctx, err := w.a.authSvc.ResumeLink(w.Context(), oidc.PendingAuth{Provider: providerSlugP, LinkUserID: id.UserID, LinkSessionLineage: id.SessionLineage, LinkSessionGeneration: id.SessionGeneration, LinkStart: start})
	if err != nil {
		w.Fatal(err)
	}
	if _, err := w.a.authSvc.ConnectExternal(ctx, oidc.ExternalUser{Provider: providerSlugP, Subject: id.UserID, Email: login.User.Email}, id.UserID, id.SessionLineage, id.SessionGeneration); err != nil {
		w.Fatal(err)
	}
}

// sealed gives ox's provider p a client secret, so that the server can ask
// it for a sign-in.
func (w *trustRoutes) sealed() {
	w.Helper()
	row, err := w.providers.Get(w.Context(), "p")
	if err == nil {
		row.SealedSecret, err = orgsso.SealClientSecret(w.a.sealer, "p", "s3cret")
	}
	if err == nil {
		err = w.providers.Update(w.Context(), row)
	}
	if err != nil {
		w.Fatal(err)
	}
	w.a.oidcStates = oidc.NewMemoryStateStore(time.Minute)
}

func (w *trustRoutes) actor(login auth.LoginResult) auth.Identity {
	w.Helper()
	id, err := w.a.signer.Verify(login.AccessToken)
	if err != nil {
		w.Fatal(err)
	}
	return id
}

// takingRequest is a request that takes the flag of ox's provider p away.
type takingRequest struct {
	method, path string
	body         func(*trustRoutes) string
	status       int
}

func takingRequests() map[string]takingRequest {
	return map[string]takingRequest{
		"FlagOff": {"PUT", orgTrust, func(w *trustRoutes) string { return trustBodyOf(false, pinnedKey, "", w.read(orgTrust).Revision) }, 200},
		"Repoint": {"PATCH", orgProvider, func(w *trustRoutes) string {
			return fmt.Sprintf(`{"kind":"oidc","enabled":true,"issuer_url":%q,"client_id":"rotated","default_role":"member"}`, w.idp.URL)
		}, 200},
		"Delete": {"DELETE", orgProvider, func(*trustRoutes) string { return "" }, 204},
	}
}

// TestProviderTakingRoutes: the routes that take a provider's flag away name
// what the act lacks, and audit the flag with the act.
func TestProviderTakingRoutes(t *testing.T) {
	for name, req := range takingRequests() {
		trustRoute(t, name+"/Members", func(w *trustRoutes) {
			w.on()
			w.connects(w.member)
			before, body := w.trustRecord(w.key), req.body(w)
			w.code(w.do(w.a, w.admin.AccessToken, req.method, req.path, body, 403), "step_up_required")
			admin := w.enrollAccount(w.admin, false)
			refused := policyResult[map[string]any](w.T, w.do(w.a, admin.AccessToken, req.method, req.path, body, 403))
			if refused["error_code"] != "step_up_required" || refused["required_actor"] != "super_admin" || refused["reason"] != "leaves_unprotected" || refused["challenge"] != nil {
				w.Fatalf("answered %v", refused)
			}
			if after := w.trustRecord(w.key); after.Revision != before.Revision || !after.Stood() {
				w.Fatalf("a refused act left %+v", after)
			}
			w.audited("ox", "org_sso.trust_changed", 1) // the flag-on's

			const act = "6a1d6e522ad74f8c9a1e0a4f6f0b7a12"
			w.do(w.a, admin.AccessToken, req.method, req.path+"?as_platform=1", body, req.status, "Idempotency-Key", act)
			if after := w.trustRecord(w.key); after.Stood() || after.Voids != before.Voids {
				w.Fatalf("the act left %+v", after)
			}
			var off map[string]any
			for _, row := range w.auditRows("ox") {
				if row.Action == "org_sso.trust_changed" && row.Meta["act_id"] == act {
					off = row.Meta
					if row.TargetID != "p" || row.ActorID != w.admin.User.ID {
						w.Fatalf("audited %+v", row)
					}
				}
			}
			if off == nil || off["before"].(map[string]any)["idp_satisfies_mfa"] != true || off["after"].(map[string]any)["idp_satisfies_mfa"] != false {
				w.Fatalf("the flag's end is audited as %v", off)
			}
			// The answer was lost: the same request answers from its receipt,
			// though the provider may be gone.
			rows := len(w.auditRows("ox"))
			again := policyResult[map[string]any](w.T, w.do(w.b, admin.AccessToken, req.method, req.path+"?as_platform=1", body, 200, "Idempotency-Key", act))
			if again["done"] != true || again["act_id"] != act || len(w.auditRows("ox")) != rows {
				w.Fatalf("a repeated act answered %v and left %d audit rows, was %d", again, len(w.auditRows("ox")), rows)
			}
			// It names one act: the same key without the platform's authority
			// is another.
			w.do(w.b, admin.AccessToken, req.method, req.path, body, 422, "Idempotency-Key", act)
		})
		// The role came through the provider itself: neither its own authority
		// nor the platform's changes it, and the answer names the case.
		trustRoute(t, name+"/AdministeredThroughIt", func(w *trustRoutes) {
			w.on()
			anchors := mfa.Anchors{mfa.ProviderAnchor("ox", providerSlugP)}
			if err := w.users.UpsertOrgMembership(w.Context(), identity.OrgMembership{UserID: w.admin.User.ID, OrgID: "ox", Role: identity.OrgRoleAdmin, JoinedAt: time.Now(),
				Provenance: identity.NewGrantProvenance(string(identity.OrgRoleAdmin), time.Now(), anchors)}); err != nil {
				w.Fatal(err)
			}
			before, body := w.trustRecord(w.key), req.body(w)
			for _, query := range []string{"", "?as_platform=1"} {
				w.code(w.do(w.a, w.admin.AccessToken, req.method, req.path+query, body, 403), "administered_through_provider")
			}
			if after := w.trustRecord(w.key); after.Revision != before.Revision || !after.Stood() {
				w.Fatalf("a refused act left %+v", after)
			}
		})
		trustRoute(t, name+"/Own", func(w *trustRoutes) {
			w.sealed()
			w.on()
			w.connects(w.admin)
			body := req.body(w)
			refusal := policyResult[linkProofRequired](w.T, w.do(w.a, w.admin.AccessToken, req.method, req.path+"?as_platform=1", body, 403))
			if refusal.ErrorCode != "link_proof_required" || len(refusal.Missing) != 1 {
				w.Fatalf("refused with %+v", refusal)
			}
			need := refusal.Missing[0]
			if need.Purpose != mfa.ForProviderAct || need.Target != string(w.key) || need.Provider != providerSlugP || !need.AsPlatform || need.LinkID == "" {
				w.Fatalf("missing %+v", need)
			}
			listed := policyResult[linkProofsResponse](w.T, w.do(w.b, w.admin.AccessToken, "GET", linkProofs+"?purpose=provider_act&as_platform=1&target="+string(w.key), "", 200))
			if len(listed.Owed) != 1 || listed.Owed[0].LinkProofNeed != need || listed.Owed[0].SatisfiedBy != "" {
				w.Fatalf("listed %+v, want %+v", listed.Owed, need)
			}
			// The provider is asked for a sign-in as fresh as the act's own
			// authority wants it.
			for platform, age := range map[bool]string{true: "600", false: "900"} {
				ask, err := json.Marshal(linkProofRequest{Purpose: need.Purpose, Target: need.Target, LinkID: need.LinkID, AsPlatform: platform})
				if err != nil {
					w.Fatal(err)
				}
				uri, err := url.Parse(policyResult[linkAuthorization](w.T, w.do(w.a, w.admin.AccessToken, "POST", linkProofs, string(ask), 200)).URL)
				if err != nil || uri.Query().Get("max_age") != age {
					w.Fatalf("as_platform %v is sent to %s, want max_age %s", platform, uri, age)
				}
			}
			w.do(w.a, w.admin.AccessToken, req.method, req.path, body, 403)
		})
	}
	trustRoute(t, "DeleteUnknown", func(w *trustRoutes) {
		// No receipt answers for a provider this request never deleted.
		w.do(w.a, w.admin.AccessToken, "DELETE", "/api/orgs/ox/sso/providers/none", "", 404, "Idempotency-Key", "6a1d6e522ad74f8c9a1e0a4f6f0b7a13")
	})
	trustRoute(t, "AsPlatformNeedsASuperAdmin", func(w *trustRoutes) {
		w.on()
		seedOrgRow(w.T, w.a, w.member.User.ID, "ox", "owner")
		w.do(w.a, w.member.AccessToken, "DELETE", orgProvider+"?as_platform=1", "", 403)
		if _, err := w.providers.Get(w.Context(), "p"); err != nil {
			w.Fatalf("the refused deletion took the row: %v", err)
		}
	})
}

// TestDeploymentTakingRoute: a super-admin turns the flag of the
// deployment's own provider off.
func TestDeploymentTakingRoute(t *testing.T) {
	protectedRoute(t, "FlagOff", func(m *protectedMember) {
		off := trustBodyOf(false, "[]", "", m.trustRecord(mfa.DeploymentKey(oidc.GenericSlug)).Revision)
		m.code(m.do(m.a, m.admin.AccessToken, "PUT", deploymentTrust, off, 403), "step_up_required")
		admin := m.enrollAccount(m.admin, false)
		view := policyResult[auth.ProviderTrustView](m.T, m.do(m.a, admin.AccessToken, "PUT", deploymentTrust, off, 200))
		if view.State != auth.ProviderTrustOff || view.IdPSatisfiesMFA {
			m.Fatalf("answered %+v", view)
		}
		row := m.audited("", "sso.trust_changed", 2)
		if row.TargetID != oidc.GenericSlug {
			m.Fatalf("audited %+v", row)
		}
	})
	protectedRoute(t, "Own", func(m *protectedMember) {
		// The super-admin's own link alone protects it: its proof, given at
		// the provider in this browser, lets the act through.
		m.idp.ext.Subject, m.idp.ext.Email = "admin", m.admin.User.Email
		m.idp.ext.Proof.Subject = "admin"
		start := m.do(m.a, m.admin.AccessToken, "GET", "/api/me/sso/sso/link/start?format=json", "", 200)
		if loc := m.back(start, m.admin.AccessToken, "code=example"); !strings.Contains(loc, "sso_linked=") {
			m.Fatalf("the link answered %s", loc)
		}
		if err := m.users.DeleteOIDCLink(m.Context(), oidc.GenericSlug, "member"); err != nil {
			m.Fatal(err)
		}
		off := trustBodyOf(false, "[]", "", m.trustRecord(mfa.DeploymentKey(oidc.GenericSlug)).Revision)
		need := policyResult[linkProofRequired](m.T, m.do(m.a, m.admin.AccessToken, "PUT", deploymentTrust, off, 403)).Missing[0]
		body, err := json.Marshal(linkProofRequest{Purpose: need.Purpose, Target: need.Target, LinkID: need.LinkID, AsPlatform: need.AsPlatform})
		if err != nil {
			m.Fatal(err)
		}
		m.signsIn("hwk")
		m.idp.ext.Proof.Subject = "admin"
		m.returns(m.back(m.do(m.b, m.admin.AccessToken, "POST", linkProofs, string(body), 200), m.admin.AccessToken, "code=example"), deeplink.Path("/account"), "link_proof", "done")
		m.do(m.a, m.admin.AccessToken, "PUT", deploymentTrust, off, 200)
	})
}
