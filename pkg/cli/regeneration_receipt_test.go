package cli_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/cli"
)

func TestPATLifecycleReceiptsAfterRetry(t *testing.T) {
	for _, op := range []string{"enable", "regenerate"} {
		for _, format := range []string{"human", "json"} {
			t.Run(op+"-"+format, func(t *testing.T) {
				var attempts atomic.Int32
				var act atomic.Value
				c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
					if r.Method != "POST" || r.URL.Path != "/api/me/tokens/row/"+op {
						t.Error("wrong endpoint")
						w.WriteHeader(404)
						return
					}
					id := r.Header.Get("Idempotency-Key")
					if attempts.Add(1) == 1 {
						act.Store(id)
						w.WriteHeader(http.StatusServiceUnavailable)
						_ = json.NewEncoder(w).Encode(map[string]any{"error_code": "credential_not_durable", "act_id": id})
						return
					}
					if act.Load() != id {
						t.Error("changed id")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"done": true, "act_id": id})
				})
				var out bytes.Buffer
				p := &cli.Printer{W: &out, Format: cli.OutputHuman}
				if format == "json" {
					p.Format = cli.OutputJSON
				}
				var err error
				if op == "enable" {
					err = cli.RemoteTokensEnable(t.Context(), c, p, "row")
				} else {
					err = cli.RemoteTokensRegenerate(t.Context(), c, p, "row")
				}
				if attempts.Load() != 2 {
					t.Fatal("wrong number of attempts")
				}
				if format == "json" {
					var receipt struct {
						Done bool
						ID   string `json:"act_id"`
					}
					if err != nil || json.Unmarshal(out.Bytes(), &receipt) != nil || !receipt.Done || receipt.ID != act.Load() {
						t.Errorf("characteristics of JSON receipt lost, error=%t", err != nil)
					}
				} else if op == "enable" {
					if err != nil || (!strings.Contains(out.String(), "row") && !strings.Contains(out.String(), act.Load().(string))) {
						t.Errorf("no reference to restored PAT or receipt, error=%t", err != nil)
					}
				} else {
					if err == nil || !strings.Contains(strings.ToLower(err.Error()), "revoke") || !strings.Contains(err.Error(), act.Load().(string)) || strings.Contains(out.String(), "store it now") {
						t.Errorf("human delivery after replay, success=%t, storage advice=%t, revoke guidance missing=%t", err == nil, strings.Contains(out.String(), "store it now"), err == nil || !strings.Contains(strings.ToLower(err.Error()), "revoke"))
					}
				}
			})
		}
	}
}
