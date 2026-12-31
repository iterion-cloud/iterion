package server

import (
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Neither client sends an envelope or subscribes. Both must see the
// session end via the periodic standing check, including the file hub.
func TestIdleSocketStanding(t *testing.T) {
	t.Setenv("ITERION_RUN_WS_STANDING_TICK", "25ms")
	srv, ts, _ := standingStack(t, store.RunStatusPausedWaitingHuman)
	id := caller("u-member-a", "tenant-A")
	files := dialWithTicket(t, srv, ts, "/api/ws", id)
	run := dialWithTicket(t, srv, ts, "/api/ws/runs/run-1", id)
	if err := srv.authSvc.RevokeUserSessions(t.Context(), id.UserID); err != nil {
		t.Fatal("failed to end test sessions")
	}
	for name, c := range map[string]*websocket.Conn{"files": files, "run": run} {
		t.Run(name, func(t *testing.T) {
			closeFrame, _ := awaitWSClose(t, c, 3*time.Second)
			if closeFrame.Code != websocket.ClosePolicyViolation ||
				closeFrame.Text != expectedCloseReason(wsCloseCredentialRefused, auth.ErrSessionRevoked.Error()) {
				t.Fatal("connection missed credential revocation")
			}
		})
	}
}
