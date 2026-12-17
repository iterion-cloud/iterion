package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

// stopAfterCommit cuts v1.1.0 through the publish job and stops the run
// right after the commit (the tag refused), the intent recorded.
func stopAfterCommit(t *testing.T, w *world, f *flow) releaseCommit {
	t.Helper()
	w.prepare("1.1.0", punctuated, nil)
	return pendingCommit(t, w, f)
}

// TestAReleaseIsAdoptedOnlyAsItsRunsIntent (round 7, H1/H2): reconcile and
// verify-tag adopt a release commit only when the run it names recorded,
// while its publish job ran and before the commit, exactly one intent that
// IS the commit — base, version, branch, event and derived change.
func TestAReleaseIsAdoptedOnlyAsItsRunsIntent(t *testing.T) {
	for _, tc := range []struct {
		name string
		bend func(t *testing.T, w *world, rc releaseCommit)
		want string
	}{
		{"no intent recorded", func(t *testing.T, w *world, _ releaseCommit) {
			w.gh.artifacts[fakeRunID] = nil
		}, "carries no release-intent artifact"},
		{"a second intent", func(t *testing.T, w *world, _ releaseCommit) {
			w.gh.artifacts[fakeRunID] = append(w.gh.artifacts[fakeRunID], w.gh.artifacts[fakeRunID][0])
		}, "carries 2 release-intent artifacts"},
		{"an intent uploaded before the publish job (prepare's)", func(t *testing.T, w *world, _ releaseCommit) {
			early := time.Now().Add(-time.Hour)
			w.gh.artifacts[fakeRunID][0].CreatedAt = &early
		}, "not after its prepare job completed"},
		{"an intent uploaded at the publish job's very start", func(t *testing.T, w *world, _ releaseCommit) {
			for _, j := range w.gh.actionsJobs[fakeRunID] {
				if j.Name == publishJob {
					at := *j.StartedAt
					w.gh.artifacts[fakeRunID][0].CreatedAt = &at
				}
			}
		}, "not after its publish job started"},
		{"an intent uploaded before its own attempt's prepare completed", func(t *testing.T, w *world, _ releaseCommit) {
			late := time.Now().Add(time.Hour)
			jobs := w.gh.actionsJobs[fakeRunID]
			for i := range jobs {
				if jobs[i].Name == prepareJob {
					jobs[i].CompletedAt = &late
				}
			}
		}, "not after its prepare job completed"},
		{"an intent listed whose content is gone", func(t *testing.T, w *world, _ releaseCommit) {
			delete(w.gh.blobs, w.gh.artifacts[fakeRunID][0].ID)
		}, "listed but its content is gone"},
		{"a job listed with no attempt", func(t *testing.T, w *world, _ releaseCommit) {
			jobs := w.gh.actionsJobs[fakeRunID]
			for i := range jobs {
				if jobs[i].Name == "gate" {
					jobs[i].RunAttempt = 0
				}
			}
		}, "lists its gate job with run_attempt 0"},
		{"a run with no completed prepare job", func(t *testing.T, w *world, _ releaseCommit) {
			w.gh.actionsJobs[fakeRunID] = []actionsJob{gateJobFixture(), publishJobFixture()}
		}, "has 0 prepare jobs"},
		{"a run of a head off main", func(t *testing.T, w *world, _ releaseCommit) {
			orphan := gittest.Run(t, w.origin, "commit-tree", "-m", "off main", w.baseSHA+"^{tree}")
			r := w.gh.actionsRuns[fakeRunID]
			r.HeadSHA = orphan
			w.gh.actionsRuns[fakeRunID] = r
		}, "which is not on main"},
		{"an intent of another base", func(t *testing.T, w *world, rc releaseCommit) {
			in := recordedOf(t, w)
			in.Base = w.firstSHA
			w.gh.artifacts[fakeRunID] = nil
			w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
		}, "the intent's base is"},
		{"an intent of another line", func(t *testing.T, w *world, rc releaseCommit) {
			in := recordedOf(t, w)
			in.Branch = "release/v1"
			w.gh.artifacts[fakeRunID] = nil
			w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
		}, "the intent releases release/v1"},
		{"an intent naming another run", func(t *testing.T, w *world, rc releaseCommit) {
			in := recordedOf(t, w)
			in.Run = "4343"
			w.gh.artifacts[fakeRunID] = nil
			w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
		}, "names run 4343"},
		{"an expired intent", func(t *testing.T, w *world, _ releaseCommit) {
			w.gh.artifacts[fakeRunID][0].Expired = true
		}, "expired"},
		{"an intent of another change", func(t *testing.T, w *world, _ releaseCommit) {
			in := intent{Run: fakeRunID, Event: "workflow_dispatch", Branch: "main", Base: w.baseSHA, Version: "1.1.0", Recommended: "1.1.0", Change: strings.Repeat("0", 64)}
			w.gh.artifacts[fakeRunID] = nil
			w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
		}, "is not the commit's"},
		{"an intent of another version", func(t *testing.T, w *world, _ releaseCommit) {
			in := intent{Run: fakeRunID, Event: "workflow_dispatch", Branch: "main", Base: w.baseSHA, Version: "1.0.1", Recommended: "1.0.1"}
			w.gh.artifacts[fakeRunID] = nil
			w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
		}, "outside the bounds"},
		{"an intent judged under another event", func(t *testing.T, w *world, _ releaseCommit) {
			r := w.gh.actionsRuns[fakeRunID]
			r.Event = "workflow_run"
			w.gh.actionsRuns[fakeRunID] = r
		}, "but the run is a workflow_run"},
		{"an automatic intent with an input", func(t *testing.T, w *world, _ releaseCommit) {
			in := intent{Run: fakeRunID, Event: "workflow_run", Input: "minor", Branch: "main", Base: w.baseSHA, Version: "1.1.0", Recommended: "1.1.0"}
			w.gh.artifacts[fakeRunID] = nil
			w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
		}, "an automatic release with the input"},
		{"an automatic intent of a major", func(t *testing.T, w *world, _ releaseCommit) {
			in := intent{Run: fakeRunID, Event: "workflow_dispatch", Input: "1.0.1", Branch: "main", Base: w.baseSHA, Version: "1.1.0", Recommended: "1.1.0"}
			w.gh.artifacts[fakeRunID] = nil
			w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, in.encode())
		}, "outside the bounds"},
		{"a skipped publish job", func(t *testing.T, w *world, _ releaseCommit) {
			j := publishJobFixture()
			j.Status, j.Conclusion = "completed", "skipped"
			w.gh.actionsJobs[fakeRunID] = []actionsJob{gateJobFixture(), prepareJobFixture(), j}
		}, "has no publish job running"},
		{"a cancelled publish job", func(t *testing.T, w *world, _ releaseCommit) {
			j := publishJobFixture()
			done := time.Now().Add(time.Hour)
			j.Status, j.Conclusion, j.CompletedAt = "completed", "cancelled", &done
			w.gh.actionsJobs[fakeRunID] = []actionsJob{gateJobFixture(), prepareJobFixture(), j}
		}, "has no publish job running"},
		{"a zero-length window", func(t *testing.T, w *world, _ releaseCommit) {
			j := publishJobFixture()
			j.Status, j.Conclusion, j.CompletedAt = "completed", "success", j.StartedAt
			w.gh.actionsJobs[fakeRunID] = []actionsJob{gateJobFixture(), prepareJobFixture(), j}
		}, "has no publish job running"},
		{"a queued job never started", func(t *testing.T, w *world, _ releaseCommit) {
			w.gh.actionsJobs[fakeRunID] = []actionsJob{gateJobFixture(), prepareJobFixture(), {Name: publishJob, RunAttempt: 1, Status: "queued"}}
		}, "has no publish job running"},
		{"a release commit on another line names the run", func(t *testing.T, w *world, _ releaseCommit) {
			other := t.TempDir() + "/line"
			gittest.Run(t, t.TempDir(), "clone", "-q", w.origin, other)
			gittest.Run(t, other, "commit", "-q", "--allow-empty", "-m", "chore: release v1.0.9\n\n"+runTrailer+fakeRunID)
			gittest.Run(t, other, "push", "-q", "origin", "HEAD:refs/heads/release/v1")
		}, "is named by the release commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			rc := stopAfterCommit(t, w, f)
			if err := f.tagRelease(context.Background(), rc); err != nil {
				t.Fatal(err)
			}
			tc.bend(t, w, rc)
			if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", rc.SHA, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("verify-tag = %v, want %q", err, tc.want)
			}
			err := f.reconcile(context.Background(), io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) || refAt(w, doneRef("1.1.0")) != "" {
				t.Errorf("reconcile = %v, want %q and nothing finished\n%s", err, tc.want, log)
			}
		})
	}
	t.Run("the recorded intent is adopted and published", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		rc := stopAfterCommit(t, w, f)
		if err := f.reconcile(context.Background(), io.Discard); err != nil || refAt(w, doneRef("1.1.0")) == "" {
			t.Fatalf("reconcile = %v\n%s", err, log)
		}
		if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", rc.SHA, &bytes.Buffer{}); err != nil {
			t.Errorf("verify-tag on the done path: %v", err)
		}
	})
	t.Run("publish refuses a run that carries a foreign intent", func(t *testing.T) {
		w := newWorld(t)
		f, _ := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, []byte("{}\n"))
		err := publishMain(w, f, collectCut(t, w, f))
		if err == nil || !strings.Contains(err.Error(), "carries 2 release-intent artifacts") || len(w.gh.commits) != 0 {
			t.Errorf("publish = %v, commits %d", err, len(w.gh.commits))
		}
	})
}

