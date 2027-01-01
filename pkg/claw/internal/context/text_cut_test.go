package context

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// What a model reads of a longer file ends on a character, wherever the bound
// falls.
func TestACutFileEndsOnACharacter(t *testing.T) {
	for shift := range utf8.UTFMax {
		text := strings.Repeat("a", shift) + strings.Repeat("é€😀", autoMemoryMaxBytes/8)
		dir := t.TempDir()
		for _, name := range []string{autoMemoryFile, "CLAUDE.md"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		memory, _ := LoadMemory(dir, MemoryOptions{MaxBytes: 1000})
		for name, got := range map[string]string{"auto-memory": LoadAutoMemorySectionAt(dir), "instructions": memory} {
			if !strings.Contains(got, "(truncated") {
				t.Fatalf("scenario broken: the %s section is not cut (%d bytes)", name, len(got))
			}
			if !utf8.ValidString(got) {
				t.Errorf("shift %d: the %s section is cut inside a character", shift, name)
			}
		}
	}
}

// So does the status of a repository that names its files as they are.
func TestACutGitStatusEndsOnACharacter(t *testing.T) {
	for shift := range utf8.UTFMax {
		dir := initTestRepo(t)
		gittest.Run(t, dir, "config", "core.quotePath", "false")
		for _, last := range []string{"1", "2", "3"} {
			if err := os.WriteFile(filepath.Join(dir, strings.Repeat("a", shift)+strings.Repeat("€", 70)+last), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		status := GitStatus(dir)
		if !strings.Contains(status, "€...") || !utf8.ValidString(status) {
			t.Errorf("shift %d: the status is cut inside a character:\n%q", shift, status)
		}
	}
}
