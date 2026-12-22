//go:build unix

package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A bundle default that is a pipe is refused by name, never opened: it
// has no size to label it by, and the open would wait for a writer.
func TestPromoteBundleAttachmentDefaults_RefusesAPipe(t *testing.T) {
	rs, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := rs.CreateRun(ctx, "run_fifo", "", nil); err != nil {
		t.Fatal(err)
	}
	attachmentsDir := filepath.Join(t.TempDir(), "attachments")
	if err := os.MkdirAll(attachmentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(attachmentsDir, "cover.png")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	// A writer, so a regression that opens the pipe stores it instead of
	// hanging; with the refusal in place it waits for a reader that never
	// comes, and ends with the test binary.
	go func() {
		if w, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
			_, _ = w.Write([]byte("\x89PNG\x0D\x0A\x1A\x0A not a regular file"))
			_ = w.Close()
		}
	}()
	b := &bundle.Bundle{
		Dir:            filepath.Dir(attachmentsDir),
		AttachmentsDir: attachmentsDir,
		Manifest:       &bundle.Manifest{Attachments: map[string]string{"cover": "cover.png"}},
	}
	wf := &ir.Workflow{Attachments: map[string]*ir.Attachment{
		"cover": {Name: "cover", Type: ir.AttachmentImage},
	}}
	err = promoteBundleAttachmentDefaults(ctx, rs, "run_fifo", wf, b, nil)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("promote = %v, want a refusal naming a non-regular file", err)
	}
}
