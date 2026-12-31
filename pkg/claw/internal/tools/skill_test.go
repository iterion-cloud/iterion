package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseSkill_Frontmatter(t *testing.T) {
	content := []byte(`---
name: my-skill
description: A test skill
argument-hint: "start|stop"
disable-model-invocation: true
allowed-tools: [Read, Bash]
version: 1.0.0
license: MIT
---

# My Skill

Body content here.`)

	front, body, ok, err := parseSkill(content)
	if err != nil {
		t.Fatalf("parseSkill: %v", err)
	}
	if !ok {
		t.Fatal("expected frontmatter to be detected")
	}
	if front.Name != "my-skill" {
		t.Errorf("Name: got %q, want %q", front.Name, "my-skill")
	}
	if front.Description != "A test skill" {
		t.Errorf("Description: got %q", front.Description)
	}
	if front.ArgumentHint != "start|stop" {
		t.Errorf("ArgumentHint: got %q", front.ArgumentHint)
	}
	if !front.DisableModelInvocation {
		t.Errorf("DisableModelInvocation: expected true")
	}
	if len(front.AllowedTools) != 2 || front.AllowedTools[0] != "Read" {
		t.Errorf("AllowedTools: got %v", front.AllowedTools)
	}
	if front.Version != "1.0.0" {
		t.Errorf("Version: got %q", front.Version)
	}
	if front.License != "MIT" {
		t.Errorf("License: got %q", front.License)
	}
	if !strings.HasPrefix(body, "# My Skill") {
		t.Errorf("body should start with '# My Skill', got %q", body[:min(20, len(body))])
	}
}

func TestParseSkill_Legacy(t *testing.T) {
	content := []byte("# Legacy Skill\n\nNo frontmatter here.")
	front, body, ok, err := parseSkill(content)
	if err != nil {
		t.Fatalf("parseSkill: %v", err)
	}
	if ok {
		t.Fatal("expected no frontmatter")
	}
	if front.Name != "" {
		t.Errorf("expected zero frontmatter, got Name=%q", front.Name)
	}
	if body != string(content) {
		t.Errorf("body should equal full content")
	}
}

// A delimited header that fails to parse or declares an invalid guard
// cannot be served as legacy prompt text. A quoted "true" is a string,
// and even a null flag must not silently become the default false.
func TestExecuteSkill_InvalidHeaderIsRefusedOnEveryPath(t *testing.T) {
	const (
		invalid = "invalid YAML"
		guard   = "disable-model-invocation"
	)
	for _, tc := range []struct{ name, header, want string }{
		{"indent", "name: foo\n  bad: indent: nope", invalid},
		{"colon", "description: Deploy to prod: only on request\ndisable-model-invocation: true", invalid},
		{"tab", "name: foo\n\tdisable-model-invocation: true", invalid},
		{"bom", "description: Deploy: on request\ndisable-model-invocation: true", invalid},
		{"invalid-merge", "<<: invalid\ndisable-model-invocation: true", invalid},
		{"invalid-tag-at-root", "!!bool invalid", invalid},
		{"invalid-tag-in-tools", "allowed-tools: !!bool invalid", invalid},
		{"second-document", "name: example\n--- # second document\ndisable-model-invocation: true", invalid},
		{"invalid-key", "[bad]: value\ndisable-model-invocation: true", invalid},
		{"quoted", "disable-model-invocation: \"true\"", guard},
		{"quoted-false", "disable-model-invocation: 'false'", guard},
		{"null", "disable-model-invocation:", guard},
		{"number", "disable-model-invocation: 1", guard},
		{"sequence", "disable-model-invocation: [true]", guard},
		{"mapping", "disable-model-invocation: {value: true}", guard},
		{"tagged", "disable-model-invocation: !!bool invalid", invalid},
		{"invalid-tag-in-metadata", "metadata: {counter: !!int invalid}", invalid},
		{"alias-key", "key: &k disable-model-invocation\n*k : 'true'", guard},
		{"alias", "flag: &f 'true'\ndisable-model-invocation: *f", guard},
		{"merge", "base: &b {disable-model-invocation: 'true'}\n<<: *b", guard},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := "---\n" + tc.header + "\n---\nBody.\n"
			if tc.name == "bom" {
				content = "\ufeff" + content
			}
			assertSkillHeaderRefused(t, content, tc.want)
		})
	}
}

