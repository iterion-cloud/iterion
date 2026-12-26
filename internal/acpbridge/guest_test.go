package acpbridge

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// relocate points the guest's fixed paths into a scratch root whose /opt
// holds stand-in programs: each CLI answers --version and the node records
// its start. Every program invocation appends a line to the returned log.
func relocate(t *testing.T) (root, calls string) {
	t.Helper()
	root = t.TempDir()
	calls = filepath.Join(root, "calls")
	for _, cli := range []struct{ name, version string }{{"codex", "codex-cli 1"}, {"claude", "1 (Claude Code)"}} {
		dir := filepath.Join(root, "opt", cli.name)
		if err := os.WriteFile(filepath.Join(mkdir(t, dir), "package.json"), []byte(`{"name":"adapter","version":"2"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		script(t, filepath.Join(dir, "bin", cli.name), "echo "+cli.name+" >> '"+calls+"'\necho '"+cli.version+"'\n")
	}
	script(t, filepath.Join(root, "bin", "node"), "echo node >> '"+calls+"'\n")
	mkdir(t, filepath.Join(root, "tmp"))
	mkdir(t, filepath.Join(root, "etc"))
	saved := layout
	t.Cleanup(func() { layout = saved })
	layout.node, layout.address = filepath.Join(root, "bin", "node"), "127.0.0.1:0"
	layout.work, layout.home, layout.temp = filepath.Join(root, "tmp", "work"), filepath.Join(root, "tmp", "home"), filepath.Join(root, "tmp", "scratch")
	layout.opt, layout.etc, layout.root = filepath.Join(root, "opt"), filepath.Join(root, "etc"), root
	return root, calls
}

func script(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
}

// runGuest feeds Run one setup frame and keeps its input open until Run
// returns, as the launcher does.
func runGuest(t *testing.T, launch Launch) error {
	t.Helper()
	raw, err := json.Marshal(launch)
	if err != nil {
		t.Fatal(err)
	}
	in, w := io.Pipe()
	go func() {
		var header [9]byte
		header[0] = setup
		binary.BigEndian.PutUint64(header[1:], uint64(len(raw)))
		_, _ = w.Write(append(header[:], raw...))
	}()
	defer w.Close()
	return Run(t.Context(), in, io.Discard)
}

// Run checks the launch state after creating it and before starting either
// program: a clean state runs the CLI's version check and the adapter once;
// a planted source refuses the launch, typed, with neither started.
func TestRunChecksTheLaunchBeforeTheCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest is a Linux program")
	}
	for _, tc := range []struct {
		name, cli string
		plant     func(root string) string
		// home, when set, is the HOME the launch environment names in
		// place of the directory Run creates.
		home string
	}{
		{"codex_clean", "codex", nil, ""},
		{"claude_clean", "claude", nil, ""},
		{"codex_ancestor_skills", "codex", func(root string) string {
			file(t, filepath.Join(root, "tmp", ".agents", "skills", "p"), "SKILL.md")
			return filepath.Join(root, "tmp", ".agents")
		}, ""},
		{"codex_managed", "codex", func(root string) string {
			file(t, filepath.Join(root, "etc", "codex"), "config.toml")
			return filepath.Join(root, "etc", "codex")
		}, ""},
		{"claude_managed", "claude", func(root string) string {
			file(t, filepath.Join(root, "etc", "claude-code"), "managed-settings.json")
			return filepath.Join(root, "etc", "claude-code")
		}, ""},
		{"claude_home_not_empty", "claude", func(root string) string {
			return file(t, filepath.Join(root, "tmp", "operator"), ".claude.json")
		}, "operator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, calls := relocate(t)
			home := layout.home
			if tc.home != "" {
				home = filepath.Join(root, "tmp", tc.home)
			}
			launch := Launch{CLI: tc.cli, CLIVersion: "1", Adapter: "adapter", AdapterVersion: "2", MaxRequestBytes: 16,
				Env: []string{"PATH=/usr/bin:/bin", "HOME=" + home}}
			if tc.cli == "codex" {
				launch.Env, launch.Config = append(launch.Env, "CODEX_HOME="+layout.home+"/.codex"), "model = \"m\"\n"
			}
			var want string
			if tc.plant != nil {
				want = tc.plant(root)
			}
			err := runGuest(t, launch)
			log, _ := os.ReadFile(calls)
			started := strings.Fields(string(log))
			if want == "" {
				if err != nil || strings.Join(started, " ") != tc.cli+" node" {
					t.Fatalf("clean launch: err=%v, programs started %v, want the CLI's version check then the adapter", err, started)
				}
				return
			}
			var refusal *AmbientSourceError
			if !errors.As(err, &refusal) || refusal.Path != want || len(started) != 0 {
				t.Fatalf("expected a refusal naming %s with no program started, got %v after %v", want, err, started)
			}
		})
	}
}
