package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
		}, "carries 0 release-intent artifacts"},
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
		}, "is not the derivation"},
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
			w.gh.actionsJobs[fakeRunID] = []actionsJob{gateJobFixture(), prepareJobFixture(), {Name: publishJob, Status: "queued"}}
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
			err := f.reconcile(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) || refAt(w, doneRef("1.1.0")) != "" {
				t.Errorf("reconcile = %v, want %q and nothing finished\n%s", err, tc.want, log)
			}
		})
	}
	t.Run("the recorded intent is adopted and published", func(t *testing.T) {
		w := newWorld(t)
		f, log := mustFlow(t, w)
		rc := stopAfterCommit(t, w, f)
		if err := f.reconcile(context.Background()); err != nil || refAt(w, doneRef("1.1.0")) == "" {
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
			if err := f.reconcile(context.Background()); err != nil || refAt(w, doneRef("1.1.0")) == "" {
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
		err = f.reconcile(context.Background())
		if err == nil || !strings.Contains(err.Error(), "after its publish job completed") || refAt(w, doneRef("1.1.0")) != "" {
			t.Errorf("reconcile = %v\n%s", err, log)
		}
	})
}
