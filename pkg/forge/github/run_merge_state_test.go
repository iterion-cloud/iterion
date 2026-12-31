package github

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestPullMergeStateReadsTheAutoMergeSwitch pins that the merge state carries
// the repository's own auto-merge switch as GitHub states it — true, false,
// or nil when the answer names none — never defaulted: a gating bot whose
// arming the forge refused reads it before merging in the arming's place.
func TestPullMergeStateReadsTheAutoMergeSwitch(t *testing.T) {
	cases := []struct {
		name   string
		repo   map[string]any
		want   *bool
		wantIn string
	}{
		{"allowed", map[string]any{"autoMergeAllowed": true}, boolPtr(true), "autoMergeAllowed"},
		{"switched off", map[string]any{"autoMergeAllowed": false}, boolPtr(false), "autoMergeAllowed"},
		{"not stated", map[string]any{}, nil, "autoMergeAllowed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req struct {
					Query string `json:"query"`
				}
				if err := json.Unmarshal(raw, &req); err != nil {
					t.Errorf("GraphQL body: %v", err)
				}
				asked = append(asked, req.Query)
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(req.Query, "mergeQueue(") {
					_, _ = w.Write([]byte(`{"data":{"repository":{"mergeQueue":null}}}`))
					return
				}
				repo := map[string]any{"squashMergeAllowed": true, "pullRequest": map[string]any{
					"id": "PR_1", "state": "OPEN", "isDraft": false, "headRefOid": strings.Repeat("a", 40),
					"baseRefName": "main", "mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN",
				}}
				for k, v := range tc.repo {
					repo[k] = v
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"repository": repo}})
			}))
			defer srv.Close()
			c := &AdminClient{HTTP: srv.Client(), APIBase: srv.URL + "/api/v3", Token: "t"}
			st, err := c.PullMergeState(context.Background(), "acme/widgets", 7)
			if err != nil {
				t.Fatalf("PullMergeState: %v", err)
			}
			if len(asked) == 0 || !strings.Contains(asked[0], tc.wantIn) {
				t.Fatalf("the merge-state query does not ask %s: %q", tc.wantIn, asked)
			}
			switch {
			case tc.want == nil && st.AutoMergeAllowed != nil:
				t.Fatalf("AutoMergeAllowed = %v, want nil when GitHub names none", *st.AutoMergeAllowed)
			case tc.want != nil && (st.AutoMergeAllowed == nil || *st.AutoMergeAllowed != *tc.want):
				t.Fatalf("AutoMergeAllowed = %v, want %v", st.AutoMergeAllowed, *tc.want)
			}
		})
	}
}

func boolPtr(b bool) *bool { return &b }