// TestVerifyTagJudgesTheCommitOnTheDonePath (round 7, H2): a done marker
// and a tag a second token writes over a commit no run recorded publish
// nothing.
func TestVerifyTagJudgesTheCommitOnTheDonePath(t *testing.T) {
	w := newWorld(t)
	f, _ := mustFlow(t, w)
	files := map[string]string{"package.json": "{\n  \"name\": \"iterion\",\n  \"version\": \"1.0.1\",\n  \"private\": true\n}\n", "charts/iterion/Chart.yaml": "apiVersion: v2\nname: iterion\nversion: 1.0.1\nappVersion: \"1.0.1\"\n"}
	sha := landOnMain(t, w, "chore: release v1.0.1\n\n"+flowTrailer+"\n"+baseTrailer+w.baseSHA+"\n"+runTrailer+fakeRunID, files)
	w.gh.created[sha] = true
	gittest.Run(t, w.origin, "tag", "-a", "-m", "Release 1.0.1\n\n"+flowTrailer, "v1.0.1", sha)
	gittest.Run(t, w.origin, "update-ref", "refs/"+doneRef("1.0.1"), w.originRef("refs/tags/v1.0.1"))
	err := f.verifyTag(context.Background(), "refs/tags/v1.0.1", sha, &bytes.Buffer{})
	if err == nil {
		t.Fatal("verify-tag published a forged tag and done marker")
	}
	if !strings.Contains(err.Error(), "not adopted") {
		t.Errorf("verify-tag = %v, want the commit itself refused", err)
	}
}

// TestPublishJudgesItsRunsOwnEvent: a publish step told it judges an
// automatic run, in a run that is a dispatch, writes nothing.
func TestPublishJudgesItsRunsOwnEvent(t *testing.T) {
	w := newWorld(t)
	f, _ := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	err := w.publish(f, collectCut(t, w, f), "main", "workflow_run", "", w.baseSHA, w.baseSHA)
	if err == nil || !strings.Contains(err.Error(), "but run 4242 is a workflow_dispatch") || len(w.gh.commits) != 0 {
		t.Errorf("publish = %v, commits %d", err, len(w.gh.commits))
	}
}

// TestPublishWritesOnlyTheIntentItsRunRecorded: an intent artifact in the
// run that is not, byte for byte, the one publish decides stops it before
// any write.
func TestPublishWritesOnlyTheIntentItsRunRecorded(t *testing.T) {
	w := newWorld(t)
	f, _ := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	dir := collectCut(t, w, f)
	ctx := context.Background()
	out := t.TempDir() + "/" + intentFile
	if err := f.writeIntent(ctx, dir, "main", "workflow_dispatch", "", "", w.baseSHA, out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	other := intent{Run: fakeRunID, Event: "workflow_dispatch", Branch: "main", Base: w.baseSHA, Version: "1.1.0", Recommended: "1.1.0", Change: strings.Repeat("a", 64)}
	w.gh.addArtifact(fakeRunID, intentArtifact, intentFile, other.encode())
	err := f.publish(ctx, dir, "main", "workflow_dispatch", "", "", w.baseSHA, out)
	if err == nil || !strings.Contains(err.Error(), "this run recorded the intent") || len(w.gh.commits) != 0 || refAt(w, pendingRef("1.1.0")) != "" {
		t.Errorf("publish = %v, commits %d", err, len(w.gh.commits))
	}
}

// recordedOf is the intent the live run recorded.
func recordedOf(t *testing.T, w *world) intent {
	t.Helper()
	arts := w.gh.artifacts[fakeRunID]
	if len(arts) != 1 {
		t.Fatalf("the run carries %d artifacts", len(arts))
	}
	zr, err := zip.NewReader(bytes.NewReader(w.gh.blobs[arts[0].ID]), int64(len(w.gh.blobs[arts[0].ID])))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	var in intent
	if err := json.NewDecoder(rc).Decode(&in); err != nil {
		t.Fatal(err)
	}
	return in
}

// TestALaterReleaseStaysPublishableAfterARetraction (round 9, F3): v1.1.0
// and v1.2.0 released, then v1.1.0 retracted (its tag deleted): v1.2.0,
// cut over v1.1.0, still publishes — the retracted marker carries v1.1.0
// for admissibility — while a new cut over v1.2.0's base is refused naming
// the remedy that does not restore the retracted tag.
func TestALaterReleaseStaysPublishableAfterARetraction(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
		t.Fatalf("publish v1.1.0: %v\n%s", err, log)
	}
	landOnMain(t, w, "feat: after v1.1.0", nil)
	gittest.Run(t, w.work, "fetch", "-q", "origin")
	gittest.Run(t, w.work, "checkout", "-q", "-f", "--detach", "origin/main")
	second := "4343"
	r := releaseRunFixture(second)
	w.gh.actionsRuns[second] = r
	w.gh.actionsJobs[second] = releaseJobsFixture()
	f.runID = second
	section := strings.Replace(sectionFor("1.2.0"), "compare/v1.0.0...v1.2.0", "compare/v1.1.0...v1.2.0", 1)
	w.prepare("1.2.0", section, nil)
	if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
		t.Fatalf("publish v1.2.0: %v\n%s", err, log)
	}
	sha := w.originRef("refs/tags/v1.2.0^{commit}")
	if err := f.retract(context.Background(), "1.1.0"); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, w.origin, "tag", "-d", "v1.1.0")
	delete(w.gh.releases, "v1.1.0")
	if err := f.verifyTag(context.Background(), "refs/tags/v1.2.0", sha, &bytes.Buffer{}); err != nil {
		t.Errorf("verify-tag of v1.2.0 after v1.1.0's retraction: %v", err)
	}
	if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", w.originRef("refs/"+doneRef("1.1.0")+"^{commit}"), &bytes.Buffer{}); err == nil {
		t.Errorf("the retracted v1.1.0 verified")
	}
}

