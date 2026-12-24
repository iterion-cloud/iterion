package picdeliver

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

const (
	operatorEmail = "test@iterion.invalid"
	trailer       = "GitHub-Commit: "
)

// sourceEnv makes a source commit look like one of GitHub's squash merges:
// written by someone other than the operator, committed by GitHub.
var sourceEnv = []string{
	"GIT_AUTHOR_NAME=Source Author",
	"GIT_AUTHOR_EMAIL=author@example.invalid",
	"GIT_AUTHOR_DATE=1700000000 +0100",
	"GIT_COMMITTER_NAME=GitHub",
	"GIT_COMMITTER_EMAIL=noreply@github.com",
	"GIT_COMMITTER_DATE=1700000100 +0100",
}

// scriptEnvVar names another copy of scripts/pic/deliver.sh to test, so that
// a mutant can be run against these cases without touching the tree.
const scriptEnvVar = "PICDELIVER_SCRIPT"

func script(t *testing.T) string {
	t.Helper()
	path := os.Getenv(scriptEnvVar)
	if path == "" {
		path = filepath.Join("..", "..", "scripts", "pic", "deliver.sh")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(abs); err != nil || len(body) == 0 { // #nosec G304 -- the script under test
		t.Fatalf("read %s: %v (%d bytes)", abs, err, len(body))
	}
	return abs
}

func requireTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"bash", "git", "gpg", "gpgconf"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is required in CI: skipping here would hide a regression of deliver.sh", tool)
			}
			t.Skipf("%s not found", tool)
		}
	}
}

// fixture is a source forge, a target forge holding the first mirror, and
// an operator clone that delivers from one to the other.
type fixture struct {
	root, src, pic, dev, op, gnupg string
	key, other                     string // fingerprints of the delivery key and of a second key
	c2                             string // the commit the first mirror stops at
}

// git runs git in dir with env appended to the test environment and returns
// its trimmed output, failing the test when git fails.
func (f *fixture) git(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := gittest.Cmd(dir, args...)
	cmd.Env = append(cmd.Env, "GNUPGHOME="+f.gnupg)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// object returns the raw object sha of kind in repo, byte for byte.
func (f *fixture) object(t *testing.T, repo, kind, sha string) string {
	t.Helper()
	cmd := gittest.Cmd(repo, "cat-file", kind, sha)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cat-file %s %s in %s: %v", kind, sha, repo, err)
	}
	return string(out)
}

func headerAndMessage(raw string) (string, string) {
	header, message, _ := strings.Cut(raw, "\n\n")
	return header, message
}

func headerLine(header, field string) string {
	for _, line := range strings.Split(header, "\n") {
		if strings.HasPrefix(line, field+" ") {
			return line
		}
	}
	return ""
}

// signers returns the fingerprints of the valid signatures on sha, read
// from gpg's status lines: the signing key and its primary key.
func (f *fixture) signers(t *testing.T, repo, kind, sha string) []string {
	t.Helper()
	cmd := gittest.Cmd(repo, "verify-"+kind, "--raw", sha)
	cmd.Env = append(cmd.Env, "GNUPGHOME="+f.gnupg)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("verify-%s %s: %v\n%s", kind, sha, err, out)
		return nil
	}
	var fprs []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "[GNUPG:]" && fields[1] == "VALIDSIG" {
			fprs = append(fprs, fields[2], fields[len(fields)-1])
		}
	}
	return fprs
}

