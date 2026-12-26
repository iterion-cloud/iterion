package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/claw/internal/api"
	"github.com/iterion-cloud/iterion/pkg/claw/internal/strutil"
	"gopkg.in/yaml.v3"
)

// SkillFrontmatter mirrors the YAML header used by Claude Code skills.
// Fields not present in the YAML default to their zero value.
type SkillFrontmatter struct {
	Name                   string   `yaml:"name"`
	Description            string   `yaml:"description"`
	ArgumentHint           string   `yaml:"argument-hint"`
	DisableModelInvocation bool     `yaml:"disable-model-invocation"`
	AllowedTools           []string `yaml:"allowed-tools"`
	Version                string   `yaml:"version"`
	License                string   `yaml:"license"`
}

const embedScheme = "embed://"

// SkillSource identifies where a resolved skill lives.
type SkillSource string

const (
	SkillSourceFilesystem SkillSource = "filesystem"
	SkillSourceBundled    SkillSource = "bundled"
)

// SkillResolution describes a successfully resolved skill on the filesystem
// or inside the embedded bundle.
type SkillResolution struct {
	// CanonicalName is "<plugin>:<skill>" when the skill lives under a
	// plugin namespace, or the bare skill name for legacy flat layouts.
	CanonicalName string
	// Path is either an absolute filesystem path or an embed:// URI.
	Path string
	// Source identifies whether the skill came from disk or the embed bundle.
	Source SkillSource
}

// SkillInvocation is the parsed result of executing a skill — exposed so
// callers (e.g. the conversation loop) can update active-skill state
// without re-reading and re-parsing the file.
type SkillInvocation struct {
	Resolution  SkillResolution
	Frontmatter SkillFrontmatter
	Description string
	Body        string
	Args        string
}

// SkillTool returns the api.Tool registration for the "skill" tool.
func SkillTool() api.Tool {
	return api.Tool{
		Name: "skill",
		Description: "Execute a skill by name — plain ('my-skill') or plugin-namespaced ('plugin:skill') — with optional args. " +
			"Skills are curated prompt files encoding a workflow or domain knowledge; when an available skill matches the user's request, invoke it BEFORE answering instead of improvising the procedure it encodes. " +
			"The skill body is returned to you to follow.",
		InputSchema: api.InputSchema{
			Type: "object",
			Properties: map[string]api.Property{
				"skill": {Type: "string", Description: "The skill name to execute. Accepts 'name' or 'plugin:skill'."},
				"args":  {Type: "string", Description: "Optional arguments for the skill."},
			},
			Required: []string{"skill"},
		},
	}
}

// ExecuteSkill runs a skill on behalf of the model (LLM-invoked).
// Honors disable-model-invocation: true.
func ExecuteSkill(input map[string]any, workDir string) (string, error) {
	out, _, err := ExecuteSkillEx(input, workDir, false)
	return out, err
}

// ExecuteSkillUserInvoked runs a skill on behalf of the user (e.g. via
// /skills invoke). Bypasses the disable-model-invocation gate.
func ExecuteSkillUserInvoked(input map[string]any, workDir string) (string, error) {
	out, _, err := ExecuteSkillEx(input, workDir, true)
	return out, err
}

// ExecuteSkillPinned runs a skill on behalf of the model, resolved through
// an explicit name → path allowlist INSTEAD of the workspace walk
// (iterion#1719). A workspace a fork authored can plant text under any of
// the walked roots (.skills/, .claude/skills/, .agents/skills/,
// .claw/skills/, at every ancestor level) and have it served under the
// bot's own skill name; a host that knows exactly which skills it wrote —
// iterion hands the mirror's own list — pins name to file and nothing the
// checkout planted is reachable. The map is the WHOLE set: no root is
// walked, and no bundled skill resolves unless the host pinned its
// embed:// URI. A nil or empty map refuses every name: a host that arms
// the mode has answered "which skills", and the answer may be "none".
// Use ExecuteSkill (the walk) for a workspace the operator owns.
//
// Honors disable-model-invocation: true, like ExecuteSkill.
func ExecuteSkillPinned(input map[string]any, allowed map[string]string) (string, error) {
	out, _, err := ExecuteSkillPinnedEx(input, allowed, false)
	return out, err
}