// TestACutOverARetractedReleaseNamesTheRemedy: the plan over a base whose
// package.json names a retracted release refuses, and does not tell the
// operator to restore the retracted tag.
func TestACutOverARetractedReleaseNamesTheRemedy(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.prepare("1.1.0", punctuated, nil)
	if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
		t.Fatalf("publish: %v\n%s", err, log)
	}
	if err := f.retract(context.Background(), "1.1.0"); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, w.origin, "tag", "-d", "v1.1.0")
	landOnMain(t, w, "feat: after the retraction", nil)
	_, err := f.plan(context.Background(), "main", "workflow_dispatch", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "was retracted") || strings.Contains(err.Error(), "restore the tag") {
		t.Errorf("plan = %v", err)
	}
}

// TestPublishRefusesARunAnotherReleaseNamed (round 9, L1): a run named by a
// release commit already is refused before the pending marker.
func TestPublishRefusesARunAnotherReleaseNamed(t *testing.T) {
	w := newWorld(t)
	f, _ := mustFlow(t, w)
	other := t.TempDir() + "/line"
	gittest.Run(t, t.TempDir(), "clone", "-q", w.origin, other)
	gittest.Run(t, other, "commit", "-q", "--allow-empty", "-m", "chore: release v1.0.9\n\n"+runTrailer+fakeRunID)
	gittest.Run(t, other, "push", "-q", "origin", "HEAD:refs/heads/release/v1")
	w.prepare("1.1.0", punctuated, nil)
	err := publishMain(w, f, collectCut(t, w, f))
	if err == nil || !strings.Contains(err.Error(), "is named by the release commit") || len(w.gh.commits) != 0 || refAt(w, pendingRef("1.1.0")) != "" {
		t.Errorf("publish = %v, commits %d", err, len(w.gh.commits))
	}
}

// TestTheArtifactRedirectIsHTTPSOnly (round 9, L2): a redirect off https,
// on the API's own host included, is refused.
func TestTheArtifactRedirectIsHTTPSOnly(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://"+r.Host+"/blob")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	c := newClient(srv.URL, srv.URL+"/graphql", fakeRepo, fakeToken)
	c.http = srv.Client()
	if _, err := c.ArtifactZip(context.Background(), 1); err == nil || !strings.Contains(err.Error(), "https only") {
		t.Errorf("ArtifactZip over an http redirect = %v", err)
	}
}

// laterAttempt is attempt 2 of the live run, a re-run: its prepare job
// prepare (skipped, queued…) and its publish job queued.
func laterAttempt(prepare actionsJob) []actionsJob {
	prepare.Name, prepare.RunAttempt = prepareJob, 2
	return []actionsJob{prepare, {Name: publishJob, RunAttempt: 2, Status: "queued"}}
}

// TestAReRunDoesNotStrandAnHonestRelease (round 11, HIGH 4): the intent is
// judged against its publish job's own attempt. A later attempt of the run
// — its prepare skipped or still queued — never moves the bounds; an
// intent created after its publish job completed is refused.
func TestAReRunDoesNotStrandAnHonestRelease(t *testing.T) {
	later := time.Now().Add(30 * time.Second)
	for _, tc := range []struct {
		name    string
		prepare actionsJob
	}{
		{"attempt 2, prepare skipped 30 s later", actionsJob{Status: "completed", Conclusion: "skipped", StartedAt: &later, CompletedAt: &later}},
		{"attempt 2, prepare still queued", actionsJob{Status: "queued"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			rc := stopAfterCommit(t, w, f)
			w.gh.actionsJobs[fakeRunID] = append(w.gh.actionsJobs[fakeRunID], laterAttempt(tc.prepare)...)
			if err := f.reconcile(context.Background(), io.Discard); err != nil || refAt(w, doneRef("1.1.0")) == "" {
				t.Fatalf("reconcile after a re-run = %v\n%s", err, log)
			}
			if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", rc.SHA, &bytes.Buffer{}); err != nil {
				t.Errorf("verify-tag after a re-run: %v", err)
			}
		})
	}
	t.Run("a done release still verifies after a later re-run", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
			t.Fatalf("publish: %v\n%s", err, log)
		}
		w.gh.actionsJobs[fakeRunID] = append(w.gh.actionsJobs[fakeRunID], laterAttempt(actionsJob{Status: "completed", Conclusion: "skipped", StartedAt: &later, CompletedAt: &later})...)
		if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", w.originRef("refs/tags/v1.1.0^{commit}"), &bytes.Buffer{}); err != nil {
			t.Errorf("verify-tag of the done release after a re-run: %v", err)
		}
	})
	t.Run("an intent created after its publish job completed is refused", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		rc := stopAfterCommit(t, w, f)
		at, err := f.committedAt(rc.SHA)
		if err != nil {
			t.Fatal(err)
		}
		done, created := at.Add(30*time.Second), at.Add(time.Minute)
		jobs := w.gh.actionsJobs[fakeRunID]
		for i := range jobs {
			if jobs[i].Name == publishJob {
				jobs[i].Status, jobs[i].Conclusion, jobs[i].CompletedAt = "completed", "failure", &done
			}
		}
		w.gh.artifacts[fakeRunID][0].CreatedAt = &created
		err = f.reconcile(context.Background(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "after its publish job completed") || refAt(w, doneRef("1.1.0")) != "" {
			t.Errorf("reconcile = %v\n%s", err, log)
		}
	})
}

// attemptJobs is one attempt of a release run: its prepare job, completed
// at prepared, and its publish job, started at started and completed at
// done with conclusion, or still running when done is nil.
func attemptJobs(attempt int, prepared, started time.Time, done *time.Time, conclusion string) []actionsJob {
	prepStart := prepared.Add(-10 * time.Second)
	publish := actionsJob{Name: publishJob, RunAttempt: attempt, Status: "in_progress", StartedAt: &started}
	if done != nil {
		publish.Status, publish.Conclusion, publish.CompletedAt = "completed", conclusion, done
	}
	return []actionsJob{
		{Name: prepareJob, RunAttempt: attempt, Status: "completed", Conclusion: "success", StartedAt: &prepStart, CompletedAt: &prepared},
		publish,
	}
}

// listingOrders are jobs as listed and reversed: the API's order is no
// fact, so a judgement must hold in both.
func listingOrders(jobs []actionsJob) map[string][]actionsJob {
	reversed := slices.Clone(jobs)
	slices.Reverse(reversed)
	return map[string][]actionsJob{"as listed": jobs, "reversed": reversed}
}

