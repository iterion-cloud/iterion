package cli_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/cli"
)

func TestRemoteTokensListDisabledByFloor(t *testing.T) {
	for _, row := range []struct{ label, fields, want string }{
		{"active", "", "active"},
		{"floor", `,"disabled_by_floor":true`, "disabled"},
		{"explicit", `,"disabled_at":"2025-01-02T03:04:05Z"`, "disabled"},
		{"restored", `,"disabled_by_floor":false`, "active"},
		{"expired", `,"disabled_by_floor":true,"expires_at":"2025-01-02T03:04:05Z"`, "expired"},
		{"revoked", `,"disabled_by_floor":true,"revoked_at":"2025-01-02T03:04:05Z"`, "revoked"},
	} {
		t.Run(row.label, func(t *testing.T) {
			c := mfaClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/api/me/tokens" {
					t.Error("wrong listing endpoint")
				}
				io.WriteString(w, `{"tokens":[{"id":"row","name":"runner"`+row.fields+`}]}`)
			})
			var buf bytes.Buffer
			p := &cli.Printer{W: &buf, Format: cli.OutputHuman}
			for _, all := range []bool{false, true} {
				buf.Reset()
				if err := cli.RemoteTokensList(t.Context(), c, p, all); err != nil {
					t.Fatal("listing failed")
				}
				if !strings.Contains(buf.String(), row.want) {
					t.Errorf("wrong status, all=%v, observed_active=%t, want=%s", all, strings.Contains(buf.String(), "active"), row.want)
				}
			}
			buf.Reset()
			p.Format = cli.OutputJSON
			var res struct {
				Tokens []struct {
					ByFloor bool `json:"disabled_by_floor"`
				} `json:"tokens"`
			}
			if err := cli.RemoteTokensList(t.Context(), c, p, true); err != nil || json.Unmarshal(buf.Bytes(), &res) != nil || len(res.Tokens) != 1 || res.Tokens[0].ByFloor != strings.Contains(row.fields, `"disabled_by_floor":true`) {
				t.Error("JSON listing failed")
			}
		})
	}
}
