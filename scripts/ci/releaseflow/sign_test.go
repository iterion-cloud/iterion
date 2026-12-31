package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/internal/testfs"
)

// ciKey is the release key made for this test binary.
var ciKey struct {
	once                sync.Once
	fpr, secret, public string
}

const releaseIdentity = "iterion release <release@iterion.invalid>"

// signingWorld is a world whose main lists a release key, CI's, beside the
// operator's, and whose GitHub knows both.
type signingWorld struct {
	*signedWorld
	release string // the release key's fingerprint
	secret  string // the key as the environment's secret holds it
	tmp     string // where the job makes its keyring
}

func newSigningWorld(t *testing.T) *signingWorld {
	t.Helper()
	w := &signingWorld{signedWorld: newSignedWorld(t)}
	ciKey.once.Do(func() {
		home := gittest.GPGHome(t)
		ciKey.fpr = gittest.NewSigningKey(t, home, releaseIdentity)
		ciKey.secret = armored(t, home, ciKey.fpr)
		ciKey.public = gittest.GPG(t, home, "--quiet", "--armor", "--export", ciKey.fpr)
	})
	w.release, w.secret = ciKey.fpr, ciKey.secret
	w.known(t, ciKey.public)
	w.baseSHA = landOnMain(t, w.world, "ci: the key releases are signed with", map[string]string{releaseSignersPath: "# keys\n" + w.release + " iterion release\n"})
	w.atMain(t)
	// Short: gpg-agent's sockets are capped at 108 bytes.
	tmp, err := os.MkdirTemp("", "rk") //nolint:usetesting // t.TempDir's path is too long
	if err != nil {
		t.Fatal(err)
	}
	w.tmp = tmp
	t.Cleanup(func() { testfs.RemoveAll(t, filepath.Dir(tmp), tmp) })
	return w
}

// armored is a secret key as `gpg --armor --export-secret-keys` writes it.
func armored(t *testing.T, home string, keys ...string) string {
	t.Helper()
	return gittest.GPG(t, home, append([]string{"--quiet", "--armor", "--export-secret-keys"}, keys...)...)
}

// known registers a public key on GitHub.
func (w *signingWorld) known(t *testing.T, public string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "pub.asc")
	if err := os.WriteFile(file, []byte(public), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.GPG(t, w.gnupg, "--quiet", "--import", file)
}

// job is a flow in the sign job: the job's own token, no committer, and the
// release run it is itself under way.
func (w *signingWorld) job(t *testing.T, log io.Writer) *flow {
	t.Helper()
	t.Setenv("TMPDIR", w.tmp)
	f := w.flow(log)
	f.committer = nil
	f.operator = signJob(fakeAppToken)
	f.operator.lock, f.operator.lockWait, f.operator.settle, f.operator.answer = filepath.Join(w.tmp, "sign.lock"), 300*time.Millisecond, 0, 0
	w.gh.runs["version.yml"] = []workflowRun{{ID: 4242, Status: "in_progress", HTMLURL: "https://example.invalid/4242"}}
	return f
}

// forgotten fails when a keyring outlives the job.
func (w *signingWorld) forgotten(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(w.tmp, "release-key-*"))
	if err != nil || len(left) != 0 {
		t.Errorf("the job left its keyring behind: %v, %v", left, err)
	}
}