// TestTheIntentIsJudgedOnTheAttemptThatRecordedIt: when several attempts'
// publish jobs ran around the release commit, the intent is judged on the
// publish job whose window holds its creation — whichever attempt that is,
// in either listing order — and an intent created between two attempts is
// refused.
//
// Mutations seen red: the recorder taken as the earliest started publish
// job (the selection before), and as the latest one.
func TestTheIntentIsJudgedOnTheAttemptThatRecordedIt(t *testing.T) {
	now := time.Now()
	early := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	failedFirst := append(attemptJobs(1, now.Add(-4*time.Minute), now.Add(-230*time.Second), early(-30*time.Second), "failure"),
		attemptJobs(2, now.Add(-22*time.Second), now.Add(-20*time.Second), nil, "")...)
	failedFirst = append([]actionsJob{gateJobFixture()}, failedFirst...)
	for order, jobs := range listingOrders(failedFirst) {
		t.Run("attempt 1 failed, attempt 2 records and publishes, "+order, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			w.gh.actionsJobs[fakeRunID] = jobs
			w.prepare("1.1.0", punctuated, nil)
			if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
				t.Fatalf("publish in attempt 2: %v\n%s", err, log)
			}
			if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", w.originRef("refs/tags/v1.1.0^{commit}"), &bytes.Buffer{}); err != nil {
				t.Errorf("verify-tag of attempt 2's release: %v", err)
			}
		})
	}
	// rerunAfter is the live run once its attempt 1 recorded the intent and
	// wrote the commit at at, then failed; attempt 2 re-ran it.
	rerunAfter := func(w *world, at time.Time, rerunDone *time.Time) []actionsJob {
		jobs := slices.Clone(w.gh.actionsJobs[fakeRunID])
		failed := at.Add(10 * time.Second)
		for i := range jobs {
			if jobs[i].Name == publishJob {
				jobs[i].Status, jobs[i].Conclusion, jobs[i].CompletedAt = "completed", "failure", &failed
			}
		}
		conclusion := ""
		if rerunDone != nil {
			conclusion = "failure"
		}
		return append(jobs, attemptJobs(2, at.Add(25*time.Second), at.Add(30*time.Second), rerunDone, conclusion)...)
	}
	for _, order := range []string{"as listed", "reversed"} {
		t.Run("attempt 1 records and commits, attempt 2 re-runs, "+order, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			rc := stopAfterCommit(t, w, f)
			at, err := f.committedAt(rc.SHA)
			if err != nil {
				t.Fatal(err)
			}
			rerunDone := at.Add(40 * time.Second)
			w.gh.actionsJobs[fakeRunID] = listingOrders(rerunAfter(w, at, &rerunDone))[order]
			if err := f.reconcile(context.Background(), io.Discard); err != nil || refAt(w, doneRef("1.1.0")) == "" {
				t.Fatalf("reconcile of attempt 1's release = %v\n%s", err, log)
			}
			if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", rc.SHA, &bytes.Buffer{}); err != nil {
				t.Errorf("verify-tag of attempt 1's release: %v", err)
			}
		})
		t.Run("an intent created between two attempts, "+order, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			rc := stopAfterCommit(t, w, f)
			at, err := f.committedAt(rc.SHA)
			if err != nil {
				t.Fatal(err)
			}
			w.gh.actionsJobs[fakeRunID] = listingOrders(rerunAfter(w, at, nil))[order]
			between := at.Add(15 * time.Second)
			w.gh.artifacts[fakeRunID][0].CreatedAt = &between
			err = f.reconcile(context.Background(), io.Discard)
			if err == nil || !strings.Contains(err.Error(), "inside no window of the publish jobs") || refAt(w, doneRef("1.1.0")) != "" {
				t.Errorf("reconcile = %v\n%s", err, log)
			}
		})
	}
}

// publishWindow is a publish job of attempt, started at start and completed
// at end (nil: still running).
func publishWindow(attempt int, start time.Time, end *time.Time) actionsJob {
	j := actionsJob{Name: publishJob, RunAttempt: attempt, Status: "in_progress", StartedAt: &start}
	if end != nil {
		j.Status, j.Conclusion, j.CompletedAt = "completed", "failure", end
	}
	return j
}

// TestTheRecorderIsOneExecutionOrNone: two different publish windows that
// both hold the intent's creation are refused, whatever the listing order;
// one window listed under two attempts is one execution, judged on its
// lowest attempt; a running and a completed window from the same start are
// two windows.
//
// Mutations seen red: the ambiguity refusal dropped; windows compared on
// their start only; the highest attempt taken.
func TestTheRecorderIsOneExecutionOrNone(t *testing.T) {
	t0 := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	end := func(s int) *time.Time { v := at(s); return &v }
	for _, tc := range []struct {
		name        string
		publishes   []actionsJob
		wantAttempt int    // the recorder's attempt, or 0
		wantErr     string // the refusal, or ""
	}{
		{"two windows hold the creation", []actionsJob{publishWindow(1, at(0), end(100)), publishWindow(2, at(50), end(150))}, 0, "several attempts"},
		{"one window under attempts 2 and 1, a third elsewhere", []actionsJob{publishWindow(2, at(0), end(100)), publishWindow(1, at(0), end(100)), publishWindow(3, at(200), end(300))}, 1, ""},
		{"one start, one window running and one completed", []actionsJob{publishWindow(1, at(0), end(100)), publishWindow(2, at(0), nil)}, 0, "several attempts"},
	} {
		for order, publishes := range listingOrders(tc.publishes) {
			t.Run(tc.name+", "+order, func(t *testing.T) {
				w := runWindow{id: fakeRunID, publishes: publishes}
				j, err := w.recorder(at(60))
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Errorf("recorder over %s = attempt %d, %v; want refused (%s)", attemptsOf(publishes), j.RunAttempt, err, tc.wantErr)
					}
					return
				}
				if err != nil || j.RunAttempt != tc.wantAttempt {
					t.Errorf("recorder over %s = attempt %d, %v; want attempt %d", attemptsOf(publishes), j.RunAttempt, err, tc.wantAttempt)
				}
			})
		}
	}
}

