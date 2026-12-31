package git

import (
	"fmt"
	"net/url"
	"strings"
)

// ConfigEntry is one git config key and its value, handed to git through the
// environment (AppendConfigEnv).
type ConfigEntry struct {
	Key, Value string
}

// AppendConfigEnv returns env with entries added as git config carried
// through GIT_CONFIG_COUNT / GIT_CONFIG_KEY_<n> / GIT_CONFIG_VALUE_<n>:
// each takes the index after the entries env already carries
// (nextConfigIndex), so it keeps them, and the count follows the last one
// added. No entries return env unchanged. git reads these entries after
// every configuration file, the repository's own included: an entry here
// decides over what the repository says.
func AppendConfigEnv(env []string, entries ...ConfigEntry) ([]string, error) {
	if len(entries) == 0 {
		return env, nil
	}
	next, err := nextConfigIndex(env)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(env)+2*len(entries)+1)
	out = append(out, env...)
	for _, e := range entries {
		out = append(out,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", next, e.Key),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", next, e.Value))
		next++
	}
	return append(out, fmt.Sprintf("GIT_CONFIG_COUNT=%d", next)), nil
}

// envConfigEntries returns the git config entries env carries through
// GIT_CONFIG_COUNT / GIT_CONFIG_KEY_<n> / GIT_CONFIG_VALUE_<n>, as git reads
// them: the last value of each variable in env, the first count indexes.
func envConfigEntries(env []string) ([][2]string, error) {
	count, err := nextConfigIndex(env)
	if err != nil {
		return nil, err
	}
	vars := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	out := make([][2]string, 0, count)
	for i := range count {
		key, ok := vars[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)]
		if !ok {
			continue
		}
		out = append(out, [2]string{key, vars[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)]})
	}
	return out, nil
}

// URLProtocol names the git transport a remote URL selects, as
// GIT_ALLOW_PROTOCOL names it: the helper of a `<helper>::<address>` URL,
// the scheme of a `<scheme>://` URL (git+ssh and ssh+git being ssh), ssh for
// the scp-like `[user@]host:path`, and file for a local path.
func URLProtocol(raw string) string {
	raw = strings.TrimSpace(raw)
	if i := strings.Index(raw, "::"); i > 0 && !strings.ContainsAny(raw[:i], "/:") {
		return strings.ToLower(raw[:i])
	}
	if i := strings.Index(raw, "://"); i > 0 {
		scheme := strings.ToLower(raw[:i])
		if scheme == "git+ssh" || scheme == "ssh+git" {
			return "ssh"
		}
		return scheme
	}
	if colon := strings.IndexByte(raw, ':'); colon > 0 && !strings.Contains(raw[:colon], "/") {
		return "ssh"
	}
	return "file"
}

// AllowedProtocols is the GIT_ALLOW_PROTOCOL value that lets a git command
// reach remoteURL and nothing else: its transport, plus the transport of the
// base of each url.<base>.insteadOf / pushInsteadOf entry env carries (an
// operator's rewrite of the forge URL, which env alone can set). A rewrite or
// a transport the repository's own configuration names is not in the list.
// An http(s) remoteURL that does not parse is an error: no list can be made
// for a URL git might read differently.
func AllowedProtocols(env []string, remoteURL string) (string, error) {
	proto := URLProtocol(remoteURL)
	if proto == "https" || proto == "http" {
		if _, err := url.Parse(remoteURL); err != nil {
			return "", fmt.Errorf("git: the remote URL does not parse, so its transport cannot be pinned")
		}
	}
	protos := []string{proto}
	entries, err := envConfigEntries(env)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		lower := strings.ToLower(e[0])
		if !strings.HasPrefix(lower, "url.") {
			continue
		}
		var base string
		switch {
		case strings.HasSuffix(lower, ".pushinsteadof"):
			base = e[0][len("url.") : len(e[0])-len(".pushinsteadof")]
		case strings.HasSuffix(lower, ".insteadof"):
			base = e[0][len("url.") : len(e[0])-len(".insteadof")]
		default:
			continue
		}
		if p := URLProtocol(base); !containsString(protos, p) {
			protos = append(protos, p)
		}
	}
	return strings.Join(protos, ":"), nil
}

// RewrittenProtocol is the transport remoteURL selects once the
// url.<base>.insteadOf / pushInsteadOf entries env carries are applied: the
// entry whose value is the longest prefix of remoteURL replaces that prefix
// with its base, as git rewrites a URL. A rewrite the repository's own
// configuration names is not applied: env alone carries the operator's.
func RewrittenProtocol(env []string, remoteURL string) (string, error) {
	entries, err := envConfigEntries(env)
	if err != nil {
		return "", err
	}
	best, bestBase := -1, ""
	for _, e := range entries {
		lower := strings.ToLower(e[0])
		if !strings.HasPrefix(lower, "url.") {
			continue
		}
		var base string
		switch {
		case strings.HasSuffix(lower, ".pushinsteadof"):
			base = e[0][len("url.") : len(e[0])-len(".pushinsteadof")]
		case strings.HasSuffix(lower, ".insteadof"):
			base = e[0][len("url.") : len(e[0])-len(".insteadof")]
		default:
			continue
		}
		if e[1] != "" && strings.HasPrefix(remoteURL, e[1]) && len(e[1]) > best {
			best, bestBase = len(e[1]), base+remoteURL[len(e[1]):]
		}
	}
	if best < 0 {
		return URLProtocol(remoteURL), nil
	}
	return URLProtocol(bestBase), nil
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
