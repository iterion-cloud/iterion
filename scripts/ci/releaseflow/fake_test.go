package main

// floortest:exempt next — the fixture pins the syntax floors to the
// symbolic "next" the release cut rewrites: these tests prove the cut
// rewrites exactly those pins to the version released, so they spell the
// symbol, never a below-floor probe.

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/gittest"
)

const (
	fakeRepo  = "iterion-cloud/iterion"
	fakeToken = "job-token"
	// fakeAppToken is the release app's installation token. The fake holds
	// both tokens to main's ruleset as GitHub does: createCommitOnBranch is
	// refused with the job token and the app token is refused everywhere
	// else, so a flow that sends either one to the wrong place goes red.
	fakeAppToken = "app-token"
	// fakeOperatorToken is the operator's own token, the one identity of the
	// three that may write a pull request: no job of version.yml holds that
	// permission.
	fakeOperatorToken = "operator-token"
	// fakeAppAuthor is the identity GitHub writes on a commit the release
	// app's token creates.
	fakeAppAuthorName  = "iterion-cloud-release[bot]"
	fakeAppAuthorEmail = "368886220+iterion-cloud-release[bot]@users.noreply.github.com"
)

// fakeGitHub is GitHub as releaseflow uses it, backed by a real bare
// repository: createCommitOnBranch writes a commit there under its
// compare-and-swap, the tag endpoints write tag objects and refs there, and
// a clone fetches what they wrote. Releases and workflow runs live in memory.
// Each write can be made to fail before it applies, or to apply and lose its
// answer.
type fakeGitHub struct {
	t    *testing.T
	bare string
	srv  *httptest.Server

	mu      sync.Mutex
	calls   []string // "METHOD path", in order
	commits []commitInput
	created map[string]bool // commits createCommitOnBranch wrote
	// jobTokenCommits counts createCommitOnBranch calls made with the job
	// token, and appTokenElsewhere every other call made with the app's:
	// both stay empty for a flow that sends each token where it belongs.
	jobTokenCommits   int
	appTokenElsewhere []string
	// jobTokenTags counts release tag refs the job token tried to create,
	// which the tag ruleset refuses.
	jobTokenTags int
	// authorName and authorEmail, when set, replace the release app's
	// identity on the next commits: a commit GitHub signed under another
	// bot account.
	authorName, authorEmail string
	releases                map[string]*release
	writes                  []releaseWrite // every release create and edit, in order
	nextID                  int64
	runs                    map[string][]workflowRun // by workflow file
	// dispatched records every dispatch accepted, "file@ref" plus its
	// inputs.
	dispatched []string

	// Failure injection, keyed by "METHOD route" (route: graphql, git/tags,
	// git/refs, releases, dispatches/<file>): fail answers without applying;
	// lose applies, then answers 502.
	fail, lose map[string]int
	// graphqlError200 answers the mutation with HTTP 200 and this GraphQL
	// error, applying nothing.
	graphqlError200 string
	// dataAndErrors applies the mutation, then answers its data AND an
	// error entry; timeoutAfterApply applies it, then answers `data: null`
	// with an error, as GitHub's GraphQL timeout does.
	dataAndErrors, timeoutAfterApply bool
	// dataAndErrorsMessage, when set, is the message of that error entry.
	dataAndErrorsMessage string
	// casMoves lands a commit on the branch just before the mutation's
	// compare-and-swap reads it: a merge racing the release.
	casMoves bool
	// unsigned and pulls override what the provenance query says of a
	// commit; a commit the fake did not create is unsigned.
	unsigned map[string]bool
	// afterRef, when set, runs once a read of a ref is answered: another
	// writer moving between two reads.
	afterRef func(ref string)
	// beforeRef, when set, runs before a read of a ref is answered, and has
	// it fail by returning false.
	beforeRef func(ref string) bool
	// beforeRuns, when set, runs before a workflow's runs are listed.
	beforeRuns func(file string)
	// refuseDelete, when set, answers a DELETE of a ref that exists.
	refuseDelete func(ref string) (int, string)
	// wroteAt, when set, dates the next commits.
	wroteAt time.Time
	pulls   map[string]int
	// prs are the open and closed pull requests, by number.
	prs map[int]*fakePull
	// gnupg is the keyring GitHub verifies pushed commits and tags with: the
	// keys registered on accounts. Empty, it verifies none.
	gnupg string
	// unread is how many provenance reads of a commit GitHub did not write
	// still answer it has no signature: one it has just received.
	unread int
	// jobTokenPulls counts the pull request writes tried with a token of
	// version.yml.
	jobTokenPulls int
	// runsUnfiltered lists every run of a workflow, whatever head_sha the
	// request asks for.
	runsUnfiltered bool
	// modes writes a path of the next commits with this mode instead of
	// 100644: a commit pushed with git, which the API cannot write, made
	// to pass for signed.
	modes map[string]string
	// actionsRuns and actionsJobs answer GET actions/runs/{id} and its
	// jobs; fakeRunID is main's version.yml with its publish job running.
	actionsRuns map[string]actionsRun
	actionsJobs map[string][]actionsJob
	// artifacts are each run's artifacts, blobs their zips by id.
	artifacts map[string][]actionsArtifact
	blobs     map[int64][]byte
}

// fakePull is one pull request.
type fakePull struct {
	HeadRef, HeadRepo, State string
	Comments                 []string
}

// openPull opens a pull request from repo's branch head.
func (f *fakeGitHub) openPull(number int, repo, head string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prs[number] = &fakePull{HeadRef: head, HeadRepo: repo, State: "open"}
}