// TestAReRunKeepsOrLosesTheIntentByItsKind: attempt 1 recorded its intent,
// wrote the release commit and failed at the tag.
//   - "Re-run failed jobs" runs publish again over the carried-over gate:
//     it finds the branch moved past its base and ends green before any
//     upload, and the next run's reconcile finishes the release from
//     attempt 1's intent.
//   - "Re-run all jobs" deletes the run's earlier artifacts: reconcile
//     refuses the pending release on every run, naming the cause and the
//     recovery by how far the release got. Before the tag, the operator
//     deletes the pending marker and reverts the release commit, and the
//     next run releases the version again. Once tagged, the operator
//     deletes the pending marker only, keeps the release before it Latest
//     and dispatches the docs: the version stands, verify-tag refuses it,
//     and the next release cuts above it as the latest.
func TestAReRunKeepsOrLosesTheIntentByItsKind(t *testing.T) {
	stopped := func(t *testing.T) (*world, *flow, *bytes.Buffer, string, releaseCommit) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		dir := collectCut(t, w, f)
		rc := pendingCommit(t, w, f)
		return w, f, log, dir, rc
	}
	t.Run("re-run failed jobs", func(t *testing.T) {
		w, f, log, dir, _ := stopped(t)
		before := len(w.gh.artifacts[fakeRunID])
		if err := w.publish(f, dir, "main", "workflow_dispatch", "", "", w.baseSHA); err != nil {
			t.Fatalf("the re-run of publish: %v\n%s", err, log)
		}
		if after := len(w.gh.artifacts[fakeRunID]); after != before || !strings.Contains(log.String(), "::notice::No release: ") {
			t.Fatalf("the re-run did not end before the upload: %d intents, then %d\n%s", before, after, log)
		}
		if err := f.reconcile(context.Background(), io.Discard); err != nil || refAt(w, doneRef("1.1.0")) == "" {
			t.Errorf("reconcile after the re-run = %v\n%s", err, log)
		}
	})
	t.Run("re-run all jobs, then the operator's recovery", func(t *testing.T) {
		w, f, log, _, rc := stopped(t)
		reRunAll(w)
		for range 2 {
			err := f.reconcile(context.Background(), io.Discard)
			if err == nil || !strings.Contains(err.Error(), `a "Re-run all jobs" of the run deleted it`) || !strings.Contains(err.Error(), "delete refs/"+pendingRef("1.1.0")+", revert the release commit on its branch") || refAt(w, pendingRef("1.1.0")) == "" {
				t.Fatalf("reconcile without the intent = %v\n%s", err, log)
			}
		}
		// The recovery: the pending marker deleted, the release commit
		// reverted on main.
		gittest.Run(t, w.origin, "update-ref", "-d", "refs/"+pendingRef("1.1.0"))
		other := filepath.Join(t.TempDir(), "other")
		gittest.Run(t, filepath.Dir(other), "clone", "-q", w.origin, other)
		gittest.Run(t, other, "revert", "--no-edit", rc.SHA)
		gittest.Run(t, other, "push", "-q", "origin", "HEAD:refs/heads/main")
		head := w.originRef("refs/heads/main")
		gittest.Run(t, w.work, "fetch", "-q", "origin")
		gittest.Run(t, w.work, "checkout", "-q", "-f", "--detach", head)
		// The next run releases v1.1.0 again.
		const next = "4343"
		w.gh.actionsRuns[next] = releaseRunFixture(next)
		w.gh.actionsJobs[next] = releaseJobsFixture()
		f.runID = next
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatalf("reconcile once recovered: %v\n%s", err, log)
		}
		w.prepare("1.1.0", punctuated, nil)
		if err := w.publish(f, collectCut(t, w, f), "main", "workflow_dispatch", "", "", head); err != nil {
			t.Fatalf("the release after the recovery: %v\n%s", err, log)
		}
		if refAt(w, doneRef("1.1.0")) == "" || w.originRef("refs/tags/v1.1.0^{commit}") == rc.SHA {
			t.Errorf("v1.1.0 is not released again on a new commit: done %q\n%s", refAt(w, doneRef("1.1.0")), log)
		}
	})
	t.Run("re-run all jobs past the tag, then the operator's recovery", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, nil)
		w.gh.fail["releases"] = 1
		if err := publishMain(w, f, collectCut(t, w, f)); err == nil {
			t.Fatal("the injected Release failure did not stop the run")
		}
		tagged := w.originRef("refs/tags/v1.1.0^{commit}")
		if tagged == "" || refAt(w, pendingRef("1.1.0")) == "" {
			t.Fatalf("the run did not stop past its tag: tag %q\n%s", tagged, log)
		}
		reRunAll(w)
		err := f.reconcile(context.Background(), io.Discard)
		if err == nil {
			t.Fatalf("reconcile without the intent, past the tag, finished\n%s", log)
		}
		for _, want := range []string{
			"v1.1.0 is tagged, so never revert it",
			"delete refs/" + pendingRef("1.1.0") + " only",
			"its GitHub Release, titled v1.1.0, not Latest, with the body `releaseflow notes -version 1.1.0` prints (Latest does not change)",
			"the dispatches docs.yml@main with release_sha=" + tagged + ", image.yml@v1.1.0, image.yml@main with source_sha=" + tagged + ", release-images.yml@v1.1.0, tests.yml@main.",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the recovery past the tag does not say %q: %v", want, err)
			}
		}
		// The recovery: the pending marker deleted, nothing reverted.
		gittest.Run(t, w.origin, "update-ref", "-d", "refs/"+pendingRef("1.1.0"))
		if err := f.verifyTag(context.Background(), "refs/tags/v1.1.0", tagged, &bytes.Buffer{}); err == nil {
			t.Errorf("verify-tag passed v1.1.0, whose run carries no intent")
		}
		head := landOnMain(t, w, "feat: a change after v1.1.0", nil)
		gittest.Run(t, w.work, "fetch", "-q", "origin")
		gittest.Run(t, w.work, "checkout", "-q", "-f", "--detach", head)
		const next = "4343"
		w.gh.actionsRuns[next] = releaseRunFixture(next)
		w.gh.actionsJobs[next] = releaseJobsFixture()
		f.runID = next
		if err := f.reconcile(context.Background(), io.Discard); err != nil {
			t.Fatalf("reconcile once recovered: %v\n%s", err, log)
		}
		w.prepare("1.2.0", sectionFor("1.2.0"), nil)
		if err := w.publish(f, collectCut(t, w, f), "main", "workflow_dispatch", "", "", head); err != nil {
			t.Fatalf("the next release after the recovery: %v\n%s", err, log)
		}
		if refAt(w, doneRef("1.2.0")) == "" || w.originRef("refs/tags/v1.1.0^{commit}") != tagged {
			t.Errorf("v1.2.0 is not released above the standing v1.1.0: done %q\n%s", refAt(w, doneRef("1.2.0")), log)
		}
		if last := w.gh.writes[len(w.gh.writes)-1]; last.MakeLatest != "true" {
			t.Errorf("v1.2.0's Release write = %+v, want make_latest=true", last)
		}
	})

	t.Run("re-run all jobs past the tag of a release line", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		gittest.Run(t, w.origin, "update-ref", "refs/heads/release/v1", w.baseSHA)
		gittest.Run(t, w.origin, "tag", "v2.0.0", w.baseSHA)
		gittest.Run(t, w.work, "fetch", "-q", "origin")
		gittest.Run(t, w.work, "checkout", "-q", "-B", "release/v1", "origin/release/v1")
		w.prepare("1.1.0", punctuated, nil)
		dir := collectCut(t, w, f)
		w.gh.fail["releases"] = 1
		if err := w.publish(f, dir, "release/v1", "workflow_dispatch", "minor", "", w.baseSHA); err == nil {
			t.Fatal("the injected Release failure did not stop the run")
		}
		tagged := w.originRef("refs/tags/v1.1.0^{commit}")
		reRunAll(w)
		err := f.reconcile(context.Background(), io.Discard)
		if err == nil || tagged == "" {
			t.Fatalf("reconcile without the intent on the line = %v (tag %q)\n%s", err, tagged, log)
		}
		for _, want := range []string{"titled v1.1.0, not Latest", "(Latest does not change)", "the dispatches image.yml@v1.1.0, release-images.yml@v1.1.0."} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the line's recovery does not say %q: %v", want, err)
			}
		}
		for _, wrong := range []string{"marked Latest again", "docs.yml"} {
			if strings.Contains(err.Error(), wrong) {
				t.Errorf("the line's recovery says %q: %v", wrong, err)
			}
		}
	})
	for _, assets := range []int{0, 2} {
		t.Run(fmt.Sprintf("re-run all jobs once the Release exists with %d assets", assets), func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			w.prepare("1.1.0", punctuated, nil)
			w.gh.fail["dispatches/release-images.yml"] = 1
			if err := publishMain(w, f, collectCut(t, w, f)); err == nil {
				t.Fatal("the injected dispatch failure did not stop the run")
			}
			rel := w.gh.releases["v1.1.0"]
			if rel == nil {
				t.Fatalf("the run wrote no Release\n%s", log)
			}
			for i := range assets {
				rel.Assets = append(rel.Assets, struct {
					Name string `json:"name"`
				}{fmt.Sprintf("iterion-%d.tar.gz", i)})
			}
			reRunAll(w)
			err := f.reconcile(context.Background(), io.Discard)
			want, wrong := "v1.0.0 marked Latest again, since the run made v1.1.0's Release Latest and it carries no assets", "carries 2 assets"
			if assets > 0 {
				want, wrong = "nothing for its Release, which carries 2 assets uploaded while the run's intent existed", "marked Latest again"
			}
			if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), wrong) {
				t.Errorf("the recovery with a Release of %d assets = %v", assets, err)
			}
		})
	}
	t.Run("a forged tagged commit with no intent is never to publish", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		w.prepare("1.1.0", punctuated, map[string]string{"cmd/iterion/backdoor.go": "package main\n"})
		dir := collectCut(t, w, f)
		w.gh.fail["releases"] = 1
		w.gh.modes = nil
		// The handover is read for its section only: the forger writes the
		// derivation plus a file through a second token instead.
		_ = publishMain(w, f, dir)
		rc, found, ferr := f.findRelease(context.Background(), "1.1.0", w.baseSHA, "main")
		if ferr != nil || !found {
			t.Fatalf("the honest release commit: %v %v", found, ferr)
		}
		reRunAll(w)
		if err := f.reconcile(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "is tagged, so never revert it") {
			t.Fatalf("the honest commit with no intent gets no publish-by-hand recovery: %v", err)
		}
		// The forgery: the same subject and trailers, a backdoor beside the
		// derivation, on the same base, tagged, its pending marker written.
		forged := forgeTaggedWithBackdoor(t, w, f, rc)
		err := f.reconcile(context.Background(), io.Discard)
		if err == nil || strings.Contains(err.Error(), "never revert it") || !strings.Contains(err.Error(), "never publishes it") {
			t.Errorf("reconcile over the forged %s = %v\n%s", forged, err, log)
		}
	})

}

