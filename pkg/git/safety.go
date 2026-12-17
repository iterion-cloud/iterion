package git

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// CredentialStoreFile is the basename, inside a clone's `.git/` directory,
// of the credential store a cloud runner once wrote there in git's
// credential-store format (`credential.helper store --file=…`), holding the
// run's forge token in plaintext. The runner writes no such file any more —
// its clone keeps no credential, and host-side git presents the token
// through its environment — but a clone, a pod copy or a bundle can still
// carry one, so the refusals stay as defense in depth.
//
// It lives here because the sites that REFUSE it match on this name: the
// claw workspace tools (`credentialReadGate`), a bundle manifest's
// `authoring.editable_files` (`authoringSensitivePath`) and the pod → host
// export list (`exportExcludes`). The review-scope handlers refuse it by a
// different rule — ValidateRelPath below rejects any `.git` path component,
// whatever it holds.
//
// Readers match it as a PREFIX of the basename: an atomic replace writes the
// value to a sibling first (`<name>.tmp`, `<name>.tmp.$$`), and a replace
// that fails leaves that sibling on disk with the token in it.
const CredentialStoreFile = "iterion-credentials"

// ValidateRelPath accepts a path coming from an HTTP query and verifies
// it stays inside the run's working directory. It rejects absolute paths,
// `..` traversal, and NUL bytes.
//
// The accepted form is a forward-slash relative path. Callers should pass
// the value straight through to git/os.ReadFile after validation; we do
// not normalise to OS separators here because git itself uses forward
// slashes on every platform.
func ValidateRelPath(p string) error {
	if p == "" {
		return fmt.Errorf("git: path must not be empty")
	}
	if strings.ContainsRune(p, 0) {
		return fmt.Errorf("git: path contains null byte")
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
		return fmt.Errorf("git: path must be relative")
	}
	// The wire format is slash-separated on every platform. Reject
	// backslashes before applying host-OS path rules so a Windows drive path
	// such as C:\secret is refused consistently even when the server runs on
	// Linux (where backslash would otherwise be treated as a normal byte).
	if strings.ContainsRune(p, '\\') {
		return fmt.Errorf("git: path must use forward slashes")
	}
	// Reject a leading dash. showAt (range.go) passes `ref:<relPath>`
	// as a single positional arg to `git show`; a path starting with
	// "-" would be parsed as a git flag (e.g. `git show HEAD:-v` ⇒
	// verbose mode), leaking unrelated output to the caller.
	if strings.HasPrefix(p, "-") {
		return fmt.Errorf("git: path %q must not start with '-' (would be parsed as a flag)", p)
	}
	// filepath.IsLocal (Go 1.20+) rejects "..", "" segments, drive
	// letters, and other escape attempts using the OS rules. We
	// normalise to OS separators just for this check so the same input
	// is judged identically on Windows and Linux.
	osPath := filepath.FromSlash(p)
	if !filepath.IsLocal(osPath) {
		return fmt.Errorf("git: path %q escapes working directory", p)
	}
	// Reject any ".git" path component. filepath.IsLocal allows ".git/config",
	// ".git/HEAD", etc. (they don't escape the root), but the read/diff
	// endpoints serve working-tree files, never the repository's internal git
	// dir — exposing it would leak config, refs, hooks and packed objects.
	for _, seg := range strings.Split(p, "/") {
		if seg == ".git" {
			return fmt.Errorf("git: path %q must not reference the .git directory", p)
		}
	}
	return nil
}

// NormalizeSource is the form of a clone source that ValidateCloneSource
// judges and git can use: raw trimmed, its scheme lower-cased. git takes a
// scheme as spelled — an upper-case `HTTPS://` or `SSH://` names a remote
// helper (`git-remote-HTTPS`) no install carries, and a leading space a
// protocol it does not support — so a clone hands git this form.
func NormalizeSource(raw string) string {
	u := strings.TrimSpace(raw)
	if i := strings.Index(u, "://"); i > 0 {
		u = strings.ToLower(u[:i]) + u[i:]
	}
	return u
}

