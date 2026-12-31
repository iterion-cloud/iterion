package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/claw/internal/strutil"
)

// FrontmatterConfig holds config overrides parsed from CLAUDE.md YAML frontmatter.
type FrontmatterConfig struct {
	Model          *string  `json:"model,omitempty"`
	PermissionMode *string  `json:"permissionMode,omitempty"`
	AllowedTools   []string `json:"allowedTools,omitempty"`

	// MinimalPrompt flips the default of every system-prompt section to off
	// (same semantics as the settings "prompt.minimal" key).
	MinimalPrompt *bool `json:"minimalPrompt,omitempty"`
	// PromptSections enables ONLY the listed sections (implies MinimalPrompt).
	PromptSections []string `json:"promptSections,omitempty"`
	// DisablePromptSections disables the listed sections; others keep defaults.
	DisablePromptSections []string `json:"disablePromptSections,omitempty"`
}

// HasOverrides returns true if any override field is set.
func (c FrontmatterConfig) HasOverrides() bool {
	return c.Model != nil || c.PermissionMode != nil || len(c.AllowedTools) > 0 ||
		c.MinimalPrompt != nil || len(c.PromptSections) > 0 || len(c.DisablePromptSections) > 0
}

// LoadFrontmatterForDir reads <dir>/CLAUDE.md and parses its YAML frontmatter.
// Returns nil when the file is missing, unparseable, or carries no overrides.
func LoadFrontmatterForDir(dir string) *FrontmatterConfig {
	data, err := os.ReadFile(filepath.Join(dir, "CLAUDE.md"))
	if err != nil {
		return nil
	}
	fm, _, err := ParseFrontmatter(data)
	if err != nil || !fm.HasOverrides() {
		return nil
	}
	return &fm
}

// ParseFrontmatter extracts YAML frontmatter from CLAUDE.md content.
// Frontmatter opens on a first line that is "---" and closes on the next line
// that is "---", the file's last line included. Between the delimiters,
// simple "key: value" lines are parsed (one level deep, no nesting). For
// list-valued keys (allowedTools, promptSections, disablePromptSections),
// YAML list items ("- item") and inline comma-separated values are
// supported. Returns the parsed config, the remaining body after the
// frontmatter block, and any error.
//
// A leading UTF-8 byte order mark is skipped, and a delimiter line may carry
// trailing spaces, tabs or a carriage return ("\r\n" endings): they are the
// file's encoding and an editor's leftovers, and a CLAUDE.md saved with them
// still opens with a frontmatter block. Missed, the block's overrides are
// lost and the memory walk injects it as instructions. The body keeps its
// own line endings.
//
// A line of dashes that is not a delimiter (` ---`, `----`) before the
// closing line is an error: the block closes on no later line. Skipped, the
// block would run to the body's next `---` rule and drop the instructions
// in between; on the error the walk injects the file verbatim.
//
// The block must be blank or carry at least one `key:` line (hasKeyLine): a
// file that opens with a Markdown horizontal rule keeps the text under it
// instead of losing it, up to the next rule, as a block of configuration.
//
// If no frontmatter is present, returns a zero FrontmatterConfig and the full
// content unchanged.
func ParseFrontmatter(content []byte) (FrontmatterConfig, []byte, error) {
	var cfg FrontmatterConfig

	// Must open on a "---" line, past a byte order mark.
	first, rest, found := bytes.Cut(bytes.TrimPrefix(content, []byte("\xef\xbb\xbf")), []byte("\n"))
	if !found || !isDelimiterLine(first) {
		return cfg, content, nil
	}

	// Find the closing "---" line.
	closeIdx, bodyIdx, stray := indexDelimiterLine(rest)
	if stray != nil {
		return cfg, nil, fmt.Errorf("frontmatter: line %q closes no block: a closing delimiter is \"---\" then optional blanks", stray)
	}
	if closeIdx < 0 {
		return cfg, nil, fmt.Errorf("frontmatter: no closing delimiter found")
	}

	frontmatterBlock := rest[:closeIdx]
	body := rest[bodyIdx:]
	if len(bytes.TrimSpace(frontmatterBlock)) > 0 && !hasKeyLine(frontmatterBlock) {
		return cfg, content, nil
	}

	// Parse simple key: value lines.
	var currentKey string
	var listItems []string
	inList := false

	assignList := func(key string, items []string) {
		switch key {
		case "allowedTools":
			cfg.AllowedTools = items
		case "promptSections":
			cfg.PromptSections = items
		case "disablePromptSections":
			cfg.DisablePromptSections = items
		}
	}

	flushList := func() {
		if inList {
			assignList(currentKey, listItems)
		}
		inList = false
		currentKey = ""
		listItems = nil
	}

	lines := strings.Split(string(frontmatterBlock), "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		// Check for list item.
		if strings.HasPrefix(trimmed, "- ") && inList {
			listItems = append(listItems, strings.TrimSpace(trimmed[2:]))
			continue
		}

		// Otherwise it's a key: value line. Flush any previous list.
		flushList()

		colonIdx := strings.Index(trimmed, ":")
		if colonIdx < 0 {
			continue
		}

		key := strings.TrimSpace(trimmed[:colonIdx])
		value := strings.TrimSpace(trimmed[colonIdx+1:])

		if value == "" {
			// Could be start of a list (e.g., "allowedTools:")
			currentKey = key
			inList = true
			continue
		}

		switch key {
		case "model":
			v := value
			cfg.Model = &v
		case "permissionMode":
			v := value
			cfg.PermissionMode = &v
		case "minimalPrompt":
			if b, err := strconv.ParseBool(value); err == nil {
				cfg.MinimalPrompt = &b
			}
		case "allowedTools", "promptSections", "disablePromptSections":
			// Inline value: single item or comma-separated (optionally
			// bracketed YAML flow style, e.g. "[a, b]").
			assignList(key, splitInlineList(value))
		}
	}
	flushList()

	return cfg, body, nil
}

