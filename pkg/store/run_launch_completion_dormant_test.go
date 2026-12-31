//go:build !iterion_exact

package store

import (
	"errors"
	"os"
	"testing"
	"time"
)

// TestALaunchCompletionIsDormantWithoutTheExactTag: a build without
// iterion_exact installs no protocol-1 storage, so the completion of a run
// born Exact × Incarnation is refused by the capability fence at its seal,
// before any write (ErrRunDataCapability): a release build completes legacy
// runs only, by their whole-document save.
func TestALaunchCompletionIsDormantWithoutTheExactTag(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	p, err := FreezeRunLaunch(ctx, &Run{ID: "keyed", WorkflowName: "wf", Status: RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.RecordSubmissionAttempt(); err != nil {
		t.Fatal(err)
	}
	format, protocol := ExactBirths.Binding()
	prior := &Run{ID: "keyed", WorkflowName: "wf", Status: RunStatusQueued, BirthID: "birth", CASVersion: 1, CreatedAt: time.Now().UTC(), FormatVersion: int(format), DataProtocol: protocol}
	if _, err := PersistLaunchCompletion(ctx, s, p, prior); !errors.Is(err, ErrRunDataCapability) {
		t.Fatalf("the completion of a protocol-1 run in a build without iterion_exact: %v, want ErrRunDataCapability", err)
	}
	if _, err := os.Stat(s.runJSONPath("keyed")); !os.IsNotExist(err) {
		t.Fatalf("the refused completion wrote run.json: %v", err)
	}
}
