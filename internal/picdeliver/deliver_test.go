package picdeliver

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/internal/testfs"
)

// scriptEnvVar names another copy of scripts/pic/deliver.sh to test, so that
// a mutant can be run against these cases without touching the tree.
const scriptEnvVar = "PICDELIVER_SCRIPT"

const (
	signersFile   = "scripts/ci/main-signers"
	releasersFile = "scripts/ci/release-signers"
	mainRef       = "refs/heads/main"
)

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
	if body, err := os.ReadFile(abs); err != nil || len(body) == 0 {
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

// fixture is GitHub (src), the PIC (pic) holding the history up to c1 and its
// release tag v1, the repository both were written from (dev), and the clone
// the operator delivers from (op).
type fixture struct {
	t                      *testing.T
	src, pic, dev, op, gpg string
	key                    string // the operator's key, the one main-signers lists
	email                  string // the committer's and the tagger's, when not the operator's
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	requireTools(t)
	root := t.TempDir()
	f := &fixture{t: t, src: filepath.Join(root, "src.git"), pic: filepath.Join(root, "pic.git"), dev: filepath.Join(root, "dev"), op: filepath.Join(root, "op")}
	f.gpg, f.key = gittest.OperatorKey(t)
	for _, dir := range []string{f.src, f.pic} {
		gittest.Run(t, root, "init", "-q", "--bare", "-b", "main", dir)
		for _, key := range []string{"gc.auto", "receive.autogc", "maintenance.auto"} {
			gittest.Run(t, dir, "config", key, "0")
		}
	}
	for _, dir := range []string{f.dev, f.op} {
		gittest.Run(t, root, "init", "-q", "-b", "main", dir)
		gittest.Run(t, dir, "config", "maintenance.auto", "false")
		gittest.Run(t, dir, "config", "gc.auto", "0")
		gittest.Run(t, dir, "remote", "add", "origin", f.src)
		gittest.Run(t, dir, "remote", "add", "pic", f.pic)
	}
	f.write(signersFile, "# The accepted keys.\n"+f.key+" the operator\n")
	f.write(releasersFile, "# Those of releases alone.\n")
	f.commit("c1", "-S"+f.key)
	f.tag("v1", "-s", "-u", f.key)
	f.publish()
	f.git(f.dev, "push", "-q", "pic", "main", "--tags")
	return f
}

func (f *fixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := gittest.Cmd(dir, args...)
	cmd.Env = append(cmd.Env, "GNUPGHOME="+f.gpg)
	if f.email != "" {
		cmd.Env = append(cmd.Env, "GIT_COMMITTER_EMAIL="+f.email)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) write(name, content string) {
	f.t.Helper()
	path := filepath.Join(f.dev, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// commit commits a file named name on dev's current branch and returns the
// commit. flags sign it, or not.
func (f *fixture) commit(name string, flags ...string) string {
	f.t.Helper()
	f.write(name, name+"\n")
	f.git(f.dev, "add", "-A")
	f.git(f.dev, append([]string{"commit", "-q", "-m", name}, flags...)...)
	return f.git(f.dev, "rev-parse", "HEAD")
}

func (f *fixture) tag(name string, flags ...string) string {
	f.t.Helper()
	f.git(f.dev, append([]string{"tag", "-m", name, name}, flags...)...)
	return f.git(f.dev, "rev-parse", "refs/tags/"+name)
}

// publish pushes dev's main and tags to GitHub.
func (f *fixture) publish() {
	f.t.Helper()
	f.git(f.dev, "push", "-q", "-f", "origin", "main", "--tags")
}

func (f *fixture) refs(repo string) string {
	f.t.Helper()
	return f.git(repo, "for-each-ref", "--format=%(objectname) %(refname)")
}

type result struct {
	stdout, stderr string
	code           int // -1 when a signal ended the script
}

func (f *fixture) deliver(env []string, args ...string) result {
	f.t.Helper()
	cmd := exec.Command("bash", append([]string{script(f.t)}, args...)...)
	cmd.Dir = f.op
	cmd.Env = append(append(gittest.Env(), "GNUPGHOME="+f.gpg), env...)
	var out, errs strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errs
	res := result{}
	if err := cmd.Run(); err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			f.t.Fatalf("run the script: %v", err)
		}
		res.code = exit.ExitCode()
	}
	res.stdout, res.stderr = out.String(), errs.String()
	return res
}

// same fails unless the PIC holds exactly GitHub's refs, ids included.
func (f *fixture) same(res result) {
	f.t.Helper()
	if res.code != 0 {
		f.t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.code, res.stdout, res.stderr)
	}
	if src, pic := f.refs(f.src), f.refs(f.pic); src != pic {
		f.t.Fatalf("the PIC holds\n%s\nand GitHub\n%s\nstdout: %s\nstderr: %s", pic, src, res.stdout, res.stderr)
	}
}

// refused runs a delivery that must exit 1, say why, and change nothing.
func (f *fixture) refused(why string, args ...string) {
	f.t.Helper()
	before := f.refs(f.pic)
	res := f.deliver(nil, append([]string{"--push"}, args...)...)
	if res.code != 1 || !strings.Contains(res.stderr, why) {
		f.t.Errorf("exit %d, want 1 and %q\nstdout: %s\nstderr: %s", res.code, why, res.stdout, res.stderr)
	}
	if after := f.refs(f.pic); after != before {
		f.t.Errorf("a refused delivery moved the PIC from\n%s\nto\n%s", before, after)
	}
}

func TestDeliversTheSameCommitsAndTags(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	c1 := f.git(f.dev, "rev-parse", "HEAD")
	f.commit("c2", "-S"+f.key)
	f.git(f.dev, "switch", "-q", "-c", "side", c1)
	f.commit("s1", "-S"+f.key)
	f.git(f.dev, "switch", "-q", "main")
	f.git(f.dev, "merge", "-q", "--no-ff", "-S"+f.key, "-m", "merge", "side")
	f.tag("v2", "-s", "-u", f.key)
	// A release line's tag brings commits main does not hold.
	f.git(f.dev, "switch", "-q", "-c", "release/1", c1)
	f.commit("r1", "-S"+f.key)
	f.tag("v1.1", "-s", "-u", f.key)
	// A marker of the release workflow, which no key signs.
	f.tag("releaseflow-done-v2", "-a")
	f.git(f.dev, "switch", "-q", "main")
	f.publish()

	before := f.refs(f.pic)
	dry := f.deliver(nil)
	if dry.code != 0 || strings.Contains(dry.stdout, "delivered") || !strings.Contains(dry.stdout, "4 commit(s) and 3 tag object(s)") || f.refs(f.pic) != before {
		t.Fatalf("a dry run: exit %d, the PIC holds\n%s\nstdout: %s\nstderr: %s", dry.code, f.refs(f.pic), dry.stdout, dry.stderr)
	}
	f.same(f.deliver(nil, "--push"))
	// git itself follows the push in the PIC's remote-tracking branch.
	if refs := f.git(f.op, "for-each-ref", "--format=%(refname)"); refs != "refs/remotes/pic/main" {
		t.Errorf("a delivery wrote refs in the operator's clone:\n%s", refs)
	}

	again := f.deliver(nil, "--push")
	f.same(again)
	if !strings.Contains(again.stdout, "nothing to deliver") {
		t.Errorf("a second delivery says %q, want nothing to deliver", again.stdout)
	}

	// A tag alone, on a commit the PIC holds, which a subkey of the key signs.
	gittest.GPG(t, f.gpg, "--quick-add-key", f.key, "rsa3072", "sign", "never")
	v3 := f.tag("v3", "-s", "-u", f.key)
	if raw := gittest.Run(t, f.dev, "cat-file", "tag", v3); !strings.Contains(raw, "SIGNATURE") {
		t.Fatalf("v3 is not signed:\n%s", raw)
	}
	f.publish()
	f.same(f.deliver(nil, "--push"))

	// A tag only the PIC holds is said, and stays.
	f.git(f.pic, "tag", "theirs", "main")
	if res := f.deliver(nil, "--push"); res.code != 0 || !strings.Contains(res.stderr, "the PIC holds 1 tag(s) GitHub does not") {
		t.Errorf("exit %d, want 0 and the PIC's own tag named\nstderr: %s", res.code, res.stderr)
	}
	f.git(f.pic, "rev-parse", "refs/tags/theirs")
}

// releaser makes CI's key, which main lists for releases alone, and has it
// commit and tag from now on.
func (f *fixture) releaser() string {
	f.t.Helper()
	const email = "release@iterion.invalid"
	key := gittest.NewSigningKey(f.t, f.gpg, "iterion release <"+email+">")
	f.write(releasersFile, "# Those of releases alone.\n"+key+" iterion release\n")
	f.commit("the release key", "-S"+f.key)
	f.email = email
	return key
}

// TestDeliversTheReleasesCISigns: a release commit and its tag under the
// release key, whether the tag comes along or not.
func TestDeliversTheReleasesCISigns(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--push"}, {"--push", "--no-tags"}} {
		f := newFixture(t)
		key := f.releaser()
		release := f.commit("chore: release v1.2.0", "-S"+key)
		f.tag("v1.2.0", "-s", "-u", key)
		f.email = ""
		f.commit("c3", "-S"+f.key)
		f.publish()
		res := f.deliver(nil, args...)
		if res.code != 0 || f.git(f.pic, "rev-parse", "main~1") != release {
			t.Errorf("%v: exit %d, the PIC's main is %s\nstdout: %s\nstderr: %s", args, res.code, f.git(f.pic, "log", "--oneline", "main"), res.stdout, res.stderr)
		}
		if len(args) == 1 {
			f.same(res)
		}
	}
}

