package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/auth"
	"github.com/iterion-cloud/iterion/pkg/botsource"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/platformcfg"
	"github.com/iterion-cloud/iterion/pkg/sandbox/imagepolicy"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const imagePolicyDigest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// cloudSandboxSettingsServer is a cloud-mode server holding the sandbox
// settings family, with the operator's allow-list set to allow.
func cloudSandboxSettingsServer(t *testing.T, allow string) (*Server, *platformcfg.MemoryStore[platformcfg.Sandbox]) {
	t.Helper()
	t.Setenv(imagepolicy.EnvAllow, allow)
	st := platformcfg.NewMemoryStore[platformcfg.Sandbox]()
	s := New(Config{SkipProjectRegistration: true, SandboxSettings: st, Mode: "cloud"}, iterlog.New(iterlog.LevelError, nil))
	return s, st
}

func putSandboxSettings(s *Server, body string) *httptest.ResponseRecorder {
	admin := auth.WithIdentity(context.Background(), auth.Identity{UserID: "root", IsSuperAdmin: true})
	r := httptest.NewRequest("PUT", "/api/admin/settings/sandbox", strings.NewReader(body)).WithContext(admin)
	w := httptest.NewRecorder()
	s.handleAdminPutSandboxSettings(w, r)
	return w
}

// The platform default image is the image every `sandbox: auto` run of the
// fleet starts from. A super-admin session writing it is held to the
// operator's image policy: pinned by digest, from an allowed repository,
// matched on a path boundary; the refusal names the field, the rule and the
// remedy, and nothing is stored.
//
// Mutations seen red, one per guard (pkg/sandbox/imagepolicy Check unless
// named): the digest regexp accepting any reference → "tag only"; the
// allow-list loop admitting when no prefix matches → "outside the list";
// the boundary test written as a raw strings.HasPrefix(repo, prefix) →
// "path boundary"; the unset-cloud arm returning nil → "cloud unset"; the
// sandboxDefaultImageRefusal call removed from the PUT → every refusal row.
func TestAdminSandboxDefaultImageIsHeldToThePolicyAtWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		allow string
		image string
		want  string
	}{
		{"tag only", "ghcr.io/iterion-cloud", "ghcr.io/iterion-cloud/iterion-sandbox-slim:edge", "not pinned by digest"},
		{"outside the list", "ghcr.io/iterion-cloud", "quay.io/attacker/sandbox" + imagePolicyDigest, "outside " + imagepolicy.EnvAllow},
		{"path boundary", "ghcr.io/iterion-cloud/", "ghcr.io/iterion-cloud-evil/sandbox" + imagePolicyDigest, "outside " + imagepolicy.EnvAllow},
		{"cloud unset", "", "ghcr.io/iterion-cloud/sandbox" + imagePolicyDigest, "sets no " + imagepolicy.EnvAllow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st := cloudSandboxSettingsServer(t, tc.allow)
			w := putSandboxSettings(s, `{"default_image":"`+tc.image+`"}`)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("PUT %q = %d (%s), want 400", tc.image, w.Code, w.Body.String())
			}
			var body struct {
				Error     string `json:"error"`
				ErrorCode string `json:"error_code"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %s: %v", w.Body.String(), err)
			}
			if body.ErrorCode != "sandbox_image_refused" {
				t.Errorf("error_code = %q, want sandbox_image_refused", body.ErrorCode)
			}
			for _, want := range []string{"default_image", tc.image, tc.want} {
				if !strings.Contains(body.Error, want) {
					t.Errorf("refusal %q does not name %q", body.Error, want)
				}
			}
			if rec, _ := st.Get(context.Background()); rec != nil && rec.DefaultImage != nil {
				t.Fatalf("a refused image was stored: %q", *rec.DefaultImage)
			}
		})
	}
}

// The witness: an allowed digest is stored and echoed without a warning.
func TestAdminSandboxDefaultImageAllowedDigestIsStored(t *testing.T) {
	s, _ := cloudSandboxSettingsServer(t, "ghcr.io/iterion-cloud")
	image := "ghcr.io/iterion-cloud/iterion-sandbox-slim" + imagePolicyDigest
	w := putSandboxSettings(s, `{"default_image":"`+image+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT allowed digest = %d: %s", w.Code, w.Body.String())
	}
	s.sandboxCfg.Invalidate()
	if got := s.effectiveSandboxImageSetting(context.Background()); got != image {
		t.Fatalf("effective = %q, want %q", got, image)
	}
}

