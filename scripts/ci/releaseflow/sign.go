package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// CI signs the releases it cuts, under a key of its own: version.yml's sign
// job runs `releaseflow sign`, which lands each cut that waits the way the
// operator's `land` does. The key is the environment's, never the operator's,
// and what it signs is a release or nothing (releaseSignersPath).

// releaseSignersPath lists the OpenPGP keys whose signature makes a release's
// commit and its tag, and no other commit of main: land.sh accepts
// main-signers' alone, and the PIC's delivery refuses one of these on any
// commit but a release's.
const releaseSignersPath = "scripts/ci/release-signers"

// releaseKeyEnv carries the armored private key, in the sign step alone.
const releaseKeyEnv = "RELEASE_SIGNING_KEY"

// errStale is a cut whose line moved past its base: it can no longer land.
var errStale = errors.New("the cut is stale")

// takeEnv reads a secret out of the environment: no git, script or other child
// this program starts inherits it.
func takeEnv(name string) (string, error) {
	v := os.Getenv(name)
	return v, os.Unsetenv(name)
}

// basicAuth is the http.extraheader value git reaches GitHub with under token.
func basicAuth(token string) string {
	return "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
}

// sign lands every cut that waits, under key. Without one, the cut waits for
// the operator's own command. A cut main moved past is no failure: the next
// run drops it, and a release is cut again.
func (f *flow) sign(ctx context.Context, key string) (err error) {
	if key == "" {
		f.say("::notice::the environment holds no %s: a cut waits for the operator's signature ("+landingCut+")", releaseKeyEnv)
		return nil
	}
	forget, err := f.holdReleaseKey(key)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, forget()) }()
	markers, err := f.gh.MatchingRefs(ctx, pendingPrefix)
	if err != nil {
		return err
	}
	slices.SortFunc(markers, func(a, b namedRef) int { return strings.Compare(a.Ref, b.Ref) })
	var stuck []error
	waiting := 0
	for _, m := range markers {
		version, ok := pendingVersion(m)
		if !ok {
			continue
		}
		waiting++
		if err := f.signPending(ctx, version, m.Object.SHA); errors.Is(err, errStale) {
			f.say("::notice::%v", err)
		} else if err != nil {
			f.say("::error::v%s is not released: %v — \"Re-run failed jobs\", or the next release run, tries it again; never \"Re-run all jobs\", which deletes the intent it is proven by", version, err)
			stuck = append(stuck, fmt.Errorf("v%s: %w", version, err))
		}
	}
	if waiting == 0 {
		f.say("no release waits for its signature")
	}
	return errors.Join(stuck...)
}

// signPending lands version's cut, or finishes the release when it landed
// already. A marker with neither is the next reconcile's to judge.
func (f *flow) signPending(ctx context.Context, version, base string) error {
	lines, err := f.releaseLines(ctx, version)
	if err != nil {
		return err
	}
	if waits, err := f.waits(ctx, version, base, lines); err != nil {
		return err
	} else if !waits {
		if _, found, err := f.landed(ctx, version, base); err != nil {
			return err
		} else if !found {
			f.say("::notice::v%s is pending on %s with no cut that can land: the next release run judges it", version, base)
			return nil
		}
	}
	return f.landPending(ctx, version, base)
}

// keyIdentity is a user id naming a person and one email.
var keyIdentity = regexp.MustCompile(`^([^<>\\]+) <([^<>\s\\]+)>$`)

// holdReleaseKey makes key the one git signs with in this checkout, and its
// user id the committer: a forge verifies a commit whose committer its key
// names. The keyring is a directory of its own, which forget deletes. A key
// main does not list for releases is refused before it signs anything.
func (f *flow) holdReleaseKey(key string) (_ func() error, err error) {
	home, err := os.MkdirTemp("", "release-key-")
	if err != nil {
		return nil, err
	}
	env := f.git.env
	if env == nil {
		env = os.Environ()
	}
	env = append(slices.Clone(env), "GNUPGHOME="+home)
	forget := func() error {
		kill := exec.Command("gpgconf", "--kill", "all")
		kill.Env = env
		_ = kill.Run() // an agent that never started is no failure
		return os.RemoveAll(home)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, forget())
		}
	}()
	if err := os.WriteFile(filepath.Join(home, "gpg.conf"), []byte("personal-digest-preferences SHA512\n"), 0o600); err != nil {
		return nil, err
	}
	gpg := func(stdin string, args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		cmd := exec.Command("gpg", append([]string{"--batch", "--no-tty"}, args...)...) // #nosec G204 -- fixed arguments
		cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, strings.NewReader(stdin), &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("gpg %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return stdout.String(), nil
	}
	if _, err := gpg(key, "--import"); err != nil {
		return nil, fmt.Errorf("%s holds no key gpg imports: %w", releaseKeyEnv, err)
	}
	listed, err := gpg("", "--with-colons", "--list-secret-keys")
	if err != nil {
		return nil, err
	}
	var primaries, uids []string
	primary := false
	for _, line := range strings.Split(listed, "\n") {
		c := strings.Split(line, ":")
		switch {
		case c[0] == "sec" || c[0] == "ssb":
			primary = c[0] == "sec"
			if primary && len(c) > 1 && (c[1] == "e" || c[1] == "r") {
				return nil, fmt.Errorf("the key of %s expired or was revoked: ADR-197 says how to replace it, and until then the operator signs ("+landingCut+")", releaseKeyEnv)
			}
		case len(c) > 9 && c[0] == "fpr" && primary:
			primaries = append(primaries, c[9])
		case len(c) > 9 && c[0] == "uid" && c[1] != "r" && c[1] != "e":
			uids = append(uids, c[9])
		}
	}
	if len(primaries) != 1 || len(uids) != 1 {
		return nil, fmt.Errorf("%s holds %d keys under %d user ids, want one under one", releaseKeyEnv, len(primaries), len(uids))
	}
	who := keyIdentity.FindStringSubmatch(uids[0])
	if who == nil {
		return nil, fmt.Errorf("the user id of %s's key is %q, want a name and an <email>", releaseKeyEnv, uids[0])
	}
	releases, err := f.signersAt(releaseSignersPath)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(releases, primaries[0]) {
		return nil, fmt.Errorf("main's %s does not list %s, the key of %s", releaseSignersPath, primaries[0], releaseKeyEnv)
	}
	// The primary key itself (!): GitHub reports the id of the key that signed.
	for _, kv := range [][2]string{{"user.name", who[1]}, {"user.email", who[2]}, {"user.signingkey", primaries[0] + "!"}, {"gpg.format", "openpgp"}} {
		if _, err := f.git.run("config", "--local", kv[0], kv[1]); err != nil {
			return nil, err
		}
	}
	f.git.env = env
	f.say("signing as %s <%s>, key %s", who[1], who[2], primaries[0])
	return forget, nil
}

// signJob is the operator of the sign job: version.yml's concurrency group
// keeps every other release run out, and the push goes with the release app's
// token, the one main's ruleset lets through.
func signJob(token string) *operator {
	return &operator{ci: true, auth: basicAuth(token), lock: filepath.Join(os.TempDir(), "iterion-release-sign.lock"), lockWait: 2 * time.Minute, settle: 2 * time.Second, answer: 10 * time.Second}
}