// TestDeliversARetractedRelease: docs/merge-policy.md's retraction deletes the
// tag and leaves the commit on main and the marker on the tag object.
func TestDeliversARetractedRelease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	key := f.releaser()
	f.commit("chore: release v1.2.0", "-S"+key)
	f.git(f.dev, "update-ref", "refs/tags/releaseflow-retracted-v1.2.0", f.tag("v1.2.0", "-s", "-u", key))
	f.git(f.dev, "tag", "-d", "v1.2.0")
	f.publish()
	f.same(f.deliver(nil, "--push"))
}

// TestAMarkerNeverHidesTheTag: anybody may write a marker, on anything; the
// release whose tag stands is read by its tag.
func TestAMarkerNeverHidesTheTag(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	key := f.releaser()
	f.commit("chore: release v1.2.0", "-S"+key)
	f.tag("v1.2.0", "-s", "-u", key)
	f.git(f.dev, "update-ref", "refs/tags/releaseflow-retracted-v1.2.0", "main~1")
	f.publish()
	f.same(f.deliver(nil, "--push"))
}

func TestRefusesWhatThePICCannotVerify(t *testing.T) {
	t.Parallel()
	const stranger = "stranger <stranger@iterion.invalid>"
	for _, tc := range []struct {
		name, why string
		change    func(f *fixture)
	}{
		{"unsigned commit", ": not signed", func(f *fixture) { f.commit("c2") }},
		{"unsigned commit under a signed one", ": not signed", func(f *fixture) {
			f.commit("c2")
			f.commit("c3", "-S"+f.key)
		}},
		{"commit of a merged side", ": not signed", func(f *fixture) {
			f.git(f.dev, "switch", "-q", "-c", "side")
			f.commit("s1")
			f.git(f.dev, "switch", "-q", "main")
			f.commit("c2", "-S"+f.key)
			f.git(f.dev, "merge", "-q", "--no-ff", "-S"+f.key, "-m", "merge", "side")
		}},
		{"commit under a release line's tag", ": not signed", func(f *fixture) {
			f.git(f.dev, "switch", "-q", "-c", "release/1")
			f.commit("r1")
			f.tag("v1.1", "-s", "-u", f.key)
			f.git(f.dev, "switch", "-q", "main")
		}},
		{"commit by a key nobody listed", "which " + signersFile + " does not list", func(f *fixture) {
			f.commit("c2", "-S"+gittest.NewSigningKey(f.t, f.gpg, stranger))
		}},
		{"commit by the release key", "a key for releases alone, and no release tag names it", func(f *fixture) {
			f.commit("c2", "-S"+f.releaser())
		}},
		{"commit by the release key that a release tag names", "a key for releases alone, and no release tag names it", func(f *fixture) {
			key := f.releaser()
			f.commit("c2", "-S"+key)
			f.tag("v1.2.0", "-s", "-u", key)
		}},
		{"release commit by the release key with no tag", "a key for releases alone, and no release tag names it", func(f *fixture) {
			f.commit("chore: release v1.2.0", "-S"+f.releaser())
		}},
		{"release commit by the release key, a bare marker on it", "a key for releases alone, and no release tag names it", func(f *fixture) {
			f.git(f.dev, "update-ref", "refs/tags/releaseflow-retracted-v1.2.0", f.commit("chore: release v1.2.0", "-S"+f.releaser()))
		}},
		{"release commit by the release key, a marker on an unsigned tag", "a key for releases alone, and no release tag names it", func(f *fixture) {
			f.commit("chore: release v1.2.0", "-S"+f.releaser())
			f.git(f.dev, "update-ref", "refs/tags/releaseflow-retracted-v1.2.0", f.tag("v1.2.0", "-a"))
			f.git(f.dev, "tag", "-d", "v1.2.0")
		}},
		{"release commit by the release key, a marker on another version's tag", "a key for releases alone, and no release tag names it", func(f *fixture) {
			key := f.releaser()
			f.commit("chore: release v1.2.0", "-S"+key)
			f.git(f.dev, "update-ref", "refs/tags/releaseflow-retracted-v1.2.0", f.tag("v1.3.0", "-s", "-u", key))
			f.git(f.dev, "tag", "-d", "v1.3.0")
		}},
		{"release commit by the release key, its tag on another", "a key for releases alone, and no release tag names it", func(f *fixture) {
			key := f.releaser()
			f.tag("v1.2.0", "-s", "-u", key)
			f.commit("chore: release v1.2.0", "-S"+key)
		}},
		{"release commit by the release key, another version's tag on it", "a key for releases alone, and no release tag names it", func(f *fixture) {
			key := f.releaser()
			f.commit("chore: release v1.2.0", "-S"+key)
			f.tag("v1.3.0", "-s", "-u", key)
		}},
		{"commit by a key the keyring lacks", "signed by a key this keyring lacks", func(f *fixture) {
			away := gittest.GPGHome(f.t)
			key := gittest.NewSigningKey(f.t, away, stranger)
			home := f.gpg
			f.gpg = away
			f.commit("c2", "-S"+key)
			f.gpg = home
		}},
		{"key listed by the delivered commit's child only", "which " + signersFile + " does not list", func(f *fixture) {
			// The list is read at the main delivered, never in the worktree.
			key := gittest.NewSigningKey(f.t, f.gpg, stranger)
			f.commit("c2", "-S"+key)
			f.publish()
			f.write(signersFile, f.key+"\n"+key+"\n")
			mustCopy(f.t, filepath.Join(f.dev, signersFile), filepath.Join(f.op, signersFile))
		}},
		{"email the key does not name", "has no valid user id for other@iterion.invalid", func(f *fixture) {
			f.email = "other@iterion.invalid"
			f.commit("c2", "-S"+f.key)
		}},
		{"email the key's user id only contains", "has no valid user id for est@iterion.invalid", func(f *fixture) {
			f.email = "est@iterion.invalid"
			f.commit("c2", "-S"+f.key)
		}},
		{"email the key does not name, read after one it names", "has no valid user id for other@iterion.invalid", func(f *fixture) {
			// The script reads commits by ascending id.
			good := f.commit("c2", "-S"+f.key)
			f.email = "other@iterion.invalid"
			for i := 0; f.commit(fmt.Sprintf("d%d", i), "-S"+f.key) < good; i++ {
				f.git(f.dev, "reset", "-q", "--hard", good)
			}
		}},
		{"unsigned commit the clone replaces by a signed one", ": not signed", func(f *fixture) {
			signed := f.commit("c2", "-S"+f.key)
			f.git(f.dev, "commit", "-q", "--amend", "--no-gpg-sign", "-m", "c2")
			unsigned := f.git(f.dev, "rev-parse", "HEAD")
			f.git(f.op, "fetch", "-q", f.dev, "main")
			f.git(f.dev, "branch", "signed", signed)
			f.git(f.op, "fetch", "-q", f.dev, "signed")
			f.git(f.op, "replace", unsigned, signed)
		}},
		{"commit whose email is a revoked user id", "has no valid user id for old@iterion.invalid", func(f *fixture) {
			gittest.GPG(f.t, f.gpg, "--quick-add-uid", f.key, "iterion test <old@iterion.invalid>")
			gittest.GPG(f.t, f.gpg, "--quick-revoke-uid", f.key, "iterion test <old@iterion.invalid>")
			f.email = "old@iterion.invalid"
			f.commit("c2", "-S"+f.key)
		}},
		{"commit by a key expired since", "does not verify (git reads it as Y)", func(f *fixture) {
			f.commit("c2", "-S"+f.key)
			f.expire()
		}},
		{"release tag by a key expired since", "refs/tags/v2: its signature does not verify", func(f *fixture) {
			f.tag("v2", "-s", "-u", f.key)
			f.expire()
		}},
		{"release tag of another's name", "refs/tags/v2: its tag object is signed as v1", func(f *fixture) {
			f.git(f.dev, "update-ref", "refs/tags/v2", "refs/tags/v1")
		}},
		{"unsigned commit under a tag the PIC holds", ": not signed", func(f *fixture) {
			f.commit("c2")
			f.tag("held", "-a")
			f.git(f.dev, "push", "-q", "pic", "refs/tags/held")
			f.git(f.op, "fetch", "-q", f.dev, "refs/tags/held:refs/tags/held")
			f.commit("c3", "-S"+f.key)
		}},
		{"unsigned release tag", "refs/tags/v2: not signed", func(f *fixture) { f.tag("v2", "-a") }},
		{"lightweight release tag", "refs/tags/v2: not signed", func(f *fixture) { f.git(f.dev, "tag", "v2") }},
		{"release tag by a key nobody listed", "refs/tags/v2: signed by", func(f *fixture) {
			f.tag("v2", "-s", "-u", gittest.NewSigningKey(f.t, f.gpg, stranger))
		}},
		{"release tag by a key the keyring lacks", "refs/tags/v2: signed by a key this keyring lacks", func(f *fixture) {
			away := gittest.GPGHome(f.t)
			key := gittest.NewSigningKey(f.t, away, stranger)
			home := f.gpg
			f.gpg = away
			f.tag("v2", "-s", "-u", key)
			f.gpg = home
		}},
		{"release tag whose email the key does not name", "refs/tags/v2: the key", func(f *fixture) {
			f.email = "other@iterion.invalid"
			f.tag("v2", "-s", "-u", f.key)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.change(f)
			f.publish()
			f.refused(tc.why)
			// The operator may deliver it all the same, and is told what it is.
			res := f.deliver(nil, "--push", "--allow-unverified")
			f.same(res)
			if !strings.Contains(res.stderr, tc.why) {
				t.Errorf("--allow-unverified does not name the reason %q: %s", tc.why, res.stderr)
			}
		})
	}
}