// signature reads a pushed object's signature with the registered keys.
func (f *fakeGitHub) signature(sha string) (valid bool, keyID string) {
	if f.gnupg == "" {
		return false, ""
	}
	env := []string{"GNUPGHOME=" + f.gnupg}
	if f.mustGit("cat-file", "-t", sha) == "tag" {
		_, err := f.git("", env, "verify-tag", sha)
		return err == nil, ""
	}
	out, err := f.git("", env, "log", "-1", "--format=%G? %GK", sha)
	if err != nil {
		f.t.Fatal(err)
	}
	good, id, _ := strings.Cut(out, " ")
	return good == "G" || good == "U", id
}

// addArtifact uploads a one-file artifact into run id, now, the way
// actions/upload-artifact does from a job of that run.
func (f *fakeGitHub) addArtifact(id, name, file string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(file)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := w.Write(content); err != nil {
		f.t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		f.t.Fatal(err)
	}
	f.nextID++
	now := time.Now()
	f.artifacts[id] = append(f.artifacts[id], actionsArtifact{ID: f.nextID, Name: name, Size: int64(buf.Len()), CreatedAt: &now})
	f.blobs[f.nextID] = buf.Bytes()
}

// fakeRunID is the run the world's flow publishes as.
const fakeRunID = "4242"

// releaseRunFixture is a run of main's version.yml whose publish job
// started at started and has not completed.
func releaseRunFixture(id string) actionsRun {
	r := actionsRun{Path: releaseWorkflow, Event: "workflow_dispatch", HeadBranch: "main"}
	fmt.Sscan(id, &r.ID)
	r.Repository.FullName = fakeRepo
	return r
}

func newFakeGitHub(t *testing.T, bare string) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{
		t: t, bare: bare,
		created:     map[string]bool{},
		releases:    map[string]*release{},
		runs:        map[string][]workflowRun{},
		fail:        map[string]int{},
		lose:        map[string]int{},
		unsigned:    map[string]bool{},
		pulls:       map[string]int{},
		prs:         map[int]*fakePull{},
		nextID:      100,
		actionsRuns: map[string]actionsRun{fakeRunID: releaseRunFixture(fakeRunID)},
		actionsJobs: map[string][]actionsJob{fakeRunID: releaseJobsFixture()},
		artifacts:   map[string][]actionsArtifact{},
		blobs:       map[int64][]byte{},
	}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) client() *client {
	return f.clientWith(fakeToken)
}

// appClient is a client on the release app's token: the committer.
func (f *fakeGitHub) appClient() *client {
	return f.clientWith(fakeAppToken)
}

func (f *fakeGitHub) clientWith(token string) *client {
	c := newClient(f.srv.URL, f.srv.URL+"/graphql", fakeRepo, token)
	c.http = f.srv.Client()
	c.http.Timeout = 2 * time.Minute
	return c
}

