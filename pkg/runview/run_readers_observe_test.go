package runview

import (
	"context"
	"errors"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// TestRunviewWritersWriteTheRunTheyRead: a control action of the run service
// reads its run through the read door and writes it under the binding that
// read observed. A successor born under the run's ID right after the read
// (storetest.DoorStore, RebirthAfterLoad) refuses the write with
// store.ErrRunDataIdentityChanged, and keeps its record: it is never renamed,
// deleted, cancelled or handed the message judged for the run it replaced.
func TestRunviewWritersWriteTheRunTheyRead(t *testing.T) {
	ctx := context.Background()
	for _, row := range []struct {
		name string
		// status is the status the run is born in ("" for the store's default).
		status store.RunStatus
		// end marks the run cancelled before the action.
		end bool
		act func(svc *Service) error
		// untouched checks the successor kept its record.
		untouched func(t *testing.T, fs *store.FilesystemRunStore)
	}{
		{
			name: "a rename (RenameRunCtx)",
			act: func(svc *Service) error {
				_, err := svc.RenameRunCtx(ctx, "r", "renamed")
				return err
			},
			untouched: func(t *testing.T, fs *store.FilesystemRunStore) {
				if r := loadSuccessor(t, fs); r.Name == "renamed" {
					t.Fatal("the successor was renamed")
				}
			},
		},
		{
			name: "a delete (DeleteRunCtx)",
			end:  true,
			act:  func(svc *Service) error { return svc.DeleteRunCtx(ctx, "r") },
			untouched: func(t *testing.T, fs *store.FilesystemRunStore) {
				loadSuccessor(t, fs)
			},
		},
		{
			name: "a queued message (QueueMessage)",
			act: func(svc *Service) error {
				_, err := svc.QueueMessage(ctx, "r", "judged for the run read")
				return err
			},
			untouched: func(t *testing.T, fs *store.FilesystemRunStore) {
				msgs, err := fs.ListQueuedMessages(ctx, "r")
				if err != nil || len(msgs) != 0 {
					t.Fatalf("the successor's queued messages = %+v, %v; want none", msgs, err)
				}
			},
		},
		{
			name:   "an operator cancel (CancelInactiveCtx)",
			status: store.RunStatusQueued,
			act: func(svc *Service) error {
				_, err := svc.CancelInactiveCtx(ctx, "r")
				return err
			},
			untouched: func(t *testing.T, fs *store.FilesystemRunStore) {
				if r := loadSuccessor(t, fs); r.Status == store.RunStatusCancelled {
					t.Fatal("the successor was cancelled")
				}
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := t.TempDir()
			fs, err := store.New(dir, store.WithLogger(iterlog.Nop()))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fs.CreateRunWithValueFormat(ctx, store.RunCreateSpec{ID: "r", WorkflowName: "wf", Format: store.LegacyValueFormat, Status: row.status}); err != nil {
				t.Fatal(err)
			}
			if row.end {
				if err := fs.UpdateRunStatus(ctx, "r", store.RunStatusCancelled, ""); err != nil {
					t.Fatal(err)
				}
			}
			door := storetest.NewDoorStore(t, fs, nil)
			door.RebirthAfterLoad = "r"
			svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()), WithStore(door))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { stopService(t, svc) })
			err = row.act(svc)
			if !door.Born() {
				t.Fatal("fixture: the run was never borne again after its read")
			}
			if !errors.Is(err, store.ErrRunDataIdentityChanged) {
				t.Errorf("the action on a run borne again after its read = %v, want %v", err, store.ErrRunDataIdentityChanged)
			}
			row.untouched(t, fs)
		})
	}
}

// loadSuccessor reads the successor storetest.DoorStore bore under "r".
func loadSuccessor(t *testing.T, fs *store.FilesystemRunStore) *store.Run {
	t.Helper()
	_, r, err := store.ObserveRun(context.Background(), fs, "r")
	if err != nil {
		t.Fatalf("the successor cannot be read: %v", err)
	}
	if r.WorkflowName != "wf-successor" {
		t.Fatalf("fixture: run r is %q, want the successor", r.WorkflowName)
	}
	return r
}
