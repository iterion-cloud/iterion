package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// NormalizeSource is the form ValidateCloneSource judges: trimmed, the
// scheme lower-cased, the rest as written.
func TestNormalizeSource_IsTheFormTheValidatorJudges(t *testing.T) {
	for raw, want := range map[string]string{
		"HTTPS://Host.Example/Org/Repo.git":    "https://Host.Example/Org/Repo.git",
		"  ssh://git@host.example/org/repo \t": "ssh://git@host.example/org/repo",
		"SsH://git@host.example/org/repo":      "ssh://git@host.example/org/repo",
		"git@host.example:Org/Repo.git":        "git@host.example:Org/Repo.git",
		" https://host.example/r.git":          "https://host.example/r.git",
	} {
		if got := NormalizeSource(raw); got != want {
			t.Errorf("NormalizeSource(%q) = %q, want %q", raw, got, want)
		}
		if err := ValidateCloneSource(raw); err != nil {
			t.Errorf("ValidateCloneSource(%q) = %v, want it accepted", raw, err)
		}
	}
}

// A clone source the validator accepts is one git can use: a scheme
// spelled in upper case, or padded, reaches git's ssh transport (seen
// through a GIT_SSH_COMMAND stand-in), and the pinned-source resolution
// hands git the same form.
func TestShallowClone_HandsGitTheSourceItValidated(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, src := range []string{"SSH://git@host.example/org/repo", "  ssh://git@host.example/org/repo  "} {
		t.Run(src, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ssh-reached")
			stand := filepath.Join(t.TempDir(), "ssh")
			if err := os.WriteFile(stand, []byte("#!/bin/sh\n: > '"+marker+"'\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GIT_SSH_COMMAND", stand)
			clones := map[string]func() error{
				"ShallowClone": func() error {
					return ShallowClone(context.Background(), src, "", filepath.Join(t.TempDir(), "dest"))
				},
				"ShallowCloneWithoutLinks": func() error {
					return ShallowCloneWithoutLinks(context.Background(), src, "", filepath.Join(t.TempDir(), "dest"))
				},
			}
			for name, clone := range clones {
				_ = os.Remove(marker)
				err := clone()
				if err == nil {
					t.Fatalf("%s(%q) succeeded against a stand-in that refuses", name, src)
				}
				if _, serr := os.Stat(marker); serr != nil {
					t.Fatalf("%s(%q) did not reach the ssh transport: %v", name, src, err)
				}
			}
		})
	}
	got, err := pinSource("  HTTPS://host.example/org/repo.git ")
	if err != nil || got != "https://host.example/org/repo.git" {
		t.Fatalf("pinSource = (%q, %v), want the normalised URL", got, err)
	}
}
