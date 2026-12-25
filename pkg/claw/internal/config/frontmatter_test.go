package config

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestParseFrontmatter(t *testing.T) {
	tests := []struct {
		name         string
		input        string
		wantModel    *string
		wantPermMode *string
		wantTools    []string
		wantBody     string
		wantErr      bool
	}{
		{
			name:      "valid frontmatter with model override",
			input:     "---\nmodel: claude-sonnet-4-6\n---\n# Hello\nBody here.",
			wantModel: strPtr("claude-sonnet-4-6"),
			wantBody:  "# Hello\nBody here.",
		},
		{
			name:     "no frontmatter passthrough",
			input:    "# Just a heading\nSome content.",
			wantBody: "# Just a heading\nSome content.",
		},
		{
			name:     "empty frontmatter",
			input:    "---\n---\nBody after empty.",
			wantBody: "Body after empty.",
		},
		{
			name:         "multiple fields",
			input:        "---\nmodel: opus\npermissionMode: auto\n---\nContent.",
			wantModel:    strPtr("opus"),
			wantPermMode: strPtr("auto"),
			wantBody:     "Content.",
		},
		{
			name:      "allowedTools as list",
			input:     "---\nallowedTools:\n- bash\n- read\n- write\n---\nBody.",
			wantTools: []string{"bash", "read", "write"},
			wantBody:  "Body.",
		},
		{
			name:    "malformed no closing delimiter",
			input:   "---\nmodel: opus\nno closing here",
			wantErr: true,
		},
		{
			name:      "body preserved correctly",
			input:     "---\nmodel: test\n---\nLine 1\nLine 2\nLine 3",
			wantModel: strPtr("test"),
			wantBody:  "Line 1\nLine 2\nLine 3",
		},
		{
			name:      "closing delimiter at EOF without trailing newline",
			input:     "---\nmodel: eof-test\n---",
			wantModel: strPtr("eof-test"),
			wantBody:  "",
		},
		{
			name:         "all fields combined",
			input:        "---\nmodel: claude-opus-4-6\npermissionMode: manual\nallowedTools:\n- edit\n- bash\n---\nReal content.",
			wantModel:    strPtr("claude-opus-4-6"),
			wantPermMode: strPtr("manual"),
			wantTools:    []string{"edit", "bash"},
			wantBody:     "Real content.",
		},
		{
			name:     "horizontal rule not on line 1 is not frontmatter",
			input:    "# Heading\n\n---\n\nSome text after a horizontal rule.",
			wantBody: "# Heading\n\n---\n\nSome text after a horizontal rule.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, body, err := ParseFrontmatter([]byte(tt.input))

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// Check model
			if tt.wantModel == nil {
				if cfg.Model != nil {
					t.Errorf("Model: got %q, want nil", *cfg.Model)
				}
			} else {
				if cfg.Model == nil {
					t.Fatalf("Model: got nil, want %q", *tt.wantModel)
				}
				if *cfg.Model != *tt.wantModel {
					t.Errorf("Model: got %q, want %q", *cfg.Model, *tt.wantModel)
				}
			}

			// Check permissionMode
			if tt.wantPermMode == nil {
				if cfg.PermissionMode != nil {
					t.Errorf("PermissionMode: got %q, want nil", *cfg.PermissionMode)
				}
			} else {
				if cfg.PermissionMode == nil {
					t.Fatalf("PermissionMode: got nil, want %q", *tt.wantPermMode)
				}
				if *cfg.PermissionMode != *tt.wantPermMode {
					t.Errorf("PermissionMode: got %q, want %q", *cfg.PermissionMode, *tt.wantPermMode)
				}
			}

			// Check allowedTools
			if len(tt.wantTools) == 0 {
				if len(cfg.AllowedTools) != 0 {
					t.Errorf("AllowedTools: got %v, want empty", cfg.AllowedTools)
				}
			} else {
				if len(cfg.AllowedTools) != len(tt.wantTools) {
					t.Fatalf("AllowedTools: got %v, want %v", cfg.AllowedTools, tt.wantTools)
				}
				for i, want := range tt.wantTools {
					if cfg.AllowedTools[i] != want {
						t.Errorf("AllowedTools[%d]: got %q, want %q", i, cfg.AllowedTools[i], want)
					}
				}
			}

			// Check body
			if string(body) != tt.wantBody {
				t.Errorf("body:\ngot:  %q\nwant: %q", string(body), tt.wantBody)
			}
		})
	}
}

