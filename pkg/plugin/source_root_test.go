package plugin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// hostFile writes a file OUTSIDE any plugin directory, holding a value no
// plugin carries, and returns its path and that value. A read that follows a
// link out of the plugin surfaces the value; a contained one never does.
func hostFile(t *testing.T, name, body string) (path, canary string) {
	t.Helper()
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	canary = "host-" + hex.EncodeToString(b[:])
	path = filepath.Join(t.TempDir(), name)
	writeFileT(t, path, strings.ReplaceAll(body, "CANARY", canary))
	return path, canary
}

// validManifest is a manifest that loads: a read that follows a link to it
// succeeds, so the refusal is the only way the tests below pass.
const validManifest = "name: CANARY\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/x.md\n"

func symlinkT(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs a privilege the Windows lane does not hold")
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func assertNoCanary(t *testing.T, canary string, got ...string) {
	t.Helper()
	for _, s := range got {
		if strings.Contains(s, canary) {
			t.Fatalf("a file outside the plugin was read: %q", s)
		}
	}
}

func mirrorAll(t *testing.T, p *Plugin) (string, error) {
	t.Helper()
	var all strings.Builder
	for _, kind := range MirrorKinds {
		files, err := p.MirrorFiles(kind)
		if err != nil {
			return all.String(), err
		}
		for _, f := range files {
			all.Write(f.Content)
		}
	}
	return all.String(), nil
}

// A contributed file that links out of the plugin — absolute, or relative
// and climbing past the root — is refused at the read, whether the plugin
// declares it in plugin.yaml or the library form lists it.
func TestLoadDir_AContributedFileLinkingOutOfThePluginIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest bool
		relative bool
	}{
		{"declared, absolute link", true, false},
		{"declared, relative link", true, true},
		{"library form, absolute link", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outside, canary := hostFile(t, "environ", "SECRET=CANARY\n")
			dir := t.TempDir()
			if tc.manifest {
				writeFileT(t, filepath.Join(dir, ManifestFile),
					"name: demo\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/ok.md\n    - skills/leak.md\n")
			}
			writeFileT(t, filepath.Join(dir, "skills", "ok.md"), "# ok\n")
			target := outside
			if tc.relative {
				rel, err := filepath.Rel(filepath.Join(dir, "skills"), outside)
				if err != nil {
					t.Fatal(err)
				}
				target = rel
			}
			symlinkT(t, target, filepath.Join(dir, "skills", "leak.md"))

			p, err := LoadDir("demo", dir)
			if err != nil {
				t.Fatalf("LoadDir: %v", err)
			}
			got, err := mirrorAll(t, p)
			if err == nil {
				t.Fatalf("a link out of the plugin was read: %q", got)
			}
			assertNoCanary(t, canary, got, err.Error())
			if !strings.Contains(err.Error(), "escapes") {
				t.Fatalf("error = %v, want the read refused as escaping the plugin", err)
			}
		})
	}
}

// The manifest itself is read inside the plugin: a plugin.yaml that links to
// a host file holding a valid manifest is refused, not loaded.
func TestLoadDir_AManifestLinkingOutOfThePluginIsRefused(t *testing.T) {
	outside, canary := hostFile(t, "plugin.yaml", validManifest)
	dir := t.TempDir()
	symlinkT(t, outside, filepath.Join(dir, ManifestFile))

	p, err := LoadDir("demo", dir)
	if err == nil {
		t.Fatalf("a manifest outside the plugin was loaded: %q", p.Name())
	}
	assertNoCanary(t, canary, err.Error())
}

