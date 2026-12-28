package runner

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A v28 server from before #2721 can republish a resume without carrying
// the run's frozen stamp. The wire passes Validate. Only pickup sees both
// records, so drive both deliveries through processOne.
func TestProcessOneParksAResumeMissingItsTeamGatewayStamp(t *testing.T) {
	conn, r, fs := windowConn(t)
	ctx := store.WithIdentity(t.Context(), "team-1", "u1")
	msg, marker := admissionDeliveryFixture(t, fs, true)
	msg.V = 28
	run, err := fs.LoadRun(ctx, msg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	run.ContentBoundary = &store.RunContentBoundary{Kind: store.ContentBoundaryTeamGateway}
	if err := fs.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.PublishRun(ctx, msg); err != nil {
		t.Fatal(err)
	}
	cons, err := conn.NewConsumer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r.cfg.SchemaMismatchDelay = schemaRolloutTestNakDelay
	for attempt := 1; attempt <= conn.MaxDeliver(); attempt++ {
		d, err := cons.Fetch(ctx, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		r.processOne(ctx, d)
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("delivery %d reached the tool or its marker cannot be checked: %v", attempt, err)
		}
		run, err = fs.LoadRun(ctx, msg.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if attempt < conn.MaxDeliver() && run.Status != store.RunStatusQueued {
			t.Fatalf("delivery %d left status %s, want queued for redelivery", attempt, run.Status)
		}
	}
	if depth, err := conn.DLQDepth(ctx); err != nil || depth != 1 {
		t.Fatalf("DLQ depth = %d, want 1: %v", depth, err)
	}
	if run.Status != store.RunStatusFailedResumable || run.FailureCode != store.FailureDLQParked {
		t.Fatalf("status = %s/%s, want a resumable DLQ park", run.Status, run.FailureCode)
	}
	remedy := fmt.Sprintf("resume this run from a server replica that publishes v%d or later", queue.ContentBoundaryProducerSchemaVersion)
	if !strings.Contains(run.Error, "team_gateway") || !strings.Contains(run.Error, remedy) {
		t.Fatalf("the park must name team_gateway and the server remedy %q", remedy)
	}
}

// The rule supplements wire validation for every delivery. An absent
// stamp on an older run is still legitimate. A weaker stamp on a newer
// message must not lift a boundary either.
func TestPickupChecksTheFrozenContentBoundary(t *testing.T) {
	team := &store.RunContentBoundary{Kind: store.ContentBoundaryTeamGateway}
	own := &store.RunContentBoundary{Kind: store.ContentBoundaryOwnKeys}
	for _, tc := range []struct {
		name      string
		version   int
		doc, wire *store.RunContentBoundary
		park      bool
	}{
		{"before carriage", 28, team, nil, true},
		{"older unstamped run", 27, nil, nil, false},
		{"own keys", 28, own, nil, false},
		{"current publisher omits stamp", queue.SchemaVersion, team, nil, true},
		{"current publisher weakens stamp", queue.SchemaVersion, team, own, true},
		{"consistent", queue.SchemaVersion, team, team, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := queue.RunMessage{V: tc.version, ContentBoundary: tc.wire}
			err := msg.ValidateContentBoundary(tc.doc)
			if !tc.park {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var stale *queue.StaleProducerError
			if !errors.Is(err, queue.ErrSchemaVersion) || !errors.As(err, &stale) ||
				stale.V != tc.version || stale.Want != queue.ContentBoundaryProducerSchemaVersion {
				t.Fatalf("got %v, want the team_gateway producer mismatch", err)
			}
		})
	}
}