// A CLAUDE.md saved with a UTF-8 byte order mark, CRLF endings, or both,
// or with blanks after a `---` delimiter, reads like its LF twin: its
// overrides parse and its body comes back without the block. The memory
// walk injects that body as instructions, so a block read as body puts the
// file's configuration in the prompt, and LoadFrontmatterForDir loses the
// overrides — `allowedTools` among them. The body keeps its own line
// endings: only the block is cut off. A value that ends in `---` closes
// nothing, whatever line break follows it: the closing delimiter starts a
// line. A mark on a file with no block is content the caller receives
// unchanged.
//
// Mutation: drop the mark's TrimPrefix in ParseFrontmatter and the two
// mark rows lose their overrides, the block left in the body; trim only
// blanks, not "\r", in isDelimiterLine and the CRLF rows do; trim only
// "\r" and the padded rows do; close at the first "---" a line break
// follows, at a line start or not, and the two value rows leave `b: c`
// and the closing line in the body.
func TestParseFrontmatterReadsAnEncodedBlock(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		wantTools   []string
		wantBody    string
	}{
		{"bom", "\ufeff---\nmodel: opus\nallowedTools: [read, grep]\n---\nBody.\nMore.", []string{"read", "grep"}, "Body.\nMore."},
		{"crlf", "---\r\nmodel: opus\r\nallowedTools:\r\n- read\r\n- grep\r\n---\r\nBody.\r\nMore.", []string{"read", "grep"}, "Body.\r\nMore."},
		{"bom-crlf", "\ufeff---\r\nmodel: opus\r\nallowedTools: [read, grep]\r\n---\r\nBody.\r\nMore.", []string{"read", "grep"}, "Body.\r\nMore."},
		{"crlf-at-eof", "---\r\nmodel: opus\r\nallowedTools: [read, grep]\r\n---", []string{"read", "grep"}, ""},
		{"open-space", "--- \nmodel: opus\nallowedTools: [read, grep]\n---\nBody.\nMore.", []string{"read", "grep"}, "Body.\nMore."},
		{"close-tab", "---\nmodel: opus\nallowedTools: [read, grep]\n---\t\nBody.\nMore.", []string{"read", "grep"}, "Body.\nMore."},
		{"padded-crlf-at-eof", "---\t\r\nmodel: opus\r\nallowedTools: [read, grep]\r\n--- ", []string{"read", "grep"}, ""},
		{"value-ends-in-delimiter-crlf", "---\nmodel: opus\nallowedTools: [read, grep]\nnote: a---\r\nb: c\n---\nBody.\nMore.", []string{"read", "grep"}, "Body.\nMore."},
		{"value-ends-in-delimiter-lf", "---\nmodel: opus\nallowedTools: [read, grep]\nnote: a---\nb: c\n---\nBody.\nMore.", []string{"read", "grep"}, "Body.\nMore."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, body, err := ParseFrontmatter([]byte(tc.input))
			if err != nil {
				t.Fatalf("ParseFrontmatter: %v", err)
			}
			if cfg.Model == nil || *cfg.Model != "opus" {
				t.Errorf("Model = %v, want opus: the block's overrides were lost", cfg.Model)
			}
			if !slices.Equal(cfg.AllowedTools, tc.wantTools) {
				t.Errorf("AllowedTools = %#v, want %#v", cfg.AllowedTools, tc.wantTools)
			}
			if string(body) != tc.wantBody {
				t.Errorf("body = %q, want %q: the block stays out of the injected text", body, tc.wantBody)
			}
		})
	}

	plain := "\ufeffNo block here.\r\n"
	cfg, body, err := ParseFrontmatter([]byte(plain))
	if err != nil || cfg.HasOverrides() || string(body) != plain {
		t.Errorf("ParseFrontmatter(%q) = (overrides=%v, %q, %v), want no overrides and the content unchanged", plain, cfg.HasOverrides(), body, err)
	}
}

