package git

import (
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

// Entries appended through the environment take the indexes after the
// GIT_CONFIG_COUNT in force, so the entries already there (an operator's
// insteadOf) and the new ones all reach git, as git reads them.
func TestAppendConfigEnv_NumbersAfterTheEntriesInForce(t *testing.T) {
	dir := t.TempDir()
	env := append(gitTestEnv(), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=iterion.before", "GIT_CONFIG_VALUE_0=kept")
	env, err := AppendConfigEnv(env, ConfigEntry{"iterion.first", "one"}, ConfigEntry{"iterion.second", "two"})
	if err != nil {
		t.Fatalf("AppendConfigEnv: %v", err)
	}
	for key, want := range map[string]string{"iterion.before": "kept", "iterion.first": "one", "iterion.second": "two"} {
		got, err := gitOutputEnv(t, dir, env, "config", "--get", key)
		if err != nil || got != want {
			t.Errorf("git config --get %s = %q, %v; want %q", key, got, err, want)
		}
	}
	// An entry with an empty value reaches git as an empty value: the shape
	// that resets, through the environment, what a configuration file names.
	env, err = AppendConfigEnv(env, ConfigEntry{"credential.helper", ""})
	if err != nil {
		t.Fatalf("AppendConfigEnv: %v", err)
	}
	if got, err := gitOutputEnv(t, dir, env, "config", "--get", "credential.helper"); err != nil || got != "" {
		t.Errorf("git config --get credential.helper = %q, %v; want the empty value", got, err)
	}
	if same, err := AppendConfigEnv(env); err != nil || len(same) != len(env) {
		t.Errorf("AppendConfigEnv with no entry changed the environment: %d entries, %v", len(same), err)
	}
	if _, err := AppendConfigEnv(append(gitTestEnv(), "GIT_CONFIG_COUNT=1x"), ConfigEntry{"a.b", "c"}); err == nil {
		t.Error("AppendConfigEnv over a count that is no count: want an error, got none")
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