func genKey(t *testing.T, gnupg, uid string) string {
	t.Helper()
	gpg := func(args ...string) string {
		cmd := exec.Command("gpg", append([]string{"--batch"}, args...)...) // #nosec G204 -- a throwaway keyring of this test
		cmd.Env = append(os.Environ(), "GNUPGHOME="+gnupg)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("gpg %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	gpg("--pinentry-mode", "loopback", "--passphrase", "", "--quick-gen-key", uid, "rsa3072", "sign", "never")
	want := false
	for _, line := range strings.Split(gpg("--with-colons", "--list-secret-keys", uid), "\n") {
		fields := strings.Split(line, ":")
		switch {
		case fields[0] == "sec":
			want = true
		case fields[0] == "fpr" && want && len(fields) > 9:
			return fields[9]
		}
	}
	t.Fatalf("no fingerprint for %s", uid)
	return ""
}

func (f *fixture) commit(t *testing.T, name, message string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dev, name), []byte(message), 0o600); err != nil {
		t.Fatal(err)
	}
	msg := filepath.Join(f.root, "msg-"+name)
	if err := os.WriteFile(msg, []byte(message), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(t, f.dev, nil, "add", name)
	f.git(t, f.dev, sourceEnv, "commit", "-q", "--cleanup=verbatim", "-F", msg)
	return f.git(t, f.dev, nil, "rev-parse", "HEAD")
}

func (f *fixture) bare(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(f.root, name)
	f.git(t, f.root, nil, "init", "-q", "--bare", "-b", "main", dir)
	for _, kv := range [][2]string{{"gc.auto", "0"}, {"receive.autogc", "false"}, {"maintenance.auto", "false"}} {
		f.git(t, dir, nil, "config", kv[0], kv[1])
	}
	return dir
}

// newFixture builds the source with history c1-c2 mirrored on the target,
// then source work the target lacks: c3 (whose message holds a `---` rule
// and ends with a trailer) tagged lw, a side commit off c2, c4 tagged v2,
// and the merge of the side branch.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	requireTools(t)
	f := &fixture{root: t.TempDir()}
	f.gnupg = filepath.Join(f.root, "g")
	// Without /run/user, gpg-agent puts its sockets there, and a socket path
	// is capped at 108 bytes.
	if len(f.gnupg+"/S.gpg-agent.browser") >= 108 {
		t.Fatalf("GNUPGHOME %s is too long for gpg-agent's sockets: shorten the test name", f.gnupg)
	}
	if err := os.Mkdir(f.gnupg, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd := exec.Command("gpgconf", "--kill", "gpg-agent")
		cmd.Env = append(os.Environ(), "GNUPGHOME="+f.gnupg)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("stop the test's gpg-agent: %v\n%s", err, out)
		}
	})
	f.key = genKey(t, f.gnupg, "iterion test <"+operatorEmail+">")
	f.other = genKey(t, f.gnupg, "other signer <other@iterion.invalid>")

	f.src = f.bare(t, "src.git")
	f.pic = f.bare(t, "pic.git")
	f.dev = filepath.Join(f.root, "dev")
	if err := os.Mkdir(f.dev, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.InitRepo(t, f.dev)
	f.git(t, f.dev, nil, "tag", "-a", "v1", "-m", "release v1")
	f.c2 = f.commit(t, "c2", "subject two\n")
	f.git(t, f.dev, nil, "push", "-q", f.src, "main", "v1")
	f.git(t, f.dev, nil, "push", "-q", f.pic, "main", "v1")

	f.commit(t, "c3", "subject three\n\nbody\n---\nafter the rule\n\nCo-Authored-By: X <x@example.invalid>\n")
	f.git(t, f.dev, nil, "tag", "lw")
	f.git(t, f.dev, nil, "checkout", "-q", "-b", "side", f.c2)
	f.commit(t, "s1", "side work\n")
	f.git(t, f.dev, nil, "checkout", "-q", "main")
	f.commit(t, "c4", "subject four\n")
	f.git(t, f.dev, nil, "tag", "-a", "v2", "-m", "release v2")
	f.git(t, f.dev, sourceEnv, "merge", "-q", "--no-ff", "-m", "Merge side", "side")
	f.git(t, f.dev, nil, "push", "-q", f.src, "main", "lw", "v2")

	f.op = filepath.Join(f.root, "op")
	f.git(t, f.root, nil, "init", "-q", "-b", "main", f.op)
	for _, kv := range [][2]string{{"gc.auto", "0"}, {"maintenance.auto", "false"}, {"user.signingkey", f.key}} {
		f.git(t, f.op, nil, "config", kv[0], kv[1])
	}
	f.git(t, f.op, nil, "remote", "add", "origin", f.src)
	f.git(t, f.op, nil, "remote", "add", "pic", f.pic)
	return f
}

type result struct {
	stdout, stderr string
	code           int
}

func (f *fixture) deliver(t *testing.T, path string, env []string, args ...string) result {
	t.Helper()
	cmd := exec.Command("bash", append([]string{path}, args...)...) // #nosec G204 -- the script under test
	cmd.Dir = f.op
	cmd.Env = append(gittest.Env(), "GNUPGHOME="+f.gnupg)
	cmd.Env = append(cmd.Env, env...)
	var out, errb strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errb
	res := result{}
	if err := cmd.Run(); err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run %s: %v\nstderr: %s", path, err, errb.String())
		}
		res.code = exit.ExitCode()
	}
	res.stdout, res.stderr = out.String(), errb.String()
	return res
}