func TestParseSkill_DoesNotMatchMalformedClosing(t *testing.T) {
	// "---foo" inside the YAML block must NOT be treated as a closing marker.
	content := []byte("---\nname: foo\nargument-hint: \"a----b\"\n---\nbody after.")
	front, body, ok, err := parseSkill(content)
	if err != nil {
		t.Fatalf("parseSkill: %v", err)
	}
	if !ok {
		t.Fatal("expected frontmatter to parse")
	}
	if front.Name != "foo" {
		t.Errorf("Name: got %q", front.Name)
	}
	if front.ArgumentHint != "a----b" {
		t.Errorf("ArgumentHint should preserve dashes, got %q", front.ArgumentHint)
	}
	if !strings.HasPrefix(body, "body after.") {
		t.Errorf("body should start with 'body after.', got %q", body)
	}
}

func TestParseSkill_NoClosingDelimiter(t *testing.T) {
	content := []byte("---\nname: foo\nbody without closing")
	_, body, ok, err := parseSkill(content)
	if err != nil {
		t.Fatalf("parseSkill: %v", err)
	}
	if ok {
		t.Fatal("missing closing delimiter should fall back to legacy")
	}
	if body != string(content) {
		t.Errorf("body should equal full content on fallback")
	}
}

// A document marker may be the first line inside the header. Treating
// it as an immediate closing delimiter would discard the guard.
func TestParseSkill_ExplicitDocument(t *testing.T) {
	const src = "---\n---\ndisable-model-invocation: true\n---\nBody.\n"
	front, body, ok, err := parseSkill([]byte(src))
	if err != nil || !ok || !front.DisableModelInvocation || body != "Body.\n" {
		t.Errorf("explicit YAML document: got header %t, disabled %t, body %q, err %v", ok, front.DisableModelInvocation, body, err)
	}
}

func TestParseSkill_ExplicitFalseKeepsTheHeader(t *testing.T) {
	const src = "---\ndisable-model-invocation: false\nallowed-tools: Read Grep\n---\nBody.\n"
	front, body, ok, err := parseSkill([]byte(src))
	if err != nil || !ok || front.DisableModelInvocation || !slices.Equal(front.AllowedTools, []string{"Read", "Grep"}) || body != "Body.\n" {
		t.Errorf("explicit false: got frontmatter %+v, header %t, body %q, err %v", front, ok, body, err)
	}
}

func TestExecuteSkill_DisableModelInvocation(t *testing.T) {
	tmp := t.TempDir()
	skillDir := filepath.Join(tmp, ".claude", "skills", "guarded", "skills", "guarded")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte(`---
name: guarded
description: user-only
disable-model-invocation: true
---
Body.`)
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), content, 0o644); err != nil {
		t.Fatal(err)
	}

	input := map[string]any{"skill": "guarded:guarded"}

	if _, err := ExecuteSkill(input, tmp); err == nil {
		t.Fatal("model-invoked call to disable-model-invocation skill should error")
	}
	out, err := ExecuteSkillUserInvoked(input, tmp)
	if err != nil {
		t.Fatalf("user-invoked call should succeed, got %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if payload["description"] != "user-only" {
		t.Errorf("description: got %v", payload["description"])
	}
	if payload["prompt"] != "Body." {
		t.Errorf("prompt should be body only, got %q", payload["prompt"])
	}
}