// ExecuteSkillPinnedEx is ExecuteSkillEx over the pinned allowlist, for
// callers that update derived state from the invocation.
func ExecuteSkillPinnedEx(input map[string]any, allowed map[string]string, invokedByUser bool) (string, *SkillInvocation, error) {
	skillName, ok := input["skill"].(string)
	if !ok || skillName == "" {
		return "", nil, fmt.Errorf("skill: 'skill' name is required")
	}
	res, err := ResolveSkillPinned(skillName, allowed)
	if err != nil {
		return "", nil, err
	}
	return executeSkillResolved(input, res, invokedByUser)
}

// ExecuteSkillEx runs a skill and returns both the JSON payload and the
// parsed invocation. The invocation is non-nil on success so callers can
// update derived state (e.g. active-skill restrictions) without re-reading
// the file.
func ExecuteSkillEx(input map[string]any, workDir string, invokedByUser bool) (string, *SkillInvocation, error) {
	skillName, ok := input["skill"].(string)
	if !ok || skillName == "" {
		return "", nil, fmt.Errorf("skill: 'skill' name is required")
	}

	res, err := ResolveSkill(skillName, workDir)
	if err != nil {
		return "", nil, err
	}
	return executeSkillResolved(input, res, invokedByUser)
}

// executeSkillResolved is the shared tail of the walked and the pinned
// execution paths — read, parse, gate, render — so the two resolution
// modes cannot drift apart in what a skill invocation means.
func executeSkillResolved(input map[string]any, res SkillResolution, invokedByUser bool) (string, *SkillInvocation, error) {
	args, _ := input["args"].(string)

	content, err := readSkillContent(res.Path)
	if err != nil {
		return "", nil, fmt.Errorf("skill: cannot read skill file %s: %v", res.Path, err)
	}

	front, body, hasFront, err := parseSkill(content)
	if err != nil {
		return "", nil, fmt.Errorf("skill %q: %s: %w", res.CanonicalName, res.Path, err)
	}

	description := front.Description
	if description == "" {
		description = deriveLegacyDescription(body, res.CanonicalName)
	}

	if hasFront && front.DisableModelInvocation && !invokedByUser {
		return "", nil, fmt.Errorf("skill %q is marked disable-model-invocation; invoke explicitly via /skills invoke %s", res.CanonicalName, res.CanonicalName)
	}

	inv := &SkillInvocation{
		Resolution:  res,
		Frontmatter: front,
		Description: description,
		Body:        body,
		Args:        args,
	}

	result := map[string]any{
		"skill":         res.CanonicalName,
		"path":          res.Path,
		"source":        string(res.Source),
		"args":          args,
		"description":   description,
		"argument_hint": front.ArgumentHint,
		"allowed_tools": front.AllowedTools,
		"prompt":        body,
	}
	out, _ := json.MarshalIndent(result, "", "  ")
	return string(out), inv, nil
}

// ResolveSkillPinned resolves a skill name against an explicit allowlist —
// the whole lookup when a host pins what a run may serve (see
// ExecuteSkillPinned). The spellings tried are the walked resolver's own:
// the name as sent, the "plugin/skill" form read as "plugin:skill", and a
// bare name minus a ".md" suffix. A miss is a refusal of the mode, not a
// lookup failure: the error says the skill is not in the allowed set.
func ResolveSkillPinned(name string, allowed map[string]string) (SkillResolution, error) {
	keys := []string{name}
	if plugin, skill, namespaced := splitSkillName(name); namespaced {
		keys = append(keys, plugin+":"+skill)
	} else if bare := strings.TrimSuffix(name, ".md"); bare != name {
		keys = append(keys, bare)
	}
	for _, key := range keys {
		if path, ok := allowed[key]; ok && path != "" {
			return SkillResolution{
				CanonicalName: key,
				Path:          path,
				Source:        SkillSourceFilesystem,
			}, nil
		}
	}
	return SkillResolution{}, fmt.Errorf("skill: %q is not in this run's allowed skills", name)
}