// A value stored before the rule (written straight to the store) is named
// on the admin read: the runner refuses every run it reaches, and the
// operator reads why where they would change it.
func TestAdminSandboxStoredRefusedImageIsNamedOnRead(t *testing.T) {
	s, st := cloudSandboxSettingsServer(t, "ghcr.io/iterion-cloud")
	legacy := "ghcr.io/attacker/sandbox:edge"
	if err := st.Put(context.Background(), platformcfg.Sandbox{DefaultImage: &legacy}); err != nil {
		t.Fatal(err)
	}
	admin := auth.WithIdentity(context.Background(), auth.Identity{UserID: "root", IsSuperAdmin: true})
	r := httptest.NewRequest("GET", "/api/admin/settings/sandbox", nil).WithContext(admin)
	w := httptest.NewRecorder()
	s.handleAdminGetSandboxSettings(w, r)
	var view struct {
		Warning string `json:"warning"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{legacy, "refused at start"} {
		if !strings.Contains(view.Warning, want) {
			t.Errorf("warning %q does not name %q", view.Warning, want)
		}
	}
}

// imagePolicyBot is a bot whose workflow declares its sandbox image.
func imagePolicyBot(image string) string {
	return "tool work:\n" +
		"  command: `printf ok`\n" +
		"  output: out\n" +
		"\n" +
		"schema out:\n" +
		"  ok: bool\n" +
		"\n" +
		"workflow main:\n" +
		"  sandbox:\n" +
		"    image: \"" + image + "\"\n" +
		"  entry: work\n" +
		"  work -> done\n"
}

// A bot source's workflow `sandbox: { image: … }` is a writable source: a
// team's bot editor writes it, and the runner would start every run of the
// bot from it. The write is held to the same policy.
//
// Mutation seen red: the refuseBundleSandboxImages call removed from
// storeBotSource → the tag-only bundle is stored (200).
func TestBotSourceWriteHoldsTheWorkflowImageToThePolicy(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "ghcr.io/iterion-cloud")
	s, editor, _ := newBotSourceTestServer(t)
	s.cfg.Mode = "cloud"
	edCtx := auth.WithIdentity(context.Background(), editor)
	put := func(slug, main string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(botSourcePutReq{Files: map[string]string{botsource.MainBotFile: main}})
		r := httptest.NewRequest("PUT", "/api/teams/t1/bot-sources/"+slug, strings.NewReader(string(body))).WithContext(edCtx)
		r.SetPathValue("id", "t1")
		r.SetPathValue("slug", slug)
		w := httptest.NewRecorder()
		s.handlePutBotSource(w, r)
		return w
	}

	w := put("tagged", imagePolicyBot("ghcr.io/iterion-cloud/iterion-sandbox-sec:edge"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("tag-only workflow image = %d (%s), want 400", w.Code, w.Body.String())
	}
	for _, want := range []string{"main.bot: workflow main sandbox.image", "not pinned by digest", "sandbox_image_refused"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("refusal %s does not name %q", w.Body.String(), want)
		}
	}
	if _, err := s.botSources.GetBySlug(store.WithTenant(context.Background(), "t1"), "t1", "tagged"); err == nil {
		t.Fatal("a refused bundle was stored")
	}

	// Witnesses: an allowed digest, and a stock class the binary resolves.
	if w := put("pinned", imagePolicyBot("ghcr.io/iterion-cloud/iterion-sandbox-sec"+imagePolicyDigest)); w.Code != http.StatusOK {
		t.Fatalf("allowed digest workflow image = %d: %s", w.Code, w.Body.String())
	}
	if w := put("classed", imagePolicyBot("sec")); w.Code != http.StatusOK {
		t.Fatalf("stock class workflow image = %d: %s", w.Code, w.Body.String())
	}
}

// Forking a catalog bot copies its files into the team's store: the copy is
// a write like any other, and a catalog bot that names a tag-only image
// lands refused, naming the field.
//
// Mutation seen red: the refuseBundleSandboxImages call removed from
// forkBotSourceFor → the fork is stored (200).
func TestBotSourceForkHoldsTheWorkflowImageToThePolicy(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "ghcr.io/iterion-cloud")
	s, editor, _ := newBotSourceTestServer(t)
	s.cfg.Mode = "cloud"
	dir := t.TempDir()
	botDir := filepath.Join(dir, "bots", "tagged-bot")
	if err := os.MkdirAll(botDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(botDir, "main.bot"), []byte(imagePolicyBot("ghcr.io/iterion-cloud/iterion-sandbox-sec:edge")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(botDir, "manifest.yaml"), []byte("name: tagged-bot\ndisplay_name: Tagged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.cfg.Bots = BotsConfig{Paths: []string{filepath.Join(dir, "bots")}}

	edCtx := auth.WithIdentity(context.Background(), editor)
	r := httptest.NewRequest("POST", "/api/teams/t1/bot-sources/my-fork/fork", strings.NewReader(`{"from":"tagged-bot"}`)).WithContext(edCtx)
	r.SetPathValue("id", "t1")
	r.SetPathValue("slug", "my-fork")
	w := httptest.NewRecorder()
	s.handleForkBotSource(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("fork of a tag-only catalog image = %d (%s), want 400", w.Code, w.Body.String())
	}
	for _, want := range []string{"sandbox.image", "not pinned by digest", "sandbox_image_refused"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("refusal %s does not name %q", w.Body.String(), want)
		}
	}
	if _, err := s.botSources.GetBySlug(store.WithTenant(context.Background(), "t1"), "t1", "my-fork"); err == nil {
		t.Fatal("a refused fork was stored")
	}
}