func (r result) expect(t *testing.T, code int) {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", r.code, code, r.stdout, r.stderr)
	}
}

func (f *fixture) refs(t *testing.T, repo string) string {
	t.Helper()
	return f.git(t, repo, nil, "for-each-ref", "--format=%(objectname) %(refname)")
}

// replays maps each source commit replayed on the target to its replay, read
// from the last line of the target's commit messages.
func (f *fixture) replays(t *testing.T) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, sha := range strings.Fields(f.git(t, f.pic, nil, "rev-list", "main")) {
		_, message := headerAndMessage(f.object(t, f.pic, "commit", sha))
		lines := strings.Split(strings.TrimSuffix(message, "\n"), "\n")
		if last := lines[len(lines)-1]; strings.HasPrefix(last, trailer) {
			got[strings.TrimPrefix(last, trailer)] = sha
		}
	}
	return got
}

// checkReplay fails the test unless replay is src re-signed: same tree,
// author and message, the trailer as last line, the operator as committer,
// the target counterparts as parents, and a good signature by the key.
func (f *fixture) checkReplay(t *testing.T, src, replay string, counterpart map[string]string) {
	t.Helper()
	if got, want := f.git(t, f.pic, nil, "rev-parse", replay+"^{tree}"), f.git(t, f.src, nil, "rev-parse", src+"^{tree}"); got != want {
		t.Errorf("replay %s of %s: tree %s, want %s", replay, src, got, want)
	}
	srcHeader, srcMessage := headerAndMessage(f.object(t, f.src, "commit", src))
	header, message := headerAndMessage(f.object(t, f.pic, "commit", replay))
	if got, want := headerLine(header, "author"), headerLine(srcHeader, "author"); got != want {
		t.Errorf("replay %s of %s: %q, want %q", replay, src, got, want)
	}
	if got := headerLine(header, "committer"); !strings.HasPrefix(got, "committer iterion test <"+operatorEmail+"> ") {
		t.Errorf("replay %s of %s: %q, want the operator", replay, src, got)
	}
	body := strings.TrimRight(srcMessage, "\n")
	line := trailer + src + "\n"
	if message != body+"\n"+line && message != body+"\n\n"+line {
		t.Errorf("replay %s of %s: message %q, want %q then the trailer line", replay, src, message, body)
	}
	var want []string
	for _, p := range strings.Fields(f.git(t, f.src, nil, "rev-list", "--parents", "-n1", src))[1:] {
		want = append(want, counterpart[p])
	}
	if got := strings.Fields(f.git(t, f.pic, nil, "rev-list", "--parents", "-n1", replay))[1:]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("replay %s of %s: parents %v, want %v", replay, src, got, want)
	}
	if got := f.signers(t, f.pic, "commit", replay); len(got) != 2 || got[1] != f.key {
		t.Errorf("replay %s of %s: signed by %v, want %s", replay, src, got, f.key)
	}
}