// expire makes the operator's key expired by the time it returns.
func (f *fixture) expire() {
	f.t.Helper()
	gittest.GPG(f.t, f.gpg, "--quick-set-expire", f.key, "seconds=1")
	for range 100 {
		if strings.Contains(gittest.GPG(f.t, f.gpg, "--with-colons", "--list-keys", f.key), "pub:e:") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	f.t.Fatal("the key never expired")
}

// TestNamesEverythingTheOperatorAccepts: a refusal shows ten objects, a
// delivery made all the same names each one.
func TestNamesEverythingTheOperatorAccepts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var unsigned []string
	for i := range 12 {
		unsigned = append(unsigned, f.commit(fmt.Sprintf("c%d", i+2)))
	}
	f.publish()
	f.refused("12 object(s) the PIC cannot verify")
	res := f.deliver(nil, "--push", "--allow-unverified")
	f.same(res)
	for _, sha := range unsigned {
		if !strings.Contains(res.stderr, sha+": not signed") {
			t.Errorf("%s was delivered unnamed:\n%s", sha, res.stderr)
		}
	}
}

// The public key is enough to deliver: neither a secret key nor a trust in
// it, which the machine that signs has both of.
func TestDeliversWithThePublicKeyAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.commit("c2", "-S"+f.key)
	f.tag("v2", "-s", "-u", f.key)
	f.publish()
	public := filepath.Join(t.TempDir(), "key.asc")
	gittest.GPG(t, f.gpg, "--armor", "--output", public, "--export", f.key)
	f.gpg = gittest.GPGHome(t)
	gittest.GPG(t, f.gpg, "--import", public)
	if got := f.git(f.dev, "log", "-1", "--format=%G?"); got != "U" {
		t.Fatalf("git reads the commit as %s, want U: a key of unknown trust", got)
	}
	f.same(f.deliver(nil, "--push"))
}

