package plugin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func mutationFixture(t *testing.T) (home, src string) {
	t.Helper()
	home, src = t.TempDir(), t.TempDir()
	t.Setenv("ITERION_HOME", home)
	const manifest = `name: sample
default_enabled: true
config:
  - key: label
  - key: credential
    type: secret
contributes:
  skills: [skills/a.md]
`
	writeFileT(t, filepath.Join(src, ManifestFile), manifest)
	writeFileT(t, filepath.Join(src, "skills/a.md"), "before")
	if _, err := Install(t.Context(), src); err != nil {
		t.Fatal(err)
	}
	reg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if err = reg.ApplyConfig("sample", map[string]string{"label": "before", "credential": "test-value"}); err != nil {
		t.Fatal(err)
	}
	if err = reg.SetEnabled("sample", true); err != nil {
		t.Fatal(err)
	}
	writeFileT(t, filepath.Join(src, "skills/a.md"), "after")
	return home, src
}

func checkPluginFixture(t *testing.T, home, tree string, enabled bool) {
	t.Helper()
	reg, err := Load()
	if err != nil {
		t.Fatalf("fixture registry: %v", err)
	}
	p, ok := reg.Get("sample")
	if !ok || p.Enabled != enabled {
		t.Fatal("plugin presence or enable state changed")
	}
	data, err := os.ReadFile(filepath.Join(home, pluginsSubdir, "sample", "skills", "a.md"))
	if err != nil || string(data) != tree {
		t.Fatal("wrong plugin tree")
	}
	config := reg.StoredConfig("sample")
	if config["label"] != "before" || config["credential"] != "test-value" {
		t.Fatal("configuration not preserved")
	}
}

func TestPluginCompensation(t *testing.T) {
	for _, scenario := range []string{"enable", "configure", "upgrade", "remove", "first install"} {
		t.Run(scenario, func(t *testing.T) {
			home, src := mutationFixture(t)
			refused := errors.New("authority refused")
			var fields []string
			var change Change
			switch scenario {
			case "enable":
				change = Enabling("sample", false)
			case "configure":
				change = Configuring("sample", map[string]string{"label": "after", "credential": "synthetic-private", "other": "omitted"})
			case "upgrade":
				change = Installing(InstallOptions{Source: src})
			case "remove":
				change = Removing("sample")
			case "first install":
				if err := Uninstall("sample"); err != nil {
					t.Fatal(err)
				}
				change = Installing(InstallOptions{Source: src})
			}
			commits := 0
			_, replay, err := change.Apply(t.Context(), Guard{ID: "first", ConfigFields: func(f []string) { fields = f }, Commit: func() (bool, error) {
				commits++
				if absent(filepath.Join(home, pendingDir, "published")) {
					t.Fatal("authority not re-read after filesystem publication")
				}
				return false, refused
			}})
			if !errors.Is(err, refused) || replay || commits != 1 {
				t.Fatal("refusal was not propagated")
			}
			if scenario == "configure" && !slices.Equal(fields, []string{"label", "after", "credential", ""}) {
				t.Fatal("receipt included private or undeclared input")
			}
			if !absent(filepath.Join(home, pendingDir)) {
				t.Fatal("refused change left live journal")
			}
			if scenario == "first install" {
				if !absent(filepath.Join(home, pluginsSubdir, "sample")) {
					t.Fatal("refusal left new install behind")
				}
				return
			}
			checkPluginFixture(t, home, "before", true)
		})
	}
}

func TestPluginPendingRecovery(t *testing.T) {
	for _, durable := range []bool{true, false} {
		t.Run(map[bool]string{true: "acknowledged", false: "rolled back"}[durable], func(t *testing.T) {
			home, src := mutationFixture(t)
			uncertain := errors.New("acknowledgement lost")
			change := Installing(InstallOptions{Source: src})
			g := Guard{ID: "original", Probe: func() (bool, error) { return false, nil }, Commit: func() (bool, error) { return false, uncertain }, Uncertain: func(err error) bool { return errors.Is(err, uncertain) }}
			if _, _, err := change.Apply(t.Context(), g); !errors.Is(err, uncertain) {
				t.Fatal("accepted uncertain receipt")
			}
			if _, err := Load(); !errors.Is(err, ErrPending) {
				t.Fatal("unconfirmed installation visible")
			}
			if _, _, err := Removing("sample").Apply(t.Context(), Guard{ID: "other"}); !errors.Is(err, ErrPending) {
				t.Fatal("other writer bypassed recovery")
			}
			// Another instance sees the same mounted home. A changed source must
			// never be copied over the staged bytes of a committed act.
			writeFileT(t, filepath.Join(src, "skills/a.md"), "third")
			g.Probe = func() (bool, error) { return durable, nil }
			g.Commit = func() (bool, error) { return false, context.Canceled }
			_, replay, err := change.Apply(t.Context(), g)
			if durable {
				if err != nil || !replay {
					t.Fatal("committed change was repeated")
				}
				checkPluginFixture(t, home, "after", true)
			} else {
				if !errors.Is(err, context.Canceled) || replay {
					t.Fatal("failed to restore a rolled-back change before retry")
				}
				checkPluginFixture(t, home, "before", true)
			}
		})
	}
}

func TestPluginConcurrentWriters(t *testing.T) {
	home, src := mutationFixture(t)
	entered, finish := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, _, err := Installing(InstallOptions{Source: src}).Apply(t.Context(), Guard{Commit: func() (bool, error) {
			close(entered)
			<-finish
			return false, context.Canceled
		}})
		result <- err
	}()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("first writer failed too early: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := Enabling("sample", false).Apply(ctx, Guard{})
	close(finish)
	if !errors.Is(<-result, context.Canceled) || !errors.Is(err, context.Canceled) {
		t.Fatal("a cancelled change landed")
	}
	checkPluginFixture(t, home, "before", true)
	if _, _, err := Enabling("sample", false).Apply(t.Context(), Guard{}); err != nil {
		t.Fatal(err)
	}
	checkPluginFixture(t, home, "before", false)
}