// isDelimiterLine reports whether line, one line without its "\n", is a
// frontmatter delimiter: "---", then optional spaces, tabs or "\r".
func isDelimiterLine(line []byte) bool {
	return string(bytes.TrimRight(line, " \t\r")) == "---"
}

// indexDelimiterLine returns where the first delimiter line of b starts and
// where the text after its "\n" starts — len(b) for a last line without
// one — or -1, -1. A delimiter line starts at a line start: a "---" that
// ends a value (`model: a---`) closes nothing. A dash-run line that is not
// a delimiter (isDashRun) met first stops the search: it is returned as
// stray, with -1, -1.
func indexDelimiterLine(b []byte) (start, next int, stray []byte) {
	for start = 0; start <= len(b); {
		line, after, found := bytes.Cut(b[start:], []byte("\n"))
		if isDelimiterLine(line) {
			return start, len(b) - len(after), nil
		}
		if isDashRun(line) {
			return -1, -1, line
		}
		if !found {
			break
		}
		start = len(b) - len(after)
	}
	return -1, -1, nil
}

// isDashRun reports whether line, past blanks on both sides, is a run of
// three dashes or more: a delimiter, or one an editor or a typo shifted
// (` ---`, `----`).
func isDashRun(line []byte) bool {
	run := bytes.Trim(line, " \t\r")
	return len(run) >= 3 && len(bytes.Trim(run, "-")) == 0
}

// hasKeyLine reports whether block carries at least one `key:` line: a
// colon after a key without blanks, or after one pair of quotes, with
// optional blanks between the key and the colon. It is what separates a
// frontmatter block from text between two horizontal rules.
func hasKeyLine(block []byte) bool {
	for _, line := range strings.Split(string(block), "\n") {
		line = strings.TrimSpace(line)
		i := strings.IndexByte(line, ':')
		if i <= 0 {
			continue
		}
		key := strings.TrimRight(line[:i], " \t")
		quoted := len(key) >= 2 && (key[0] == '"' || key[0] == '\'') && key[len(key)-1] == key[0]
		if quoted || !strings.ContainsAny(key, " \t") {
			return true
		}
	}
	return false
}

// splitInlineList splits an inline YAML-ish list value ("a, b" or "[a, b]")
// into trimmed non-empty items.
func splitInlineList(value string) []string {
	return strutil.SplitComma(strings.TrimSuffix(strings.TrimPrefix(value, "["), "]"))
}
