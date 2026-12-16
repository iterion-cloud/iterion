//go:build iterion_exact

package mongo

import (
	"errors"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/internal/mongotest"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// The tests of this file hold the process-wide exact-births grant: none calls
// t.Parallel (storetest.GrantExactBirths).

// TestSubbotLeaseMongoNATSBirthsTheChildOfAnExactParentExact is the Mongo
// twin of the sub-bot lease seam's Exact birth (ADR-181 D4): on a store
// whose policy births exact, the child of an Exact × Incarnation parent,
// reserved under the JetStream lease and published through it from its
// launch preimage, is born Exact × Incarnation with its parent link, and its
// prepared context carries the child's own birth, never the parent's.
func TestSubbotLeaseMongoNATSBirthsTheChildOfAnExactParentExact(t *testing.T) {
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	s, _, _, base := subbotLeaseMongoNATS(t, ctx, stampExactBlob{&valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}})
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	parentLaunch, err := store.FreezeRunLaunch(base, &store.Run{ID: "parent", WorkflowName: "wf"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := store.PrepareRunInvocation(base, s, store.LaunchBirthInvocation{Preimage: parentLaunch})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := runview.AcquireSubbotLease(parent.Context, s, "parent", "child", runview.SubbotLeaseOptions{HeartbeatInterval: 200 * time.Millisecond})
	if err != nil {
		t.Fatalf("the lease of an Exact parent's child: %v", err)
	}
	defer func() { _ = lease.Release() }()
	launch, err := store.FreezeRunLaunch(parent.Context, &store.Run{ID: "child", ParentRunID: "parent", WorkflowName: "child-wf", Status: store.RunStatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := lease.PrepareInvocation(lease.Context, s, launch)
	if err != nil {
		t.Fatalf("the reserved child of an Exact parent: %v", err)
	}
	format, protocol := store.ExactBirths.Binding()
	data, bound := store.RunDataBindingFrom(prepared.Context)
	if !bound || data.Header() != (store.RunDataHeader{RunID: "child", Format: format, Protocol: protocol, BirthID: prepared.Run.BirthID}) {
		t.Fatalf("the child's prepared context binds %+v (%v), want the child's own Exact × Incarnation birth", data.Header(), bound)
	}
	_, got, err := store.ObserveRun(base, s, "child")
	if err != nil {
		t.Fatal(err)
	}
	if store.ValueFormat(got.FormatVersion) != format || got.DataProtocol != protocol || got.ParentRunID != "parent" || got.Status != store.RunStatusRunning || got.WorkflowName != "child-wf" {
		t.Fatalf("the child reads format %d × protocol %d, parent %q, status %s, workflow %q; want a running Exact × Incarnation child of parent", got.FormatVersion, got.DataProtocol, got.ParentRunID, got.Status, got.WorkflowName)
	}
}

// TestSubbotLeaseMongoNATSRefusesTheChildOfALegacyParentOnAnExactStore
// (ADR-181 D5b): on a store whose policy births exact, the child of a legacy
// parent is refused, typed (runview.ErrSubbotLineageRefused, a
// store.ErrBirthRefused), before any effect: no lease is taken and no child
// row is written.
func TestSubbotLeaseMongoNATSRefusesTheChildOfALegacyParentOnAnExactStore(t *testing.T) {
	ctx, cancel := mongotest.Ctx(t)
	defer cancel()
	s, conn, _, base := subbotLeaseMongoNATS(t, ctx, stampExactBlob{&valueFormatTestBlob{newInMemoryBlob(), newInMemoryBlob()}})
	parentCtx, err := store.WithRunValueFormat(base, store.RunValueFormat{RunID: "parent", Format: store.LegacyValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateRun(parentCtx, "parent", "wf", nil); err != nil {
		t.Fatal(err)
	}
	storetest.GrantExactBirths(t)
	storetest.SetExactBirthsLedger(t, s, store.ExactBirthsApplied)
	lease, err := runview.AcquireSubbotLease(parentCtx, s, "parent", "child", runview.SubbotLeaseOptions{HeartbeatInterval: 200 * time.Millisecond})
	if lease != nil {
		_ = lease.Release()
	}
	if !errors.Is(err, runview.ErrSubbotLineageRefused) || !errors.Is(err, store.ErrBirthRefused) {
		t.Fatalf("the lease of a legacy parent's child on an exact store: %v, want ErrSubbotLineageRefused", err)
	}
	if _, err := s.LoadRun(parentCtx, "child"); !errors.Is(err, store.ErrRunNotFound) {
		t.Fatalf("the refused child left a row: %v", err)
	}
	peer, err := conn.AcquireLock(parentCtx, "child", "after-refusal")
	if err != nil {
		t.Fatalf("the refusal left the child's lease taken: %v", err)
	}
	_ = peer.Unlock()
}