// ValidateCloneSource gates the URL passed to `git clone`. The `--` sentinel
// in ShallowClone already blocks command-line flag injection, but it does NOT
// constrain git's URL transports: git supports remote-helper transports such
// as `ext::` (which executes an arbitrary command) and `file://` (which clones
// an arbitrary local repository). Those are a security boundary issue the
// moment a less-trusted surface — marketplace catalogs, webhooks — can feed an
// install source, so we allow only a small set of known-safe transports rather
// than reject a blocklist that git keeps extending.
//
// Accepted:
//   - `https://…` Git URLs.
//   - `ssh://…` Git URLs.
//   - scp-like SSH syntax `[user@]host:path` (e.g. `git@github.com:org/repo.git`).
//
// Rejected (with a clear error): the remote-helper marker `::` in any position
// (`ext::…`, `<transport>::address`), and every other URL scheme — `file://`,
// `git://` and `http://` (cleartext/unauthenticated), `ftp://`, etc. A bare
// local or relative path is also rejected here: intentional local-directory
// installs are handled upstream by botinstall.resolveRepoRoot (os.Stat+IsDir)
// before a source ever reaches the clone path, so anything left that looks
// like a path is not a recognised git transport.
//
// Edge cases left deliberately permissive (not security regressions — none is
// `ext::`/`file://`): a Windows drive path like `C:\repo` matches the scp-like
// shape, and an `ssh://` URL without a user is accepted. iterion targets Linux
// and local directories are diverted upstream, so widening the rules to chase
// these would add complexity without closing a real hole.
func ValidateCloneSource(src string) error {
	s := strings.TrimSpace(src)
	if s == "" {
		return fmt.Errorf("git: clone url is empty")
	}
	if strings.ContainsRune(s, 0) {
		return fmt.Errorf("git: clone url contains null byte")
	}
	// A source, or the user or host it names, that starts with '-' reads
	// as an option of the program git hands it to (ssh): refused whatever
	// its shape.
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("git: clone source %q must not start with '-'", src)
	}
	// `::` is git's remote-helper transport marker (`ext::`, `transport::addr`).
	// Reject it in any position before scheme parsing so `ext::sh -c …` cannot
	// slip through as a path-shaped value.
	if strings.Contains(s, "::") {
		return fmt.Errorf("git: clone source %q uses an unsupported transport (remote-helper transports such as ext:: are not allowed; use an https:// or ssh git URL)", src)
	}
	if i := strings.Index(s, "://"); i >= 0 {
		scheme := strings.ToLower(s[:i])
		switch scheme {
		case "https", "ssh":
			if u, err := url.Parse(s); err == nil && optionShaped(u) {
				return fmt.Errorf("git: clone source %q names a user or host that starts with '-'", src)
			}
			return nil
		default:
			return fmt.Errorf("git: clone source %q uses an unsupported transport %q (only https:// and ssh git URLs are allowed)", src, scheme)
		}
	}
	// No explicit scheme: the only accepted form is scp-like SSH, which git
	// recognises when a colon appears before the first slash (`host:path`).
	colon := strings.Index(s, ":")
	slash := strings.Index(s, "/")
	if colon > 0 && (slash == -1 || colon < slash) {
		host := s[:colon]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		if strings.HasPrefix(host, "-") || strings.HasPrefix(strings.TrimPrefix(host, "["), "-") {
			return fmt.Errorf("git: clone source %q names a host that starts with '-'", src)
		}
		if host != "" {
			return nil
		}
	}
	return fmt.Errorf("git: clone source %q is not a supported git transport (only https:// and ssh git URLs are allowed; install a local bundle by its directory path instead)", src)
}

// ValidateFetchURL accepts the URL of a repository a non-owner names for the
// server to fetch — a team's plugin source or context binding: http(s) or
// ssh with a host, or git's scp-like ssh form (user@host:path, as
// ValidateCloneSource reads it). A path of this host, file://, a remote
// helper, or a URL whose scheme part hides one is refused. It is the
// registration-time half; the fetch itself also refuses git's local
// transport (protocol.file.allow=never).
func ValidateFetchURL(raw string) error {
	s := strings.TrimSpace(raw)
	if i := strings.Index(s, "://"); i >= 0 {
		// git picks a remote helper only for `<helper>::` BEFORE any "://",
		// which the scheme switch refuses; a "::" after it is an IPv6 host.
		switch strings.ToLower(s[:i]) {
		case "http", "https", "ssh", "git+ssh", "ssh+git":
		default:
			return fmt.Errorf("git: %q must be an http(s) or ssh git URL", raw)
		}
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || strings.ContainsRune(s, 0) {
			return fmt.Errorf("git: %q must be an http(s) or ssh git URL with a host", raw)
		}
		if optionShaped(u) {
			return fmt.Errorf("git: %q names a user or host that starts with '-'", raw)
		}
		return nil
	}
	if err := ValidateCloneSource(s); err != nil {
		return fmt.Errorf("git: %q must be an http(s) or ssh git URL (git@host:path)", raw)
	}
	return nil
}