func TestDeliversReSignedReplays(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	before := f.refs(t, f.pic)

	dry := f.deliver(t, script(t), nil)
	dry.expect(t, 0)
	if !strings.Contains(dry.stdout, "dry run, nothing pushed") {
		t.Errorf("dry run stdout %q", dry.stdout)
	}
	if got := f.refs(t, f.pic); got != before {
		t.Fatalf("the dry run changed the target:\n%s\nwant\n%s", got, before)
	}

	f.deliver(t, script(t), nil, "--push").expect(t, 0)
	replays := f.replays(t)
	srcMain := f.git(t, f.src, nil, "rev-parse", "main")
	todo := strings.Fields(f.git(t, f.src, nil, "rev-list", "--reverse", f.c2+".."+srcMain))
	if len(todo) != 4 || len(replays) != 4 {
		t.Fatalf("replays %v for source commits %v, want 4", replays, todo)
	}
	counterpart := map[string]string{f.c2: f.c2}
	for s, r := range replays {
		counterpart[s] = r
	}
	for _, s := range todo {
		f.checkReplay(t, s, replays[s], counterpart)
	}
	if got, want := f.git(t, f.pic, nil, "rev-parse", "main"), replays[srcMain]; got != want {
		t.Errorf("target main %s, want the replay %s of the source tip", got, want)
	}
	c3 := f.git(t, f.src, nil, "rev-parse", "lw")
	if _, message := headerAndMessage(f.object(t, f.pic, "commit", replays[c3])); !strings.Contains(message, "\n---\nafter the rule\n\nCo-Authored-By: X <x@example.invalid>\n"+trailer) {
		t.Errorf("c3's replay message %q: the trailer must join its trailer block, after the rule", message)
	}

	if got, want := f.git(t, f.pic, nil, "rev-parse", "refs/tags/v1"), f.git(t, f.src, nil, "rev-parse", "refs/tags/v1"); got != want {
		t.Errorf("tag v1 %s, want the mirrored %s untouched", got, want)
	}
	if got := f.git(t, f.pic, nil, "cat-file", "-t", "refs/tags/lw"); got != "commit" {
		t.Errorf("tag lw is a %s, want a lightweight tag", got)
	}
	if got := f.git(t, f.pic, nil, "rev-parse", "refs/tags/lw"); got != replays[c3] {
		t.Errorf("tag lw on %s, want the replay %s", got, replays[c3])
	}
	v2 := f.git(t, f.pic, nil, "rev-parse", "refs/tags/v2")
	c4 := f.git(t, f.src, nil, "rev-parse", "v2^{commit}")
	header, message := headerAndMessage(f.object(t, f.pic, "tag", v2))
	if headerLine(header, "object") != "object "+replays[c4] || headerLine(header, "tag") != "tag v2" ||
		!strings.HasPrefix(headerLine(header, "tagger"), "tagger iterion test <"+operatorEmail+"> ") {
		t.Errorf("tag v2 header %q, want it on %s, tagged by the operator", header, replays[c4])
	}
	if !strings.HasPrefix(message, "release v2\n-----BEGIN PGP SIGNATURE-----") {
		t.Errorf("tag v2 message %q, want the source message then the signature", message)
	}
	if got := f.signers(t, f.pic, "tag", v2); len(got) != 2 || got[1] != f.key {
		t.Errorf("tag v2 signed by %v, want %s", got, f.key)
	}

	delivered := f.refs(t, f.pic)
	again := f.deliver(t, script(t), nil, "--push")
	again.expect(t, 0)
	if !strings.Contains(again.stdout, "nothing to deliver") || f.refs(t, f.pic) != delivered {
		t.Errorf("second delivery stdout %q changed the target or delivered again", again.stdout)
	}

	tip := f.git(t, f.pic, nil, "rev-parse", "main")
	c5 := f.commit(t, "c5", "subject five\n")
	f.git(t, f.dev, nil, "push", "-q", f.src, "main")
	f.deliver(t, script(t), nil, "--push").expect(t, 0)
	next := f.replays(t)
	if len(next) != 5 || next[c5] == "" {
		t.Fatalf("replays after c5 %v, want c5 added", next)
	}
	counterpart[c5] = next[c5]
	f.checkReplay(t, c5, next[c5], counterpart)
	if got := f.git(t, f.pic, nil, "rev-parse", next[c5]+"^"); got != tip {
		t.Errorf("c5's replay sits on %s, want the previous delivery %s", got, tip)
	}
}