// git runs git in the bare repository.
func (f *fakeGitHub) git(stdin string, env []string, args ...string) (string, error) {
	cmd := gittest.Cmd(f.bare, args...)
	cmd.Env = append(cmd.Env, env...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, ee.Stderr)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (f *fakeGitHub) mustGit(args ...string) string {
	f.t.Helper()
	out, err := f.git("", nil, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fakeGitHub) take(m map[string]int, key string) bool {
	if m[key] > 0 {
		m[key]--
		return true
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	auth := r.Header.Get("Authorization")
	if auth != "Bearer "+fakeOperatorToken && auth != "Bearer "+fakeToken && auth != "Bearer "+fakeAppToken {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	body, _ := io.ReadAll(r.Body)
	commit := r.URL.Path == "/graphql" && strings.Contains(string(body), "createCommitOnBranch")
	// A release tag's ref: a job's own token never creates one (#4427).
	tagRef := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/refs") && strings.Contains(string(body), `"ref":"refs/tags/v`)
	pullWrite := r.Method != http.MethodGet && (strings.Contains(r.URL.Path, "/pulls/") || strings.Contains(r.URL.Path, "/issues/"))
	switch {
	case pullWrite && auth != "Bearer "+fakeOperatorToken:
		f.jobTokenPulls++
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	case commit && auth != "Bearer "+fakeAppToken:
		f.jobTokenCommits++
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"createCommitOnBranch": nil}, "errors": []map[string]string{{"type": "FORBIDDEN", "message": "Repository rule violations found: the job token cannot write main"}}})
		return
	case tagRef && auth != "Bearer "+fakeAppToken:
		f.jobTokenTags++
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Repository rule violations found\n\nCannot create ref due to creations being restricted."})
		return
	case !commit && !tagRef && auth == "Bearer "+fakeAppToken:
		f.appTokenElsewhere = append(f.appTokenElsewhere, r.Method+" "+r.URL.RequestURI())
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	if r.URL.Path == "/graphql" {
		f.graphql(w, body)
		return
	}
	if blob, ok := strings.CutPrefix(r.URL.Path, "/blob/"); ok {
		var id int64
		fmt.Sscan(blob, &id)
		content, kept := f.blobs[id]
		if !kept {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(content)
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/repos/"+fakeRepo+"/")
	if !ok {
		f.t.Errorf("fake GitHub: request outside the repository: %s %s", r.Method, r.URL)
		writeJSON(w, http.StatusNotFound, nil)
		return
	}
	route := r.Method + " " + rest
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "commits/") && strings.HasSuffix(rest, "/pulls"):
		sha := strings.TrimSuffix(strings.TrimPrefix(rest, "commits/"), "/pulls")
		f.listPulls(w, func(p *fakePull) bool {
			tip, err := f.git("", nil, "rev-parse", "--verify", "refs/heads/"+p.HeadRef)
			return err == nil && tip == sha
		})
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "compare/"):
		base, head, _ := strings.Cut(strings.TrimPrefix(rest, "compare/"), "...")
		status := "diverged"
		if _, err := f.git("", nil, "cat-file", "-e", base+"^{commit}"); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		} else if base == head {
			status = "identical"
		} else if _, err := f.git("", nil, "merge-base", "--is-ancestor", base, head); err == nil {
			status = "ahead"
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": status})
	case route == "GET pulls":
		q := r.URL.Query()
		f.listPulls(w, func(p *fakePull) bool {
			owner, _, _ := strings.Cut(p.HeadRepo, "/")
			return p.State == q.Get("state") && owner+":"+p.HeadRef == q.Get("head")
		})
	case r.Method == http.MethodPatch && strings.HasPrefix(rest, "pulls/"):
		var n int
		fmt.Sscan(strings.TrimPrefix(rest, "pulls/"), &n)
		var in struct{ State string }
		if json.Unmarshal(body, &in) != nil || f.prs[n] == nil {
			writeJSON(w, http.StatusNotFound, nil)
			return
		}
		if f.take(f.fail, "pulls") {
			writeJSON(w, http.StatusInternalServerError, nil)
			return
		}
		f.prs[n].State = in.State
		writeJSON(w, http.StatusOK, map[string]int{"number": n})
	case strings.HasPrefix(rest, "issues/") && strings.HasSuffix(rest, "/comments"):
		var n int
		fmt.Sscan(strings.TrimSuffix(strings.TrimPrefix(rest, "issues/"), "/comments"), &n)
		if r.Method == http.MethodPost {
			var in struct{ Body string }
			_ = json.Unmarshal(body, &in)
			f.prs[n].Comments = append(f.prs[n].Comments, in.Body)
		}
		list := []map[string]string{}
		for _, c := range f.prs[n].Comments {
			list = append(list, map[string]string{"body": c})
		}
		writeJSON(w, http.StatusOK, list)
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "git/ref/"):
		f.getRef(w, "refs/"+strings.TrimPrefix(rest, "git/ref/"))
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "git/tags/"):
		f.getTag(w, strings.TrimPrefix(rest, "git/tags/"))
	case route == "POST git/tags":
		f.postTag(w, body)
	case route == "POST git/refs":
		f.postRef(w, body)
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "git/matching-refs/"):
		f.matchingRefs(w, "refs/"+strings.TrimPrefix(rest, "git/matching-refs/"))
	case r.Method == http.MethodDelete && strings.HasPrefix(rest, "git/refs/"):
		f.deleteRef(w, "refs/"+strings.TrimPrefix(rest, "git/refs/"))
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "releases/tags/"):
		// GitHub answers published releases only on this route.
		rel := f.releases[strings.TrimPrefix(rest, "releases/tags/")]
		if rel == nil || rel.Draft {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		writeJSON(w, http.StatusOK, rel)
	case route == "GET releases":
		list := []*release{}
		for _, tag := range slices.Sorted(maps.Keys(f.releases)) {
			list = append(list, f.releases[tag])
		}
		if r.URL.Query().Get("page") != "1" {
			list = []*release{}
		}
		writeJSON(w, http.StatusOK, list)
	case route == "POST releases":
		f.postRelease(w, body)
	case r.Method == http.MethodPatch && strings.HasPrefix(rest, "releases/"):
		f.patchRelease(w, strings.TrimPrefix(rest, "releases/"), body)
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "actions/workflows/") && strings.HasSuffix(rest, "/runs"):
		file := strings.TrimSuffix(strings.TrimPrefix(rest, "actions/workflows/"), "/runs")
		if file != "version.yml" && r.URL.Query().Get("event") != "workflow_dispatch" {
			f.t.Errorf("fake GitHub: runs listed for event %q", r.URL.Query().Get("event"))
		}
		if f.beforeRuns != nil {
			f.beforeRuns(file)
		}
		q := r.URL.Query()
		var runs []workflowRun
		for _, run := range f.runs[file] {
			switch {
			case f.runsUnfiltered:
			case q.Has("head_sha") && run.HeadSHA != q.Get("head_sha"):
				continue
			case q.Has("branch") && run.HeadBranch != q.Get("branch"):
				continue
			}
			runs = append(runs, run)
		}
		// GitHub lists runs newest first, one page of per_page at most.
		slices.Reverse(runs)
		total := len(runs)
		if len(runs) > 100 {
			runs = runs[:100]
		}
		writeJSON(w, http.StatusOK, map[string]any{"total_count": total, "workflow_runs": runs})
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "actions/runs/") && strings.HasSuffix(rest, "/artifacts"):
		name := r.URL.Query().Get("name")
		list := []actionsArtifact{}
		for _, a := range f.artifacts[strings.TrimSuffix(strings.TrimPrefix(rest, "actions/runs/"), "/artifacts")] {
			if name == "" || a.Name == name {
				list = append(list, a)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"total_count": len(list), "artifacts": list})
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "actions/artifacts/") && strings.HasSuffix(rest, "/zip"):
		id := strings.TrimSuffix(strings.TrimPrefix(rest, "actions/artifacts/"), "/zip")
		w.Header().Set("Location", f.srv.URL+"/blob/"+id)
		w.WriteHeader(http.StatusFound)
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "actions/runs/") && strings.HasSuffix(rest, "/jobs"):
		jobs, ok := f.actionsJobs[strings.TrimSuffix(strings.TrimPrefix(rest, "actions/runs/"), "/jobs")]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"total_count": len(jobs), "jobs": jobs})
	case r.Method == http.MethodGet && strings.HasPrefix(rest, "actions/runs/"):
		run, ok := f.actionsRuns[strings.TrimPrefix(rest, "actions/runs/")]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		if run.HeadSHA == "" {
			// The run ran main's definition: main's first commit.
			run.HeadSHA = f.mustGit("rev-list", "--max-parents=0", "refs/heads/main")
		}
		writeJSON(w, http.StatusOK, run)
	case r.Method == http.MethodPost && strings.HasPrefix(rest, "actions/workflows/") && strings.HasSuffix(rest, "/dispatches"):
		f.postDispatch(w, strings.TrimSuffix(strings.TrimPrefix(rest, "actions/workflows/"), "/dispatches"), body)
	default:
		f.t.Errorf("fake GitHub: unexpected %s %s", r.Method, r.URL)
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
	}
}

func (f *fakeGitHub) listPulls(w http.ResponseWriter, match func(*fakePull) bool) {
	list := []map[string]any{}
	for _, n := range slices.Sorted(maps.Keys(f.prs)) {
		if p := f.prs[n]; match(p) {
			list = append(list, map[string]any{"number": n, "head": map[string]any{"ref": p.HeadRef, "repo": map[string]string{"full_name": p.HeadRepo}}})
		}
	}
	writeJSON(w, http.StatusOK, list)
}

func (f *fakeGitHub) lost(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadGateway, map[string]string{"message": "upstream timed out"})
}

func (f *fakeGitHub) graphql(w http.ResponseWriter, body []byte) {
	var req struct {
		Query     string `json:"query"`
		Variables struct {
			Input commitInput `json:"input"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		f.t.Errorf("fake GitHub: unreadable GraphQL request %q (%v)", body, err)
		writeJSON(w, http.StatusBadRequest, nil)
		return
	}
	if strings.Contains(req.Query, "associatedPullRequests") {
		var q struct {
			Variables struct{ Owner, Name, Oid string } `json:"variables"`
		}
		_ = json.Unmarshal(body, &q)
		oid := q.Variables.Oid
		var sig any
		if f.created[oid] && !f.unsigned[oid] {
			sig = map[string]any{"isValid": true, "wasSignedByGitHub": true, "keyId": "B5690EEEBB952194"}
		} else if !f.created[oid] && f.unread > 0 {
			f.unread--
		} else if valid, id := f.signature(oid); !f.created[oid] && id != "" {
			sig = map[string]any{"isValid": valid, "wasSignedByGitHub": false, "keyId": id}
		}
		pulls := f.pulls[oid]
		for _, p := range f.prs {
			if tip, err := f.git("", nil, "rev-parse", "--verify", "refs/heads/"+p.HeadRef); err == nil && tip == oid && p.State == "open" {
				pulls++
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"repository": map[string]any{"object": map[string]any{
			"signature": sig, "associatedPullRequests": map[string]int{"totalCount": pulls},
		}}}})
		return
	}
	if !strings.Contains(req.Query, "createCommitOnBranch") {
		f.t.Errorf("fake GitHub: unexpected GraphQL request %q", req.Query)
		writeJSON(w, http.StatusBadRequest, nil)
		return
	}
	in := req.Variables.Input
	f.commits = append(f.commits, in)
	if f.take(f.fail, "graphql") {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "Server Error"})
		return
	}
	if f.graphqlError200 != "" {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"createCommitOnBranch": nil}, "errors": []map[string]string{{"type": "UNPROCESSABLE", "message": f.graphqlError200}}})
		return
	}
	ref := "refs/heads/" + in.Branch.BranchName
	if f.casMoves {
		tip := f.mustGit("rev-parse", ref)
		tree := f.mustGit("rev-parse", tip+"^{tree}")
		moved, err := f.git("fix: a merge racing the release", nil, "commit-tree", tree, "-p", tip)
		if err != nil {
			f.t.Fatal(err)
		}
		f.mustGit("update-ref", ref, moved)
	}
	head, err := f.git("", nil, "rev-parse", "--verify", ref)
	if err != nil || in.Branch.RepositoryNameWithOwner != fakeRepo {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"createCommitOnBranch": nil}, "errors": []map[string]string{{"type": "NOT_FOUND", "message": "Could not resolve to a branch"}}})
		return
	}
	if head != in.ExpectedHeadOid {
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"createCommitOnBranch": nil}, "errors": []map[string]string{{"type": "STALE_DATA", "message": fmt.Sprintf("Expected branch to point to %q but it did not. Pull and try again.", in.ExpectedHeadOid)}}})
		return
	}
	sha, err := f.writeCommit(in)
	if err != nil {
		f.t.Errorf("fake GitHub: write the commit: %v", err)
		writeJSON(w, http.StatusInternalServerError, nil)
		return
	}
	if f.take(f.lose, "graphql") {
		f.lost(w)
		return
	}
	if f.timeoutAfterApply {
		writeJSON(w, http.StatusOK, map[string]any{"data": nil, "errors": []map[string]string{{"message": "Something went wrong while executing your query. This may be the result of a timeout, or it could be a GitHub bug."}}})
		return
	}
	answer := map[string]any{"data": map[string]any{"createCommitOnBranch": map[string]any{"commit": map[string]string{"oid": sha}}}}
	if f.dataAndErrors {
		answer["errors"] = []map[string]string{{"type": "TIMEOUT", "message": cmp.Or(f.dataAndErrorsMessage, "the operation timed out")}}
	}
	writeJSON(w, http.StatusOK, answer)
}