// A CLAUDE.md that opens with a Markdown horizontal rule keeps the text
// under it: a block with no `key:` line is not frontmatter, whatever the
// file's encoding, and the content comes back unchanged — the memory walk
// injects all of it. A blank block, a `key :` line and a quoted key with a
// blank inside still make a frontmatter block, cut off the body.
//
// Mutation: drop the hasKeyLine check in ParseFrontmatter and the three
// rule rows lose "Never push to main." with the block; drop its quoted-key
// case and the quoted-key row keeps its block in the body.
func TestParseFrontmatterKeepsTheTextUnderAHorizontalRule(t *testing.T) {
	for _, tc := range []struct{ name, input, wantBody string }{
		{"rule-lf", "---\n# Rules\nNever push to main.\n---\nTail.\n", "---\n# Rules\nNever push to main.\n---\nTail.\n"},
		{"rule-crlf", "---\r\n# Rules\r\nNever push to main.\r\n---\r\nTail.\r\n", "---\r\n# Rules\r\nNever push to main.\r\n---\r\nTail.\r\n"},
		{"rule-bom", "\ufeff---\n# Rules\nNever push to main.\n---\nTail.\n", "\ufeff---\n# Rules\nNever push to main.\n---\nTail.\n"},
		{"blank-block", "---\n  \n---\nTail.\n", "Tail.\n"},
		{"space-before-colon", "---\ntitle : Rules\n---\nTail.\n", "Tail.\n"},
		{"quoted-key", "---\n\"page title\": Rules\n---\nTail.\n", "Tail.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, body, err := ParseFrontmatter([]byte(tc.input))
			if err != nil {
				t.Fatalf("ParseFrontmatter: %v", err)
			}
			if cfg.HasOverrides() {
				t.Errorf("overrides = %+v, want none", cfg)
			}
			if string(body) != tc.wantBody {
				t.Errorf("body = %q, want %q", body, tc.wantBody)
			}
		})
	}
}

// A block whose closing line is a shifted delimiter (` ---`, `----`) is an
// error naming that line, not a block that runs to the body's next `---`
// rule: the memory walk then injects the file verbatim.
//
// Mutation: drop the dash-run stop in indexDelimiterLine and every row
// parses, its model override set from a block that swallowed the rules.
func TestParseFrontmatterRefusesAStrayDashLineBeforeTheClose(t *testing.T) {
	for _, tc := range []struct{ name, input, stray string }{
		{"lead-space", "---\nmodel: m\n ---\nNever push.\n\n---\nTail.\n", ` ---`},
		{"four-dash-crlf", "---\r\nmodel: m\r\n----\r\nNever push.\r\n\r\n---\r\nTail.\r\n", "----\r"},
		{"indented-bom", "\ufeff---\nmodel: m\n  ---  \nNever push.\n---\nTail.\n", `  ---  `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, body, err := ParseFrontmatter([]byte(tc.input))
			if err == nil {
				t.Fatalf("ParseFrontmatter = (%+v, %q, nil), want an error naming %q", cfg, body, tc.stray)
			}
			if want := strconv.Quote(tc.stray); !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to name the line %s", err, want)
			}
			if body != nil || cfg.HasOverrides() {
				t.Errorf("got (%+v, %q), want no overrides and no body", cfg, body)
			}
		})
	}
}

// LoadFrontmatterForDir reads the overrides of a CLAUDE.md saved with a
// byte order mark and CRLF endings: the reader the config loader calls.
//
// Mutation: drop the mark's TrimPrefix in ParseFrontmatter and the loader
// returns nil — no overrides.
func TestLoadFrontmatterForDirReadsAnEncodedCLAUDEMd(t *testing.T) {
	dir := t.TempDir()
	content := "\ufeff---\r\nallowedTools: [read]\r\n---\r\nInstructions.\r\n"
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	fm := LoadFrontmatterForDir(dir)
	if fm == nil {
		t.Fatal("LoadFrontmatterForDir = nil, want the allowedTools override")
	}
	if !slices.Equal(fm.AllowedTools, []string{"read"}) {
		t.Errorf("AllowedTools = %#v, want [read]", fm.AllowedTools)
	}
}

func strPtr(s string) *string {
	return &s
}