// The release workflow deletes a pending marker, and creates it again on
// another base when a cut goes stale: it stays off the PIC.
func TestPendingMarkersNeverTravel(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const marker = "releaseflow-pending-v2"
	for _, name := range []string{"c2", "c3"} {
		c := f.commit(name, "-S"+f.key)
		f.git(f.dev, "tag", "-f", marker)
		f.publish()
		res := f.deliver(nil, "--push")
		if refs := f.refs(f.pic); res.code != 0 || strings.Contains(refs, marker) || !strings.Contains(refs, c+" "+mainRef) {
			t.Fatalf("exit %d, the PIC holds\n%s\nstderr: %s", res.code, refs, res.stderr)
		}
	}
	// One the PIC holds all the same refuses nothing.
	f.git(f.dev, "push", "-q", "pic", "refs/tags/"+marker)
	f.git(f.dev, "tag", "-f", marker, "HEAD~")
	f.publish()
	if res := f.deliver(nil, "--push"); res.code != 0 || res.stderr != "" {
		t.Errorf("exit %d: %s", res.code, res.stderr)
	}
}

// A commit the operator delivered all the same is not refused again under the
// next tag of its line.
func TestWhatThePICHoldsUnderATagIsNotReadAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.git(f.dev, "switch", "-q", "-c", "release/1")
	f.commit("r1")
	f.tag("v1.1", "-s", "-u", f.key)
	f.git(f.dev, "switch", "-q", "main")
	f.publish()
	f.same(f.deliver(nil, "--push", "--allow-unverified"))
	f.git(f.dev, "switch", "-q", "release/1")
	f.commit("r2", "-S"+f.key)
	f.tag("v1.2", "-s", "-u", f.key)
	f.git(f.dev, "switch", "-q", "main")
	f.publish()
	f.same(f.deliver(nil, "--push"))
}