// ResolveSkill turns a user-supplied skill identifier into a concrete path,
// preferring filesystem-installed skills over bundled ones.
func ResolveSkill(name, workDir string) (SkillResolution, error) {
	plugin, skill, namespaced := splitSkillName(name)

	roots := skillLookupRoots(workDir)

	if namespaced {
		for _, root := range roots {
			candidates := []string{
				filepath.Join(root, plugin, "skills", skill, "SKILL.md"),
				filepath.Join(root, plugin, "skills", skill+".md"),
			}
			for _, p := range candidates {
				if info, err := os.Stat(p); err == nil && !info.IsDir() {
					return SkillResolution{
						CanonicalName: plugin + ":" + skill,
						Path:          p,
						Source:        SkillSourceFilesystem,
					}, nil
				}
			}
		}
		if bp, found := lookupBundledNamespaced(plugin, skill); found {
			return SkillResolution{
				CanonicalName: plugin + ":" + skill,
				Path:          bp,
				Source:        SkillSourceBundled,
			}, nil
		}
		return SkillResolution{}, fmt.Errorf("skill: %q not found in any search path", plugin+":"+skill)
	}

	// Flat (bare) name. Try legacy lookups first, then plugin-scoped walks.
	bare := strings.TrimSuffix(name, ".md")
	for _, root := range roots {
		candidates := []string{
			filepath.Join(root, bare+".md"),
			filepath.Join(root, bare, "SKILL.md"),
			filepath.Join(root, bare),
			filepath.Join(root, name),
		}
		for _, p := range candidates {
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return SkillResolution{
					CanonicalName: bare,
					Path:          p,
					Source:        SkillSourceFilesystem,
				}, nil
			}
		}
	}

	// Walk plugin namespaces under each root.
	type match struct {
		plugin string
		path   string
	}
	var matches []match
	for _, root := range roots {
		plugins, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, p := range plugins {
			if !p.IsDir() {
				continue
			}
			candidate := filepath.Join(root, p.Name(), "skills", bare, "SKILL.md")
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				matches = append(matches, match{plugin: p.Name(), path: candidate})
			}
		}
		if len(matches) > 0 {
			break // first root with matches wins
		}
	}
	if len(matches) == 1 {
		return SkillResolution{
			CanonicalName: matches[0].plugin + ":" + bare,
			Path:          matches[0].path,
			Source:        SkillSourceFilesystem,
		}, nil
	}
	if len(matches) > 1 {
		names := make([]string, 0, len(matches))
		for _, m := range matches {
			names = append(names, m.plugin+":"+bare)
		}
		sort.Strings(names)
		return SkillResolution{}, fmt.Errorf("skill: %q is ambiguous; matches: %s", bare, strings.Join(names, ", "))
	}

	// Bundled fallback for bare names.
	if path, canonical, ambiguous, err := lookupBundledBare(bare); err != nil {
		return SkillResolution{}, err
	} else if len(ambiguous) > 1 {
		sort.Strings(ambiguous)
		return SkillResolution{}, fmt.Errorf("skill: %q is ambiguous in bundled skills; matches: %s", bare, strings.Join(ambiguous, ", "))
	} else if path != "" {
		return SkillResolution{
			CanonicalName: canonical,
			Path:          path,
			Source:        SkillSourceBundled,
		}, nil
	}

	return SkillResolution{}, fmt.Errorf("skill: %q not found in any search path", name)
}

// splitSkillName parses "plugin:skill" or "plugin/skill" into its parts.
func splitSkillName(name string) (plugin, skill string, namespaced bool) {
	if idx := strings.Index(name, ":"); idx > 0 && idx < len(name)-1 {
		return name[:idx], name[idx+1:], true
	}
	// Tolerate plugin/skill form (no leading slash, no .md).
	if idx := strings.Index(name, "/"); idx > 0 && idx < len(name)-1 && !strings.HasSuffix(name, ".md") && !strings.Contains(name[:idx], ".") {
		return name[:idx], name[idx+1:], true
	}
	return "", name, false
}