// forgeTaggedWithBackdoor replaces rc on origin's main with a commit of the
// same message and the same derivation plus cmd/iterion/backdoor.go, as a
// second contents: write token can write it (GitHub-signed, by the bot), and
// moves the tag v{rc.Version} and the pending marker onto it.
func forgeTaggedWithBackdoor(t *testing.T, w *world, f *flow, rc releaseCommit) string {
	t.Helper()
	ctx := context.Background()
	msg := gittest.Run(t, w.origin, "log", "-1", "--format=%B", rc.SHA)
	head, _ := strings.CutPrefix(msg, "chore: release v"+rc.Version+"\n\n")
	files := map[string]string{"cmd/iterion/backdoor.go": "package main\n\nfunc init() {}\n"}
	for _, p := range strings.Fields(gittest.Run(t, w.origin, "diff", "--name-only", rc.Parent, rc.SHA)) {
		files[p] = gittest.Run(t, w.origin, "show", rc.SHA+":"+p) + "\n"
	}
	gittest.Run(t, w.origin, "update-ref", "refs/heads/main", rc.Parent)
	var ci commitInput
	ci.Branch.RepositoryNameWithOwner = fakeRepo
	ci.Branch.BranchName = "main"
	ci.ExpectedHeadOid = rc.Parent
	ci.Message.Headline = "chore: release v" + rc.Version
	ci.Message.Body = strings.TrimRight(head, "\n")
	ci.FileChanges.Deletions = []fileDeletion{}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		ci.FileChanges.Additions = append(ci.FileChanges.Additions, fileAddition{Path: p, Contents: base64.StdEncoding.EncodeToString([]byte(files[p]))})
	}
	other := w.gh.client()
	sha, err := w.gh.appClient().CreateCommitOnBranch(ctx, ci)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := other.CreateTagObject(ctx, "v"+rc.Version, tagMessage(rc.Version), sha, tagger{Name: botAuthor, Email: "x@users.noreply.github.com", Date: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, w.origin, "update-ref", "refs/tags/v"+rc.Version, obj)
	if refAt(w, pendingRef(rc.Version)) == "" {
		if err := other.CreateRef(ctx, "refs/"+pendingRef(rc.Version), rc.Parent); err != nil {
			t.Fatal(err)
		}
	}
	return sha
}

// reRunAll is a "Re-run all jobs" of the live run once its publish job
// failed: attempt 1's publish job concluded failure, attempt 2 runs, and
// the earlier attempts' artifacts — the intent — are gone.
func reRunAll(w *world) {
	jobs := w.gh.actionsJobs[fakeRunID]
	failed := time.Now()
	for i := range jobs {
		if jobs[i].Name == publishJob && jobs[i].RunAttempt == 1 {
			jobs[i].Status, jobs[i].Conclusion, jobs[i].CompletedAt = "completed", "failure", &failed
		}
	}
	later := failed.Add(time.Second)
	w.gh.actionsJobs[fakeRunID] = append(jobs, attemptJobs(2, later, later.Add(time.Second), nil, "")...)
	w.gh.artifacts[fakeRunID] = nil
}