// A release tag as long as anyone may write one is read like the others.
func TestReadsALongTag(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	notes := filepath.Join(t.TempDir(), "notes")
	if err := os.WriteFile(notes, []byte("notes\n\ntag v9\n"+strings.Repeat("a line of the release's notes\n", 8000)), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.dev, "tag", "-s", "-u", f.key, "-F", notes, "v2")
	f.publish()
	f.same(f.deliver(nil, "--push"))
}

func mustCopy(t *testing.T, from, to string) {
	t.Helper()
	body, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A delivery only adds: whatever the PIC holds that GitHub does not hold
// under the same id stops it, --allow-unverified or not.
func TestNeverRewritesThePIC(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, why string
		change    func(f *fixture)
	}{
		{"a commit pushed to the PIC", "is not in the history of GitHub's main", func(f *fixture) {
			f.commit("p1", "-S"+f.key)
			f.git(f.dev, "push", "-q", "pic", "main")
			f.git(f.dev, "reset", "-q", "--hard", "HEAD~")
			f.commit("c2", "-S"+f.key)
			f.publish()
		}},
		{"GitHub's main moved back", "is not in the history of GitHub's main", func(f *fixture) {
			f.commit("c2", "-S"+f.key)
			f.git(f.dev, "push", "-q", "pic", "main")
			f.git(f.op, "fetch", "-q", "pic", "main")
		}},
		{"a tag on another object", "tag(s) name another object on each forge", func(f *fixture) {
			f.commit("c2", "-S"+f.key)
			f.git(f.dev, "tag", "-f", "-s", "-u", f.key, "-m", "v1 again", "v1")
			f.publish()
		}},
		{"a shallow clone", "this clone is shallow", func(f *fixture) {
			f.commit("c2", "-S"+f.key)
			f.publish()
			f.git(f.op, "fetch", "-q", "--depth=1", "origin", "main")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.change(f)
			f.refused(tc.why)
			f.refused(tc.why, "--allow-unverified")
		})
	}
}

func TestNoTagsDeliversMainAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	v1 := f.git(f.pic, "rev-parse", "refs/tags/v1")
	c2 := f.commit("c2", "-S"+f.key)
	f.git(f.dev, "tag", "-f", "-s", "-u", f.key, "-m", "v1 again", "v1")
	f.tag("v2", "-a")
	f.publish()
	res := f.deliver(nil, "--push", "--no-tags")
	if want := c2 + " " + mainRef + "\n" + v1 + " refs/tags/v1"; res.code != 0 || f.refs(f.pic) != want {
		t.Fatalf("exit %d, the PIC holds\n%s\nwant\n%s\nstdout: %s\nstderr: %s", res.code, f.refs(f.pic), want, res.stdout, res.stderr)
	}
}

// What the operator's clone calls main, v2 or origin/main never travels.
func TestLocalRefsTakeNoPart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.git(f.op, "fetch", "-q", "origin", "main")
	f.git(f.op, "commit", "-q", "--allow-empty", "-m", "local work")
	for _, ref := range []string{"refs/tags/v2", "refs/tags/main", "refs/tags/origin/main", "refs/remotes/origin/main", "refs/heads/" + mainRef} {
		f.git(f.op, "update-ref", ref, "HEAD")
	}
	f.commit("c2", "-S"+f.key)
	f.tag("v2", "-s", "-u", f.key)
	f.publish()
	// A local tag on a commit that travels, which push.followTags would send.
	f.git(f.op, "config", "push.followTags", "true")
	f.git(f.op, "tag", "-a", "-m", "mine", "mine", "FETCH_HEAD")
	// A branch that ends like main is not main.
	f.git(f.dev, "push", "-q", "origin", "HEAD~:refs/heads/x/"+mainRef)
	res := f.deliver(nil, "--push")
	f.git(f.src, "update-ref", "-d", "refs/heads/x/"+mainRef)
	f.same(res)
}