// writeCommit applies the file changes to the base's tree in a private
// index, commits it as GitHub would (committer GitHub, author the release
// app's bot, whose token alone may write it) and moves the branch under the
// compare-and-swap.
func (f *fakeGitHub) writeCommit(in commitInput) (string, error) {
	index := filepath.Join(f.t.TempDir(), "index")
	env := []string{"GIT_INDEX_FILE=" + index}
	if _, err := f.git("", env, "read-tree", in.ExpectedHeadOid); err != nil {
		return "", err
	}
	for _, a := range in.FileChanges.Additions {
		content, err := base64.StdEncoding.DecodeString(a.Contents)
		if err != nil {
			return "", fmt.Errorf("%s: contents are not base64: %w", a.Path, err)
		}
		blob, err := f.git(string(content), nil, "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		mode := cmp.Or(f.modes[a.Path], "100644")
		if _, err := f.git("", env, "update-index", "--add", "--cacheinfo", mode+","+blob+","+a.Path); err != nil {
			return "", err
		}
	}
	for _, d := range in.FileChanges.Deletions {
		if _, err := f.git("0 "+strings.Repeat("0", 40)+"\t"+d.Path+"\n", env, "update-index", "--index-info"); err != nil {
			return "", err
		}
	}
	tree, err := f.git("", env, "write-tree")
	if err != nil {
		return "", err
	}
	msg := in.Message.Headline
	if in.Message.Body != "" {
		msg += "\n\n" + in.Message.Body
	}
	when := f.wroteAt
	if when.IsZero() {
		when = time.Now()
	}
	date := fmt.Sprintf("@%d +0000", when.Unix())
	sha, err := f.git(msg, []string{
		"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date,
		"GIT_AUTHOR_NAME=" + cmp.Or(f.authorName, fakeAppAuthorName), "GIT_AUTHOR_EMAIL=" + cmp.Or(f.authorEmail, fakeAppAuthorEmail),
		"GIT_COMMITTER_NAME=GitHub", "GIT_COMMITTER_EMAIL=noreply@github.com",
	}, "commit-tree", tree, "-p", in.ExpectedHeadOid)
	if err != nil {
		return "", err
	}
	if _, err := f.git("", nil, "update-ref", "refs/heads/"+in.Branch.BranchName, sha, in.ExpectedHeadOid); err != nil {
		return "", err
	}
	f.created[sha] = true
	return sha, nil
}

func (f *fakeGitHub) getRef(w http.ResponseWriter, ref string) {
	if f.beforeRef != nil && !f.beforeRef(ref) {
		f.lost(w)
		return
	}
	if f.afterRef != nil {
		defer f.afterRef(ref)
	}
	sha, err := f.git("", nil, "rev-parse", "--verify", ref)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	typ := f.mustGit("cat-file", "-t", sha)
	writeJSON(w, http.StatusOK, map[string]any{"ref": ref, "object": map[string]string{"sha": sha, "type": typ}})
}

func (f *fakeGitHub) getTag(w http.ResponseWriter, sha string) {
	raw, err := f.git("", nil, "cat-file", "tag", sha)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	head, message, _ := strings.Cut(raw, "\n\n")
	v := map[string]any{"sha": sha, "message": message + "\n"}
	obj := map[string]string{}
	for _, line := range strings.Split(head, "\n") {
		k, val, _ := strings.Cut(line, " ")
		switch k {
		case "object":
			obj["sha"] = val
		case "type":
			obj["type"] = val
		case "tag":
			v["tag"] = val
		}
	}
	v["object"] = obj
	verified, _ := f.signature(sha)
	v["verification"] = map[string]any{"verified": verified, "reason": map[bool]string{true: "valid", false: "unsigned"}[verified]}
	writeJSON(w, http.StatusOK, v)
}

func (f *fakeGitHub) postTag(w http.ResponseWriter, body []byte) {
	var in struct {
		Tag, Message, Object, Type string
		Tagger                     tagger
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, nil)
		return
	}
	if f.take(f.fail, "git/tags") {
		writeJSON(w, http.StatusInternalServerError, nil)
		return
	}
	when, err := time.Parse(time.RFC3339, in.Tagger.Date)
	if err != nil || in.Tagger.Name == "" || in.Type != "commit" {
		f.t.Errorf("fake GitHub: tag %s without a dated tagger or of type %q: %+v", in.Tag, in.Type, in.Tagger)
		writeJSON(w, http.StatusUnprocessableEntity, nil)
		return
	}
	mktag := fmt.Sprintf("object %s\ntype commit\ntag %s\ntagger %s <%s> %d +0000\n\n%s", in.Object, in.Tag, in.Tagger.Name, in.Tagger.Email, when.Unix(), in.Message)
	sha, err := f.git(mktag, nil, "mktag")
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"sha": sha})
}

