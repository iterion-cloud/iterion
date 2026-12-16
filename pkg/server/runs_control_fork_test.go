package server

import (
	"context"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// TestAForkWhoseChildCannotBeReadSaysSo: shareForkGrant reads the fork child
// to find the grant it inherited; a child it cannot read leaves that grant
// neither bound to it nor shared, and the log says so, naming the child and
// the read's cause, instead of returning without a word. The fork of an
// Exact parent is held over HTTP by the iterion_exact lane
// (runs_control_fork_exact_test.go).
func TestAForkWhoseChildCannotBeReadSaysSo(t *testing.T) {
	s, _, _ := newLaunchAuditServer(t, &countingPublisher{})
	s.forgePublishTokens = NewForgePublishTokenRegistry()
	out := &lockedBuffer{}
	s.logger = iterlog.New(iterlog.LevelWarn, out)
	s.shareForkGrant(context.Background(), "run-never-forked")
	if log := out.String(); !strings.Contains(log, "fork run-never-forked: could not read the fork") || !strings.Contains(log, "not found") {
		t.Fatalf("shareForkGrant of a child it cannot read logged:\n%s\nwant a warning naming the child and the read's cause", log)
	}
}
