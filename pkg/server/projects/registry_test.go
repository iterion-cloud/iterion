package projects

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestLoadFromWrongTypedFieldErrorsWithFieldName(t *testing.T) {
	cases := []struct {
		field   string
		content string
	}{
		{"recent_projects", `{"version": 1, "recent_projects": "not-an-array"}`},
		{"version", `{"version": "one"}`},
		{"current_project_id", `{"version": 1, "current_project_id": 42}`},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			path := writeConfigFile(t, tc.content)
			cfg, err := loadFrom(path)
			if err == nil {
				t.Fatalf("expected error for wrong-typed %q, got cfg %+v", tc.field, cfg)
			}
			want := `parse config field "` + tc.field + `"`
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error should name the field: want substring %q, got %q", want, err)
			}
		})
	}
}

func TestLoadFromValidConfig(t *testing.T) {
	dir := t.TempDir() // must exist so pruneDeadProjects keeps it
	content := `{
		"version": 1,
		"recent_projects": [
			{"id": "p1", "name": "one", "dir": ` + string(mustJSON(t, dir)) + `, "last_opened": "2026-01-02T03:04:05Z"}
		],
		"current_project_id": "p1"
	}`
	path := writeConfigFile(t, content)
	cfg, err := loadFrom(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Version != 1 {
		t.Errorf("version: want 1, got %d", cfg.Version)
	}
	if len(cfg.RecentProjects) != 1 || cfg.RecentProjects[0].ID != "p1" {
		t.Errorf("recent_projects: want [p1], got %+v", cfg.RecentProjects)
	}
	if cfg.CurrentProjectID != "p1" {
		t.Errorf("current_project_id: want p1, got %q", cfg.CurrentProjectID)
	}
}

func TestLoadFromKeepsPinnedProjectWhenRootIsUnavailable(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "unmounted")
	storeDir := t.TempDir()
	content := `{
		"version": 1,
		"recent_projects": [
			{"id": "stable", "name": "offline", "dir": ` + string(mustJSON(t, missingRoot)) + `, "store_dir": ` + string(mustJSON(t, storeDir)) + `, "last_opened": "2026-01-02T03:04:05Z"}
		],
		"current_project_id": "stable"
	}`
	cfg, err := loadFrom(writeConfigFile(t, content))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.RecentProjects) != 1 || cfg.RecentProjects[0].ID != "stable" {
		t.Fatalf("pinned unavailable project was pruned: %+v", cfg.RecentProjects)
	}
}

func TestRegisterWithStoreCanonicalizesAliasesAndPinsStore(t *testing.T) {
	root := t.TempDir()
	storeDir := t.TempDir()
	rootAlias := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink(root, rootAlias); err != nil {
		t.Fatalf("symlink root: %v", err)
	}
	cfg := &Config{Version: schemaVersion}
	first, created, err := cfg.RegisterWithStore(rootAlias, storeDir, []string{filepath.Join(root, "bots")}, filepath.Join(root, ".env"))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if !created || first.StoreDir != storeDir || first.Dir != root {
		t.Fatalf("unexpected first registration: created=%v project=%+v", created, first)
	}
	second, created, err := cfg.RegisterWithStore(root, storeDir, nil, "")
	if err != nil {
		t.Fatalf("register alias: %v", err)
	}
	if created || second.ID != first.ID || len(cfg.RecentProjects) != 1 {
		t.Fatalf("alias minted another project: created=%v first=%+v second=%+v all=%+v", created, first, second, cfg.RecentProjects)
	}
}

func TestRegisterWithStoreRejectsSharedStoreAndMissingStore(t *testing.T) {
	cfg := &Config{Version: schemaVersion}
	storeDir := t.TempDir()
	if _, _, err := cfg.RegisterWithStore(t.TempDir(), storeDir, nil, ""); err != nil {
		t.Fatalf("first register: %v", err)
	}
	if _, _, err := cfg.RegisterWithStore(t.TempDir(), storeDir, nil, ""); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("shared store error = %v", err)
	}
	if _, _, err := cfg.RegisterWithStore(t.TempDir(), filepath.Join(t.TempDir(), "missing"), nil, ""); err == nil || !strings.Contains(err.Error(), "project store") {
		t.Fatalf("missing store error = %v", err)
	}
}