func TestRefusesBeforePushing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, f *fixture) []string
		args  []string
		want  string
	}{
		{"rewritten", func(t *testing.T, f *fixture) []string {
			f.deliver(t, script(t), nil, "--push").expect(t, 0)
			f.git(t, f.dev, nil, "checkout", "-q", "--orphan", "fresh")
			f.commit(t, "fresh", "a new history\n")
			f.git(t, f.dev, nil, "push", "-q", "-f", f.src, "fresh:main")
			return nil
		}, nil, "the source history was rewritten"},
		{"foreign", func(t *testing.T, f *fixture) []string {
			f.git(t, f.dev, nil, "checkout", "-q", "-b", "foreign", f.c2)
			f.commit(t, "foreign", "pushed to the target by hand\n")
			f.git(t, f.dev, nil, "push", "-q", f.pic, "foreign:main")
			return nil
		}, nil, "is neither a replay nor a commit of origin/main"},
		{"committer", func(*testing.T, *fixture) []string {
			return []string{"GIT_COMMITTER_EMAIL=someone@iterion.invalid"}
		}, nil, "is not a user id of key"},
		{"tag-taken", func(t *testing.T, f *fixture) []string {
			f.git(t, f.dev, nil, "push", "-q", f.pic, f.c2+":refs/tags/v2")
			return nil
		}, nil, "tag v2 is on pic at"},
		{"no-key", func(t *testing.T, f *fixture) []string {
			f.git(t, f.op, nil, "config", "--unset", "user.signingkey")
			return nil
		}, nil, "no signing key"},
		{"unknown-key", func(*testing.T, *fixture) []string { return nil },
			[]string{"--key", strings.Repeat("0", 40)}, "no secret key matches"},
		{"ambiguous", func(t *testing.T, f *fixture) []string {
			f.commit(t, "amb", "quotes a replay\n\n"+trailer+strings.Repeat("a", 40)+"\n")
			f.git(t, f.dev, nil, "push", "-q", f.src, "main")
			return nil
		}, nil, "already ends with a GitHub-Commit line"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			env := c.setup(t, f)
			before := f.refs(t, f.pic)
			res := f.deliver(t, script(t), env, append([]string{"--push"}, c.args...)...)
			res.expect(t, 1)
			if !strings.Contains(res.stderr, c.want) {
				t.Errorf("stderr %q, want %q", res.stderr, c.want)
			}
			if got := f.refs(t, f.pic); got != before {
				t.Errorf("the refused delivery changed the target:\n%s\nwant\n%s", got, before)
			}
		})
	}
}

// Each mutant builds one part of the replay wrong and leaves the
// verification as it is: the verification must name that part and push
// nothing. The mutated text must occur exactly once in the script.
func TestVerifyCatchesMutants(t *testing.T) {
	t.Parallel()
	body, err := os.ReadFile(script(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ name, from, to, want string }{
		{"tree", `git commit-tree "$tree"`, `git commit-tree "$(git mktree </dev/null)"`, "tree differs"},
		{"author", `GIT_AUTHOR_DATE="$ts $tz"`, `GIT_AUTHOR_DATE="1000000000 +0000"`, "author line differs"},
		{"parents", `"$tree" "${pargs[@]}"`, `"$tree"`, "parents are not the target counterparts"},
		{"trailer", `msg="$m"$'\n\n'"$trailer: $c"$'\n'`, `msg="$m"$'\n\n'"$trailer: $G0"$'\n'`, "last line does not name"},
		{"message", `msg="$m"$'\n\n'"$trailer`, `msg="x$m"$'\n\n'"$trailer`, "message is not the source message"},
		{"committer", `GIT_AUTHOR_NAME=$name GIT_AUTHOR_EMAIL`, `GIT_COMMITTER_EMAIL=x@example.invalid GIT_AUTHOR_NAME=$name GIT_AUTHOR_EMAIL`, "committer is not"},
		{"unsigned", ` -S"$key" -F -`, ` -F -`, "signature does not verify"},
		{"other-key", `-S"$key" -F -`, `-S"$PICDELIVER_OTHER_KEY" -F -`, ", not by "},
		{"tip", `tip=${to_target[$S]}`, `tip=${new_list[0]}`, "does not hold origin/main's tree"},
		{"tag-object", `payload="object $want"`, `payload="object $P"`, "does not point at"},
		{"tag-name", `"tag $name"$'\n'"tagger`, `"tag x$name"$'\n'"tagger`, "carries another name"},
		{"tag-key", `"$gpg" -bsau "$key"`, `"$gpg" -bsau "$PICDELIVER_OTHER_KEY"`, ", not by "},
	} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			if n := strings.Count(string(body), m.from); n != 1 {
				t.Fatalf("the script holds %q %d times, want once: update the mutant", m.from, n)
			}
			f := newFixture(t)
			mutant := filepath.Join(f.root, "deliver.sh")
			if err := os.WriteFile(mutant, []byte(strings.Replace(string(body), m.from, m.to, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			before := f.refs(t, f.pic)
			res := f.deliver(t, mutant, []string{"PICDELIVER_OTHER_KEY=" + f.other}, "--push")
			res.expect(t, 1)
			if !strings.Contains(res.stderr, "verification failed, nothing pushed") || !strings.Contains(res.stderr, m.want) {
				t.Errorf("stderr %q, want the verification to name %q", res.stderr, m.want)
			}
			if got := f.refs(t, f.pic); got != before {
				t.Errorf("the mutant changed the target:\n%s\nwant\n%s", got, before)
			}
		})
	}
}