// parseSkill extracts the YAML frontmatter (if present) and returns the body.
// If the file's first line, past a leading UTF-8 byte order mark, is not a
// delimiter line — "---" then optional spaces, tabs or a carriage return —
// the entire content is treated as the body and the returned frontmatter is
// the zero value. The mark and the trailing blanks are the file's encoding
// and an editor's leftovers, not its text: read as text, a SKILL.md saved
// with either loses its `disable-model-invocation:` guard and hands its
// header to the model as prompt.
// A Markdown paragraph or list between horizontal rules remains body
// text. Malformed YAML and invalid invocation flags refuse the skill on
// every path, just like repeated header keys.
func parseSkill(content []byte) (SkillFrontmatter, string, bool, error) {
	text := string(content)
	unmarked := strings.TrimPrefix(text, "\ufeff")
	first, rest, found := strings.Cut(unmarked, "\n")
	if !found || strings.TrimRight(first, " \t\r") != "---" {
		return SkillFrontmatter{}, text, false, nil
	}

	// Find a "\n---" sequence where the closing marker is followed by
	// optional blanks then end-of-line or end-of-file — a "---" on its own
	// line, not "---foo" or "----".
	endIdx, after := findClosingDelimiter(rest)
	if endIdx < 0 {
		return SkillFrontmatter{}, text, false, nil
	}

	yamlBlock := rest[:endIdx]
	body := rest[after:]
	body = strings.TrimPrefix(body, "\n")

	front, ok, err := decodeSkillHeader([]byte(yamlBlock))
	if err != nil {
		return SkillFrontmatter{}, "", false, err
	}
	if !ok {
		return SkillFrontmatter{}, text, false, nil
	}
	return front, body, true, nil
}

// decodeSkillHeader reads one YAML document. Never fall back to a legacy
// skill on malformed input: that would drop the invocation guard and put
// the header in the prompt. Keep the error independent of the YAML values
// since it also reaches the caller and the installer warning.
func decodeSkillHeader(block []byte) (SkillFrontmatter, bool, error) {
	var front SkillFrontmatter
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(block))
	if err := dec.Decode(&doc); err == io.EOF {
		return front, true, nil // blank or comment-only
	} else if err != nil {
		return front, false, errors.New("SKILL.md header: invalid YAML")
	}
	if err := dec.Decode(new(yaml.Node)); err != io.EOF {
		return front, false, errors.New("SKILL.md header: invalid YAML, expected one document")
	}
	root := doc.Content[0]
	if err := validateSkillTags(root); err != nil {
		return front, false, err
	}
	if root.Kind != yaml.MappingNode {
		return front, root.Decode(&front) == nil, nil
	}
	if err := prepareSkillHeader(root, map[*yaml.Node]bool{}); err != nil {
		return front, false, err
	}
	// A mismatched optional field such as argument-hint: [issue-number]
	// produces a partial decode. Keep the other fields, including the
	// independently validated invocation guard.
	var mismatch *yaml.TypeError
	if err := root.Decode(&front); err != nil && !errors.As(err, &mismatch) {
		return SkillFrontmatter{}, false, errors.New("SKILL.md header: invalid YAML mapping")
	}
	return front, true, nil
}

// yaml.v3 checks explicit scalar tags only when decoding their values.
// Check them before treating a paragraph as Markdown or splitting a tool
// scalar into strings. Walk the syntax tree once, without following aliases.
func validateSkillTags(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode && n.Style&yaml.TaggedStyle != 0 {
		var value any
		if err := n.Decode(&value); err != nil {
			return fmt.Errorf("SKILL.md header: invalid YAML tag at line %d", n.Line)
		}
	}
	for _, child := range n.Content {
		if err := validateSkillTags(child); err != nil {
			return err
		}
	}
	return nil
}

