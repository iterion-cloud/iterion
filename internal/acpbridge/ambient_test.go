package acpbridge

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// launchDirs lays out a launch the way the guest does, under a scratch root:
// an empty cwd, an empty /etc and HOME, which for Codex holds CODEX_HOME
// with only config.toml inside, and for Claude nothing.
type launchDirs struct {
	env                              []string
	root, home, codexHome, work, etc string
}

func newLaunchDirs(t *testing.T, cli string) launchDirs {
	t.Helper()
	root := t.TempDir()
	d := launchDirs{root: root, home: filepath.Join(root, "home"), work: filepath.Join(root, "work"), etc: filepath.Join(root, "etc")}
	d.codexHome = filepath.Join(d.home, ".codex")
	for _, dir := range []string{d.home, d.work, d.etc} {
		mkdir(t, dir)
	}
	d.env = []string{"PATH=/usr/bin:/bin", "HOME=" + d.home}
	if cli == "codex" {
		file(t, d.codexHome, "config.toml")
		d.env = append(d.env, "CODEX_HOME="+d.codexHome)
	}
	return d
}

// check walks up to the scratch root: the host's own directories above it
// are outside the test.
func (d launchDirs) check(cli string) error { return checkLaunch(cli, d.env, d.work, d.etc, d.root) }

func TestCheckLaunchAdmitsTheGuestState(t *testing.T) {
	for _, cli := range []string{"claude", "codex"} {
		d := newLaunchDirs(t, cli)
		if err := d.check(cli); err != nil {
			t.Fatalf("%s: the guest state refused: %v", cli, err)
		}
		// Empty managed directories, and the other CLI's managed entries.
		other := map[string]string{"claude": "codex", "codex": "claude-code"}[cli]
		mkdir(t, filepath.Join(d.etc, managedDirs[cli]))
		file(t, filepath.Join(d.etc, other), "config")
		if err := d.check(cli); err != nil {
			t.Fatalf("%s: an empty managed directory or the other CLI's refused: %v", cli, err)
		}
	}
}

