package main

import (
	"bytes"
	"context"
	"io"
	"slices"
	"testing"
)

// TestAnOlderFlowTrailerIsStillThisFlows: main's helper may write a newer
// Release-Flow line than the one a release was written under; the release
// stays this flow's. Read as foreign, a pending release's marker is deleted
// as an attempt that never landed, and the release can no longer be cut or
// published (#4402, round 2).
//
// Mutations seen red: releaseMessage reading the current line only (the
// pending release); ownTag reading it only (the published tag).
func TestAnOlderFlowTrailerIsStillThisFlows(t *testing.T) {
	bump := func(t *testing.T) {
		older, olderAll := flowTrailer, flowTrailers
		t.Cleanup(func() { flowTrailer, flowTrailers = older, olderAll })
		flowTrailers = append(slices.Clone(olderAll), "Release-Flow: releaseflow/2")
		flowTrailer = flowTrailers[len(flowTrailers)-1]
	}
	t.Run("a pending release", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		pendingCommit(t, w, f)
		bump(t)
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatalf("reconcile under a newer trailer: %v\n%s", err, log)
		}
		if refAt(w, doneRef("1.1.0")) == "" || refAt(w, pendingRef("1.1.0")) != "" {
			t.Errorf("the release written under the older trailer was not finished: done %q pending %q\n%s", refAt(w, doneRef("1.1.0")), refAt(w, pendingRef("1.1.0")), log)
		}
	})
	t.Run("a published tag", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
			t.Fatalf("publish: %v\n%s", err, log)
		}
		bump(t)
		var out bytes.Buffer
		if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", w.originRef("refs/tags/v1.1.0^{commit}"), &out); err != nil || out.String() != "version=1.1.0\n" {
			t.Fatalf("verify-tag of a tag written under the older trailer: %v (stdout %q)", err, out.String())
		}
	})
}

// TestTheFirstFlowTrailerIsNeverDropped: every release from v7.56.0 on
// carries "Release-Flow: releaseflow/1"; the helper reads it for as long as
// one of them may be re-run, dispatched or reconciled.
func TestTheFirstFlowTrailerIsNeverDropped(t *testing.T) {
	if len(flowTrailers) == 0 || flowTrailers[0] != "Release-Flow: releaseflow/1" || flowTrailer != flowTrailers[len(flowTrailers)-1] {
		t.Fatalf("flowTrailers = %q, flowTrailer = %q: the first line written stays first, the one written is the last", flowTrailers, flowTrailer)
	}
}