// A link that stays inside the plugin still reads: the boundary is the
// plugin root, not "no links at all".
func TestLoadDir_ALinkInsideThePluginReads(t *testing.T) {
	dir := t.TempDir()
	writeFileT(t, filepath.Join(dir, ManifestFile),
		"name: demo\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/alias.md\n")
	writeFileT(t, filepath.Join(dir, "shared", "real.md"), "# real body\n")
	symlinkT(t, filepath.Join("..", "shared", "real.md"), filepath.Join(dir, "skills", "alias.md"))

	p, err := LoadDir("demo", dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	got, err := mirrorAll(t, p)
	if err != nil || got != "# real body\n" {
		t.Fatalf("in-plugin link = %q, %v; want the linked file's body", got, err)
	}
}

// An installed plugin under the iterion home is read the same way.
func TestRegistry_AnInstalledPluginLinkingOutIsRefused(t *testing.T) {
	outside, canary := hostFile(t, "token", "CANARY\n")
	home := t.TempDir()
	dir := filepath.Join(home, pluginsSubdir, "demo")
	writeFileT(t, filepath.Join(dir, ManifestFile),
		"name: demo\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/leak.md\n")
	symlinkT(t, outside, filepath.Join(dir, "skills", "leak.md"))

	reg, err := LoadFromForTest(home, home)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := reg.Get("demo")
	if !ok {
		t.Fatalf("installed plugin not loaded; skips: %v", reg.LoadSkips())
	}
	got, err := mirrorAll(t, p)
	if err == nil {
		t.Fatalf("a link out of an installed plugin was read: %q", got)
	}
	assertNoCanary(t, canary, got, err.Error())
}

// An installed plugin's manifest linking out is a load skip, not a plugin.
func TestRegistry_AnInstalledManifestLinkingOutIsSkipped(t *testing.T) {
	outside, canary := hostFile(t, "plugin.yaml", validManifest)
	home := t.TempDir()
	symlinkT(t, outside, filepath.Join(home, pluginsSubdir, "demo", ManifestFile))

	reg, err := LoadFromForTest(home, home)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Get(canary); ok {
		t.Fatalf("a manifest outside the plugin was loaded")
	}
	assertNoCanary(t, canary, reg.LoadSkips()...)
}

// Inspect reads the manifest and the README inside the source.
func TestInspect_FilesLinkingOutOfTheSourceAreRefused(t *testing.T) {
	t.Run("README", func(t *testing.T) {
		outside, canary := hostFile(t, "notes", "CANARY\n")
		dir := t.TempDir()
		writeFileT(t, filepath.Join(dir, ManifestFile),
			"name: demo\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/ok.md\n")
		writeFileT(t, filepath.Join(dir, "skills", "ok.md"), "# ok\n")
		symlinkT(t, outside, filepath.Join(dir, "README.md"))

		info, err := Inspect(context.Background(), dir)
		if err == nil {
			t.Fatalf("a README outside the source was read: %q", info.README)
		}
		assertNoCanary(t, canary, err.Error())
	})
	t.Run("manifest", func(t *testing.T) {
		outside, canary := hostFile(t, "plugin.yaml", validManifest)
		dir := t.TempDir()
		symlinkT(t, outside, filepath.Join(dir, ManifestFile))

		info, err := Inspect(context.Background(), dir)
		if err == nil {
			t.Fatalf("a manifest outside the source was read: %q", info.Manifest.Name)
		}
		if errors.Is(err, ErrNoManifest) {
			t.Fatalf("a manifest refused as escaping reads as absent: %v", err)
		}
		assertNoCanary(t, canary, err.Error())
	})
}

// treeContains reports whether any file under dir holds s.
func treeContains(t *testing.T, dir, s string) bool {
	t.Helper()
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, rerr := os.ReadFile(p); rerr == nil && strings.Contains(string(b), s) {
			found = true
		}
		return nil
	})
	return found
}

// An install copies only files of the source: a file or a subpath linking
// out of it fails the install, and nothing of the host lands in the plugin.
func TestInstallWith_ALinkOutOfTheSourceFailsTheInstall(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("ITERION_HOME", home)
		outside, canary := hostFile(t, "id_key", "CANARY\n")
		src := t.TempDir()
		writeFileT(t, filepath.Join(src, ManifestFile),
			"name: demo\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/ok.md\n")
		writeFileT(t, filepath.Join(src, "skills", "ok.md"), "# ok\n")
		symlinkT(t, outside, filepath.Join(src, "skills", "extra.md"))

		if _, err := InstallWith(context.Background(), InstallOptions{Source: src}); err == nil {
			t.Fatal("an install copying a file of the host succeeded")
		} else {
			assertNoCanary(t, canary, err.Error())
		}
		if treeContains(t, home, canary) {
			t.Fatal("a file of the host was copied into the plugin home")
		}
	})
	t.Run("subpath", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("ITERION_HOME", home)
		elsewhere := t.TempDir()
		_, canary := hostFile(t, "unused", "CANARY")
		writeFileT(t, filepath.Join(elsewhere, ManifestFile),
			"name: demo\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/s.md\n")
		writeFileT(t, filepath.Join(elsewhere, "skills", "s.md"), canary+"\n")
		src := t.TempDir()
		symlinkT(t, elsewhere, filepath.Join(src, "plugins", "demo"))

		if _, err := InstallWith(context.Background(), InstallOptions{Source: src, Subpath: "plugins/demo"}); err == nil {
			t.Fatal("an install through a subpath linking out of the source succeeded")
		}
		if treeContains(t, home, canary) {
			t.Fatal("a directory of the host was copied into the plugin home")
		}
	})
}