func (f *fakeGitHub) postRef(w http.ResponseWriter, body []byte) {
	var in struct{ Ref, SHA string }
	if err := json.Unmarshal(body, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, nil)
		return
	}
	if f.take(f.fail, "git/refs") {
		writeJSON(w, http.StatusInternalServerError, nil)
		return
	}
	if _, err := f.git("", nil, "rev-parse", "--verify", in.Ref); err == nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Reference already exists"})
		return
	}
	if _, err := f.git("", nil, "update-ref", in.Ref, in.SHA, strings.Repeat("0", 40)); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
		return
	}
	if f.take(f.lose, "git/refs") {
		f.lost(w)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ref": in.Ref, "object": map[string]string{"sha": in.SHA}})
}

func (f *fakeGitHub) matchingRefs(w http.ResponseWriter, prefix string) {
	out := f.mustGit("for-each-ref", "--format=%(refname) %(objectname) %(objecttype)")
	refs := []map[string]any{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && strings.HasPrefix(fields[0], prefix) {
			refs = append(refs, map[string]any{"ref": fields[0], "object": map[string]string{"sha": fields[1], "type": fields[2]}})
		}
	}
	writeJSON(w, http.StatusOK, refs)
}

func (f *fakeGitHub) deleteRef(w http.ResponseWriter, ref string) {
	if f.take(f.fail, "delete") {
		writeJSON(w, http.StatusInternalServerError, nil)
		return
	}
	if f.refuseDelete != nil {
		if status, why := f.refuseDelete(ref); status != 0 {
			writeJSON(w, status, map[string]string{"message": why})
			return
		}
	}
	if _, err := f.git("", nil, "rev-parse", "--verify", ref); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Reference does not exist"})
		return
	}
	f.mustGit("update-ref", "-d", ref)
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeGitHub) postRelease(w http.ResponseWriter, body []byte) {
	var in releaseWrite
	if err := json.Unmarshal(body, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, nil)
		return
	}
	f.writes = append(f.writes, in)
	if f.take(f.fail, "releases") {
		writeJSON(w, http.StatusInternalServerError, nil)
		return
	}
	if f.releases[in.TagName] != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed", "errors": []map[string]string{{"resource": "Release", "code": "already_exists", "field": "tag_name"}}})
		return
	}
	f.nextID++
	rel := &release{ID: f.nextID, TagName: in.TagName, Name: in.Name, Body: in.Body, Draft: in.Draft, Prerelease: in.Prerelease, HTMLURL: "https://github.com/" + fakeRepo + "/releases/tag/" + in.TagName}
	f.releases[in.TagName] = rel
	if f.take(f.lose, "releases") {
		f.lost(w)
		return
	}
	writeJSON(w, http.StatusCreated, rel)
}

