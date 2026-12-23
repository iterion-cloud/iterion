package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/iterion-cloud/iterion/internal/stdiotest"
	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/knowledge"
	"github.com/iterion-cloud/iterion/pkg/memory"
)

func runRemoteMemory(t *testing.T, serverURL string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("ITERION_REMOTE_URL", serverURL)
	t.Setenv("ITERION_REMOTE_TOKEN", "test-token")
	t.Setenv("ITERION_REMOTE_ALLOW_MAJOR_MISMATCH", "")
	// Both commands share flag targets. Start from the defaults each time,
	// including the root's --json, just like separate processes.
	reset := func() {
		for _, flags := range []*pflag.FlagSet{rootCmd.PersistentFlags(), remoteMemoryExportCmd.LocalFlags(), remoteMemoryImportCmd.LocalFlags()} {
			flags.VisitAll(func(f *pflag.Flag) {
				_ = f.Value.Set(f.DefValue)
				f.Changed = false
			})
		}
		rootCmd.SetArgs(nil)
	}
	reset()
	defer reset()
	rootCmd.SetArgs(append([]string{"remote", "memory"}, args...))
	var err error
	out := stdiotest.Run(t, &os.Stdout, func() { err = rootCmd.Execute() })
	return out, err
}

func TestRemoteMemoryExportImportRoundTrip(t *testing.T) {
	for _, mode := range []string{"default", "json"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("ITERION_HOME", t.TempDir())
			src := knowledge.SpaceRef{Visibility: knowledge.VisibilityProject, ProjectID: "demo", Name: "notes"}
			dst := src
			dst.Name = "restored"
			const path = "nested/coverage.md"
			seedMemoryDoc(t, src, path, memoryDocBody)
			var archive bytes.Buffer
			if _, err := knowledge.ExportSpace(t.Context(), memory.DefaultFSStore(), src, &archive); err != nil {
				t.Fatal(err)
			}

			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/memory/export", func(w http.ResponseWriter, r *http.Request) {
				if q := r.URL.Query(); q.Get("name") != src.Name || q.Get("project") != src.ProjectID {
					http.Error(w, "wrong source space", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/gzip")
				_, _ = w.Write(archive.Bytes())
			})
			mux.HandleFunc("POST /api/memory/import", func(w http.ResponseWriter, r *http.Request) {
				if q := r.URL.Query(); q.Get("name") != dst.Name || q.Get("project") != dst.ProjectID {
					http.Error(w, "wrong destination space", http.StatusBadRequest)
					return
				}
				sum, err := knowledge.ImportSpace(r.Context(), memory.DefaultFSStore(), dst, r.Body, knowledge.ImportSkip)
				if err != nil {
					http.Error(w, err.Error(), http.StatusUnprocessableEntity)
					return
				}
				_ = json.NewEncoder(w).Encode(sum)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			run := func(args ...string) string {
				t.Helper()
				args = append(args, "--project", src.ProjectID)
				if mode == "json" {
					args = append(args, "--json")
				}
				out, err := runRemoteMemory(t, srv.URL, args...)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			out := run("export", "--name", src.Name)
			// A tar reader may tolerate a trailing newline. Check stdout too.
			if !bytes.Equal([]byte(out), archive.Bytes()) {
				t.Errorf("export changed the archive: stdout %d bytes, server %d", len(out), archive.Len())
			}
			file := filepath.Join(t.TempDir(), "notes.tar.gz")
			if err := os.WriteFile(file, []byte(out), 0o600); err != nil {
				t.Fatal(err)
			}
			run("import", "--name", dst.Name, "--data", "@"+file)
			if got := readMemoryDoc(t, dst, path); got != memoryDocBody {
				t.Error("restored document differs from the original")
			}
		})
	}
}

func TestRemoteMemoryExportKeepsErrorsOffStdout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid space\x1b[2J", http.StatusBadRequest)
	}))
	defer srv.Close()
	out, err := runRemoteMemory(t, srv.URL, "export", "--name", "notes")
	var apiErr *cli.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || !strings.Contains(err.Error(), "invalid space") || strings.Contains(err.Error(), "\x1b") {
		t.Errorf("expected a safe API error, got %v", err)
	}
	if out != "" {
		t.Errorf("export printed %d bytes of an error response to stdout", len(out))
	}
}