// The operator's own git settings change nothing of a delivery.
func TestOperatorConfigTakesNoPart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, kv := range [][2]string{
		{"remote.origin.tagOpt", "--tags"}, {"log.showSignature", "true"}, {"gpg.minTrustLevel", "ultimate"},
		{"tag.gpgSign", "true"}, {"fetch.prune", "true"}, {"log.date", "relative"}, {"format.pretty", "oneline"},
		{"hook.mine.event", "pre-push"}, {"hook.mine.command", "echo no >&2; exit 1 #"},
	} {
		f.git(f.op, "config", kv[0], kv[1])
	}
	hook(t, filepath.Join(f.op, ".git"), "pre-push", "echo no >&2; exit 1")
	f.commit("c2", "-S"+f.key)
	f.tag("v2", "-s", "-u", f.key)
	f.publish()
	f.same(f.deliver(nil, "--push"))
	if tags := f.git(f.op, "tag"); tags != "" {
		t.Errorf("a delivery wrote tags in the operator's clone:\n%s", tags)
	}
}

// The PIC refuses one tag: main does not move without it.
func TestTheDeliveryIsWhole(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	hook(t, f.pic, "update", `[ "$1" != refs/tags/v2 ] || { echo "protected tag"; exit 1; }`)
	c2 := f.commit("c2", "-S"+f.key)
	f.tag("v2", "-s", "-u", f.key)
	f.publish()
	f.refused("the PIC does not hold the delivery")
	if res := f.deliver(nil, "--push", "--no-tags"); res.code != 0 || f.git(f.pic, "rev-parse", mainRef) != c2 {
		t.Errorf("--no-tags: exit %d, the PIC's main is %s, want %s\nstderr: %s", res.code, f.git(f.pic, "rev-parse", mainRef), c2, res.stderr)
	}
}

