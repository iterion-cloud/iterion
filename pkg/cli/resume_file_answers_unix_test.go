//go:build unix

package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A pipe is read once, never ahead: it takes the type of its name's
// extension and is stored whole.
func TestResolveFileAnswerFlags_LabelsAPipeByItsName(t *testing.T) {
	ctx := context.Background()
	s := fileAnswerStore(t, "cli-run")
	fifo := filepath.Join(t.TempDir(), "shot.png")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	data := append([]byte("\x89PNG\x0D\x0A\x1A\x0A"), bytes.Repeat([]byte{7}, 4096)...)
	wrote := make(chan error, 1)
	go func() {
		w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err != nil {
			wrote <- err
			return
		}
		_, err = w.Write(data)
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		wrote <- err
	}()
	answers := map[string]any{"shot": "@" + fifo}
	if err := resolveFileAnswerFlags(ctx, s, "cli-run", "gate", map[string]bool{"shot": true}, answers); err != nil {
		t.Fatalf("resolveFileAnswerFlags: %v", err)
	}
	if err := <-wrote; err != nil {
		t.Fatalf("write the pipe: %v", err)
	}
	desc, ok := answers["shot"].(map[string]any)
	if !ok {
		t.Fatalf("shot = %T, want a descriptor map", answers["shot"])
	}
	if desc["mime"] != "image/png" {
		t.Fatalf("mime = %v, want image/png", desc["mime"])
	}
	rc, _, err := s.OpenAttachment(ctx, "cli-run", "gate.shot")
	if err != nil {
		t.Fatalf("OpenAttachment: %v", err)
	}
	defer rc.Close()
	stored, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, data) {
		t.Fatalf("stored %d bytes, want the %d the pipe carried", len(stored), len(data))
	}
}
