package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/identity"
)

// someone is another account, with a role in org.
func (f *agoraFixture) someone(org string, role identity.OrgRole) auth.LoginResult {
	f.Helper()
	email := "someone-" + bson.NewObjectID().Hex() + "@example.test"
	res, err := f.s.authSvc.Register(f.Context(), email, fixturePassword, "Fixture", "", "ua", "ip")
	agoraCheck(f.T, err)
	seedOrgRow(f.T, f.s, res.User.ID, org, role)
	return f.login(email)
}

// TestAgoraConformance holds the relay to its contract from outside, by the
// program of iterion-cloud/agora that judges any relay. The program is not
// built here: ITERION_TEST_AGORA_CONFORMANCE names it. The limits are those a
// server has by default.
func TestAgoraConformance(t *testing.T) {
	program := os.Getenv("ITERION_TEST_AGORA_CONFORMANCE")
	if program == "" {
		t.Skip("ITERION_TEST_AGORA_CONFORMANCE not set; skipping the conformance program of agora.relay/0")
	}
	backends := map[string]func(*testing.T) agoraBackend{"memory": func(*testing.T) agoraBackend { return agoraMemory(false) }}
	if os.Getenv("ITERION_TEST_MONGO_URI") != "" {
		backends["mongo"] = agoraMongo
	} else {
		t.Log("MongoDB conformance omitted (ITERION_TEST_MONGO_URI unset)")
	}
	for name, backend := range backends {
		t.Run(name, func(t *testing.T) {
			f := newAgoraFixture(t, backend(t), func(c *Config) {
				c.AgoraLimits.RequestsPerMinute, c.AgoraLimits.TakesPerMinute = 600, 60
				c.AgoraLimits.OrganisationBytes, c.AgoraLimits.DirectoryBytes = 5<<30, 16<<20
			})
			elsewhere := func(name string) string {
				f.org = name + "-" + f.org
				seedOrg(t, f.s, f.org, f.org)
				f.openOrg(true)
				return f.grantTo(f.someone(f.org, identity.OrgRoleOwner)).Token
			}
			tokens := map[string]string{
				"administrator": f.grantTo(f.admin).Token, "first": f.grant().Token, "first_again": f.grant().Token,
				"second": f.grantTo(f.someone(f.org, identity.OrgRoleMember)).Token,
				"third":  f.grantTo(f.someone(f.org, identity.OrgRoleMember)).Token,
			}
			tokens["outsider"] = elsewhere("outside")
			tokens["off"] = elsewhere("off")
			f.openOrg(false)

			server := httptest.NewServer(f.s.Handler())
			t.Cleanup(server.Close)
			relay, err := json.Marshal(map[string]any{"address": server.URL + "/api/agora", "tokens": tokens})
			agoraCheck(t, err)
			path := filepath.Join(t.TempDir(), "relay.json")
			agoraCheck(t, os.WriteFile(path, relay, 0o600))
			began := time.Now()
			// The checker only needs the synthetic file. Never forward diagnostics
			// or relay responses to the test log, even on failure.
			cmd := exec.CommandContext(t.Context(), program, path)
			cmd.Env = []string{}
			report, err := cmd.Output()
			if err != nil {
				if cmd.ProcessState == nil {
					t.Fatal("could not start agora-conformance")
				}
				t.Fatalf("agora-conformance exited with status %d", cmd.ProcessState.ExitCode())
			}

			// The baseline has 31 checks. A successful process with no report
			// (or a partial run) is not evidence that the relay passed.
			passed := bytes.Count(report, []byte("ok      "))
			summary := fmt.Sprintf("\n%d of %d checks pass", passed, passed)
			if passed < 31 || !bytes.HasSuffix(bytes.TrimSpace(report), []byte(summary)) {
				t.Fatal("agora-conformance did not report a complete run")
			}
			t.Logf("agora.relay/0: %d checks passed on %s in %s", passed, name, time.Since(began).Round(time.Second))
		})
	}
}