// TestTheSignJobLandsTheCut: CI signs the release it cut, under the release
// key and that key's identity, pushes it with the app's token, and finishes
// every stage; every reader adopts it.
func TestTheSignJobLandsTheCut(t *testing.T) {
	ctx := context.Background()
	w := newSigningWorld(t)
	cut := w.cutMain(t)
	w.gh.openPull(12, fakeRepo, "release-cut-v1.1.0")
	seen := filepath.Join(t.TempDir(), "push")
	bend(t, "push", `printf '%s\n' "$GIT_CONFIG_VALUE_0" >>'`+seen+`'`)
	var log bytes.Buffer
	if err := w.job(t, &log).sign(ctx, w.secret); err != nil {
		t.Fatalf("sign: %v\n%s", err, &log)
	}
	w.finished(t, &log)
	w.forgotten(t)
	sha := refAt(w.world, "heads/main")
	raw := gittest.Run(t, w.origin, "cat-file", "commit", sha)
	if carriedOver(raw) != carriedOver(gittest.Run(t, w.origin, "cat-file", "commit", cut)) || !strings.Contains(raw, "\ncommitter "+releaseIdentity+" ") {
		t.Errorf("landed\n%s\nwant the cut's under %s", raw, releaseIdentity)
	}
	if tag := gittest.Run(t, w.origin, "cat-file", "tag", "v1.1.0"); !strings.Contains(tag, "\ntagger "+releaseIdentity+" ") || !strings.Contains(tag, "object "+sha+"\n") {
		t.Errorf("the tag is\n%s", tag)
	}
	for _, args := range [][]string{{"verify-commit", "--raw", sha}, {"verify-tag", "--raw", "v1.1.0"}} {
		cmd := gittest.Cmd(w.origin, args...)
		cmd.Env = append(cmd.Env, "GNUPGHOME="+w.gnupg)
		out, err := cmd.CombinedOutput()
		// VALIDSIG's ninth word is the hash: 10 is SHA-512.
		if err != nil || !strings.Contains(string(out), "VALIDSIG "+w.release+" ") || !strings.Contains(string(out), " 1 10 00 "+w.release) {
			t.Errorf("git %v: %v, want the release key and SHA-512\n%s", args, err, out)
		}
	}
	if got := strings.TrimSpace(string(mustReadFile(t, seen))); got != basicAuth(fakeAppToken) {
		t.Errorf("the push went with %q, want the app's token", got)
	}
	if pr := w.gh.prs[12]; len(pr.Comments) != 0 || w.gh.jobTokenPulls != 0 {
		t.Errorf("the job wrote to a pull request: %+v, %d tries", pr, w.gh.jobTokenPulls)
	}
	ci, _ := mustFlow(t, w.world)
	if err := ci.verifyTag(ctx, "refs/tags/v1.1.0", sha, io.Discard); err != nil {
		t.Errorf("verify-tag: %v", err)
	}
	log.Reset()
	if err := w.job(t, &log).sign(ctx, w.secret); err != nil || !strings.Contains(log.String(), "no release waits") {
		t.Errorf("signing with nothing left: %v\n%s", err, &log)
	}
	if strings.Contains(log.String(), "PRIVATE KEY") {
		t.Error("the key is in the log")
	}
}

// TestTheSignJobRefusesAnotherKey: only the one key main lists for releases
// signs, under the one identity it names.
func TestTheSignJobRefusesAnotherKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  func(t *testing.T, w *signingWorld) string
		want string
	}{
		{"the operator's", func(t *testing.T, w *signingWorld) string { return armored(t, w.gnupg, w.key) }, "does not list "},
		{"one main does not list", func(t *testing.T, w *signingWorld) string {
			home := gittest.GPGHome(t)
			key := gittest.NewSigningKey(t, home, releaseIdentity)
			w.known(t, gittest.GPG(t, home, "--quiet", "--armor", "--export", key))
			return armored(t, home, key)
		}, "does not list "},
		{"two keys", func(t *testing.T, w *signingWorld) string { return w.secret + "\n" + armored(t, w.gnupg, w.key) }, "holds 2 keys under 2 user ids"},
		{"a key under two names", func(t *testing.T, w *signingWorld) string {
			home := gittest.GPGHome(t)
			key := gittest.NewSigningKey(t, home, releaseIdentity)
			gittest.GPG(t, home, "--quick-add-uid", key, "another <another@iterion.invalid>")
			return armored(t, home, key)
		}, "holds 1 keys under 2 user ids"},
		{"a key that names no email", func(t *testing.T, w *signingWorld) string {
			home := gittest.GPGHome(t)
			return armored(t, home, gittest.NewSigningKey(t, home, "iterion release"))
		}, "want a name and an <email>"},
		{"an expired key", func(t *testing.T, w *signingWorld) string {
			home := gittest.GPGHome(t)
			gittest.GPG(t, home, "--quiet", "--faked-system-time", "20200101T000000", "--passphrase", "", "--quick-generate-key", releaseIdentity, "rsa3072", "sign", "1y")
			return armored(t, home)
		}, "expired or was revoked"},
		{"a public key", func(t *testing.T, w *signingWorld) string {
			return gittest.GPG(t, w.gnupg, "--quiet", "--armor", "--export", w.release)
		}, "holds 0 keys"},
		{"no key at all", func(*testing.T, *signingWorld) string { return "a word" }, "holds no key gpg imports"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSigningWorld(t)
			cut := w.cutMain(t)
			var log bytes.Buffer
			err := w.job(t, &log).sign(context.Background(), tc.key(t, w))
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error()+log.String(), "PRIVATE KEY") {
				t.Errorf("sign: %v, want %q\n%s", err, tc.want, &log)
			}
			w.untouched(t, w.baseSHA)
			w.forgotten(t)
			if refAt(w.world, "heads/release-cut-v1.1.0") != cut {
				t.Error("the cut is gone")
			}
		})
	}
}

