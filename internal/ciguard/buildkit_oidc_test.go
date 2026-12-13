package ciguard

import (
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// buildkitOperatorAction is the composite action that builds an image on the
// in-house buildkit-operator daemon.
const buildkitOperatorAction = "iterion-cloud/buildkit-operator@"

// TestTheImageBuildAuthenticatesToBuilddByOIDCOnly: buildd routes a build
// only for a GitHub OIDC token whose repository claim its allowlist names,
// and the action mints that token itself when its job may (`id-token:
// write`). So every job that calls the action holds that permission, and the
// call passes no static credential: a `token` or `admin-token` input would
// bypass OIDC with a secret that outlives the run.
//
// Mutations seen red: `id-token: write` dropped from _build-image.yml's
// amd64 job; `token: ${{ secrets.BUILDKIT_OPERATOR_TOKEN }}` back in its
// call.
func TestTheImageBuildAuthenticatesToBuilddByOIDCOnly(t *testing.T) {
	path := filepath.Join(workflowDir, "_build-image.yml")
	var wf struct {
		Jobs map[string]struct {
			Permissions map[string]string `yaml:"permissions"`
			Steps       []struct {
				Name string            `yaml:"name"`
				Uses string            `yaml:"uses"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(mustRead(t, path), &wf); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	calls := 0
	for name, job := range wf.Jobs {
		for _, s := range job.Steps {
			if !strings.HasPrefix(s.Uses, buildkitOperatorAction) {
				continue
			}
			calls++
			if job.Permissions["id-token"] != "write" {
				t.Errorf("job %s calls %s without `id-token: write`: the action mints no OIDC token and buildd refuses the build", name, s.Uses)
			}
			for _, input := range []string{"token", "admin-token"} {
				if _, ok := s.With[input]; ok {
					t.Errorf("job %s step %q passes `%s:` to the action: buildd authenticates the run by OIDC only", name, s.Name, input)
				}
			}
		}
	}
	if calls == 0 {
		t.Fatalf("%s calls no %s: the guard reads the wrong file", path, buildkitOperatorAction)
	}
}