// A link inside the source is installed as the file it names.
func TestInstallWith_ALinkInsideTheSourceInstallsItsTarget(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	src := t.TempDir()
	writeFileT(t, filepath.Join(src, ManifestFile),
		"name: demo\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/alias.md\n")
	writeFileT(t, filepath.Join(src, "shared", "real.md"), "# real body\n")
	symlinkT(t, filepath.Join("..", "shared", "real.md"), filepath.Join(src, "skills", "alias.md"))

	name, err := InstallWith(context.Background(), InstallOptions{Source: src})
	if err != nil {
		t.Fatalf("InstallWith: %v", err)
	}
	installed := filepath.Join(home, pluginsSubdir, name, "skills", "alias.md")
	fi, err := os.Lstat(installed)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("installed alias = %v, %v; want a regular file", fi, err)
	}
	if b, _ := os.ReadFile(installed); string(b) != "# real body\n" {
		t.Fatalf("installed alias = %q, want the linked file's body", b)
	}
}

// Git metadata is not part of a plugin: a manifest naming a path under .git
// is refused at the read, link or no link.
func TestLoadDir_GitMetadataIsNotPartOfThePlugin(t *testing.T) {
	_, canary := hostFile(t, "unused", "CANARY")
	dir := t.TempDir()
	writeFileT(t, filepath.Join(dir, ".git", "config"), "[remote \"origin\"]\n\turl = https://"+canary+"@example.invalid/p.git\n")
	writeFileT(t, filepath.Join(dir, ManifestFile),
		"name: demo\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/ok.md\n    - .git/config\n")
	writeFileT(t, filepath.Join(dir, "skills", "ok.md"), "# ok\n")

	p, err := LoadDir("demo", dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	got, err := mirrorAll(t, p)
	if err == nil {
		t.Fatalf("git metadata was read as a contribution: %q", got)
	}
	assertNoCanary(t, canary, got, err.Error())
}

// A plugin name is one path element of the iterion home: a manifest whose
// name climbs out is refused before anything is written.
func TestInstallWith_ANameOutsideThePluginsDirIsRefused(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	t.Setenv("ITERION_HOME", home)
	src := t.TempDir()
	writeFileT(t, filepath.Join(src, ManifestFile),
		"name: ../../escaped\nversion: 1.0.0\ncontributes:\n  skills:\n    - skills/ok.md\n")
	writeFileT(t, filepath.Join(src, "skills", "ok.md"), "# ok\n")

	if name, err := InstallWith(context.Background(), InstallOptions{Source: src}); err == nil {
		t.Fatalf("a plugin named %q was installed", name)
	}
	if _, err := os.Stat(filepath.Join(base, "escaped")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an install wrote outside the plugins directory: %v", err)
	}
}

// An upgrade that cannot land leaves the installed version in place.
func TestInstallWith_ARefusedUpgradeKeepsTheInstalledVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	manifest := "name: demo\nversion: %s\ncontributes:\n  skills:\n    - skills/ok.md\n"
	v1 := t.TempDir()
	writeFileT(t, filepath.Join(v1, ManifestFile), strings.Replace(manifest, "%s", "1.0.0", 1))
	writeFileT(t, filepath.Join(v1, "skills", "ok.md"), "# v1\n")
	if _, err := InstallWith(context.Background(), InstallOptions{Source: v1}); err != nil {
		t.Fatalf("install v1: %v", err)
	}
	outside, _ := hostFile(t, "outside", "CANARY")
	v2 := t.TempDir()
	writeFileT(t, filepath.Join(v2, ManifestFile), strings.Replace(manifest, "%s", "2.0.0", 1))
	writeFileT(t, filepath.Join(v2, "skills", "ok.md"), "# v2\n")
	symlinkT(t, outside, filepath.Join(v2, "skills", "zz-leak.md"))

	if _, err := InstallWith(context.Background(), InstallOptions{Source: v2}); err == nil {
		t.Fatal("an upgrade carrying a link out of its source was installed")
	}
	body, err := os.ReadFile(filepath.Join(home, pluginsSubdir, "demo", "skills", "ok.md"))
	if err != nil || string(body) != "# v1\n" {
		t.Fatalf("installed v1 after a refused upgrade = %q, %v; want it intact", body, err)
	}
}

// A skill library holding a nested clone installs: the walk skips its .git
// rather than failing on it, and nothing under it is listed.
func TestSynthesizeSkillsManifest_SkipsANestedGitDir(t *testing.T) {
	dir := t.TempDir()
	writeFileT(t, filepath.Join(dir, "skills", "pack", "deploy.md"), "# deploy\n")
	writeFileT(t, filepath.Join(dir, "skills", "pack", ".git", "HEAD"), "ref: refs/heads/main\n")
	writeFileT(t, filepath.Join(dir, "skills", "pack", ".git", "notes.md"), "# not a skill\n")

	m, err := SynthesizeSkillsManifest("my-skills", dir)
	if err != nil {
		t.Fatalf("SynthesizeSkillsManifest: %v", err)
	}
	if got := strings.Join(m.Contributes.Skills, ","); got != "skills/pack/deploy.md" {
		t.Fatalf("skills = %q, want only skills/pack/deploy.md", got)
	}
}