// TestACutTheSignJobCannotLand: without a key it waits for the operator, and
// one main moved past is the next run's to drop. Neither is a failure.
func TestACutTheSignJobCannotLand(t *testing.T) {
	t.Run("the environment holds no key", func(t *testing.T) {
		w := newSigningWorld(t)
		w.cutMain(t)
		var log bytes.Buffer
		if err := w.job(t, &log).sign(context.Background(), ""); err != nil || !strings.Contains(log.String(), "::notice::") || !strings.Contains(log.String(), landingCut) {
			t.Errorf("sign: %v, want a notice naming the operator's command\n%s", err, &log)
		}
		w.untouched(t, w.baseSHA)
		w.gh.runs["version.yml"] = nil // the job's run ended
		if err := w.operator(t, &log).land(context.Background(), ""); err != nil {
			t.Errorf("the operator lands it: %v", err)
		}
	})
	t.Run("main moved past it", func(t *testing.T) {
		w := newSigningWorld(t)
		w.cutMain(t)
		tip := landOnMain(t, w.world, "fix: a merge", nil)
		var log bytes.Buffer
		if err := w.job(t, &log).sign(context.Background(), w.secret); err != nil || !strings.Contains(log.String(), "with no cut that can land") {
			t.Errorf("sign: %v\n%s", err, &log)
		}
		w.untouched(t, tip)
	})
	t.Run("main moves while the key signs", func(t *testing.T) {
		w := newSigningWorld(t)
		w.cutMain(t)
		var log bytes.Buffer
		f := w.job(t, &log)
		other := landOnMain(t, w.world, "fix: a merge", nil)
		gittest.Run(t, w.origin, "update-ref", "refs/heads/main", w.baseSHA)
		bend(t, "commit-tree", "\"$real\" -C '"+w.origin+"' update-ref refs/heads/main "+other)
		if err := f.sign(context.Background(), w.secret); err != nil || !strings.Contains(log.String(), "::notice::nothing was pushed: ") || !strings.Contains(log.String(), "the cut is stale") {
			t.Errorf("sign: %v\n%s", err, &log)
		}
		w.untouched(t, other)
	})
}

// TestTheSignJobRunAgainFinishesTheRelease: "Re-run failed jobs", or the next
// run, begins with what landed.
func TestTheSignJobRunAgainFinishesTheRelease(t *testing.T) {
	w := newSigningWorld(t)
	w.cutMain(t)
	w.gh.fail["releases"] = 1
	var log bytes.Buffer
	if err := w.job(t, &log).sign(context.Background(), w.secret); err == nil || !strings.Contains(log.String(), "::error::v1.1.0 is not released") {
		t.Fatalf("sign: %v, want the Release's failure\n%s", err, &log)
	}
	landed := refAt(w.world, "heads/main")
	if landed == w.baseSHA {
		t.Fatal("nothing landed before the failure")
	}
	if err := w.job(t, &log).sign(context.Background(), w.secret); err != nil {
		t.Fatalf("sign again: %v\n%s", err, &log)
	}
	w.finished(t, &log)
	if refAt(w.world, "heads/main") != landed {
		t.Error("the second run landed another commit")
	}
}

// TestALandingGitHubCannotReadYetIsNeverGreen: the release is on main, and no
// stage past its push is written.
func TestALandingGitHubCannotReadYetIsNeverGreen(t *testing.T) {
	w := newSigningWorld(t)
	w.cutMain(t)
	w.gh.unread = 100
	for i := range 2 {
		var log bytes.Buffer
		if err := w.job(t, &log).sign(context.Background(), w.secret); err == nil {
			t.Errorf("run %d ends green over a release it did not finish\n%s", i, &log)
		}
	}
}