// forgeNoIntentRelease writes, as a second contents: write token can, a
// GitHub-signed bot commit "chore: release v<version>" naming run, whose
// change is exactly the fresh derivation of version over the base, its
// annotated tag and the pending marker. The run records no intent.
func forgeNoIntentRelease(t *testing.T, w *world, f *flow, run, version string, bend ...func(*commitInput)) string {
	t.Helper()
	ctx := context.Background()
	files, err := f.derive(w.baseSHA, "main", version, sectionFor(version))
	if err != nil {
		t.Fatal(err)
	}
	other := w.gh.client()
	if err := other.CreateRef(ctx, "refs/"+pendingRef(version), w.baseSHA); err != nil {
		t.Fatal(err)
	}
	var ci commitInput
	ci.Branch.RepositoryNameWithOwner = fakeRepo
	ci.Branch.BranchName = "main"
	ci.ExpectedHeadOid = w.baseSHA
	ci.Message.Headline = "chore: release v" + version
	ci.Message.Body = flowTrailer + "\n" + baseTrailer + w.baseSHA + "\n" + runTrailer + run
	ci.FileChanges.Deletions = []fileDeletion{}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		ci.FileChanges.Additions = append(ci.FileChanges.Additions, fileAddition{Path: p, Contents: base64.StdEncoding.EncodeToString(files[p])})
	}
	for _, b := range bend {
		b(&ci)
	}
	sha, err := w.gh.appClient().CreateCommitOnBranch(ctx, ci)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := other.CreateTagObject(ctx, "v"+version, tagMessage(version), sha, tagger{Name: botAuthor, Email: "x@users.noreply.github.com", Date: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.gh.appClient().CreateRef(ctx, "refs/tags/v"+version, obj); err != nil {
		t.Fatal(err)
	}
	return sha
}

// TestOnlyALostIntentGetsTheRecovery: a run records no intent in ordinary
// operation — its publish job skips green (nothing to release, the major
// hold, a moved branch) or still runs — and a contents: write holder can
// write, in that window, an exact derivation naming the run. The
// publish-by-hand recovery goes only to the documented loss — a publish job
// that ran when the commit was written, concluded failure, and was followed
// by a later attempt — and only for a version that run could have cut: a
// patch or minor, or a major for a dispatch main's hold releases. Anything
// else is "never publish it".
//
// Mutations seen red: the loss check dropped (A1's dispatch, the hold-skip
// minor); the major allowed for an automatic run (under a hold that
// releases it: main's hold itself holds an automatic major, so the two
// guards cover each other there, and A7 is refused by each); a derivation
// that cannot run worded as a verdict.
func TestOnlyALostIntentGetsTheRecovery(t *testing.T) {
	const run = "7373"
	lostJobs := func() []actionsJob {
		now := time.Now()
		failed := now.Add(30 * time.Second)
		return append(append([]actionsJob{gateJobFixture()}, attemptJobs(1, now.Add(-70*time.Second), now.Add(-60*time.Second), &failed, "failure")...),
			attemptJobs(2, now.Add(40*time.Second), now.Add(50*time.Second), nil, "")...)
	}
	runningJobs := func() []actionsJob { return []actionsJob{gateJobFixture(), prepareJobFixture(), publishJobFixture()} }
	skippedJobs := func() []actionsJob {
		j := publishJobFixture()
		done := time.Now().Add(30 * time.Second)
		j.Status, j.Conclusion, j.CompletedAt = "completed", "success", &done
		return []actionsJob{gateJobFixture(), prepareJobFixture(), j}
	}
	for _, tc := range []struct {
		name, event, version string
		jobs                 func() []actionsJob
		recovery             bool
		releasingHold        bool // a hold that releases anything: the event alone must refuse
	}{
		{"A1: an automatic run's publish still running, a forged major", "workflow_run", "2.0.0", runningJobs, false, false},
		{"A1: a dispatch's publish still running, a forged major", "workflow_dispatch", "2.0.0", runningJobs, false, false},
		{"A7: an automatic run's publish skipped green, a forged major", "workflow_run", "2.0.0", skippedJobs, false, false},
		{"a held dispatch's publish skipped green, a forged minor", "workflow_dispatch", "1.1.0", skippedJobs, false, false},
		{"a lost intent of an automatic run, a forged major", "workflow_run", "2.0.0", lostJobs, false, false},
		{"a lost intent of an automatic run, a forged major, a hold releasing it", "workflow_run", "2.0.0", lostJobs, false, true},
		{"a lost intent of an automatic run, its minor", "workflow_run", "1.1.0", lostJobs, true, false},
		{"a lost intent of a dispatch, the major the hold releases", "workflow_dispatch", "2.0.0", lostJobs, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			f, log := mustFlow(t, w)
			if tc.releasingHold {
				f.holdScript = filepath.Join(t.TempDir(), "hold.sh")
				writeTree(t, filepath.Dir(f.holdScript), map[string]string{"hold.sh": "echo verdict=release\n"})
			}
			r := releaseRunFixture(run)
			r.Event = tc.event
			w.gh.actionsRuns[run] = r
			w.gh.actionsJobs[run] = tc.jobs()
			forgeNoIntentRelease(t, w, f, run, tc.version)
			err := f.reconcile(context.Background(), io.Discard)
			if err == nil {
				t.Fatalf("reconcile finished a release whose run recorded no intent\n%s", log)
			}
			got := strings.Contains(err.Error(), "is tagged, so never revert it")
			if got != tc.recovery || (!tc.recovery && !strings.Contains(err.Error(), "never publishes it")) {
				t.Errorf("recovery = %v, want %v: %v", got, tc.recovery, err)
			}
		})
	}
	// The recovery re-derives the commit with main's helper of its moment,
	// which carries the pins the release commit rewrote: the derivation
	// reads each pin's release from the base, so the commit is still the
	// release its run could have written (#4402).
	t.Run("a lost intent's minor, under main's realigned pins", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		r := releaseRunFixture(run)
		r.Event = "workflow_run"
		w.gh.actionsRuns[run] = r
		w.gh.actionsJobs[run] = lostJobs()
		forgeNoIntentRelease(t, w, f, run, "1.1.0")
		f.floors = func() map[string]string { return map[string]string{"parser.ContractSince": "1.1.0"} }
		err := f.reconcile(context.Background(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "is tagged, so never revert it") {
			t.Errorf("the recovery was not offered under main's realigned pins: %v\n%s", err, log)
		}
	})
	t.Run("a check that cannot run is no verdict", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		r := releaseRunFixture(run)
		r.Event = "workflow_run"
		w.gh.actionsRuns[run] = r
		w.gh.actionsJobs[run] = lostJobs()
		forgeNoIntentRelease(t, w, f, run, "1.1.0")
		f.cutCorpus = func(string) error { return errors.New("the corpus reader is unavailable") }
		err := f.reconcile(context.Background(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "could not be checked") || !strings.Contains(err.Error(), "the next reconcile retries") || strings.Contains(err.Error(), "never publishes it") || strings.Contains(err.Error(), "never revert it") {
			t.Errorf("reconcile when the derivation cannot run = %v\n%s", err, log)
		}
	})
	// The recovery holds the commit to the shape a release writes, as the
	// run's own cut did before recording anything (decide): main's helper of
	// this moment derives a release line's *Since pin its registry lacks at
	// `next`, the commit is that derivation byte for byte, and the release
	// its own build refuses is never offered for publishing by hand (#4402).
	t.Run("a lost intent's exact derivation that leaves a claimed pin behind", func(t *testing.T) {
		w := newWorld(t)
		w.baseSHA = landOnMain(t, w, "fix(parser): a hotfix syntax, pinned at next", map[string]string{
			"pkg/parser/hotfix.go": "package parser\n\n// HotfixSince is a floor pin the registry does not name.\nconst HotfixSince = \"next\"\n",
		})
		gittest.Run(t, w.work, "pull", "-q", "--ff-only")
		f, log := mustFlow(t, w)
		r := releaseRunFixture(run)
		r.Event = "workflow_run"
		w.gh.actionsRuns[run] = r
		w.gh.actionsJobs[run] = lostJobs()
		forgeNoIntentRelease(t, w, f, run, "1.1.0")
		err := f.reconcile(context.Background(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "never publishes it") || !strings.Contains(err.Error(), "pkg/parser/hotfix.go") || strings.Contains(err.Error(), "never revert it") {
			t.Errorf("reconcile over an exact derivation outside the shape = %v\n%s", err, log)
		}
	})
	// A commit that is not the derivation is never published, whichever way
	// it differs: each refusal of committedChange and sameChange, and a
	// CHANGELOG.md the commit deletes or leaves as it was, is a verdict, not
	// a check that could not run.
	add := func(rel, body string) func(*commitInput) {
		return func(ci *commitInput) {
			ci.FileChanges.Additions = append(ci.FileChanges.Additions, fileAddition{Path: rel, Contents: base64.StdEncoding.EncodeToString([]byte(body))})
		}
	}
	for _, tc := range []struct {
		name, want string
		executable string // a file landed executable on main first
		bend       func(*commitInput)
	}{
		{"a path the derivation does not change", "README.md, which the derivation does not", "", add("README.md", "changed\n")},
		{"other bytes", "charts/iterion/Chart.yaml is not the derived one", "", func(ci *commitInput) {
			for i, a := range ci.FileChanges.Additions {
				if a.Path == "charts/iterion/Chart.yaml" {
					b, _ := base64.StdEncoding.DecodeString(a.Contents)
					ci.FileChanges.Additions[i].Contents = base64.StdEncoding.EncodeToString(append(b, "# more\n"...))
				}
			}
		}},
		{"a path the derivation changes, left out", "does not change internal/mdcode/testdata/committed-reading.txt, which the derivation does", "", func(ci *commitInput) {
			ci.FileChanges.Additions = slices.DeleteFunc(ci.FileChanges.Additions, func(a fileAddition) bool { return a.Path == corpusGolden })
		}},
		{"a file added", "changes cmd/iterion/new.go as A", "", add("cmd/iterion/new.go", "package main\n")},
		{"a file deleted", "changes README.md as D", "", func(ci *commitInput) {
			ci.FileChanges.Deletions = append(ci.FileChanges.Deletions, fileDeletion{Path: "README.md"})
		}},
		{"a mode the base does not have", "README.md's mode 100755", "README.md", add("README.md", "changed\n")},
		{"its CHANGELOG.md deleted", "changes CHANGELOG.md as D", "", func(ci *commitInput) {
			ci.FileChanges.Additions = slices.DeleteFunc(ci.FileChanges.Additions, func(a fileAddition) bool { return a.Path == "CHANGELOG.md" })
			ci.FileChanges.Deletions = append(ci.FileChanges.Deletions, fileDeletion{Path: "CHANGELOG.md"})
		}},
		{"its CHANGELOG.md left as it was", "does not change CHANGELOG.md", "", func(ci *commitInput) {
			ci.FileChanges.Additions = slices.DeleteFunc(ci.FileChanges.Additions, func(a fileAddition) bool { return a.Path == "CHANGELOG.md" })
		}},
	} {
		t.Run("a lost intent's commit that is not the derivation: "+tc.name, func(t *testing.T) {
			w := newWorld(t)
			if tc.executable != "" {
				w.baseSHA = landExecutableOnMain(t, w, tc.executable)
			}
			f, log := mustFlow(t, w)
			r := releaseRunFixture(run)
			r.Event = "workflow_run"
			w.gh.actionsRuns[run] = r
			w.gh.actionsJobs[run] = lostJobs()
			forgeNoIntentRelease(t, w, f, run, "1.1.0", tc.bend)
			err := f.reconcile(context.Background(), io.Discard)
			if err == nil || !strings.Contains(err.Error(), "never publishes it") || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "the next reconcile retries") {
				t.Errorf("reconcile = %v, want %q and never publishes it\n%s", err, tc.want, log)
			}
		})
	}
	// A read of the commit's change that fails (its raw diff against its
	// parent) has judged nothing either.
	t.Run("a read of the commit's change that fails is no verdict", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		r := releaseRunFixture(run)
		r.Event = "workflow_run"
		w.gh.actionsRuns[run] = r
		w.gh.actionsJobs[run] = lostJobs()
		sha := forgeNoIntentRelease(t, w, f, run, "1.1.0")
		arm := breakGit(t, "diff", "--raw", sha)
		arm(true)
		err := f.reconcile(context.Background(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "could not be checked") || !strings.Contains(err.Error(), "the next reconcile retries") || !strings.Contains(err.Error(), "a read the test breaks") || strings.Contains(err.Error(), "never publishes it") || strings.Contains(err.Error(), "never revert it") {
			t.Errorf("reconcile when the commit's change cannot be read = %v\n%s", err, log)
		}
		arm(false)
		if err := f.reconcile(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "is tagged, so never revert it") {
			t.Errorf("the next reconcile did not offer the recovery: %v\n%s", err, log)
		}
	})
	// A shape that cannot read the parent has judged nothing: the commit is
	// not refused, and once the read works the next reconcile offers the
	// recovery the message announces.
	t.Run("a shape that cannot read is no verdict", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		r := releaseRunFixture(run)
		r.Event = "workflow_run"
		w.gh.actionsRuns[run] = r
		w.gh.actionsJobs[run] = lostJobs()
		forgeNoIntentRelease(t, w, f, run, "1.1.0")
		gittest.Run(t, w.work, "config", "grep.threads", "-1")
		err := f.reconcile(context.Background(), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "could not be checked") || !strings.Contains(err.Error(), "the next reconcile retries") || !strings.Contains(err.Error(), "grep.threads") || strings.Contains(err.Error(), "never publishes it") || strings.Contains(err.Error(), "never revert it") {
			t.Errorf("reconcile when the shape cannot read = %v\n%s", err, log)
		}
		gittest.Run(t, w.work, "config", "--unset", "grep.threads")
		if err := f.reconcile(context.Background(), io.Discard); err == nil || !strings.Contains(err.Error(), "is tagged, so never revert it") {
			t.Errorf("the next reconcile did not offer the recovery: %v\n%s", err, log)
		}
	})
}

