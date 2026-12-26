package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/mimesniff"
	"github.com/iterion-cloud/iterion/pkg/mimesniff/mimesnifftest"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func uploadTestServer(t *testing.T) *Server {
	t.Helper()
	storeDir := t.TempDir()
	cfg := Config{
		Port:               -1,
		WorkDir:            t.TempDir(),
		StoreDir:           storeDir,
		Mode:               "web",
		MaxUploadSize:      1 << 20, // 1 MB
		MaxTotalUploadSize: 5 << 20, // 5 MB
		MaxUploadsPerRun:   3,
	}
	logger := iterlog.New(iterlog.LevelError, os.Stderr)
	srv := New(cfg, logger)
	if srv.runs == nil {
		t.Skip("runview service unavailable in this build")
	}
	return srv
}

func multipartBody(t *testing.T, filename, contentType string, body []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	w, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if contentType != "" {
		_ = mw.WriteField("declared_mime", contentType)
	}
	mw.Close()
	return &buf, mw.FormDataContentType()
}

func TestUploadAttachment_HappyPath(t *testing.T) {
	srv := uploadTestServer(t)

	body, ct := multipartBody(t, "logo.png",
		"image/png",
		// PNG magic bytes + a few bytes so http.DetectContentType sniffs image/png.
		append([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, []byte("rest")...),
	)

	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/runs/uploads", body)
	r.Header.Set("Content-Type", ct)

	w := httptest.NewRecorder()

	srv.handleUploadAttachment(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	var resp stagedUpload
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.HasPrefix(resp.UploadID, "up_") {
		t.Errorf("unexpected upload_id: %q", resp.UploadID)
	}
	if resp.MIME != "image/png" {
		t.Errorf("mime = %q, want image/png", resp.MIME)
	}
	if resp.Size == 0 {
		t.Errorf("size = 0")
	}
	// Staged file must exist on disk.
	dir := filepath.Join(srv.runs.StoreRoot(), store.UploadStagingSubdir, resp.UploadID)
	if _, err := os.Stat(filepath.Join(dir, "logo.png")); err != nil {
		t.Errorf("staged file missing: %v", err)
	}
}

func TestUploadAttachment_TooLarge(t *testing.T) {
	srv := uploadTestServer(t)
	srv.cfg.MaxUploadSize = 64 // bytes
	body, ct := multipartBody(t, "big.txt", "text/plain", bytes.Repeat([]byte{'A'}, 4096))

	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/runs/uploads", body)
	r.Header.Set("Content-Type", ct)

	w := httptest.NewRecorder()

	srv.handleUploadAttachment(w, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("expected 413, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestUploadAttachment_DisallowedMIME(t *testing.T) {
	srv := uploadTestServer(t)
	srv.cfg.AllowedUploadMIMEs = []string{"image/png"}
	body, ct := multipartBody(t, "evil.exe", "application/octet-stream",
		// MZ header — http.DetectContentType identifies as
		// application/octet-stream which is not allowlisted.
		[]byte{0x4D, 0x5A, 0x90, 0x00, 0x03},
	)
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/runs/uploads", body)
	r.Header.Set("Content-Type", ct)

	w := httptest.NewRecorder()

	srv.handleUploadAttachment(w, r)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("expected 415, got %d (%s)", w.Code, w.Body.String())
	}
}

func TestServerInfo(t *testing.T) {
	srv := uploadTestServer(t)
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/server/info", nil)

	w := httptest.NewRecorder()
	srv.handleServerInfo(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	var info serverInfoResponse
	if err := json.NewDecoder(w.Body).Decode(&info); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if info.Mode != "web" {
		t.Errorf("mode = %q want web", info.Mode)
	}
	if info.Limits.Upload.MaxFileSize != 1<<20 {
		t.Errorf("max_file_size = %d", info.Limits.Upload.MaxFileSize)
	}
}

func TestMimeAllowed(t *testing.T) {
	tests := []struct {
		mime string
		pat  []string
		want bool
	}{
		{"image/png", []string{"image/*"}, true},
		{"image/png", []string{"image/png"}, true},
		{"image/png", []string{"text/*"}, false},
		{"application/octet-stream", []string{"application/json"}, false},
		{"text/plain; charset=utf-8", []string{"text/plain"}, true},
		{"image/PNG", []string{"image/png"}, true},
	}
	for _, tc := range tests {
		got := mimeAllowed(tc.mime, tc.pat)
		if got != tc.want {
			t.Errorf("mimeAllowed(%q,%v) = %v want %v", tc.mime, tc.pat, got, tc.want)
		}
	}
}

func TestValidUploadFilename(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		want     bool
	}{
		{"happy ascii", "report.pdf", true},
		{"happy utf8", "résumé—final.txt", true},
		{"empty", "", false},
		{"dot", ".", false},
		{"dotdot", "..", false},
		{"forward slash", "a/b.txt", false},
		{"backslash", `a\b.txt`, false},
		{"nul byte", "ok\x00.exe", false},
		{"tab", "a\tb.txt", false},
		{"newline", "a\nb.txt", false},
		{"del", "a\x7fb.txt", false},
		{"invalid utf8", "a\xffb.txt", false},
		{"too long", strings.Repeat("a", 256), false},
		{"dots inside the name", "report..final.pdf", false},
		{"max len", strings.Repeat("a", 255), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := validUploadFilename(tc.filename); got != tc.want {
				t.Errorf("validUploadFilename(%q) = %v, want %v", tc.filename, got, tc.want)
			}
		})
	}
}

func TestPromoteStaged(t *testing.T) {
	srv := uploadTestServer(t)
	srv.cfg.AllowedUploadMIMEs = []string{"text/*", "image/*", "application/octet-stream"}

	// First upload -> staging
	body, ct := multipartBody(t, "data.txt", "text/plain", []byte("hello world"))
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/runs/uploads", body)
	r.Header.Set("Content-Type", ct)

	w := httptest.NewRecorder()
	srv.handleUploadAttachment(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("upload status %d", w.Code)
	}
	var staged stagedUpload
	_ = json.NewDecoder(w.Body).Decode(&staged)

	// Manually seed run.json under the FS store root so promoteStaged
	// has somewhere to write the attachment.
	runID := "run-promote-001"
	rootDir := srv.runs.StoreRoot()
	runDir := filepath.Join(rootDir, "runs", runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "run.json"),
		[]byte(`{"id":"`+runID+`","format_version":1,"workflow_name":"wf","status":"running","created_at":"2025-01-01T00:00:00Z","updated_at":"2025-01-01T00:00:00Z"}`),
		0o644); err != nil {
		t.Fatalf("write run.json: %v", err)
	}

	mapping := map[string]string{"data": staged.UploadID}
	out, _, err := srv.promoteStaged(r.Context(), runID, mapping)
	if err != nil {
		t.Fatalf("promoteStaged: %v", err)
	}
	if rec, ok := out["data"]; !ok || rec.Size == 0 {
		t.Errorf("output missing or empty: %+v", out)
	}
	// Staging dir for that upload must be gone.
	if _, err := os.Stat(filepath.Join(rootDir, store.UploadStagingSubdir, staged.UploadID)); !os.IsNotExist(err) {
		t.Errorf("staging dir not cleaned: %v", err)
	}
	// And the run must have the attachment persisted (read back via store).
	stored, _, err := srv.runs.OpenAttachment(r.Context(), runID, "data")
	if err != nil {
		t.Fatalf("OpenAttachment: %v", err)
	}
	defer stored.Close()
	got, _ := io.ReadAll(stored)
	if string(got) != "hello world" {
		t.Errorf("body = %q", got)
	}
}

// TestUploadAttachment_NamesOfficeDocuments drives the public upload route
// with each document kind: the answer carries the type the bytes prove,
// not application/zip, and a .gz is accepted under its IANA name.
func TestUploadAttachment_NamesOfficeDocuments(t *testing.T) {
	want := map[string]string{
		"spec.docx":   mimesniff.DOCX,
		"budget.xlsx": mimesniff.XLSX,
		"spec.odt":    mimesniff.ODT,
		"spec.doc":    mimesniff.DOC,
		"letter.rtf":  mimesniff.RTF,
		"book.epub":   mimesniff.EPUB,
		"logs.gz":     mimesniff.Gzip,
		"stream.ogg":  mimesniff.Ogg,
		"voice.opus":  mimesniff.AudioOgg,
	}
	for _, f := range mimesnifftest.All(t) {
		kind, ok := want[f.Filename]
		if !ok {
			continue
		}
		delete(want, f.Filename)
		t.Run(f.Filename, func(t *testing.T) {
			srv := uploadTestServer(t)
			body, ct := multipartBody(t, f.Filename, "", f.Data)
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/runs/uploads", body)
			r.Header.Set("Content-Type", ct)
			w := httptest.NewRecorder()
			srv.handleUploadAttachment(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
			}
			var resp stagedUpload
			if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.MIME != kind {
				t.Fatalf("mime = %q, want %q", resp.MIME, kind)
			}
			if resp.Sniffed != f.Sniffed {
				t.Fatalf("sniffed = %q, want %q", resp.Sniffed, f.Sniffed)
			}
			// Promotion carries both names onto the run's record.
			if _, err := srv.runs.RunStore().CreateRun(r.Context(), "run-"+f.Filename, "wf", nil); err != nil {
				t.Fatal(err)
			}
			promoted, _, err := srv.promoteStaged(r.Context(), "run-"+f.Filename, map[string]string{"doc": resp.UploadID})
			if err != nil {
				t.Fatalf("promote: %v", err)
			}
			if got := promoted["doc"]; got.MIME != kind || got.Sniffed != f.Sniffed {
				t.Fatalf("promoted record = %q / %q, want %q / %q", got.MIME, got.Sniffed, kind, f.Sniffed)
			}
		})
	}
	if len(want) != 0 {
		t.Fatalf("no fixture for %v", want)
	}
}

// TestUploadAttachment_AllowlistTakesEitherName drives the upload route
// with operator allowlists: an entry matches the document's name or the
// name its bytes sniff as. A list written for the old labels keeps
// accepting what it accepted, and a list can now name a document without
// naming every archive.
func TestUploadAttachment_AllowlistTakesEitherName(t *testing.T) {
	fixture := map[string][]byte{}
	for _, f := range mimesnifftest.All(t) {
		fixture[f.Filename] = f.Data
	}
	cases := []struct {
		name     string
		allow    []string
		filename string
		want     int
	}{
		{"archives still take a docx", []string{"application/zip"}, "spec.docx", http.StatusOK},
		{"the old gzip name still takes a .gz", []string{"application/x-gzip"}, "logs.gz", http.StatusOK},
		{"text still takes RTF", []string{"text/*"}, "letter.rtf", http.StatusOK},
		{"octet-stream still takes a .doc", []string{"application/octet-stream"}, "spec.doc", http.StatusOK},
		{"a docx without every archive", []string{mimesniff.DOCX}, "spec.docx", http.StatusOK},
		{"naming docx does not take a zip", []string{mimesniff.DOCX}, "bundle.zip", http.StatusUnsupportedMediaType},
		{"macro-free types refuse a docm", []string{mimesniff.DOCX, mimesniff.XLSX, mimesniff.PPTX}, "spec.docm", http.StatusUnsupportedMediaType},
		{"neither name listed", []string{"image/png"}, "spec.docx", http.StatusUnsupportedMediaType},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			data, ok := fixture[c.filename]
			if !ok {
				t.Fatalf("no fixture %s", c.filename)
			}
			srv := uploadTestServer(t)
			srv.cfg.AllowedUploadMIMEs = c.allow
			body, ct := multipartBody(t, c.filename, "", data)
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/runs/uploads", body)
			r.Header.Set("Content-Type", ct)
			w := httptest.NewRecorder()
			srv.handleUploadAttachment(w, r)
			if w.Code != c.want {
				t.Fatalf("status = %d, want %d (%s)", w.Code, c.want, w.Body.String())
			}
		})
	}
}

// TestDefaultMIMEAllowlistMatchesDetect holds the allowlist to Detect's
// vocabulary both ways: an entry no name Detect reads can match is a
// promise the server never keeps (application/gzip is one wherever gzip
// sniffs only as application/x-gzip), and a type Detect names that the
// defaults refuse is a document the server labels and rejects.
func TestDefaultMIMEAllowlistMatchesDetect(t *testing.T) {
	allow := defaultAllowedMIMEs()
	fixtures := mimesnifftest.All(t)
	for _, entry := range allow {
		reached := false
		for _, f := range fixtures {
			if mimeAllowed(f.Want, []string{entry}) || mimeAllowed(f.Sniffed, []string{entry}) {
				reached = true
				break
			}
		}
		if !reached {
			t.Errorf("default allowlist entry %q matches no name Detect reads", entry)
		}
	}
	// The handler accepts a file when either name matches, so a file is
	// refused by default only when neither does.
	for _, f := range fixtures {
		if !mimeAllowed(f.Want, allow) && !mimeAllowed(f.Sniffed, allow) {
			t.Errorf("%s: Detect names %q (sniffed %q), which the default allowlist refuses", f.Filename, f.Want, f.Sniffed)
		}
	}
}
