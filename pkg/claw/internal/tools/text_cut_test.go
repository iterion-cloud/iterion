package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// What a person or a model reads of a longer text ends on a character, wherever
// the bound falls.
func TestACutTextEndsOnACharacter(t *testing.T) {
	dir := t.TempDir()
	for shift := range utf8.UTFMax {
		text := strings.Repeat("a", shift) + strings.Repeat("é€😀", oraclePerFileCap/8)
		q, err := ParseAskUserInput(map[string]any{"question": "?", "options": []any{map[string]any{"id": "y", "label": text}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		_, prompt, err := BuildOraclePrompt(map[string]any{"question": "?", "files": []any{"notes.md"}}, dir)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(prompt, "[file truncated at") {
			t.Fatalf("scenario broken: a file of %d bytes was not cut", len(text))
		}
		for name, got := range map[string]string{"ask_user label": q.Options[0].Label, "search excerpt": excerptLine(text, 120), "oracle file": prompt} {
			if !utf8.ValidString(got) {
				t.Errorf("shift %d: the %s is cut inside a character", shift, name)
			}
		}
		if got := len(q.Options[0].Label); got > askUserMaxOptionLen || got <= askUserMaxOptionLen-utf8.UTFMax {
			t.Errorf("shift %d: the label keeps %d bytes, want up to %d", shift, got, askUserMaxOptionLen)
		}
	}
}