func (f *fakeGitHub) patchRelease(w http.ResponseWriter, id string, body []byte) {
	var in releaseEdit
	if err := json.Unmarshal(body, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, nil)
		return
	}
	f.writes = append(f.writes, releaseWrite{Name: in.Name, Draft: in.Draft, Prerelease: in.Prerelease, MakeLatest: in.MakeLatest})
	for _, rel := range f.releases {
		if fmt.Sprint(rel.ID) == id {
			rel.Name, rel.Draft, rel.Prerelease = in.Name, in.Draft, in.Prerelease
			if in.Body != nil {
				rel.Body = *in.Body
			}
			writeJSON(w, http.StatusOK, rel)
			return
		}
	}
	writeJSON(w, http.StatusNotFound, nil)
}

func (f *fakeGitHub) postDispatch(w http.ResponseWriter, file string, body []byte) {
	var in struct {
		Ref    string            `json:"ref"`
		Inputs map[string]string `json:"inputs"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, nil)
		return
	}
	if f.take(f.fail, "dispatches/"+file) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "Server Error"})
		return
	}
	ref := "refs/heads/" + in.Ref
	if strings.HasPrefix(in.Ref, "v") {
		ref = "refs/tags/" + in.Ref
	}
	head, err := f.git("", nil, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "No ref found for: " + in.Ref})
		return
	}
	// GitHub reads the workflow at the ref: no workflow_dispatch trigger, or
	// an input it does not declare, is a 422.
	src, err := f.git("", nil, "show", head+":"+workflowsDir+"/"+file)
	trig, perr := parseTriggers([]byte(src))
	if err != nil || perr != nil || !trig.Dispatch {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Workflow does not have 'workflow_dispatch' trigger"})
		return
	}
	for name := range in.Inputs {
		if !trig.DispatchInputs[name] {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Unexpected inputs provided: [\"" + name + "\"]"})
			return
		}
	}
	entry := file + "@" + in.Ref
	if len(in.Inputs) > 0 {
		entry += fmt.Sprintf(" %v", in.Inputs)
	}
	f.dispatched = append(f.dispatched, entry)
	created := time.Now()
	f.runs[file] = append(f.runs[file], workflowRun{ID: int64(len(f.dispatched)), Event: "workflow_dispatch", HeadBranch: in.Ref, HeadSHA: head, HTMLURL: "https://github.com/" + fakeRepo + "/actions/runs/" + fmt.Sprint(len(f.dispatched)), CreatedAt: &created})
	if f.take(f.lose, "dispatches/"+file) {
		f.lost(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// count reports how many calls were made with that method and path prefix.
func (f *fakeGitHub) count(method, prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, method+" /repos/"+fakeRepo+"/"+prefix) {
			n++
		}
	}
	return n
}

// world is an origin, a checkout of it and the fake GitHub in front of
// origin, seeded with the repository's real workflows and an old-flow tag.
type world struct {
	t                 *testing.T
	origin, work      string
	gh                *fakeGitHub
	latestScript      string
	holdScript        string
	firstSHA, baseSHA string
	// header is the CHANGELOG header the flow is configured with, and
	// release-it writes under.
	header string
}

// repoRoot is this repository's root, from the package directory.
const repoRoot = "../../.."

// longAgo is a date before any commit.
var longAgo = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// publishJobFixture is a publish job that started a minute ago and is
// running; gateJobFixture a gate job that completed before it.
func publishJobFixture() actionsJob {
	started := time.Now().Add(-time.Minute)
	return actionsJob{Name: publishJob, RunAttempt: 1, Status: "in_progress", StartedAt: &started}
}

// prepareJobFixture is a prepare job that completed before the publish job
// started.
func prepareJobFixture() actionsJob {
	started, done := time.Now().Add(-2*time.Minute), time.Now().Add(-70*time.Second)
	return actionsJob{Name: prepareJob, RunAttempt: 1, Status: "completed", Conclusion: "success", StartedAt: &started, CompletedAt: &done}
}

// releaseJobsFixture is a release run's jobs while its publish job runs.
func releaseJobsFixture() []actionsJob {
	return []actionsJob{gateJobFixture(), prepareJobFixture(), publishJobFixture()}
}

func gateJobFixture() actionsJob {
	started, done := time.Now().Add(-3*time.Minute), time.Now().Add(-2*time.Minute)
	return actionsJob{Name: "gate", RunAttempt: 1, Status: "completed", Conclusion: "success", StartedAt: &started, CompletedAt: &done}
}

// fixtureHeader is the fixture's CHANGELOG.md preamble.
const fixtureHeader = "# Changelog\n\nGenerated from Conventional Commits at each release."

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldSeed(t).clone(t)
}

// A worldSeed holds only the initial history. Its owner must keep the
// repository read-only and alive until all clones have finished.
type worldSeed struct {
	dir      string
	firstSHA string
	baseSHA  string
}

func newWorldSeed(t *testing.T) worldSeed {
	t.Helper()
	seed := t.TempDir()
	gittest.InitRepo(t, seed)
	files := map[string]string{
		"package.json": "{\n  \"name\": \"iterion\",\n  \"version\": \"1.0.0\",\n  \"private\": true,\n  \"scripts\": {\n    \"version\": \"echo version\"\n  }\n}\n",
		"CHANGELOG.md": fixtureHeader + "\n\n## [1.0.0](https://example.invalid) (2026-01-01)\n\n* first\n",
		"README.md":    "seed\n",
		// What cmd/release-floors realigns at a cut: a Go pin and a shipped
		// manifest's floor (the fixture's registry, fixtureFloors).
		"pkg/parser/floors.go":                           "package parser\n\nconst ContractSince = \"next\"\n",
		"bots/review-pr/manifest.yaml":                   fixtureManifest("next"),
		"charts/iterion/Chart.yaml":                      "apiVersion: v2\nname: iterion\nversion: 1.0.0\nappVersion: \"1.0.0\"\ndescription: the chart\n",
		"internal/mdcode/testdata/committed-reading.txt": "pinned at 1.0.0\n",
	}
	entries, err := os.ReadDir(filepath.Join(repoRoot, workflowsDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		src, err := os.ReadFile(filepath.Join(repoRoot, workflowsDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[workflowsDir+"/"+e.Name()] = string(src)
	}
	writeTree(t, seed, files)
	gittest.Run(t, seed, "add", "-A")
	gittest.Run(t, seed, "commit", "-q", "-m", "chore: seed")
	firstSHA := gittest.Run(t, seed, "rev-parse", "HEAD")
	// The newest tag before the migration: release-it's annotation, no
	// trailer.
	gittest.Run(t, seed, "tag", "-a", "-m", "Release 1.0.0", "v1.0.0")
	gittest.Run(t, seed, "commit", "-q", "--allow-empty", "-m", "feat(parser): a contract block")
	baseSHA := gittest.Run(t, seed, "rev-parse", "HEAD")
	return worldSeed{dir: seed, firstSHA: firstSHA, baseSHA: baseSHA}
}

func (seed worldSeed) clone(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, header: fixtureHeader, firstSHA: seed.firstSHA, baseSHA: seed.baseSHA}

	w.origin = filepath.Join(t.TempDir(), "origin.git")
	// Keep even the loose Git objects private to each case.
	gittest.Run(t, filepath.Dir(w.origin), "clone", "-q", "--bare", "--no-hardlinks", seed.dir, w.origin)
	bareConfig(t, w.origin)
	w.work = filepath.Join(t.TempDir(), "work")
	gittest.Run(t, filepath.Dir(w.work), "clone", "-q", w.origin, w.work)
	for _, kv := range [][2]string{{"maintenance.auto", "false"}, {"gc.auto", "0"}} {
		gittest.Run(t, w.work, "config", kv[0], kv[1])
	}
	w.gh = newFakeGitHub(t, w.origin)
	var err error
	w.latestScript, err = filepath.Abs(filepath.Join(repoRoot, "scripts/ci/release-line-latest.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if w.holdScript, err = filepath.Abs(filepath.Join(repoRoot, "scripts/ci/release-major-hold.sh")); err != nil {
		t.Fatal(err)
	}
	return w
}

// bareConfig makes a test's bare origin quiet: no detached maintenance, no
// automatic gc on receive, any reachable sha fetchable.
func bareConfig(t *testing.T, bare string) {
	t.Helper()
	for _, kv := range [][2]string{{"maintenance.auto", "false"}, {"gc.auto", "0"}, {"receive.autogc", "false"}, {"uploadpack.allowAnySHA1InWant", "true"}} {
		gittest.Run(t, bare, "config", kv[0], kv[1])
	}
}

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// fixtureFloors is the fixture's syntax-floor registry.
func fixtureFloors() map[string]string { return map[string]string{"parser.ContractSince": "next"} }

// fixtureManifest is a shipped bot manifest whose engine floor is floor.
func fixtureManifest(floor string) string {
	return "name: review-pr\nversion: 1.0.0\nrequires:\n  iterion: \">= " + floor + "\"\n"
}

// flow is releaseflow over this world, logging into log.
func (w *world) flow(log io.Writer) *flow {
	return &flow{
		gh:           w.gh.client(),
		committer:    w.gh.appClient(),
		git:          repo{dir: w.work, env: gittest.Env()},
		repo:         fakeRepo,
		latestScript: w.latestScript,
		holdScript:   w.holdScript,
		floors:       fixtureFloors,
		cutCorpus:    fixtureCorpusCut,
		header:       w.header,
		runID:        fakeRunID,
		log:          log,
		now:          func() time.Time { return time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC) },
	}
}

// fixtureCorpusCut stands in for main's corpus reader in the fixture: it
// pins the version the tree carries.
func fixtureCorpusCut(root string) error {
	src, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return err
	}
	v, err := packageVersion(src)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "internal/mdcode/testdata/committed-reading.txt"), []byte("pinned at "+v+"\n"), 0o644)
}

// prepare writes what release-it writes for version in the checkout — the
// bump, the chart, the section on top, the floors, the corpus golden —
// plus extra edits and deletions a compromised prepare job could add.
func (w *world) prepare(version, section string, extra map[string]string, remove ...string) {
	w.t.Helper()
	read := func(rel string) []byte {
		b, err := os.ReadFile(filepath.Join(w.work, rel))
		if err != nil {
			w.t.Fatal(err)
		}
		return b
	}
	pkg, err := setPackageVersion(read("package.json"), version)
	if err != nil {
		w.t.Fatal(err)
	}
	files := map[string]string{
		"package.json":                                   string(pkg),
		"charts/iterion/Chart.yaml":                      string(setChartVersion(read("charts/iterion/Chart.yaml"), version)),
		"CHANGELOG.md":                                   string(writeChangelog(read("CHANGELOG.md"), w.header, section)),
		"pkg/parser/floors.go":                           "package parser\n\nconst ContractSince = \"" + version + "\"\n",
		"bots/review-pr/manifest.yaml":                   fixtureManifest(version),
		"internal/mdcode/testdata/committed-reading.txt": "pinned at " + version + "\n",
	}
	for k, v := range extra {
		files[k] = v
	}
	writeTree(w.t, w.work, files)
	for _, p := range remove {
		if err := os.Remove(filepath.Join(w.work, p)); err != nil {
			w.t.Fatal(err)
		}
	}
}

// originRef reads a ref of origin, "" when it does not exist.
func (w *world) originRef(ref string) string {
	out, err := gittest.Try(w.origin, "rev-parse", "--verify", "-q", ref)
	if err != nil {
		return ""
	}
	return out
}

// landOnMain writes a commit on origin's main the way a squash or a rebase
// merge would — committer GitHub, the message exactly as given — with the
// tree of main's tip and files applied, and returns it.
func landOnMain(t *testing.T, w *world, msg string, files map[string]string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	gittest.Run(t, filepath.Dir(other), "clone", "-q", w.origin, other)
	if files != nil {
		writeTree(t, other, files)
		gittest.Run(t, other, "add", "-A")
	}
	tree := gittest.Run(t, other, "write-tree")
	msgFile := filepath.Join(t.TempDir(), "msg")
	if err := os.WriteFile(msgFile, []byte(msg), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := gittest.Cmd(other, "commit-tree", tree, "-p", "HEAD", "-F", msgFile)
	cmd.Env = append(cmd.Env, "GIT_COMMITTER_NAME=GitHub", "GIT_COMMITTER_EMAIL=noreply@github.com")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("commit-tree: %v", err)
	}
	sha := strings.TrimSpace(string(out))
	gittest.Run(t, other, "push", "-q", "origin", sha+":refs/heads/main")
	return sha
}

// publish cuts a release and lands it as GitHub signed it: the way every
// release landed that no operator signed, which reconcile and verify-tag
// still adopt. land_test.go drives the operator's landing.
func (w *world) publish(f *flow, dir, branch, event, input, proven, base string) error {
	w.t.Helper()
	if err := w.cut(f, dir, branch, event, input, proven, base); err != nil {
		return err
	}
	return w.landAsGitHubSigned(f, branch, base)
}

// landAsGitHubSigned moves branch from base to the commit waiting on a cut
// branch, and finishes the release with the app's token. It does nothing
// when no cut waits.
func (w *world) landAsGitHubSigned(f *flow, branch, base string) error {
	w.t.Helper()
	out := gittest.Run(w.t, w.origin, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/"+cutPrefix+"*")
	if out == "" {
		return nil
	}
	ref, sha, _ := strings.Cut(out, " ")
	if strings.Contains(sha, "\n") {
		w.t.Fatalf("several cuts wait: %s", out)
	}
	gittest.Run(w.t, w.origin, "update-ref", "refs/heads/"+branch, sha, base)
	gittest.Run(w.t, w.origin, "update-ref", "-d", ref)
	return f.complete(context.Background(), releaseCommit{SHA: sha, Parent: base, Version: strings.TrimPrefix(ref, "refs/heads/"+cutPrefix), Branch: branch})
}

// cut runs version.yml's publish job over the fake: the intent step,
// the upload of its intent into the run (actions/upload-artifact), then
// the publish step.
func (w *world) cut(f *flow, dir, branch, event, input, proven, base string) error {
	w.t.Helper()
	ctx := context.Background()
	out := filepath.Join(w.t.TempDir(), intentFile)
	var stdout bytes.Buffer
	if err := f.writeIntent(ctx, dir, branch, event, input, proven, base, out, &stdout); err != nil {
		return err
	}
	if stdout.String() == "cut=false\n" {
		return nil
	}
	recorded, err := os.ReadFile(out)
	if err != nil {
		return err
	}
	w.gh.addArtifact(f.runID, intentArtifact, intentFile, recorded)
	return f.publish(ctx, dir, branch, event, input, proven, base, out)
}

// breakGit puts on PATH a git that, while armed, fails every call whose
// arguments include each of match — exit 128 and a "fatal:" line, as git
// answers a read it cannot make — and runs the real git otherwise. It
// returns the switch that arms and disarms it.
func breakGit(t *testing.T, match ...string) func(armed bool) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "armed")
	script := "#!/bin/sh\nif [ \"$(cat '" + state + "')\" = 1 ]; then\n\thit=1\n"
	for _, m := range append([]string{real, dir}, match...) {
		if m == "" || strings.ContainsAny(m, "'\"$`\\ \t\n*?[") {
			t.Fatalf("breakGit cannot quote %q", m)
		}
	}
	for _, m := range match {
		script += "\tcase \" $* \" in *\" " + m + " \"*) ;; *) hit=0 ;; esac\n"
	}
	script += "\tif [ \"$hit\" = 1 ]; then echo 'fatal: a read the test breaks' >&2; exit 128; fi\nfi\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	arm := func(armed bool) {
		v := "0"
		if armed {
			v = "1"
		}
		if err := os.WriteFile(state, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	arm(false)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return arm
}
