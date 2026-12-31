package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/botregistry"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

// The bot list carries each bundle's manifest tier on the wire, under the key
// `tier`, and omits it for a bundle that declares none — read straight from
// the raw JSON, so the assertion is on what a client receives, not on a Go
// struct that would decode a renamed key as empty in silence.
func TestBotsListRoute_CarriesTheManifestTier(t *testing.T) {
	botregistry.ClearSchemaCache()
	dir := t.TempDir()
	writeBotFile(t, filepath.Join(dir, "tiered", "manifest.yaml"), "name: tiered\ndescription: A tiered bot.\ntier: beta\n")
	writeBotFile(t, filepath.Join(dir, "tiered", "main.bot"), testBotSrc)
	writeBotFile(t, filepath.Join(dir, "untiered", "manifest.yaml"), "name: untiered\ndescription: No tier.\n")
	writeBotFile(t, filepath.Join(dir, "untiered", "main.bot"), testBotSrc)

	srv := New(Config{
		DisableAuth: true,
		Bots:        BotsConfig{Paths: []string{dir}},
	}, iterlog.New(iterlog.LevelError, nil))
	srv.handler = srv.mux

	rec := httptest.NewRecorder()
	srv.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/bots", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Bots []map[string]any `json:"bots"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v; body=%s", err, rec.Body.String())
	}
	byName := map[string]map[string]any{}
	for _, b := range resp.Bots {
		name, _ := b["name"].(string)
		byName[name] = b
	}
	tiered, ok := byName["tiered"]
	if !ok {
		t.Fatalf("the tiered bundle is not listed; body=%s", rec.Body.String())
	}
	if got, _ := tiered["tier"].(string); got != "beta" {
		t.Errorf("tiered bot: tier = %v, want \"beta\"; entry=%v", tiered["tier"], tiered)
	}
	untiered, ok := byName["untiered"]
	if !ok {
		t.Fatalf("the untiered bundle is not listed; body=%s", rec.Body.String())
	}
	if v, present := untiered["tier"]; present {
		t.Errorf("untiered bot carries tier = %v, want the key absent", v)
	}
}

// The spec types the bot list, and an entry's schema publishes `tier` as a
// string: a generated client learns the field exists only from here.
func TestTheSpecTypesTheBotListTier(t *testing.T) {
	doc, err := BuildOpenAPISpec()
	if err != nil {
		t.Fatal(err)
	}
	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		t.Fatal("spec has no paths")
	}
	get, ok := paths["/api/v1/bots"].(map[string]any)["get"].(map[string]any)
	if !ok {
		t.Fatal("GET /api/v1/bots is not in the spec")
	}
	resp, ok := get["responses"].(map[string]any)["200"].(map[string]any)
	if !ok {
		t.Fatalf("the bot list has no typed 200 response: %+v", get["responses"])
	}
	schema := resp["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	resolve := func(s map[string]any) map[string]any {
		if ref, _ := s["$ref"].(string); ref != "" {
			name := ref[len("#/components/schemas/"):]
			target, ok := schemas[name].(map[string]any)
			if !ok {
				t.Fatalf("$ref %q resolves to nothing", ref)
			}
			return target
		}
		return s
	}
	schema = resolve(schema)
	bots, ok := schema["properties"].(map[string]any)["bots"].(map[string]any)
	if !ok {
		t.Fatalf("the 200 schema does not carry a bots array: %+v", schema)
	}
	entry := resolve(bots["items"].(map[string]any))
	tier, ok := entry["properties"].(map[string]any)["tier"].(map[string]any)
	if !ok {
		t.Fatalf("a bot entry's schema publishes no tier: %+v", entry["properties"])
	}
	if typ, _ := tier["type"].(string); typ != "string" {
		t.Errorf("tier type = %v, want string", tier["type"])
	}
}
