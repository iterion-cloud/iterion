package pluginsource

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy/gitproxytest"
)

// Validate normalises what it checks to what a fetch uses: the git URL and
// the ref lose their surrounding space and the URL's scheme is lower-cased,
// in the persisted value, and a ref that starts with '-' once trimmed is
// refused.
func TestValidate_ChecksTheSourceAFetchUses(t *testing.T) {
	s := validSource()
	s.GitURL = "  SSH://git@host.example/org/repo.git \n"
	s.Ref = " v1.2.0\t"
	if err := s.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if s.GitURL != "ssh://git@host.example/org/repo.git" || s.Ref != "v1.2.0" {
		t.Fatalf("validated source = (%q, %q), want the normalised URL and ref", s.GitURL, s.Ref)
	}
	bad := validSource()
	bad.Ref = " -x"
	if err := bad.Validate(); err == nil {
		t.Fatalf("ref %q was accepted", " -x")
	}
}

// A fetch hands git the normalised source: a ref with surrounding space is
// fetched as the ref, and an ssh URL whose scheme is written in capitals
// reaches the ssh transport (the GIT_SSH_COMMAND stand-in runs with the
// host) instead of an unknown remote helper.
func TestFetch_UsesTheNormalisedSource(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Run("ref", func(t *testing.T) {
		f := &Fetcher{CacheDir: t.TempDir(), AllowFileTransport: true}
		s := validSource()
		s.GitURL = gitOrigin(t, "v1.0.0")
		s.Ref = " v1.0.0 "
		dir, err := f.Fetch(context.Background(), s)
		if err != nil {
			t.Fatalf("Fetch at ref %q: %v", s.Ref, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "skills", "deploy-target.md")); err != nil {
			t.Fatalf("checkout: %v", err)
		}
	})
	t.Run("scheme", func(t *testing.T) {
		strictGuard(t)
		noProxy(t)
		dir := t.TempDir()
		marker := filepath.Join(dir, "ssh-args")
		script := filepath.Join(dir, "ssh.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"$@\" > "+marker+"\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_SSH_COMMAND", script)
		f := &Fetcher{CacheDir: t.TempDir(), resolver: gitproxytest.Resolver{"git.origin.test": "93.184.215.14"}}
		s := validSource()
		s.GitURL = "SSH://git@git.origin.test/org/repo.git"
		if _, err := f.Fetch(context.Background(), s); err == nil {
			t.Fatal("the stand-in ssh answered no repository, yet the fetch succeeded")
		}
		args, err := os.ReadFile(marker)
		if err != nil || !strings.Contains(string(args), "git.origin.test") {
			t.Fatalf("the ssh transport was not reached (args %q, %v)", args, err)
		}
	})
}