// A SKILL.md saved with a UTF-8 byte order mark, alone or before CRLF
// endings, or with blanks after a `---` delimiter, opening or closing, keeps
// its frontmatter like its plain twin. Read as body, the header loses
// `disable-model-invocation: true` — the model invokes a skill its author
// reserved to the user — and reaches the model inside the prompt, its
// `allowed-tools:` with it. The walked and the pinned resolutions share the
// parse, so both are driven.
//
// Mutation: drop the mark's TrimPrefix in parseSkill and the two mark rows
// serve the model-invoked call, the header in the prompt; compare the first
// line with "---" exactly, its blanks kept, and the two padded-opening rows
// do; accept only "\n", "\r\n" or the end of the file right after a
// closing "---" in findClosingDelimiter and the two padded-closing rows do.
func TestExecuteSkill_EncodedFrontmatterKeepsItsGuard(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"lf", "---\ndescription: user-only\ndisable-model-invocation: true\nallowed-tools: [Read]\n---\nBody.\n"},
		{"crlf", "---\r\ndescription: user-only\r\ndisable-model-invocation: true\r\nallowed-tools: [Read]\r\n---\r\nBody.\r\n"},
		{"bom", "\ufeff---\ndescription: user-only\ndisable-model-invocation: true\nallowed-tools: [Read]\n---\nBody.\n"},
		{"bom-crlf", "\ufeff---\r\ndescription: user-only\r\ndisable-model-invocation: true\r\nallowed-tools: [Read]\r\n---\r\nBody.\r\n"},
		{"open-space", "--- \ndescription: user-only\ndisable-model-invocation: true\nallowed-tools: [Read]\n---\nBody.\n"},
		{"open-tab-crlf", "---\t\r\ndescription: user-only\r\ndisable-model-invocation: true\r\nallowed-tools: [Read]\r\n---\r\nBody.\r\n"},
		{"close-space", "---\ndescription: user-only\ndisable-model-invocation: true\nallowed-tools: [Read]\n--- \nBody.\n"},
		{"close-tab-crlf", "---\r\ndescription: user-only\r\ndisable-model-invocation: true\r\nallowed-tools: [Read]\r\n---\t\r\nBody.\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("HOME", t.TempDir())
			skillFile := filepath.Join(tmp, ".claude", "skills", "guarded", "SKILL.md")
			if err := os.MkdirAll(filepath.Dir(skillFile), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(skillFile, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			input := map[string]any{"skill": "guarded"}

			if out, err := ExecuteSkill(input, tmp); err == nil {
				t.Errorf("model-invoked ExecuteSkill served a disable-model-invocation skill: %s", out)
			}
			if out, err := ExecuteSkillPinned(input, map[string]string{"guarded": skillFile}); err == nil {
				t.Errorf("model-invoked ExecuteSkillPinned served a disable-model-invocation skill: %s", out)
			}

			out, err := ExecuteSkillUserInvoked(input, tmp)
			if err != nil {
				t.Fatalf("user-invoked ExecuteSkill: %v", err)
			}
			var payload struct {
				Description  string   `json:"description"`
				AllowedTools []string `json:"allowed_tools"`
				Prompt       string   `json:"prompt"`
			}
			if err := json.Unmarshal([]byte(out), &payload); err != nil {
				t.Fatalf("payload is not JSON: %v", err)
			}
			if payload.Description != "user-only" {
				t.Errorf("description = %q, want the frontmatter's", payload.Description)
			}
			if len(payload.AllowedTools) != 1 || payload.AllowedTools[0] != "Read" {
				t.Errorf("allowed_tools = %#v, want [Read]", payload.AllowedTools)
			}
			if strings.Contains(payload.Prompt, "---") || strings.Contains(payload.Prompt, "disable-model-invocation") || !strings.HasPrefix(payload.Prompt, "Body.") {
				t.Errorf("prompt = %q, want the body alone, the header kept out", payload.Prompt)
			}
		})
	}
}

