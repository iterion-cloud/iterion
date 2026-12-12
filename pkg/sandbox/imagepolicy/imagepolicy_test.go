package imagepolicy

import (
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/envtrust"
)

const digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func load(t *testing.T, cloud bool, allow string) Policy {
	t.Helper()
	t.Setenv(EnvAllow, allow)
	p, err := Load(cloud)
	if err != nil {
		t.Fatalf("Load(%v) with %s=%q: %v", cloud, EnvAllow, allow, err)
	}
	return p
}

func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cloud  bool
		allow  string
		ref    string
		refuse string // "" admits; otherwise a substring of the refusal
	}{
		{"allowed digest", true, "ghcr.io/iterion-cloud", "ghcr.io/iterion-cloud/iterion-sandbox-slim" + digest, ""},
		{"allowed digest, trailing slash entry", true, "ghcr.io/iterion-cloud/", "ghcr.io/iterion-cloud/x" + digest, ""},
		{"tag and digest", true, "ghcr.io/iterion-cloud", "ghcr.io/iterion-cloud/x:v1" + digest, ""},
		{"exact repository entry", true, "ghcr.io/iterion-cloud/x", "ghcr.io/iterion-cloud/x" + digest, ""},
		{"tag only", true, "ghcr.io/iterion-cloud", "ghcr.io/iterion-cloud/x:edge", "not pinned by digest"},
		{"short digest", true, "ghcr.io/iterion-cloud", "ghcr.io/iterion-cloud/x@sha256:abc", "not pinned by digest"},
		{"uppercase digest", true, "ghcr.io/iterion-cloud", "ghcr.io/iterion-cloud/x@sha256:" + strings.ToUpper(digest[8:]), "not pinned by digest"},
		{"outside the list", true, "ghcr.io/iterion-cloud", "quay.io/evil/x" + digest, "outside " + EnvAllow},
		{"path boundary", true, "ghcr.io/iterion-cloud", "ghcr.io/iterion-cloud-evil/x" + digest, "outside " + EnvAllow},
		{"exact entry is not a prefix of a sibling", true, "ghcr.io/iterion-cloud/x", "ghcr.io/iterion-cloud/xy" + digest, "outside " + EnvAllow},
		{"docker hub normalised", true, "docker.io/library", "ubuntu" + digest, ""},
		{"docker hub org normalised", true, "docker.io/acme", "acme/tool" + digest, ""},
		{"docker hub not matched by a bare host-less prefix", true, "ghcr.io/iterion-cloud", "socialgouv/x" + digest, "outside " + EnvAllow},
		{"registry port kept", true, "registry.example:5000/team", "registry.example:5000/team/x" + digest, ""},
		{"registry-wide entry", true, "registry.example", "registry.example/any/x" + digest, ""},
		{"cloud unset refuses", true, "", "ghcr.io/iterion-cloud/x" + digest, "admits no custom sandbox image"},
		{"star admits any repository", true, "*", "quay.io/anyone/x" + digest, ""},
		{"star keeps the digest rule", true, "*", "quay.io/anyone/x:1", "not pinned by digest"},
		{"local unset is unchecked", false, "", "anything:edge", ""},
		{"local armed by the list", false, "ghcr.io/iterion-cloud", "ghcr.io/iterion-cloud/x:edge", "not pinned by digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := load(t, tc.cloud, tc.allow).Check("field_x", tc.ref)
			if tc.refuse == "" {
				if err != nil {
					t.Fatalf("Check(%q) = %v, want admitted", tc.ref, err)
				}
				return
			}
			var r *Refusal
			if !errors.As(err, &r) {
				t.Fatalf("Check(%q) = %v, want a *Refusal", tc.ref, err)
			}
			for _, want := range []string{tc.refuse, "field_x", tc.ref} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not name %q", err, want)
				}
			}
			if r.Remedy == "" {
				t.Errorf("refusal %q names no remedy", err)
			}
		})
	}
}

func TestCheckBuild(t *testing.T) {
	if err := load(t, false, "").CheckBuild("b"); err != nil {
		t.Fatalf("local unset refuses a build: %v", err)
	}
	if err := load(t, true, "*").CheckBuild("b"); err == nil || !strings.Contains(err.Error(), "built at run start") {
		t.Fatalf("armed policy admits a build: %v", err)
	}
}

// Each row is refused by exactly one rule of parseAllowList, so a rule that
// stops refusing turns its own row red.
func TestMalformedAllowList(t *testing.T) {
	for _, tc := range []struct {
		name, allow, reason string
	}{
		{"tag", "ghcr.io/iterion-cloud/x:edge", "carries a tag"},
		{"digest", "ghcr.io/iterion-cloud/x" + digest, "not a repository prefix"},
		{"digest marker without a colon", "ghcr.io/iterion-cloud/x@sha256", "not a repository prefix"},
		{"wildcard inside an entry", "ghcr.io/social*", "not a repository prefix"},
		{"bare word", "ubuntu", "neither a registry host nor a repository path"},
		{"empty once trimmed", "/", "is empty"},
		{"star mixed with prefixes", "*,ghcr.io/iterion-cloud", "mixes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvAllow, tc.allow)
			_, err := Load(true)
			if err == nil {
				t.Fatalf("Load with %s=%q admitted a malformed allow-list", EnvAllow, tc.allow)
			}
			for _, want := range []string{EnvAllow, tc.reason} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Load with %s=%q = %v, want an error naming %q", EnvAllow, tc.allow, err, want)
				}
			}
		})
	}
}

// A project `.env` that plants the allow-list is ignored: `*` from the
// repository under review must not widen which code the sandbox starts from.
func TestPlantedAllowListIsIgnored(t *testing.T) {
	t.Setenv(EnvAllow, "*")
	envtrust.MarkPlantedForTest(t, EnvAllow)
	p, err := Load(true)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Unset() {
		t.Fatalf("a planted %s=* armed the policy as %s", EnvAllow, p.Describe())
	}
	if err := p.Check("f", "quay.io/anyone/x"+digest); err == nil {
		t.Fatal("a planted * admitted an arbitrary repository")
	}
}