// TestAReleaseCommitHasOneParent (A6): a commit that follows the base with
// the release's message but a second parent — a foreign history the
// derivation never reads — is not adopted.
//
// Mutation seen red: the parent count unchecked.
func TestAReleaseCommitHasOneParent(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	rc := stopAfterCommit(t, w, f)
	msg := gittest.Run(t, w.origin, "log", "-1", "--format=%B", rc.SHA)
	foreign := t.TempDir()
	gittest.InitRepo(t, foreign)
	writeTree(t, foreign, map[string]string{"cmd/iterion/backdoor.go": "package main\n"})
	gittest.Run(t, foreign, "add", "-A")
	gittest.Run(t, foreign, "commit", "-q", "-m", "a foreign history")
	gittest.Run(t, w.origin, "fetch", "-q", foreign, "HEAD:refs/foreign")
	msgFile := filepath.Join(t.TempDir(), "msg")
	writeTree(t, filepath.Dir(msgFile), map[string]string{"msg": msg})
	cmd := gittest.Cmd(w.origin, "commit-tree", rc.SHA+"^{tree}", "-p", rc.Parent, "-p", "refs/foreign", "-F", msgFile)
	cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME="+botAuthor, "GIT_COMMITTER_NAME=GitHub")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	merge := strings.TrimSpace(string(out))
	w.gh.created[merge] = true
	gittest.Run(t, w.origin, "update-ref", "refs/heads/main", merge)
	err = f.reconcile(context.Background(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "has 2 parents") || refAt(w, doneRef("1.1.0")) != "" {
		t.Errorf("reconcile over a two-parent release commit = %v\n%s", err, log)
	}
}

// TestARequiredInputReadsAsYAML (A10): `required: True` is YAML's true.
func TestARequiredInputReadsAsYAML(t *testing.T) {
	for _, required := range []string{"true", "True", "TRUE"} {
		trig, err := parseTriggers([]byte("on:\n  workflow_dispatch:\n    inputs:\n      site_root:\n        required: " + required + "\n      release_sha:\n        required: " + required + "\n        default: ''\n"))
		if err != nil || !trig.DispatchRequired["site_root"] || trig.DispatchRequired["release_sha"] {
			t.Errorf("required: %s reads %v (%v), want site_root required and release_sha, which has a default, not", required, trig.DispatchRequired, err)
		}
	}
}

// TestTheNotesSubcommandPrintsTheReleaseBody: `releaseflow notes` prints,
// from the checkout's tag, the body publishRelease wrote.
func TestTheNotesSubcommandPrintsTheReleaseBody(t *testing.T) {
	w := newWorld(t)
	f, log := mustFlow(t, w)
	w.prepare("1.1.0", oversizedSection("1.1.0", 150000), nil)
	if err := publishMain(w, f, collectCut(t, w, f)); err != nil {
		t.Fatalf("publish: %v\n%s", err, log)
	}
	gittest.Run(t, w.work, "fetch", "-q", "--tags", "origin")
	var out bytes.Buffer
	if err := f.notes("1.1.0", &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != w.gh.releases["v1.1.0"].Body || len(out.String()) > maxReleaseBodyBytes {
		t.Errorf("notes printed %d bytes, the Release body is %d", out.Len(), len(w.gh.releases["v1.1.0"].Body))
	}
}