// A file the guest does not create, wherever Codex would read it, refuses
// the launch and names the entry.
func TestCheckLaunchRefusesEachSource(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cli   string
		plant func(t *testing.T, d launchDirs) string
	}{
		{"claude_managed_settings", "claude", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.etc, "claude-code"), "managed-settings.json")
			return filepath.Join(d.etc, "claude-code")
		}},
		{"claude_managed_is_a_link", "claude", func(t *testing.T, d launchDirs) string {
			return link(t, d.root, filepath.Join(d.etc, "claude-code"))
		}},
		{"claude_managed_link_to_empty", "claude", func(t *testing.T, d launchDirs) string {
			return link(t, mkdir(t, filepath.Join(d.root, "empty")), filepath.Join(d.etc, "claude-code"))
		}},
		{"codex_managed_link_to_empty", "codex", func(t *testing.T, d launchDirs) string {
			return link(t, mkdir(t, filepath.Join(d.root, "empty")), filepath.Join(d.etc, "codex"))
		}},
		{"claude_home_memory", "claude", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.home, ".claude", "projects", "p", "memory"), "MEMORY.md")
			return filepath.Join(d.home, ".claude")
		}},
		{"claude_home_unexpected_file", "claude", func(t *testing.T, d launchDirs) string { return file(t, d.home, ".claude.json") }},
		{"claude_home_is_a_link", "claude", func(t *testing.T, d launchDirs) string {
			moved := filepath.Join(d.root, "elsewhere")
			if err := os.Rename(d.home, moved); err != nil {
				t.Fatal(err)
			}
			return link(t, moved, d.home)
		}},
		{"claude_cwd_project_file", "claude", func(t *testing.T, d launchDirs) string { return file(t, d.work, "CLAUDE.md") }},
		{"claude_cwd_dot_claude", "claude", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.work, ".claude"), "settings.json")
			return filepath.Join(d.work, ".claude")
		}},
		{"codex_managed_config", "codex", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.etc, "codex"), "requirements.toml")
			return filepath.Join(d.etc, "codex")
		}},
		{"codex_managed_is_a_file", "codex", func(t *testing.T, d launchDirs) string { return file(t, d.etc, "codex") }},
		{"codex_home_agents", "codex", func(t *testing.T, d launchDirs) string { return file(t, d.codexHome, "AGENTS.md") }},
		{"codex_home_override", "codex", func(t *testing.T, d launchDirs) string { return file(t, d.codexHome, "AGENTS.override.md") }},
		{"codex_home_unexpected_file", "codex", func(t *testing.T, d launchDirs) string { return file(t, d.codexHome, "instructions.md") }},
		{"codex_home_skills", "codex", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.codexHome, "skills", "p"), "SKILL.md")
			return filepath.Join(d.codexHome, "skills")
		}},
		{"codex_home_empty_skills", "codex", func(t *testing.T, d launchDirs) string {
			return mkdir(t, filepath.Join(d.codexHome, "skills"))
		}},
		{"codex_home_config_is_a_link", "codex", func(t *testing.T, d launchDirs) string {
			config := filepath.Join(d.codexHome, "config.toml")
			if err := os.Remove(config); err != nil {
				t.Fatal(err)
			}
			return link(t, file(t, d.root, "config.toml"), config)
		}},
		{"codex_home_config_missing", "codex", func(t *testing.T, d launchDirs) string {
			config := filepath.Join(d.codexHome, "config.toml")
			if err := os.Remove(config); err != nil {
				t.Fatal(err)
			}
			return config
		}},
		{"codex_home_beside_home", "codex", func(t *testing.T, d launchDirs) string {
			// CODEX_HOME elsewhere, named like the HOME entry Codex reads
			// skills from: HOME then holds exactly one entry of that name.
			codexHome := filepath.Join(d.root, "x", ".agents")
			file(t, codexHome, "config.toml")
			if err := os.RemoveAll(d.codexHome); err != nil {
				t.Fatal(err)
			}
			file(t, filepath.Join(d.home, ".agents", "skills", "p"), "SKILL.md")
			d.env[len(d.env)-1] = "CODEX_HOME=" + codexHome
			return codexHome
		}},
		{"home_agents_skills", "codex", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.home, ".agents", "skills", "p"), "SKILL.md")
			return filepath.Join(d.home, ".agents")
		}},
		{"home_unexpected_file", "codex", func(t *testing.T, d launchDirs) string { return file(t, d.home, "AGENTS.md") }},
		{"home_codex_is_a_link", "codex", func(t *testing.T, d launchDirs) string {
			moved := filepath.Join(d.root, "elsewhere")
			if err := os.Rename(d.codexHome, moved); err != nil {
				t.Fatal(err)
			}
			return link(t, moved, d.codexHome)
		}},
		{"cwd_dot_codex_config", "codex", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.work, ".codex"), "config.toml")
			return filepath.Join(d.work, ".codex")
		}},
		{"cwd_dot_codex_skills", "codex", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.work, ".codex", "skills", "p"), "SKILL.md")
			return filepath.Join(d.work, ".codex")
		}},
		{"cwd_agents_skills", "codex", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.work, ".agents", "skills", "p"), "SKILL.md")
			return filepath.Join(d.work, ".agents")
		}},
		{"cwd_unexpected_file", "codex", func(t *testing.T, d launchDirs) string { return file(t, d.work, "README.md") }},
		{"cwd_dangling_link", "codex", func(t *testing.T, d launchDirs) string {
			return link(t, filepath.Join(d.root, "missing"), filepath.Join(d.work, "AGENTS.md"))
		}},
		{"cwd_is_a_link", "codex", func(t *testing.T, d launchDirs) string {
			moved := filepath.Join(d.root, "real-work")
			if err := os.Rename(d.work, moved); err != nil {
				t.Fatal(err)
			}
			return link(t, moved, d.work)
		}},
		{"ancestor_dot_codex", "codex", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.root, ".codex"), "config.toml")
			return filepath.Join(d.root, ".codex")
		}},
		{"ancestor_agents_skills", "codex", func(t *testing.T, d launchDirs) string {
			file(t, filepath.Join(d.root, ".agents", "skills", "p"), "SKILL.md")
			return filepath.Join(d.root, ".agents")
		}},
		{"ancestor_agents_md", "codex", func(t *testing.T, d launchDirs) string { return file(t, d.root, "AGENTS.md") }},
		{"ancestor_agents_prefix", "codex", func(t *testing.T, d launchDirs) string { return file(t, d.root, "AGENTS.local.txt") }},
		{"ancestor_unlistable", "codex", func(t *testing.T, d launchDirs) string {
			// Traversable, not listable: Codex still reaches .agents/skills
			// by name.
			if os.Geteuid() == 0 {
				t.Skip("root lists any directory")
			}
			file(t, filepath.Join(d.root, ".agents", "skills", "p"), "SKILL.md")
			if err := os.Chmod(d.root, 0o311); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(d.root, 0o700) })
			return d.root
		}},
		{"ancestor_dangling_link", "codex", func(t *testing.T, d launchDirs) string {
			return link(t, filepath.Join(d.root, "missing"), filepath.Join(d.root, ".codex"))
		}},
		{"resolved_ancestor_dot_codex", "codex", func(t *testing.T, d launchDirs) string {
			// The cwd's parent is a link to a directory beside a .codex:
			// lexically clean, the resolved ancestors are not.
			repo := filepath.Join(d.root, "repo")
			file(t, filepath.Join(repo, ".codex"), "config.toml")
			moved := filepath.Join(repo, "sub", "work")
			if err := os.MkdirAll(filepath.Dir(moved), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(d.work, moved); err != nil {
				t.Fatal(err)
			}
			link(t, filepath.Join(repo, "sub"), filepath.Join(d.root, "via"))
			return filepath.Join(repo, ".codex")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newLaunchDirs(t, tc.cli)
			want := tc.plant(t, d)
			if tc.name == "resolved_ancestor_dot_codex" {
				d.work = filepath.Join(d.root, "via", "work")
			}
			var refusal *AmbientSourceError
			if err := d.check(tc.cli); !errors.As(err, &refusal) || refusal.Path != want {
				t.Fatalf("expected a refusal naming %s, got %v", want, err)
			}
		})
	}
}