// A SKILL.md header in each `allowed-tools` shape the Claude Code skill docs
// publish — a YAML list, or a string of entries separated by commas or
// blanks — keeps its frontmatter, and so does a header where a value's YAML
// shape is not its field's (an unquoted `argument-hint: [issue-number]` is a
// list). Read as body, the header loses `disable-model-invocation: true` —
// the model invokes a skill its author reserved to the user — and reaches
// the model inside the prompt; the invocation handed to the conversation
// loop loses the `allowed-tools` narrowing. The walked and the pinned
// resolutions share the parse, so both are driven.
//
// Mutation: decode the header with yaml.Unmarshal into SkillFrontmatter,
// any error a fallback, and every string row serves the model-invoked call;
// drop the allowed-tools rewrite alone and the string rows keep the guard
// but read allowed_tools nil; refuse a *yaml.TypeError alone and
// hint-list serves the model-invoked call; split on commas only and the
// blank rows read one entry; split inside parentheses too and
// docs-patterns and pattern-comma cut their patterns; drop the alias case
// and alias reads allowed_tools nil.
func TestExecuteSkill_DocumentedHeaderShapesKeepTheGuard(t *testing.T) {
	header := func(open, tools string) string {
		return open + "\ndescription: user-only\ndisable-model-invocation: true\nallowed-tools: " + tools + "\n---\nBody.\n"
	}
	for _, tc := range []struct {
		name, content string
		want          []string
	}{
		{"list", header("---", "[Read, Grep]"), []string{"Read", "Grep"}},
		{"comma", header("---", "Read, Grep, Glob"), []string{"Read", "Grep", "Glob"}},
		{"comma-bom", header("\ufeff---", "Read, Grep, Glob"), []string{"Read", "Grep", "Glob"}},
		{"comma-open-space", header("--- ", "Read, Grep, Glob"), []string{"Read", "Grep", "Glob"}},
		{"comma-crlf", strings.ReplaceAll(header("---", "Read, Grep, Glob"), "\n", "\r\n"), []string{"Read", "Grep", "Glob"}},
		{"blank", header("---", "Read Grep"), []string{"Read", "Grep"}},
		{"blank-literal-block", header("---", "|\n  Read\n  Grep"), []string{"Read", "Grep"}},
		{"docs-patterns", header("---", "Bash(git add *) Bash(git commit *) Bash(git status *)"), []string{"Bash(git add *)", "Bash(git commit *)", "Bash(git status *)"}},
		{"pattern-comma", header("---", "Bash(git add, commit), Read"), []string{"Bash(git add, commit)", "Read"}},
		{"literal-paren", header("---", "Bash(printf ')' word more) Read"), []string{"Bash(printf ')' word more)", "Read"}},
		{"quoted", header("---", `"Read, Grep"`), []string{"Read", "Grep"}},
		{"single", header("---", "Bash"), []string{"Bash"}},
		{"alias", "---\ndescription: user-only\nreadonly: &ro Read, Grep\ndisable-model-invocation: true\nallowed-tools: *ro\n---\nBody.\n", []string{"Read", "Grep"}},
		{"merged-scalar", "---\ndescription: user-only\nbase: &b {disable-model-invocation: true, allowed-tools: Read Grep}\n<<: *b\n---\nBody.\n", []string{"Read", "Grep"}},
		{"reused-anchor", "---\nfirst: &k description\n*k : user-only\nsecond: &k disable-model-invocation\n*k : true\nallowed-tools: Read Grep\n---\nBody.\n", []string{"Read", "Grep"}},
		{"null-key", "---\nnull: a\n'null': b\ndescription: user-only\ndisable-model-invocation: true\nallowed-tools: Read\n---\nBody.\n", []string{"Read"}},
		{"alias-flag", "---\ndescription: user-only\nflag: &v true\ndisable-model-invocation: *v\nallowed-tools: Read\n---\nBody.\n", []string{"Read"}},
		{"hint-list", "---\ndescription: user-only\nargument-hint: [issue-number]\ndisable-model-invocation: true\nallowed-tools: [Read]\n---\nBody.\n", []string{"Read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("HOME", t.TempDir())
			skillFile := filepath.Join(tmp, ".claude", "skills", "guarded", "SKILL.md")
			if err := os.MkdirAll(filepath.Dir(skillFile), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(skillFile, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			input := map[string]any{"skill": "guarded"}

			if out, err := ExecuteSkill(input, tmp); err == nil {
				t.Errorf("model-invoked ExecuteSkill served a disable-model-invocation skill: %s", out)
			}
			if out, err := ExecuteSkillPinned(input, map[string]string{"guarded": skillFile}); err == nil {
				t.Errorf("model-invoked ExecuteSkillPinned served a disable-model-invocation skill: %s", out)
			}

			out, inv, err := ExecuteSkillEx(input, tmp, true)
			if err != nil {
				t.Fatalf("user-invoked ExecuteSkillEx: %v", err)
			}
			if !slices.Equal(inv.Frontmatter.AllowedTools, tc.want) {
				t.Errorf("invocation allowed-tools = %#v, want %#v", inv.Frontmatter.AllowedTools, tc.want)
			}
			var payload struct {
				Description  string   `json:"description"`
				AllowedTools []string `json:"allowed_tools"`
				Prompt       string   `json:"prompt"`
			}
			if err := json.Unmarshal([]byte(out), &payload); err != nil {
				t.Fatalf("payload is not JSON: %v", err)
			}
			if payload.Description != "user-only" {
				t.Errorf("description = %q, want the frontmatter's", payload.Description)
			}
			if !slices.Equal(payload.AllowedTools, tc.want) {
				t.Errorf("allowed_tools = %#v, want %#v", payload.AllowedTools, tc.want)
			}
			if strings.Contains(payload.Prompt, "---") || strings.Contains(payload.Prompt, "disable-model-invocation") || !strings.HasPrefix(payload.Prompt, "Body.") {
				t.Errorf("prompt = %q, want the body alone, the header kept out", payload.Prompt)
			}
		})
	}
}

// A SKILL.md header that repeats a key is refused, the key named, on every
// path: yaml.v3 refuses such a mapping before it decodes any field, and
// accepted, the header reads as one with every field empty — its
// `disable-model-invocation: true` lost, the skill served to the model.
// A refused header serves the skill to no one, the user included, so no
// spelling of the repetition (`true` then `false`) can open the guard.
//
// Mutation: skip prepareSkillHeader and every row is served to the
// model, walked and pinned; compare keys without resolving an alias and
// alias-key is; skip the merge sources and merge-source-repeat is.
func TestExecuteSkill_RepeatedHeaderKeyIsRefusedOnEveryPath(t *testing.T) {
	for _, tc := range []struct{ name, content, key string }{
		{"description", "---\nname: x\ndisable-model-invocation: true\nallowed-tools: Read\ndescription: a\ndescription: b\n---\nBody.\n", "description"},
		{"unknown-key", "---\nmetadata: a\ndisable-model-invocation: true\nallowed-tools: [Read]\nmetadata: b\n---\nBody.\n", "metadata"},
		{"tools-plain", "---\ndisable-model-invocation: true\nallowed-tools: Read\nallowed-tools: Grep\n---\nBody.\n", "allowed-tools"},
		{"tools-quoted", "---\ndisable-model-invocation: true\nallowed-tools: \"Read\"\nallowed-tools: \"Grep\"\n---\nBody.\n", "allowed-tools"},
		{"tools-quoted-key", "---\ndisable-model-invocation: true\n\"allowed-tools\": Read\nallowed-tools: Grep\n---\nBody.\n", "allowed-tools"},
		{"guard-true-then-false", "---\ndisable-model-invocation: true\ndisable-model-invocation: false\n---\nBody.\n", "disable-model-invocation"},
		{"guard-crlf", "---\r\ndisable-model-invocation: true\r\ndisable-model-invocation: false\r\n---\r\nBody.\r\n", "disable-model-invocation"},
		{"alias-key", "---\nlabel: &k disable-model-invocation\n*k : false\ndisable-model-invocation: true\n---\nBody.\n", "disable-model-invocation"},
		{"merge-source-repeat", "---\nbase: &b {disable-model-invocation: true, note: a, note: b}\n<<: *b\ndescription: d\n---\nBody.\n", "note"},
		{"merge-key-twice", "---\na: &a {disable-model-invocation: true}\nb: &b {description: d}\n<<: *a\n<<: *b\n---\nBody.\n", "<<"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := `key "` + tc.key + `"`
			assertSkillHeaderRefused(t, tc.content, want)
		})
	}
}

func assertSkillHeaderRefused(t *testing.T, content, want string) {
	t.Helper()
	if _, body, ok, err := parseSkill([]byte(content)); body != "" || ok || err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("parseSkill = (body length %d, %v, %v), want no body and an error naming %s", len(body), ok, err, want)
	}

	tmp := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	skillFile := filepath.Join(tmp, ".claude", "skills", "guarded", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillFile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	input := map[string]any{"skill": "guarded"}
	for path, call := range map[string]func() (string, error){
		"walked model-invoked": func() (string, error) { return ExecuteSkill(input, tmp) },
		"pinned model-invoked": func() (string, error) {
			return ExecuteSkillPinned(input, map[string]string{"guarded": skillFile})
		},
		"walked user-invoked": func() (string, error) { return ExecuteSkillUserInvoked(input, tmp) },
		"pinned user-invoked": func() (string, error) {
			out, _, err := ExecuteSkillPinnedEx(input, map[string]string{"guarded": skillFile}, true)
			return out, err
		},
		"frontmatter resolver": func() (string, error) {
			front, _, err := ResolveSkillFrontmatter("guarded", tmp)
			return front.Description, err
		},
	} {
		if out, err := call(); out != "" || err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s = (%q, %v), want a refusal naming %s", path, out, err, want)
		}
	}
}