func TestLoadFromUnknownKeysPassThroughExtras(t *testing.T) {
	path := writeConfigFile(t, `{
		"version": 1,
		"recent_projects": [],
		"current_project_id": "",
		"Window": {"width": 1280, "height": 800},
		"FirstRunDone": true
	}`)
	cfg, err := loadFrom(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, key := range []string{"Window", "FirstRunDone"} {
		if _, ok := cfg.Extras[key]; !ok {
			t.Errorf("extras: missing key %q, got %v", key, cfg.Extras)
		}
	}
	// Extras survive a Save round-trip verbatim.
	if err := cfg.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	reloaded, err := loadFrom(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	var w struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	}
	if err := json.Unmarshal(reloaded.Extras["Window"], &w); err != nil {
		t.Fatalf("unmarshal round-tripped Window: %v", err)
	}
	if w.Width != 1280 || w.Height != 800 {
		t.Errorf("Window round-trip: want 1280x800, got %+v", w)
	}
}

func TestRegisterWithStoreCanClearPinnedEnvFile(t *testing.T) {
	root, storeDir := t.TempDir(), t.TempDir()
	envFile := filepath.Join(root, ".env")
	if err := os.WriteFile(envFile, []byte("PROJECT=one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Version: schemaVersion}
	registered, _, err := cfg.RegisterWithStore(root, storeDir, nil, envFile)
	if err != nil {
		t.Fatal(err)
	}
	if registered.EnvFile != envFile {
		t.Fatalf("env file = %q, want %q", registered.EnvFile, envFile)
	}
	registered, _, err = cfg.RegisterWithStore(root, storeDir, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if registered.EnvFile != "" {
		t.Fatalf("env file = %q, want cleared", registered.EnvFile)
	}
}

// A clock that reads the same instant at every open, as Windows' does within
// its granularity: each of the five LastOpened writes (RegisterWithStore's
// new and known project, AddOrTouch's new and known directory, SetCurrent)
// still puts the project it opens at the MRU head, ahead of the project
// opened in the same tick before it, and the order survives a save and load.
// The frozen instant sits in the future, so a write that bypasses the
// config's clock stamps an earlier time and loses the head.
func TestMRUAFrozenClockStillOrdersEveryOpenAcrossARoundTrip(t *testing.T) {
	frozen := time.Date(2100, 1, 2, 3, 4, 5, 0, time.UTC)
	cfg := &Config{Version: schemaVersion, path: filepath.Join(t.TempDir(), "config.json")}
	cfg.now = func() time.Time { return frozen }

	head := func(step, want string) {
		t.Helper()
		if got := cfg.RecentProjects[0].ID; got != want {
			t.Fatalf("after %s: MRU head = %q, want %q (list %+v)", step, got, want, cfg.RecentProjects)
		}
		if cfg.CurrentProjectID != want {
			t.Fatalf("after %s: CurrentProjectID = %q, want %q", step, cfg.CurrentProjectID, want)
		}
	}
	register := func(root, storeDir string) Project {
		t.Helper()
		p, _, err := cfg.RegisterWithStore(root, storeDir, nil, "")
		if err != nil {
			t.Fatalf("RegisterWithStore(%s): %v", root, err)
		}
		return p
	}

	rootA, storeA := t.TempDir(), t.TempDir()
	a := register(rootA, storeA)
	// The first stamp is the frozen instant itself: the open reads the
	// config's clock, so every step below opens in the same tick.
	if got := cfg.RecentProjects[0].LastOpened; !got.Equal(frozen) {
		t.Fatalf("first stamp = %v, want the frozen instant %v", got, frozen)
	}
	b := register(t.TempDir(), t.TempDir())
	head("registering b", b.ID)
	register(rootA, storeA)
	head("registering a again", a.ID)
	c := cfg.AddOrTouch(t.TempDir())
	head("adding c", c.ID)
	cfg.AddOrTouch(b.Dir)
	head("touching b", b.ID)
	if !cfg.SetCurrent(a.ID) {
		t.Fatalf("SetCurrent(%q) = false", a.ID)
	}
	head("switching to a", a.ID)

	want := []string{a.ID, b.ID, c.ID}
	if err := cfg.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := loadFrom(cfg.path)
	if err != nil {
		t.Fatalf("loadFrom: %v", err)
	}
	if len(got.RecentProjects) != len(want) {
		t.Fatalf("reloaded %d projects, want %d: %+v", len(got.RecentProjects), len(want), got.RecentProjects)
	}
	for i, id := range want {
		if got.RecentProjects[i].ID != id {
			t.Fatalf("reloaded MRU[%d] = %q, want %q", i, got.RecentProjects[i].ID, id)
		}
		if i > 0 && !got.RecentProjects[i-1].LastOpened.After(got.RecentProjects[i].LastOpened) {
			t.Fatalf("reloaded stamps tie or invert at %d: %v then %v; the order would rest on file position",
				i, got.RecentProjects[i-1].LastOpened, got.RecentProjects[i].LastOpened)
		}
	}
}

// The floor reads every stamp, not the head alone: a config written out of
// order (by hand, or by the desktop app) keeps its newest stamp elsewhere,
// and the project opened next still leads.
func TestMRUTheOpenedProjectLeadsAnOutOfOrderList(t *testing.T) {
	frozen := time.Date(2100, 1, 2, 3, 4, 5, 0, time.UTC)
	cfg := &Config{Version: schemaVersion, now: func() time.Time { return frozen }}
	cfg.RecentProjects = []Project{
		{ID: "older", Dir: "/x/older", LastOpened: frozen.Add(-time.Hour)},
		{ID: "newest", Dir: "/x/newest", LastOpened: frozen.Add(time.Hour)},
		{ID: "opened", Dir: "/x/opened", LastOpened: frozen.Add(-2 * time.Hour)},
	}
	if !cfg.SetCurrent("opened") {
		t.Fatal("SetCurrent(opened) = false")
	}
	if got := cfg.RecentProjects[0].ID; got != "opened" {
		t.Fatalf("MRU head = %q, want opened (the newest stamp sat at index 1)", got)
	}
}

// A stamp at the last instant JSON can hold is no floor: following it would
// stamp year 10000 and every later Save would fail to marshal the config. A
// loaded stamp in another offset is followed as a UTC instant: one
// nanosecond past 9999-12-31T23:59:59.999999999+14:00 is still 9999 in UTC,
// but year 10000 in +14:00.
func TestMRUAFloorNeverStampsAnUnmarshalableYear(t *testing.T) {
	cases := []struct {
		name  string
		stamp string
	}{
		{"a stamp at latestStamp", latestStamp.Format(time.RFC3339Nano)},
		{"a stamp at the last +14:00 instant", "9999-12-31T23:59:59.999999999+14:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storeDir := t.TempDir()
			path := writeConfigFile(t, `{"version":1,"recent_projects":[{"id":"stamped","name":"stamped","dir":`+string(mustJSON(t, t.TempDir()))+`,"store_dir":`+string(mustJSON(t, storeDir))+`,"last_opened":"`+tc.stamp+`"}]}`)
			cfg, err := loadFrom(path)
			if err != nil {
				t.Fatalf("loadFrom: %v", err)
			}
			cfg.now = func() time.Time { return time.Date(2100, 1, 2, 3, 4, 5, 0, time.UTC) }
			p := cfg.AddOrTouch(t.TempDir())
			if y := p.LastOpened.Year(); y > 9999 {
				t.Fatalf("opened stamp = %v, year %d cannot be marshalled", p.LastOpened, y)
			}
			if err := cfg.Save(); err != nil {
				t.Fatalf("Save after opening past a %s stamp (opened stamp %v): %v", tc.stamp, p.LastOpened, err)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
