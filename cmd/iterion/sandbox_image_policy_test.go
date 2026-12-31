package main

import (
	"bytes"
	"strings"
	"testing"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/sandbox/imagepolicy"
)

// A malformed allow-list stops the boot of both processes: an entry that can
// never match reads like a configured guard and is not one.
func TestBootSandboxImagePolicyStopsOnAMalformedAllowList(t *testing.T) {
	t.Setenv(imagepolicy.EnvAllow, "ghcr.io/iterion-cloud/x:edge")
	for _, tc := range []struct {
		who   string
		cloud bool
	}{{"server", true}, {"server", false}, {"runner", true}} {
		err := bootSandboxImagePolicy(iterlog.Nop(), tc.who, tc.cloud)
		if err == nil {
			t.Fatalf("%s (cloud=%v) booted with a malformed %s", tc.who, tc.cloud, imagepolicy.EnvAllow)
		}
		for _, want := range []string{tc.who + ":", imagepolicy.EnvAllow, "carries a tag"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s boot error %q does not name %q", tc.who, err, want)
			}
		}
	}
}

// A well-formed list, or none at all, lets the process boot; a cloud
// process with no list says once that every judged image is refused.
func TestBootSandboxImagePolicyBootsOnAWellFormedOrUnsetList(t *testing.T) {
	for _, tc := range []struct {
		name, allow string
		cloud       bool
		logs        string
	}{
		{"cloud list", "ghcr.io/iterion-cloud", true, "sandbox image policy: " + imagepolicy.EnvAllow + "=ghcr.io/iterion-cloud"},
		{"cloud unset", "", true, imagepolicy.EnvAllow + " unset"},
		{"local unset", "", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(imagepolicy.EnvAllow, tc.allow)
			var buf bytes.Buffer
			if err := bootSandboxImagePolicy(iterlog.New(iterlog.LevelInfo, &buf), "server", tc.cloud); err != nil {
				t.Fatalf("boot refused a valid policy: %v", err)
			}
			if tc.logs == "" {
				if buf.Len() != 0 {
					t.Errorf("an unarmed local policy logged %q", buf.String())
				}
				return
			}
			if !strings.Contains(buf.String(), tc.logs) {
				t.Errorf("boot log %q does not say %q", buf.String(), tc.logs)
			}
		})
	}
}