// A key of the header and the same key brought in by a merge (`<<`) is no
// repetition: the header's own key wins, before or after the merge, and
// the merge brings in the rest — here `disable-model-invocation: true`. Two
// merge sources that share a key are no repetition either: the first wins.
//
// Mutation: check a merge source's keys against the header's keys read so
// far and merge-after is refused as a repetition of `description`.
func TestParseSkill_MergedKeysYieldToTheHeaderOwn(t *testing.T) {
	for _, tc := range []struct{ name, content, description string }{
		{"merge-after", "---\nbase: &b {description: from-merge, disable-model-invocation: true}\ndescription: explicit\n<<: *b\n---\nBody.\n", "explicit"},
		{"merge-before", "---\nbase: &b {description: from-merge, disable-model-invocation: true}\n<<: *b\ndescription: explicit\n---\nBody.\n", "explicit"},
		{"merge-list", "---\na: &a {description: first}\nb: &b {description: second, disable-model-invocation: true}\n<<: [*a, *b]\n---\nBody.\n", "first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			front, body, ok, err := parseSkill([]byte(tc.content))
			if err != nil || !ok {
				t.Fatalf("parseSkill = (%v, %v), want the header read", ok, err)
			}
			if front.Description != tc.description || !front.DisableModelInvocation || body != "Body.\n" {
				t.Errorf("parseSkill = (%+v, %q), want description %q, the merged guard and the body", front, body, tc.description)
			}
			tmp := t.TempDir()
			t.Setenv("HOME", t.TempDir())
			skillFile := filepath.Join(tmp, "SKILL.md")
			if err := os.WriteFile(skillFile, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			input := map[string]any{"skill": "guarded"}
			pinned := map[string]string{"guarded": skillFile}
			if out, err := ExecuteSkillPinned(input, pinned); err == nil || !strings.Contains(err.Error(), "disable-model-invocation") {
				t.Errorf("model-invoked = (%q, %v), want the merged guard's refusal", out, err)
			}
			if _, _, err := ExecuteSkillPinnedEx(input, pinned, true); err != nil {
				t.Errorf("user-invoked: %v", err)
			}
		})
	}
}

