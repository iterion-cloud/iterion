package git

import (
	"strings"
	"testing"
)

func TestURLProtocol_IsTheTransportGitSelects(t *testing.T) {
	for raw, want := range map[string]string{
		"https://forge.example/o/r.git": "https",
		"HTTP://forge.example/o/r.git":  "http",
		"ssh://git@forge.example/o/r":   "ssh",
		"git+ssh://forge.example/o/r":   "ssh",
		"git@forge.example:o/r.git":     "ssh",
		"file:///srv/r.git":             "file",
		"/srv/r.git":                    "file",
		"./r.git":                       "file",
		"marker::anything":              "marker",
	} {
		if got := URLProtocol(raw); got != want {
			t.Errorf("URLProtocol(%q) = %q, want %q", raw, got, want)
		}
	}
}

// The allowed transports are the remote's and those of the insteadOf bases
// env carries, the entries past GIT_CONFIG_COUNT being none of git's.
func TestAllowedProtocols_TakesTheRemoteAndTheEnvRewrites(t *testing.T) {
	env := []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=url.file:///srv/origin.git.insteadOf",
		"GIT_CONFIG_VALUE_0=https://forge.example/o/r.git",
		"GIT_CONFIG_KEY_1=url.ssh://mirror.example/.pushInsteadOf",
		"GIT_CONFIG_VALUE_1=https://forge.example/",
		"GIT_CONFIG_KEY_2=url.marker::x.insteadOf",
		"GIT_CONFIG_VALUE_2=https://forge.example/",
	}
	got, err := AllowedProtocols(env, "https://forge.example/o/r.git")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https:file:ssh" {
		t.Fatalf("AllowedProtocols = %q, want https:file:ssh", got)
	}
	if got, _ := AllowedProtocols(nil, "https://forge.example/o/r.git"); got != "https" {
		t.Fatalf("AllowedProtocols with no rewrite = %q, want https", got)
	}
}

// An entry appended through the environment takes the next index, so the
// entries env carries keep theirs.
func TestAppendConfigEnv_NumbersAfterTheEntriesInForce(t *testing.T) {
	env, err := AppendConfigEnv([]string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=a.b", "GIT_CONFIG_VALUE_0=c"}, "credential.helper", "")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{"GIT_CONFIG_KEY_0=a.b", "GIT_CONFIG_KEY_1=credential.helper", "GIT_CONFIG_VALUE_1=", "GIT_CONFIG_COUNT=2"} {
		if !strings.Contains(joined, want) {
			t.Errorf("env lacks %q:\n%s", want, joined)
		}
	}
}

// The transport a remote selects once the operator's env-carried rewrites
// apply: the longest matching insteadOf / pushInsteadOf value decides, and a
// rewrite whose value is no prefix of the remote leaves it as it is.
func TestRewrittenProtocol_AppliesTheLongestEnvRewrite(t *testing.T) {
	env := []string{
		"GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=url./srv/.insteadOf", "GIT_CONFIG_VALUE_0=https://forge.example/",
		"GIT_CONFIG_KEY_1=url.ssh://git@forge.example/o/.pushInsteadOf", "GIT_CONFIG_VALUE_1=https://forge.example/o/",
		"GIT_CONFIG_KEY_2=url./srv/other.insteadOf", "GIT_CONFIG_VALUE_2=https://elsewhere.example/",
	}
	for remote, want := range map[string]string{
		"https://forge.example/x/r.git":     "file",
		"https://forge.example/o/r.git":     "ssh",
		"https://unrelated.example/o/r.git": "https",
	} {
		got, err := RewrittenProtocol(env, remote)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("RewrittenProtocol(%s) = %q, want %q", remote, got, want)
		}
	}
}