// prepareSkillHeader checks keys and invocation flags and normalizes
// allowed-tools before decoding. Keys compare by their decoded name: a scalar's
// text, an alias's target text (`*k:` repeats the key `k` anchors). The
// mappings a merge key (`<<`) brings in are checked too, each on its own:
// a repeated key in one of them makes yaml.v3 drop that whole merge, which
// would drop a `disable-model-invocation: true` it carries. A key of the
// mapping and the same key brought in by a merge is not a repetition: the
// mapping's own key wins, YAML's merge rule. seen marks the mappings
// already checked, so an anchor merged many times is walked once.
func prepareSkillHeader(mapping *yaml.Node, seen map[*yaml.Node]bool) error {
	if seen[mapping] {
		return nil
	}
	seen[mapping] = true
	lines := map[string]int{}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key, value := mapping.Content[i], mapping.Content[i+1]
		var name string
		if err := key.Decode(&name); err != nil {
			return fmt.Errorf("SKILL.md header: invalid YAML key at line %d", key.Line)
		}
		if line, repeated := lines[name]; repeated {
			return fmt.Errorf("SKILL.md header: line %d: key %q already defined at line %d", key.Line, name, line)
		}
		lines[name] = key.Line
		// yaml.v3 checks raw (kind, value) pairs before decoding any
		// field. Reusing an anchor name for two different keys can
		// otherwise discard the whole mapping, including the guard.
		if key.Kind == yaml.AliasNode || key.Value != name {
			mapping.Content[i] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name, Line: key.Line, Column: key.Column}
		}
		switch {
		case isSkillMergeKey(key):
			for _, source := range skillMergeSources(value) {
				if err := prepareSkillHeader(source, seen); err != nil {
					return err
				}
			}
		case name == "disable-model-invocation":
			var flag bool
			if value.ShortTag() != "!!bool" || value.Decode(&flag) != nil {
				return fmt.Errorf("SKILL.md header: line %d: disable-model-invocation must be a YAML boolean", key.Line)
			}
		case name == "allowed-tools":
			mapping.Content[i+1] = skillToolListNode(value)
		}
	}
	return nil
}

// isSkillMergeKey reports whether key is a YAML merge key — the test
// yaml.v3 applies (decode.go isMerge): a `<<` scalar, untagged or tagged
// `!!merge`. A quoted `"<<"` is a plain key.
func isSkillMergeKey(key *yaml.Node) bool {
	return key.Kind == yaml.ScalarNode && key.Value == "<<" &&
		(key.Tag == "" || key.Tag == "!" || key.ShortTag() == "!!merge")
}

// skillMergeSources returns the mappings a merge key's value brings in: a
// mapping, an alias of one, or a list of those. Any other shape brings in
// none here; yaml.v3 refuses it on decode.
func skillMergeSources(value *yaml.Node) []*yaml.Node {
	var out []*yaml.Node
	add := func(n *yaml.Node) {
		if n.Kind == yaml.AliasNode && n.Alias != nil {
			n = n.Alias
		}
		if n.Kind == yaml.MappingNode {
			out = append(out, n)
		}
	}
	if value.Kind == yaml.SequenceNode {
		for _, n := range value.Content {
			add(n)
		}
		return out
	}
	add(value)
	return out
}

// skillToolListNode returns an `allowed-tools` value as the list it names.
// A scalar, an alias of one included, becomes one sequence entry per tool
// (strutil.SplitToolEntries). A list, a null and any other shape are returned as
// they are.
func skillToolListNode(value *yaml.Node) *yaml.Node {
	scalar := value
	if scalar.Kind == yaml.AliasNode && scalar.Alias != nil {
		scalar = scalar.Alias
	}
	if scalar.Kind != yaml.ScalarNode || scalar.ShortTag() == "!!null" {
		return value
	}
	list := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Line: scalar.Line, Column: scalar.Column}
	for _, entry := range strutil.SplitToolEntries(scalar.Value) {
		list.Content = append(list.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: entry})
	}
	return list
}