func TestCheckLaunchRefusesUnclearPaths(t *testing.T) {
	d := newLaunchDirs(t, "codex")
	for name, tc := range map[string]struct {
		cli string
		env []string
		cwd string
	}{
		"unknown_cli":           {"other", d.env, d.work},
		"no_home":               {"codex", d.env[:1], d.work},
		"relative_codex":        {"codex", append(d.env, "CODEX_HOME=.codex"), d.work},
		"unclean_home":          {"codex", append(d.env, "HOME="+d.home+"/../home"), d.work},
		"codex_home_elsewhere":  {"codex", append(d.env, "CODEX_HOME="+filepath.Join(d.root, ".codex")), d.work},
		"relative_cwd":          {"codex", d.env, "work"},
		"root_cwd":              {"codex", d.env, "/"},
		"last_value_counts":     {"codex", append(d.env, "CODEX_HOME="), d.work},
		"cwd_is_codex_home":     {"codex", d.env, d.codexHome},
		"cwd_missing":           {"codex", d.env, filepath.Join(d.root, "missing")},
		"home_is_cwd":           {"codex", append(d.env, "HOME="+d.root, "CODEX_HOME="+filepath.Join(d.root, "work")), d.work},
		"codex_home_is_a_file":  {"codex", append(d.env, "CODEX_HOME="+filepath.Join(d.codexHome, "config.toml"), "HOME="+d.codexHome), d.work},
		"cwd_inside_codex_home": {"codex", d.env, filepath.Join(d.codexHome, "config.toml")},
	} {
		t.Run(name, func(t *testing.T) {
			var refusal *AmbientSourceError
			if err := checkLaunch(tc.cli, tc.env, tc.cwd, d.etc, d.root); !errors.As(err, &refusal) {
				t.Fatalf("expected a refusal, got %v", err)
			}
		})
	}
}

// Claude's HOME and session cwd must be clean absolute paths: each unclear
// one, on an otherwise admitted Claude layout, is refused for its shape and
// named.
func TestCheckLaunchRefusesUnclearClaudePaths(t *testing.T) {
	d := newLaunchDirs(t, "claude")
	for name, tc := range map[string]struct {
		home, cwd, refused string
	}{
		"no_home":       {"", d.work, ""},
		"relative_home": {"home", d.work, "home"},
		"unclean_home":  {d.home + "/", d.work, d.home + "/"},
		"dotted_home":   {d.work + "/../home", d.work, d.work + "/../home"},
		"relative_cwd":  {d.home, "work", "work"},
		"unclean_cwd":   {d.home, d.work + "/", d.work + "/"},
		"dotted_cwd":    {d.home, d.home + "/../work", d.home + "/../work"},
		"root_cwd":      {d.home, "/", "/"},
	} {
		t.Run(name, func(t *testing.T) {
			env := []string{"PATH=/usr/bin:/bin", "HOME=" + tc.home}
			var refusal *AmbientSourceError
			err := checkLaunch("claude", env, tc.cwd, d.etc, d.root)
			if !errors.As(err, &refusal) || refusal.Path != tc.refused || !strings.Contains(refusal.Reason, "clean absolute paths") {
				t.Fatalf("expected a refusal for the shape of %q, got %v", tc.refused, err)
			}
		})
	}
	if err := checkLaunch("claude", d.env, d.work, d.etc, d.root); err != nil {
		t.Fatalf("the Claude layout itself refused: %v", err)
	}
}

// The guest's paths are the image contract: the exported check reads the
// managed directories under /etc and walks up to the filesystem root.
func TestLayoutIsTheImageContract(t *testing.T) {
	want := layout
	want.node, want.work, want.home, want.temp, want.address = Node, Work, Home, Temp, Address
	want.opt, want.etc, want.root = "/opt/iterion", "/etc", "/"
	if layout != want || managedDirs["claude"] != "claude-code" || managedDirs["codex"] != "codex" || len(managedDirs) != 2 {
		t.Fatalf("layout %+v and managed directories %v, want %+v with /etc/claude-code and /etc/codex", layout, managedDirs, want)
	}
}

func file(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("planted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mkdir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func link(t *testing.T, target, path string) string {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	return path
}
