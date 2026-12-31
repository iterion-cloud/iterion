package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// The act obtains its binding key after reading history and before it
// starts the write. Commit on the other service in that interval.
type interleavedActRing struct {
	auth.ActKeyRing
	before func()
}

func (r *interleavedActRing) CurrentKeyID() string {
	if f := r.before; f != nil {
		r.before = nil
		f()
	}
	return r.ActKeyRing.CurrentKeyID()
}

func TestConcurrentPATRegenerationReceipt(t *testing.T) {
	for _, step := range []string{"same", "distinct", "mismatch"} {
		t.Run(step, func(t *testing.T) {
			hook := &interleavedActRing{}
			a, b, actor, _ := platformTestPods(t, "", nil, platformTestConfig{ring: hook})
			rowsStore := pat.NewMemoryStore()
			for _, pod := range []*Server{a, b} {
				pod.pats = rowsStore
				pod.wirePATState()
			}
			if err := a.authSvc.ArmRecords(t.Context(), time.Now(), map[string]bool{actor.UserID: true}); err != nil {
				t.Fatal(err)
			}
			_, old := fixtureMint(t, b, actor, "", true)
			ctx := dispatchContext(t, actor)
			if auth.ActID(ctx) == "" {
				t.Fatal("missing id")
			}
			call := func(s *Server, requestCtx context.Context, revoke bool) *httptest.ResponseRecorder {
				path := "/api/me/tokens/" + old.ID
				method := http.MethodPost
				if revoke {
					method = http.MethodDelete
				} else {
					path += "/regenerate"
				}
				r := httptest.NewRequestWithContext(requestCtx, method, path, nil)
				r.SetPathValue("token_id", old.ID)
				w := httptest.NewRecorder()
				if revoke {
					s.handleRevokePAT(w, r)
				} else {
					s.handleRegeneratePAT(w, r)
				}
				return w
			}
			first := 0
			hook.before = func() {
				firstCtx := ctx
				if step == "distinct" {
					firstCtx = dispatchContext(t, actor)
				}
				first = call(b, firstCtx, step == "mismatch").Code
			}
			second := call(a, ctx, false)
			if step == "mismatch" {
				if first != 204 {
					t.Fatalf("first revoke status %d", first)
				}
			} else if first != 201 {
				t.Fatalf("first regeneration status %d", first)
			}
			var reply struct {
				Done  bool
				ActID string `json:"act_id"`
				Code  string `json:"error_code"`
				Token string
			}
			if json.Unmarshal(second.Body.Bytes(), &reply) != nil {
				t.Fatal("invalid response")
			}
			expected := map[string]int{"same": 200, "distinct": 409, "mismatch": 422}[step]
			if second.Code != expected || reply.Token != "" || step == "same" && (!reply.Done || reply.ActID != auth.ActID(ctx)) || step == "mismatch" && reply.Code != "idempotency_key_mismatch" {
				t.Errorf("second status=%d want %d, confirmed=%t, repeated material=%t", second.Code, expected, reply.Done, reply.Token != "")
			}
			rows, err := b.pats.ListByUser(ctx, actor.UserID)
			if err != nil {
				t.Fatal("read inventory")
			}
			active := 0
			for _, p := range rows {
				if p.RevokedAt == nil {
					active++
				}
			}
			want := 1
			if step == "mismatch" {
				want = 0
			}
			if active != want {
				t.Fatalf("active count=%d want %d", active, want)
			}
		})
	}
}