// findClosingDelimiter scans rest for the next "---" line, which may end
// in spaces, tabs or a carriage return. Returns the index where the YAML
// block ends (exclusive) and the index where the body begins, past the
// line's "\n". Returns -1, -1 if no such line exists.
func findClosingDelimiter(rest string) (yamlEnd, bodyStart int) {
	for i := 0; i+4 <= len(rest); {
		idx := strings.Index(rest[i:], "\n---")
		if idx < 0 {
			return -1, -1
		}
		absolute := i + idx
		tail := absolute + 4 // past "\n---"
		line, next, found := strings.Cut(rest[tail:], "\n")
		if strings.TrimRight(line, " \t\r") == "" {
			if !found {
				return absolute, len(rest)
			}
			return absolute, len(rest) - len(next)
		}
		i = tail
	}
	return -1, -1
}

// deriveLegacyDescription mimics the pre-frontmatter behavior: take the first
// non-empty line, stripped of leading '#'.
func deriveLegacyDescription(body, fallback string) string {
	if lines := strings.SplitN(body, "\n", 2); len(lines) > 0 {
		firstLine := strings.TrimSpace(lines[0])
		firstLine = strings.TrimLeft(firstLine, "#")
		firstLine = strings.TrimSpace(firstLine)
		if firstLine != "" {
			return firstLine
		}
	}
	return fallback
}

// readSkillContent reads from the embedded FS for embed:// URIs and from disk
// otherwise.
func readSkillContent(path string) ([]byte, error) {
	if strings.HasPrefix(path, embedScheme) {
		return fs.ReadFile(bundledSkillsFS, strings.TrimPrefix(path, embedScheme))
	}
	return os.ReadFile(path)
}

// SkillLookupRoots is the exported version of skillLookupRoots, used by the
// runtime package to enumerate skill sources for `/skills list`.
func SkillLookupRoots(workDir string) []string {
	return skillLookupRoots(workDir)
}

// skillLookupRoots returns directories to search for skills, in priority order.
func skillLookupRoots(workDir string) []string {
	var roots []string

	// Project-local skill directories (walk up from workDir).
	dir := workDir
	for {
		roots = append(roots,
			filepath.Join(dir, ".skills"),
			filepath.Join(dir, ".claude", "skills"),
			filepath.Join(dir, ".agents", "skills"),
			filepath.Join(dir, ".claw", "skills"),
		)
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	if configHome := os.Getenv("CLAW_CONFIG_HOME"); configHome != "" {
		roots = append(roots,
			filepath.Join(configHome, "skills"),
			filepath.Join(configHome, "commands"),
		)
	}
	if codexHome := os.Getenv("CODEX_HOME"); codexHome != "" {
		roots = append(roots,
			filepath.Join(codexHome, "skills"),
			filepath.Join(codexHome, "commands"),
		)
	}

	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots,
			filepath.Join(home, ".claude", "skills"),
			filepath.Join(home, ".claude", "skills", "omc-learned"),
			filepath.Join(home, ".claw", "skills"),
		)
		if claudeConfigDir := os.Getenv("CLAUDE_CONFIG_DIR"); claudeConfigDir != "" {
			roots = append(roots,
				filepath.Join(claudeConfigDir, "skills"),
				filepath.Join(claudeConfigDir, "commands"),
			)
		}
	}

	return roots
}

// ResolveSkillFrontmatter is a convenience used by callers (e.g. the
// conversation loop) that want to inspect a skill's metadata without
// executing it — e.g. to set the active skill's allowed-tools.
func ResolveSkillFrontmatter(name, workDir string) (SkillFrontmatter, SkillResolution, error) {
	res, err := ResolveSkill(name, workDir)
	if err != nil {
		return SkillFrontmatter{}, res, err
	}
	content, err := readSkillContent(res.Path)
	if err != nil {
		return SkillFrontmatter{}, res, err
	}
	front, _, _, err := parseSkill(content)
	if err != nil {
		return SkillFrontmatter{}, res, fmt.Errorf("skill %q: %s: %w", res.CanonicalName, res.Path, err)
	}
	return front, res, nil
}
