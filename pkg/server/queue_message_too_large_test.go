package server

import (
	"net/http"
	"strings"
	"testing"
)

// An operator message whose stored row no inbox reader could read back is
// refused with 413 and the store's reason, through the real handler chain.
// 2 MiB of '<' is a 2 MiB body but a 12 MiB row: json escapes each '<'.
func TestQueueMessageTooLargeIsRefusedWith413(t *testing.T) {
	row := actionRowByName(t, "queue-message")
	fx := newActionFixture(t, row)
	hs := withAfterFlag(t, fx.gateFixture)
	row.body = `{"text":"` + strings.Repeat("<", 2<<20) + `"}`
	got := actionDo(t, hs.URL, row, fx.birth)
	if got.status != http.StatusRequestEntityTooLarge || !strings.Contains(got.body, "queued message too large") {
		reply := got.body
		if len(reply) > 300 {
			reply = reply[:300]
		}
		t.Fatalf("an oversized message answered HTTP %d %s, want 413 naming the bound", got.status, reply)
	}
	row.body = `{"text":"hello"}`
	if got := actionDo(t, hs.URL, row, fx.birth); got.status != http.StatusCreated {
		t.Fatalf("a small message after the refusal answered HTTP %d %s", got.status, got.body)
	}
}