// TestALandedReleaseThatLostItsIntentKeepsItsRecovery: the sign job
// failed past the landing, then "Re-run all jobs" deleted the intent.
func TestALandedReleaseThatLostItsIntentKeepsItsRecovery(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, conclusion string
		signed, recovery bool
	}{
		{"the sign job failed", "failure", true, true},
		{"the sign job was cancelled", "cancelled", true, true},
		{"no key then, and somebody signed it since", "success", true, true},
		{"the run was cancelled before the sign job", "", true, true},
		{"a commit GitHub signed", "failure", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSigningWorld(t)
			w.cutMain(t)
			w.gh.fail["releases"] = 1
			var log bytes.Buffer
			err := w.job(t, &log).sign(ctx, w.secret)
			if err == nil || !strings.Contains(log.String(), `never "Re-run all jobs"`) {
				t.Fatalf("sign: %v, want the failure and how to finish\n%s", err, &log)
			}
			sha := refAt(w.world, "heads/main")
			w.gh.created[sha] = !tc.signed // read as GitHub's own
			done := time.Now().Add(time.Second)
			jobs := w.gh.actionsJobs[fakeRunID]
			for i := range jobs {
				if jobs[i].Name == publishJob {
					jobs[i].Status, jobs[i].Conclusion, jobs[i].CompletedAt = "completed", "success", &done
				}
			}
			s, e := done.Add(time.Second), done.Add(2*time.Second)
			if tc.conclusion != "" {
				jobs = append(jobs, actionsJob{Name: "sign", RunAttempt: 1, Status: "completed", Conclusion: tc.conclusion, StartedAt: &s, CompletedAt: &e})
			}
			w.gh.actionsJobs[fakeRunID] = append(jobs, actionsJob{Name: "reconcile", RunAttempt: 2, Status: "in_progress", StartedAt: &e})
			w.gh.artifacts[fakeRunID] = nil
			f, _ := mustFlow(t, w.world)
			err = f.reconcile(ctx, io.Discard)
			if err == nil {
				t.Fatal("reconcile adopted a release with no intent")
			}
			recovery := strings.Contains(err.Error(), "v1.1.0 is tagged, so never revert it") && strings.Contains(err.Error(), "delete refs/"+pendingRef("1.1.0")+" only")
			if recovery != tc.recovery || !recovery && !strings.Contains(err.Error(), "never publishes it") {
				t.Fatalf("recovery offered: %v, want %v: %v", recovery, tc.recovery, err)
			}
			if !recovery {
				return
			}
			// Followed, it frees the next release.
			gittest.Run(t, w.origin, "update-ref", "-d", "refs/"+pendingRef("1.1.0"))
			landOnMain(t, w.world, "feat: after v1.1.0", nil)
			f, _ = mustFlow(t, w.world)
			if err := f.reconcile(ctx, io.Discard); err != nil {
				t.Fatalf("reconcile once recovered: %v", err)
			}
			if p, err := f.plan(ctx, "main", "workflow_dispatch", "", "", ""); err != nil || p.Base == "" || p.Current != "1.1.0" {
				t.Errorf("the next plan is %+v, %v", p, err)
			}
		})
	}
}

// TestNoRecoveryWithoutALaterAttempt: an intent missing from a run nobody ran
// again is no loss a re-run explains.
func TestNoRecoveryWithoutALaterAttempt(t *testing.T) {
	ctx := context.Background()
	w := newSigningWorld(t)
	w.cutMain(t)
	w.gh.fail["releases"] = 1
	if err := w.job(t, io.Discard).sign(ctx, w.secret); err == nil {
		t.Fatal("the Release's refusal ended green")
	}
	w.gh.artifacts[fakeRunID] = nil
	f, _ := mustFlow(t, w.world)
	if err := f.reconcile(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "never publishes it") {
		t.Errorf("reconcile = %v, want no recovery", err)
	}
}

