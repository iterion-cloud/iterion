package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/webhooks"
)

// Let another label take the failed row between the first label's read and
// its compare-and-set. Only the loser's read of the winner can fail.
type racingRetryClaims struct {
	webhooks.DeliveryStore
	win      func()
	failRead bool
}

func (s *racingRetryClaims) ClaimFailedRetry(ctx context.Context, d webhooks.Delivery, expect int) (bool, error) {
	if win := s.win; win != nil {
		s.win = nil
		win()
	}
	claimed, err := s.DeliveryStore.ClaimFailedRetry(ctx, d, expect)
	if !claimed && err == nil && s.failRead {
		s.DeliveryStore = &failingFirstRead{DeliveryStore: s.DeliveryStore}
	}
	return claimed, err
}

// A 200 promises the losing event is known even after the winner stops
// serving. If we cannot read the winner, ask the forge to retry (#3386).
func TestTriggerLane_Direct_RetryLoserNeedsTheWinningRow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failRead bool
	}{
		{name: "winner readable"},
		{name: "winner unreadable", failRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := laneForges()[1] // GitLab
			s, runs, counter := newDirectLaneServer(t)
			deliver := f.bind(t, s, "")
			launch := s.webhookLaunchBot
			s.webhookLaunchBot = func(context.Context, string, map[string]string, string, string, string, map[string]string, map[string]string) (string, error) {
				return "", errors.New("provider 503")
			}
			wantLaunched(t, deliver(f.labeled("2026-11-18T10:00:00Z", "implement"), "d-1"), "initial claim before launch failure")
			s.webhookLaunchBot = launch

			loser := f.labeled("2026-11-18T10:05:00Z", "implement")
			s.webhookDeliveries = &racingRetryClaims{
				DeliveryStore: s.webhookDeliveries,
				failRead:      tc.failRead,
				win: func() {
					wantLaunched(t, deliver(f.labeled("2026-11-18T10:06:00Z", "implement"), "d-3"), "winning takeover")
				},
			}
			w := deliver(loser, "d-2")
			if tc.failRead {
				if w.Code != http.StatusInternalServerError {
					t.Fatalf("unreadable winning claim: got HTTP %d, want 500", w.Code)
				}
				if strings.Contains(w.Body.String(), "mongo:") {
					t.Fatal("response exposed the store error")
				}
				w = deliver(loser, "d-2")
			}
			wantDuplicate(t, w, "losing label while the winning run serves", "run-1")
			runs.end("run-1")
			wantDuplicate(t, deliver(loser, "d-2"), "losing label after the winning run ended", "")
			if n, got := runs.count(), monthlyRuns(t, counter); n != 1 || got != 1 {
				t.Fatalf("launches = %d, monthly runs = %d, want 1 and 1", n, got)
			}
		})
	}
}
