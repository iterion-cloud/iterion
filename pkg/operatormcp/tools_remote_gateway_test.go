package operatormcp

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/internal/appinfo"
)

const (
	gatewayTestKey        = "k0123456789abcdef0123456789abcdef"
	gatewayTestCredential = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	gatewayTestResult     = `{"key_id":"` + gatewayTestKey + `","credential_id":"` + gatewayTestCredential + `"}`
	gatewayTestArgs       = `{"team_id":"t1","request_id":"r1","name":"daily","bot":"digest","repo":"org/news","model":"reader"}`
)

func TestRemoteGatewayProvision(t *testing.T) {
	old := appinfo.Version
	t.Cleanup(func() { appinfo.Version = old })
	appinfo.Version = "v7.69.0"
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"sealed", 200, gatewayTestResult},
		{"extra", 200, strings.TrimSuffix(gatewayTestResult, "}") + `,"secret":"private-detail"}`},
		{"key", 200, strings.Replace(gatewayTestResult, gatewayTestKey, "private-detail", 1)},
		{"credential", 200, strings.Replace(gatewayTestResult, gatewayTestCredential, "private-detail", 1)},
		{"wrong type", 200, strings.Replace(gatewayTestResult, `"`+gatewayTestKey+`"`, `{"private-detail":1}`, 1)},
		{"trailing", 200, gatewayTestResult + " private-detail"},
		{"refused", 403, `{"error":"private-detail"}`},
		{"wrong status", 201, gatewayTestResult},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/server/info", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
			mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
				t.Error("unexpected preflight request")
				w.WriteHeader(http.StatusForbidden)
			})
			mux.HandleFunc("POST /api/teams/t1/gateway/keys/provision", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer iap_test" {
					t.Error("missing process-scoped token")
				}
				var got map[string]string
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil || !maps.Equal(got, map[string]string{"request_id": "r1", "name": "daily", "bot": "digest", "repo": "org/news", "model": "reader"}) {
					t.Error("wrong provision request")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			newRemoteStub(t, mux)
			text, isErr := call(t, newTestServer(t), "remote_gateway_provision", gatewayTestArgs)
			if tc.name == "sealed" {
				var ids map[string]string
				if isErr || json.Unmarshal([]byte(text), &ids) != nil || !maps.Equal(ids, map[string]string{"key_id": gatewayTestKey, "credential_id": gatewayTestCredential}) {
					t.Fatal("expected exactly the two IDs")
				}
			} else if !isErr || strings.Contains(text, "private-detail") || strings.Contains(text, gatewayTestCredential) {
				t.Fatal("unexpected response not safely rejected")
			}
		})
	}
}

func TestRemoteGatewayRequired(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /", func(http.ResponseWriter, *http.Request) { t.Error("incomplete request sent") })
	newRemoteStub(t, mux)
	for _, field := range []string{"team_id", "request_id", "name", "bot", "repo", "model"} {
		var args map[string]string
		if err := json.Unmarshal([]byte(gatewayTestArgs), &args); err != nil {
			t.Fatal(err)
		}
		args[field] = " "
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		if _, isErr := call(t, newTestServer(t), "remote_gateway_provision", string(raw)); !isErr {
			t.Errorf("blank %s accepted", field)
		}
	}
}

func TestRemoteGatewayMetadataAndReadOnly(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/teams/t1/gateway/keys", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after") != gatewayTestKey {
			t.Error("missing cursor")
		}
		_, _ = w.Write([]byte(`{"keys":[{"id":"` + gatewayTestKey + `","rev":2,"state":"active","name":"private-detail","last4":"private-detail"}]}`))
	})
	mux.HandleFunc("DELETE /api/teams/t1/gateway/keys/"+gatewayTestKey, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"` + gatewayTestKey + `","rev":3,"state":"revoked","secret":"private-detail"}`))
	})
	newRemoteStub(t, mux)
	ro := newTestServer(t)
	ro.ReadOnly = true
	for _, tool := range []string{"remote_gateway_provision", "remote_gateway_revoke"} {
		var unknown *ErrUnknownTool
		if _, err := ro.Call(t.Context(), tool, json.RawMessage(gatewayTestArgs)); !errors.As(err, &unknown) {
			t.Errorf("%s available read-only", tool)
		}
	}
	text, isErr := call(t, ro, "remote_gateway_keys_list", `{"team_id":"t1","after":"`+gatewayTestKey+`"}`)
	if isErr || !strings.Contains(text, "active") || strings.Contains(text, "private-detail") {
		t.Fatal("unexpected metadata page")
	}
	text, isErr = call(t, newTestServer(t), "remote_gateway_revoke", `{"team_id":"t1","key_id":"`+gatewayTestKey+`"}`)
	if isErr || !strings.Contains(text, "revoked") || strings.Contains(text, "private-detail") {
		t.Fatal("unexpected revocation result")
	}
}

func TestRemoteGatewayMissingRevision(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/teams/t1/gateway/keys", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[{"id":"` + gatewayTestKey + `","state":"active"}]}`))
	})
	mux.HandleFunc("DELETE /api/teams/t1/gateway/keys/"+gatewayTestKey, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"` + gatewayTestKey + `","state":"revoked"}`))
	})
	newRemoteStub(t, mux)
	if _, bad := call(t, newTestServer(t), "remote_gateway_keys_list", `{"team_id":"t1"}`); !bad {
		t.Error("accepted list without revision")
	}
	if _, bad := call(t, newTestServer(t), "remote_gateway_revoke", `{"team_id":"t1","key_id":"`+gatewayTestKey+`"}`); !bad {
		t.Error("accepted revocation without revision")
	}
}

func TestRemoteGatewayConflictReason(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/teams/t1/gateway/keys/provision", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(409)
		_, _ = w.Write([]byte(`{"error_code":"gateway_model_unavailable","error":"private-detail"}`))
	})
	newRemoteStub(t, mux)
	text, bad := call(t, newTestServer(t), "remote_gateway_provision", gatewayTestArgs)
	if !bad || !strings.Contains(text, "gateway_model_unavailable") || strings.Contains(text, "private-detail") {
		t.Fatal("expected only the known model conflict code")
	}
}