// A block that is blank, null or only a comment is an empty header; a null
// `allowed-tools` declares no list. A block that YAML reads as a string or a
// list is no header at all: a SKILL.md opening with a Markdown horizontal
// rule keeps the text under it.
//
// Mutation: report false for a document without content and blank-block
// and comment-only read as no header; decode a string or list
// root with its type error accepted and string-block and list-block lose
// their text; rewrite a null `allowed-tools` as an empty list and null-tools
// reads []string{}.
func TestParseSkill_HeaderShapesOtherThanAMapping(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		header        bool
	}{
		{"blank-block", "---\n\n---\nBody.\n", true},
		{"null-block", "---\n~\n---\nBody.\n", true},
		{"comment-only", "---\n# reserved\n---\nBody.\n", true},
		{"null-tools", "---\nallowed-tools:\n---\nBody.\n", true},
		{"string-block", "---\nRead the notes first.\n---\nBody.\n", false},
		{"list-block", "---\n- Read the notes first.\n---\nBody.\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			front, body, ok, err := parseSkill([]byte(tc.content))
			if err != nil {
				t.Fatalf("parseSkill: %v", err)
			}
			if ok != tc.header {
				t.Fatalf("parseSkill header = %v, want %v (body %q)", ok, tc.header, body)
			}
			if !tc.header {
				if body != tc.content {
					t.Errorf("body = %q, want the whole content", body)
				}
				return
			}
			if body != "Body.\n" {
				t.Errorf("body = %q, want the text after the block", body)
			}
			if front.AllowedTools != nil {
				t.Errorf("AllowedTools = %#v, want nil (no list declared)", front.AllowedTools)
			}
		})
	}
}

