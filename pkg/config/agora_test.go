package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The environment wins over the file, and the file over the defaults, one
// setting at a time.
func TestLoad_Agora(t *testing.T) {
	clearITERION(t)
	want := AgoraConfig{
		EntryBytes: 1 << 20, WaitSeconds: 30, RetentionDays: 45, RequestsPerMinute: 600, TakesPerMinute: 60, WaitsPerDevice: 8,
		OrganisationBytes: 5 << 30, DirectoryBytes: 16 << 20,
	}
	check := func(o LoadOptions) {
		t.Helper()
		cfg, err := Load(o)
		if err != nil || cfg.Agora != want {
			t.Fatalf("got %+v, %v; want %+v", cfg.Agora, err, want)
		}
	}
	check(LoadOptions{})

	path := filepath.Join(t.TempDir(), "agora.yaml")
	if err := os.WriteFile(path, []byte("agora:\n  retention_days: 60\n  organisation_bytes: 9000000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want.RetentionDays, want.OrganisationBytes = 60, 9000000000
	check(LoadOptions{YAMLPath: path})

	for name, value := range map[string]string{
		"ITERION_AGORA_ENTRY_BYTES": "2", "ITERION_AGORA_WAIT_SECONDS": "3", "ITERION_AGORA_RETENTION_DAYS": "4",
		"ITERION_AGORA_REQUESTS_PER_MINUTE": "5", "ITERION_AGORA_TAKES_PER_MINUTE": "6", "ITERION_AGORA_WAITS_PER_DEVICE": "7",
		"ITERION_AGORA_ORGANISATION_BYTES": "8", "ITERION_AGORA_DIRECTORY_BYTES": "9",
	} {
		t.Setenv(name, value)
	}
	want = AgoraConfig{2, 3, 4, 5, 6, 7, 8, 9}
	check(LoadOptions{YAMLPath: path})
}

func TestValidate_RefusesAnAgoraSettingOutOfBounds(t *testing.T) {
	for name, values := range map[string][]string{
		"ITERION_AGORA_ENTRY_BYTES":         {"0", "8388609", "1MiB"},
		"ITERION_AGORA_WAIT_SECONDS":        {"0", "30s", "3601"},
		"ITERION_AGORA_RETENTION_DAYS":      {"0", "-1", "36501"},
		"ITERION_AGORA_REQUESTS_PER_MINUTE": {"0", "1000001"},
		"ITERION_AGORA_TAKES_PER_MINUTE":    {"0", "1000001"},
		"ITERION_AGORA_WAITS_PER_DEVICE":    {"0", "1000001"},
		"ITERION_AGORA_ORGANISATION_BYTES":  {"0", "1125899906842625"},
		"ITERION_AGORA_DIRECTORY_BYTES":     {"0", "1125899906842625"},
	} {
		for _, value := range values {
			t.Run(name+"="+value, func(t *testing.T) {
				clearITERION(t)
				t.Setenv(name, value)
				if _, err := Load(LoadOptions{}); err == nil || !strings.Contains(err.Error(), name) {
					t.Fatalf("got %v, want a refusal that names %s", err, name)
				}
			})
		}
	}
	clearITERION(t)
	for name, most := range map[string]string{
		"ITERION_AGORA_ENTRY_BYTES": "8388608", "ITERION_AGORA_WAIT_SECONDS": "3600", "ITERION_AGORA_RETENTION_DAYS": "36500",
		"ITERION_AGORA_REQUESTS_PER_MINUTE": "1000000", "ITERION_AGORA_TAKES_PER_MINUTE": "1000000", "ITERION_AGORA_WAITS_PER_DEVICE": "1000000",
		"ITERION_AGORA_ORGANISATION_BYTES": "1125899906842624", "ITERION_AGORA_DIRECTORY_BYTES": "1125899906842624",
	} {
		t.Setenv(name, most)
	}
	if _, err := Load(LoadOptions{}); err != nil {
		t.Fatalf("the largest settings: %v", err)
	}
}
