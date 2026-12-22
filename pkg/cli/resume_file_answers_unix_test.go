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

// A file that is not regular is read once, never ahead: it takes the type
// of its name's extension, application/octet-stream without one, and is
// stored whole. The bytes written disagree with the name, so a label read
// from them would show.
func TestResolveFileAnswerFlags_LabelsAPipeByItsName(t *testing.T) {
	for name, want := range map[string]string{
		"shot.png": "image/png",
		"stdin":    "application/octet-stream",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := fileAnswerStore(t, "cli-run")
			fifo := filepath.Join(t.TempDir(), name)
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
			data := bytes.Repeat([]byte("plain words, not an image\n"), 160)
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
			if desc["mime"] != want {
				t.Fatalf("mime = %v, want %s", desc["mime"], want)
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
		})
	}
}
