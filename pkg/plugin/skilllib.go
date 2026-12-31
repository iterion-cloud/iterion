package plugin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/iterion-cloud/iterion/internal/yamlx"
)

// SynthesizeSkillsManifest builds a skills-only Manifest for a directory that
// ships bare Claude-style skills but no plugin.yaml — the common shape of a
// public skill library. It collects markdown skills under <dir>/skills/
// (recursively); if there is no skills/ directory it falls back to top-level
// *.md files. The returned manifest is disabled by default (an installed
// third-party skill pack should be opt-in). Returns an error when no skill
// files are found, so the caller can report that the repo is not installable.
func SynthesizeSkillsManifest(name, dir string) (*Manifest, error) {
	return synthesizeSkillsManifest(name, dirFS(dir), dir)
}

// synthesizeSkillsManifest is SynthesizeSkillsManifest over the plugin's read
// view; label names the source in errors.
func synthesizeSkillsManifest(name string, fsys fs.FS, label string) (*Manifest, error) {
	rels, err := collectSkillFiles(fsys, label)
	if err != nil {
		return nil, err
	}
	if len(rels) == 0 {
		return nil, fmt.Errorf("plugin: %q has no plugin.yaml and no skills/ or top-level *.md to install as a skill library", label)
	}
	return &Manifest{
		Name:          NormalizeName(name),
		Version:       "0.0.0+synthesized",
		Description:   fmt.Sprintf("Skill library (%d skill(s)) — synthesized on install", len(rels)),
		SchemaVersion: SchemaVersion,
		// Installed skill packs are opt-in: the operator enables them explicitly.
		DefaultEnabled: false,
		Contributes:    Contributes{Skills: rels},
	}, nil
}

// collectSkillFiles returns skill markdown paths relative to the plugin root
// (slash-form, sorted). Prefers skills/**.md; falls back to top-level *.md.
// Every read goes through fsys, so a skills/ that links out of the plugin is
// an error rather than a directory of the host.
func collectSkillFiles(fsys fs.FS, label string) ([]string, error) {
	var rels []string
	fi, err := fs.Stat(fsys, "skills")
	switch {
	case err == nil && fi.IsDir():
		walkErr := fs.WalkDir(fsys, "skills", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if isGitMetadata(d.Name()) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() || !strings.EqualFold(path.Ext(p), ".md") {
				return nil
			}
			rels = append(rels, p)
			return nil
		})
		if walkErr != nil {
			return nil, fmt.Errorf("plugin: scan skills in %q: %w", label, walkErr)
		}
		sort.Strings(rels)
		return rels, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("plugin: stat skills in %q: %w", label, err)
	}
	// Fallback: top-level *.md (e.g. a single SKILL.md at the repo root).
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("plugin: read %q: %w", label, err)
	}
	for _, e := range entries {
		if !e.IsDir() && strings.EqualFold(path.Ext(e.Name()), ".md") &&
			!strings.EqualFold(e.Name(), "README.md") {
			rels = append(rels, e.Name())
		}
	}
	sort.Strings(rels)
	return rels, nil
}

// NormalizeName derives a kebab-case plugin name from a directory path or git
// URL: it takes the last path segment, strips a trailing ".git", lowercases,
// and replaces any run of non-alphanumeric characters with a single dash.
func NormalizeName(src string) string {
	s := strings.TrimSpace(src)
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".git")
	if i := strings.LastIndexAny(s, "/:"); i >= 0 {
		s = s[i+1:]
	}
	s = strings.ToLower(s)
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "skill-library"
	}
	return out
}

// WriteManifest marshals m to <dir>/plugin.yaml. Used by the install path to
// persist a synthesized manifest into an installed skill library.
func WriteManifest(dir string, m *Manifest) error {
	data, err := yamlx.Marshal(m)
	if err != nil {
		return fmt.Errorf("plugin: marshal synthesized manifest: %w", err)
	}
	return os.WriteFile(filepath.Join(dir, ManifestFile), data, 0o644)
}

// LoadDir reads a plugin from an arbitrary directory — a tree fetched from a
// git remote rather than installed under the iterion home.
//
// It accepts both shapes an operator can host in a repository: a full
// plugin.yaml, or a bare skills/ library (no manifest), for which it
// synthesizes a skills-only manifest exactly like `iterion plugin install`
// does. name seeds the synthesized manifest and is ignored when the directory
// carries its own manifest.
//
// Enabled is left to the caller: a PluginSource carries its own enable state,
// which is the authority for a git-hosted plugin (default_enabled belongs to
// the artifact, not to the operator's binding).
func LoadDir(name, dir string) (*Plugin, error) {
	fsys := dirFS(dir)
	var m *Manifest
	data, err := fs.ReadFile(fsys, ManifestFile)
	switch {
	case err == nil:
		if m, err = ParseManifest(data); err != nil {
			return nil, fmt.Errorf("plugin: parse %s in %s: %w", ManifestFile, dir, err)
		}
	case errors.Is(err, fs.ErrNotExist):
		if m, err = synthesizeSkillsManifest(name, fsys, dir); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("plugin: read %s in %s: %w", ManifestFile, dir, err)
	}
	return &Plugin{Manifest: *m, Dir: dir, fsys: fsys}, nil
}