// TestACutThatLostItsIntentNamesItsWayOut: nothing finishes it, a re-run
// included.
func TestACutThatLostItsIntentNamesItsWayOut(t *testing.T) {
	w := newSigningWorld(t)
	w.cutMain(t)
	w.gh.artifacts[fakeRunID] = nil
	var log bytes.Buffer
	err := w.job(t, &log).sign(context.Background(), w.secret)
	if err == nil || !strings.Contains(err.Error(), "delete the branch release-cut-v1.1.0") || strings.Contains(log.String(), "finishes it") {
		t.Errorf("sign = %v\n%s", err, &log)
	}
	w.untouched(t, w.baseSHA)
}

// TestTheSignJobNeverTagsAlone: its push carries a release's commit and
// tag at once, so a landed release with no tag lost it to somebody.
func TestTheSignJobNeverTagsAlone(t *testing.T) {
	ctx := context.Background()
	w := newSigningWorld(t)
	w.cutMain(t)
	if err := w.job(t, io.Discard).sign(ctx, w.secret); err != nil {
		t.Fatal(err)
	}
	f, _ := mustFlow(t, w.world)
	if err := f.retract(ctx, "1.1.0"); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"tags/v1.1.0", retractedRef("1.1.0"), doneRef("1.1.0")} {
		gittest.Run(t, w.origin, "update-ref", "-d", "refs/"+ref)
	}
	delete(w.gh.releases, "v1.1.0")
	gittest.Run(t, w.origin, "update-ref", "refs/"+pendingRef("1.1.0"), w.baseSHA)
	err := w.job(t, io.Discard).sign(ctx, w.secret)
	if err == nil || !strings.Contains(err.Error(), "the operator signs it") || refAt(w.world, "tags/v1.1.0") != "" || w.gh.releases["v1.1.0"] != nil {
		t.Errorf("sign = %v, tag %q, Release %v", err, refAt(w.world, "tags/v1.1.0"), w.gh.releases["v1.1.0"] != nil)
	}
}

// TestReconcileNamesTheCutThatWaits: the sign job of a later run starts on it.
func TestReconcileNamesTheCutThatWaits(t *testing.T) {
	w := newSigningWorld(t)
	for _, want := range []string{"tags=\nwaiting=\n", "tags=\nwaiting=1.1.0\n"} {
		if strings.Contains(want, "1.1.0") {
			w.cutMain(t)
		}
		f, log := mustFlow(t, w.world)
		var out bytes.Buffer
		if err := f.reconcile(context.Background(), &out); err != nil || out.String() != want {
			t.Errorf("reconcile printed %q (%v), want %q\n%s", &out, err, want, log)
		}
	}
}

// TestTheSignStepTakesItsSecretsOutOfTheEnvironment: no child inherits them.
func TestTheSignStepTakesItsSecretsOutOfTheEnvironment(t *testing.T) {
	w := newSigningWorld(t)
	w.cutMain(t)
	real := newGitHub
	t.Cleanup(func() { newGitHub = real })
	newGitHub = func() (*client, repo, error) { return w.gh.client(), repo{dir: "."}, nil }
	writeTree(t, w.work, map[string]string{"scripts/changelog-writer.mjs": "export const HEADER = `" + fixtureHeader + "`\n"})
	t.Chdir(w.work)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("TMPDIR", w.tmp)
	t.Setenv("RELEASE_COMMIT_TOKEN", fakeAppToken)
	t.Setenv(releaseKeyEnv, w.secret)
	seen := filepath.Join(t.TempDir(), "env")
	bend(t, "commit-tree", "env >'"+seen+"'")
	var log bytes.Buffer
	if err := run(context.Background(), []string{"sign", "-latest-script", w.latestScript, "-hold-script", w.holdScript}, io.Discard, &log); err != nil {
		t.Fatalf("sign: %v\n%s", err, &log)
	}
	w.finished(t, &log)
	if env := string(mustReadFile(t, seen)); strings.Contains(env, "PRIVATE KEY") || strings.Contains(env, releaseKeyEnv) || strings.Contains(env, "RELEASE_COMMIT_TOKEN") {
		t.Error("git was started with a secret in its environment")
	}
	t.Setenv("RELEASE_COMMIT_TOKEN", "")
	if err := run(context.Background(), []string{"sign", "-latest-script", w.latestScript, "-hold-script", w.holdScript}, io.Discard, &log); err == nil || !strings.Contains(err.Error(), "RELEASE_COMMIT_TOKEN") {
		t.Errorf("sign without the app's token: %v", err)
	}
}
