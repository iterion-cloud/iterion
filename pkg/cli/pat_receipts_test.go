package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/cli"
)

func TestPATMintReceiptAfterRetry(t *testing.T) {
	for _, path := range []string{"create", "login", "switch", "json", "confirmed"} {
		t.Run(path, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("ITERION_REMOTE_URL", "")
			var n atomic.Int32
			var initial atomic.Value
			c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/auth/login" {
					io.WriteString(w, `{"access_token":"synthetic"}`)
					return
				}
				if r.URL.Path != "/api/me/tokens" || r.Method != "POST" {
					t.Error("wrong endpoint")
					w.WriteHeader(404)
					return
				}
				id := r.Header.Get("Idempotency-Key")
				switch n.Add(1) {
				case 1:
					initial.Store(id)
					w.WriteHeader(503)
					io.WriteString(w, `{"error_code":"credential_not_durable"}`)
				case 2:
					if initial.Load() != id || len(id) != 32 {
						t.Error("act changed")
					}
					if path == "confirmed" {
						w.WriteHeader(201)
						io.WriteString(w, `{"pat":{"id":"fixture"},"token":"example"}`)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"done": true, "act_id": id})
				default:
					t.Error("unexpected extra request")
				}
			})
			var buf bytes.Buffer
			p := &cli.Printer{W: &buf, Format: cli.OutputHuman}
			var err error
			switch path {
			case "create", "confirmed":
				err = cli.RemoteTokensCreate(t.Context(), c, p, "agent", "", 0)
			case "login":
				_, _, err = c.LoginWithPassword(t.Context(), "user@example.test", "test", "agent", "")
			case "switch":
				err = cli.RemoteTeamsSwitch(t.Context(), c, p, "11111111-1111-1111-1111-111111111111", "agent", nil)
			case "json":
				p.Format = cli.OutputJSON
				err = cli.RemoteTokensCreate(t.Context(), c, p, "agent", "", 0)
			}
			if n.Load() != 2 {
				t.Fatal("wrong number of attempts")
			}
			if path == "json" {
				var receipt struct {
					Done  bool   `json:"done"`
					ActID string `json:"act_id"`
				}
				if err != nil || json.Unmarshal(buf.Bytes(), &receipt) != nil || !receipt.Done || receipt.ActID != initial.Load() {
					t.Fatal("JSON did not preserve the receipt")
				}
				return
			}
			if path == "confirmed" {
				if err != nil || !strings.Contains(buf.String(), "created") {
					t.Error("fresh delivery failed")
				}
				return
			}
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), "revoke") || !strings.Contains(err.Error(), "act_id="+initial.Load().(string)) || strings.Contains(buf.String(), "store it now") {
				t.Errorf("unavailable PAT: success=%t, storage advice=%t, revoke guidance missing=%t", err == nil, strings.Contains(buf.String(), "store it now"), err == nil || !strings.Contains(strings.ToLower(err.Error()), "revoke"))
			}
		})
	}
}
