package server

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestForgeHumanDispatch(t *testing.T) {
	for _, test := range []string{"repo", "uncertain", "revoke", "denied", "auto", "explicit", "changed", "book"} {
		policyWitness(t, test, func(f *policyFixture) {
			q := newFlowFixture(f, false, false)
			seedOrgRow(f.T, f.a, f.admin.User.ID, "ox", identity.OrgRoleMember)
			seedTeamGrant(f.T, f.a, f.admin.User.ID, "tx", identity.RoleMember)
			f.admin = f.enrollAccount(f.admin, false)
			var creates, uploads int
			ctx := store.WithTenant(f.Context(), "tx")
			admin := f.admin.AccessToken
			bot := test == "auto" || test == "changed" || test == "book" || test == "explicit"
			update := func() {
				row := q.rows()[0]
				row.AccountLogin = "replacement"
				if err := q.a.forgeConnections.Update(ctx, row); err != nil {
					f.Fatal("cannot replace account")
				}
			}
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					defer r.Body.Close()
				}
				if r.URL.Host != "gitlab.example.test" {
					return nil, fmt.Errorf("wrong destination")
				}
				var data string
				status := 200
				switch r.Method + " " + r.URL.Path {
				case "GET /api/v4/personal_access_tokens/self":
					data = fmt.Sprintf(`{"scopes":["api"],"active":true,"revoked":false,"expires_at":%q}`, time.Now().AddDate(0, 6, 0).Format("2006-01-02"))
				case "GET /api/v4/user":
					if test == "changed" && len(q.rows()) > 0 {
						update()
					}
					data = fmt.Sprintf(`{"id":575,"username":"group_1026_bot_aa","bot":%t,"avatar_url":""}`, bot)
				case "PUT /api/v4/user/avatar":
					uploads++
					if test == "book" {
						update()
					}
					data = `{"avatar_url":"https://gitlab.example.test/uploads/avatar.png"}`
				case "POST /api/v4/projects":
					creates++
					if test == "uncertain" {
						return nil, fmt.Errorf("no reply")
					}
					if test == "revoke" {
						if err := f.b.authSvc.Logout(ctx, f.admin.RefreshToken); err != nil {
							f.Fatal("end session")
						}
					}
					status = 201
					data = `{"id":87,"name":"one","path_with_namespace":"team/one"}`
				default:
					return nil, fmt.Errorf("unexpected call")
				}
				return &http.Response{Request: r, StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
			})
			for _, s := range []*Server{q.a, q.b} {
				s.forgeHTTPClient().Transport = transport
				s.cfg.DisableForgeBrandAvatar = test == "explicit"
			}
			body := `{"provider":"gitlab","mode":"pat","forge_base_url":"` + forgeStarterBase + `","pat":"glpat-synthetic"}`
			w := q.do(q.a, q.member.AccessToken, "POST", forgeStarterPath, body, 200)
			conn := policyResult[forgeConnectResp](q.T, w).Connection
			if conn == nil || len(q.rows()) != 1 {
				f.Fatal("missing connection")
			}
			key := strings.Repeat("b", 32)
			if bot {
				want := 1
				if test == "explicit" {
					if uploads != 0 {
						f.Fatal("disabled upload was dispatched")
					}
					q.do(q.b, admin, "POST", "/api/teams/tx/forge/connections/"+conn.ID+"/avatar", "{}", 200, "Idempotency-Key", key)
				}
				if test == "changed" {
					want = 0
				}
				row := q.rows()[0]
				if uploads != want || creates != 0 {
					f.Fatal("unexpected upload count")
				}
				if test == "book" || test == "changed" {
					if row.AccountLogin != "replacement" || row.AvatarAppliedAt != nil {
						f.Fatal("replacement inherited an upload")
					}
				} else if row.AvatarAppliedAt == nil {
					f.Fatal("upload not recorded")
				}
				return
			}
			send := func(s *Server, name string, status int) string {
				f.Helper()
				body := fmt.Sprintf(`{"name":%q,"connection_id":%q}`, name, conn.ID)
				return f.do(s, admin, "POST", "/api/teams/tx/forge/repos", body, status, "Idempotency-Key", key).Body.String()
			}
			switch test {
			case "repo":
				send(f.a, "one", 200)
				if !strings.Contains(send(f.b, "one", 200), "dispatch") {
					f.Fatal("missing dispatch receipt")
				}
				send(f.a, "other", 422)
			case "uncertain":
				send(f.a, "one", 502)
				if !strings.Contains(send(f.b, "one", 409), "uncertain") {
					f.Fatal("replayed uncertain create")
				}
			case "revoke":
				if strings.Contains(send(f.a, "one", 401), "clone_url") {
					f.Fatal("disclosed result to revoked actor")
				}
			case "denied":
				time.Sleep(11 * time.Minute)
				send(f.b, "one", 403)
				if creates != 0 {
					f.Fatal("sent despite stale authority")
				}
				return
			}
			if creates != 1 || uploads != 0 {
				f.Fatal("wrong number of sends")
			}
		})
	}
}