func TestResolveSkill_Namespaced(t *testing.T) {
	tmp := t.TempDir()
	skillDir := filepath.Join(tmp, ".claude", "skills", "myplugin", "skills", "myskill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := ResolveSkill("myplugin:myskill", tmp)
	if err != nil {
		t.Fatal(err)
	}
	if res.CanonicalName != "myplugin:myskill" {
		t.Errorf("canonical: got %q", res.CanonicalName)
	}
	if res.Source != "filesystem" {
		t.Errorf("source: got %q", res.Source)
	}
}

func TestResolveSkill_BareUnique(t *testing.T) {
	tmp := t.TempDir()
	skillDir := filepath.Join(tmp, ".claude", "skills", "myplugin", "skills", "uniqueskill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Ensure no bundled match conflicts: use a clearly invented name.
	res, err := ResolveSkill("uniqueskill", tmp)
	if err != nil {
		t.Fatal(err)
	}
	if res.CanonicalName != "myplugin:uniqueskill" {
		t.Errorf("canonical: got %q", res.CanonicalName)
	}
}

func TestResolveSkill_BareAmbiguous(t *testing.T) {
	tmp := t.TempDir()
	for _, plug := range []string{"alpha", "beta"} {
		dir := filepath.Join(tmp, ".claude", "skills", plug, "skills", "common")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("body"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, err := ResolveSkill("common", tmp)
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}
	if !strings.Contains(err.Error(), "alpha:common") || !strings.Contains(err.Error(), "beta:common") {
		t.Errorf("error should list candidates, got %q", err.Error())
	}
}

func TestResolveSkill_FilesystemOverridesBundled(t *testing.T) {
	// skill-creator is in the bundle. Override locally.
	tmp := t.TempDir()
	skillDir := filepath.Join(tmp, ".claude", "skills", "skill-creator", "skills", "skill-creator")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("local override"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := ResolveSkill("skill-creator:skill-creator", tmp)
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != "filesystem" {
		t.Errorf("expected filesystem source to win, got %q", res.Source)
	}
}

func TestResolveSkill_BundledFallback(t *testing.T) {
	tmp := t.TempDir()
	// Avoid touching the user's home by hiding it: point HOME to tmp so
	// skillLookupRoots doesn't find anything filesystem-wise.
	t.Setenv("HOME", tmp)
	t.Setenv("CLAW_CONFIG_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")

	res, err := ResolveSkill("skill-creator:skill-creator", tmp)
	if err != nil {
		t.Fatal(err)
	}
	if res.Source != "bundled" {
		t.Errorf("expected bundled fallback, got %q", res.Source)
	}
	if res.CanonicalName != "skill-creator:skill-creator" {
		t.Errorf("canonical: got %q", res.CanonicalName)
	}
}

func TestListBundledSkills(t *testing.T) {
	got := ListBundledSkills()
	want := []string{
		"claude-code-setup:claude-automation-recommender",
		"claude-md-management:claude-md-improver",
		"frontend-design:frontend-design",
		"hookify:writing-rules",
		"math-olympiad:math-olympiad",
		"mcp-server-dev:build-mcp-app",
		"mcp-server-dev:build-mcp-server",
		"mcp-server-dev:build-mcpb",
		"playground:playground",
		"plugin-dev:agent-development",
		"plugin-dev:command-development",
		"plugin-dev:hook-development",
		"plugin-dev:mcp-integration",
		"plugin-dev:plugin-settings",
		"plugin-dev:plugin-structure",
		"plugin-dev:skill-development",
		"session-report:session-report",
		"skill-creator:skill-creator",
	}
	if len(got) != len(want) {
		t.Fatalf("count: got %d, want %d (%v)", len(got), len(want), got)
	}
	set := map[string]struct{}{}
	for _, s := range got {
		set[s] = struct{}{}
	}
	for _, w := range want {
		if _, ok := set[w]; !ok {
			t.Errorf("missing expected bundled skill: %s", w)
		}
	}
}

func TestSplitSkillName(t *testing.T) {
	cases := []struct {
		in         string
		plugin     string
		skill      string
		namespaced bool
	}{
		{"foo", "", "foo", false},
		{"foo:bar", "foo", "bar", true},
		{"foo/bar", "foo", "bar", true},
		{"foo.md", "", "foo.md", false},
		{":bar", "", ":bar", false}, // empty plugin, not namespaced
	}
	for _, c := range cases {
		p, s, n := splitSkillName(c.in)
		if p != c.plugin || s != c.skill || n != c.namespaced {
			t.Errorf("splitSkillName(%q) = (%q, %q, %v); want (%q, %q, %v)",
				c.in, p, s, n, c.plugin, c.skill, c.namespaced)
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