func hook(t *testing.T, repo, name, body string) {
	t.Helper()
	path := filepath.Join(repo, "hooks", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	testfs.WriteExecutable(t, path, []byte("#!/bin/sh\n"+body+"\n"))
}

// git's exit code is not the outcome of a push: the PIC's refs are. bend runs
// before a git call whose arguments hold when, and leaves a line in bent.
func TestTheOutcomeIsReadOnThePIC(t *testing.T) {
	t.Parallel()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	const (
		lost    = `"$git" "$@"; exit 128`
		nothing = `exit 0`
		push    = `*" push "*`
		read    = `"ls-remote --refs pic "*`
	)
	commit := func(f *fixture) { f.commit("c2", "-S"+f.key) }
	tag := func(f *fixture) { f.tag("v2", "-s", "-u", f.key) }
	for _, tc := range []struct {
		name, when, bend string
		change           func(f *fixture)
		took             bool   // the PIC holds the delivery
		refused          string // "" when it is said delivered
		signaled         bool
	}{
		{"the connection drops after the PIC took main", push, lost, commit, true, "", false},
		{"the connection drops after the PIC took a tag", push, lost, tag, true, "", false},
		{"git exits 0 and the PIC did not take main", push, nothing, commit, false, "the PIC does not hold the delivery", false},
		{"git exits 0 and the PIC did not take a tag", push, nothing, tag, false, "the PIC does not hold the delivery", false},
		{"the PIC cannot be read back", read, `[ "$(grep -c . "$bent")" != 2 ] || { echo "fatal: no route" >&2; exit 128; }`, commit, true, "whether it holds the delivery is not known", false},
		{"git does not list every commit it was given", `"log "*`, `"$git" "$@" | tail -n +2; exit 0`, commit, false, "git read 0 of 1 commits", false},
		{"the operator stops it while the PIC answers", push, `"$git" "$@"; kill -TERM $PPID; exit 0`, commit, true, "stopped by a signal; the push was sent", true},
		{"a command of the script fails", `"rev-list "*`, `echo "fatal: bad object" >&2; exit 128`, commit, false, "stopped on a command that failed (exit 128)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			bin := t.TempDir()
			bent := filepath.Join(bin, "bent")
			testfs.WriteExecutable(t, filepath.Join(bin, "git"), []byte("#!/usr/bin/env bash\ngit="+git+" bent="+bent+"\nif [[ $* == "+tc.when+" ]]; then echo \"$*\" >>\"$bent\"; "+tc.bend+"\nfi\nexec \"$git\" \"$@\"\n"))
			tc.change(f)
			f.publish()
			before := f.refs(f.pic)
			res := f.deliver([]string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}, "--push")
			if _, err := os.Stat(bent); err != nil {
				t.Fatalf("no git call was bent: %v", err)
			}
			if tc.took != (f.refs(f.pic) == f.refs(f.src)) || !tc.took && f.refs(f.pic) != before {
				t.Fatalf("took=%v, and the PIC holds\n%s", tc.took, f.refs(f.pic))
			}
			want := 1
			if tc.signaled {
				want = -1
			}
			if tc.refused == "" {
				f.same(res)
			} else if res.code != want || !strings.Contains(res.stderr, tc.refused) || strings.Contains(res.stdout, "delivered") {
				t.Errorf("exit %d, want %d and %q\nstdout: %s\nstderr: %s", res.code, want, tc.refused, res.stdout, res.stderr)
			}
		})
	}
}

func TestRefusesAnUnknownArgument(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	clone := f.op
	f.op = t.TempDir()
	if res := f.deliver(nil); res.code != 1 || !strings.Contains(res.stderr, "run this in a clone of the repository") {
		t.Errorf("outside a clone: exit %d: %s", res.code, res.stderr)
	}
	f.op = clone
	if res := f.deliver(nil, "--force"); res.code != 2 || !strings.Contains(res.stderr, "unknown argument --force") {
		t.Errorf("exit %d, want 2: %s", res.code, res.stderr)
	}
}

// The program git verifies with is the one that knows the keys.
func TestReadsUserIDsWithGitsOwnProgram(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.commit("c2", "-S"+f.key)
	f.publish()
	home := t.TempDir()
	testfs.WriteExecutable(t, filepath.Join(home, "g"), []byte("#!/bin/sh\nGNUPGHOME="+f.gpg+" exec gpg \"$@\"\n"))
	// Under either name, git runs the last one its configuration gives.
	f.git(f.op, "config", "gpg.openpgp.program", filepath.Join(home, "none"))
	f.git(f.op, "config", "gpg.program", filepath.Join(home, "g"))
	res := f.deliver([]string{"GNUPGHOME=" + gittest.GPGHome(t)}, "--push")
	f.same(res)
}