// optionShaped reports whether a URL's user or host starts with '-', a
// value the ssh client git hands it to would read as an option.
func optionShaped(u *url.URL) bool {
	if u.User != nil && strings.HasPrefix(u.User.Username(), "-") {
		return true
	}
	return strings.HasPrefix(u.Hostname(), "-") || strings.HasPrefix(u.Host, "-")
}

// ValidateBranchName accepts a branch/ref name coming from a user-controlled
// surface (`--branch-name` CLI flag, Launch API, studio modal, webhook repo
// refs) and rejects forms that could either confuse git flag parsing or be
// rejected by `git check-ref-format` downstream — failing early with a clear
// error rather than surfacing a noisy git stderr to the caller.
//
// The rules mirror git's own check-ref-format for a one-level ref, with ONE
// deliberate extra: a leading `-` is refused so a value can never reach a git
// invocation as something an argv parser might re-read as a flag (defense in
// depth — callers also pass `--`). Everything else git accepts is accepted
// here — parentheses, `+`, `@` inside a name, non-ASCII. An earlier allowlist
// ([A-Za-z0-9][A-Za-z0-9._/-]*) rejected legal names: Renovate's grouped
// branches (`renovate/npm-(non-major)`) could never be fetched, which made
// their PRs permanently unreviewable on the webhook lane.
func ValidateBranchName(name string) error {
	if name == "" {
		return fmt.Errorf("git: branch name must not be empty")
	}
	if len(name) > 255 {
		return fmt.Errorf("git: branch name must be at most 255 bytes")
	}
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("git: branch name %q must not start with '-' (would be parsed as a flag)", name)
	}
	// git itself accepts a leading '+' in a branch NAME, but several callers
	// place the validated value in a refspec position (`git fetch origin
	// <ref>`), where '+' is the force sigil and silently changes what is
	// fetched. No dependency bot generates such names; refusing is the safe
	// uniform rule.
	if strings.HasPrefix(name, "+") {
		return fmt.Errorf("git: branch name %q must not start with '+' (a refspec force sigil)", name)
	}
	// `git check-ref-format --branch HEAD` refuses it too; accepting it here
	// only defers to a noisier failure at `git checkout -B`.
	if name == "HEAD" {
		return fmt.Errorf("git: branch name must not be 'HEAD'")
	}
	// git check-ref-format: no spaces, no control bytes, and none of the
	// ref-syntax metacharacters. Byte-wise walk is UTF-8 safe — multi-byte
	// runes are all >= 0x80 and pass through untouched.
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b <= 0x20 || b == 0x7f {
			return fmt.Errorf("git: branch name %q contains a space or control character", name)
		}
		switch b {
		case '~', '^', ':', '?', '*', '[', '\\':
			return fmt.Errorf("git: branch name %q contains %q, which git check-ref-format refuses", name, string(rune(b)))
		}
	}
	if name == "@" {
		return fmt.Errorf("git: branch name must not be the single character '@'")
	}
	if strings.Contains(name, "@{") {
		return fmt.Errorf("git: branch name %q must not contain '@{'", name)
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("git: branch name %q must not contain '..'", name)
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "//") {
		return fmt.Errorf("git: branch name %q must not start or end with '/' or contain '//'", name)
	}
	if strings.HasSuffix(name, ".") {
		return fmt.Errorf("git: branch name %q must not end with '.'", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if strings.HasPrefix(seg, ".") {
			return fmt.Errorf("git: branch name %q has a path component starting with '.'", name)
		}
		if strings.HasSuffix(seg, ".lock") {
			return fmt.Errorf("git: branch name %q has a path component ending with '.lock'", name)
		}
	}
	return nil
}
