package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// client talks to the GitHub REST and GraphQL APIs of one repository under
// one token: the job's GITHUB_TOKEN, or the operator's under land.
type client struct {
	api, graphql, repo, token string
	http                      *http.Client
}

// httpError is a non-2xx answer: the server decided, nothing is ambiguous
// about it except a 5xx (see ambiguous).
type httpError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *httpError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// transportError is a request whose answer never arrived or could not be
// read: the server may have applied it.
type transportError struct {
	Method, Path string
	Err          error
}

func (e *transportError) Error() string {
	return fmt.Sprintf("%s %s: no usable answer: %v", e.Method, e.Path, e.Err)
}

func (e *transportError) Unwrap() error { return e.Err }

// graphqlError is a GraphQL answer carrying `errors`, which GitHub sends
// with HTTP 200.
type graphqlError struct {
	Messages []string
}

func (e *graphqlError) Error() string {
	return "GraphQL errors: " + strings.Join(e.Messages, "; ")
}

// ambiguous reports whether a failed write may still have been applied: the
// answer was lost, unreadable, or a server error. A 4xx and a GraphQL error
// are decisions; nothing was written.
func ambiguous(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var he *httpError
	return errors.As(err, &he) && he.Status >= 500
}

// statusIs reports whether err is an HTTP answer with that status.
func statusIs(err error, status int) bool {
	var he *httpError
	return errors.As(err, &he) && he.Status == status
}

func excerpt(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 500 {
		return s[:500] + "…"
	}
	return s
}

func (c *client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		buf, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("%s %s: encode request: %w", method, path, err)
		}
		body = bytes.NewReader(buf)
	}
	target := path
	if !strings.Contains(path, "://") {
		target = c.api + path
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return &transportError{Method: method, Path: path, Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return &transportError{Method: method, Path: path, Err: fmt.Errorf("read response: %w", err)}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &httpError{Method: method, Path: path, Status: resp.StatusCode, Body: excerpt(string(raw))}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &transportError{Method: method, Path: path, Err: fmt.Errorf("decode response %q: %w", excerpt(string(raw)), err)}
	}
	return nil
}

func (c *client) repoPath(format string, a ...any) string {
	return "/repos/" + c.repo + fmt.Sprintf(format, a...)
}

// gitObject is what a ref points at.
type gitObject struct {
	SHA  string `json:"sha"`
	Type string `json:"type"`
}

// Ref reads one exact ref ("heads/main", "tags/v7.1.0"); found is false on
// a 404.
func (c *client) Ref(ctx context.Context, ref string) (obj gitObject, found bool, err error) {
	var v struct {
		Ref    string    `json:"ref"`
		Object gitObject `json:"object"`
	}
	err = c.do(ctx, http.MethodGet, c.repoPath("/git/ref/%s", ref), nil, &v)
	if statusIs(err, http.StatusNotFound) {
		return gitObject{}, false, nil
	}
	if err != nil {
		return gitObject{}, false, err
	}
	if v.Ref != "refs/"+ref {
		return gitObject{}, false, fmt.Errorf("GET ref %s answered %q: not the exact ref", ref, v.Ref)
	}
	return v.Object, true, nil
}

// tagObject is an annotated tag as GET /git/tags/{sha} reports it.
type tagObject struct {
	SHA     string    `json:"sha"`
	Tag     string    `json:"tag"`
	Message string    `json:"message"`
	Object  gitObject `json:"object"`
	// Verification is GitHub's reading of the tag's signature.
	Verification struct {
		Verified bool   `json:"verified"`
		Reason   string `json:"reason"`
	} `json:"verification"`
}

func (c *client) TagObject(ctx context.Context, sha string) (tagObject, error) {
	var v tagObject
	return v, c.do(ctx, http.MethodGet, c.repoPath("/git/tags/%s", sha), nil, &v)
}

// tagger is the identity and date an annotated tag carries: its date is the
// tag's creatordate, which version.yml's daily cap reads.
type tagger struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Date  string `json:"date"`
}

func (c *client) CreateTagObject(ctx context.Context, tag, message, object string, who tagger) (string, error) {
	in := map[string]any{"tag": tag, "message": message, "object": object, "type": "commit", "tagger": who}
	var v struct {
		SHA string `json:"sha"`
	}
	if err := c.do(ctx, http.MethodPost, c.repoPath("/git/tags"), in, &v); err != nil {
		return "", err
	}
	if v.SHA == "" {
		return "", fmt.Errorf("POST /git/tags for %s answered no sha", tag)
	}
	return v.SHA, nil
}

// CreateRef creates a ref that must not exist yet: GitHub answers 422 when
// it does.
func (c *client) CreateRef(ctx context.Context, ref, sha string) error {
	return c.do(ctx, http.MethodPost, c.repoPath("/git/refs"), map[string]string{"ref": ref, "sha": sha}, nil)
}

// namedRef is one ref of a listing.
type namedRef struct {
	Ref    string    `json:"ref"`
	Object gitObject `json:"object"`
}

// MatchingRefs lists every ref whose name starts with prefix ("tags/v",
// "tags/releaseflow/pending/").
func (c *client) MatchingRefs(ctx context.Context, prefix string) ([]namedRef, error) {
	var v []namedRef
	if err := c.do(ctx, http.MethodGet, c.repoPath("/git/matching-refs/%s", prefix), nil, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// DeleteRef deletes one ref ("tags/releaseflow/pending/v7.1.0").
func (c *client) DeleteRef(ctx context.Context, ref string) error {
	return c.do(ctx, http.MethodDelete, c.repoPath("/git/refs/%s", ref), nil, nil)
}

// provenance is what GitHub says of a commit's origin: its signature and
// the pull requests it belongs to.
type provenance struct {
	SignatureValid, SignedByGitHub bool
	// KeyID is the 16-digit id of the OpenPGP key that signed, "" for any
	// other signature.
	KeyID        string
	PullRequests int
}

const provenanceQuery = `query($owner: String!, $name: String!, $oid: GitObjectID!) {
  repository(owner: $owner, name: $name) {
    object(oid: $oid) {
      ... on Commit {
        signature { isValid wasSignedByGitHub ... on GpgSignature { keyId } }
        associatedPullRequests(first: 1) { totalCount }
      }
    }
  }
}`

func (c *client) Provenance(ctx context.Context, sha string) (provenance, error) {
	owner, name, _ := strings.Cut(c.repo, "/")
	var v struct {
		Repository struct {
			Object *struct {
				Signature *struct {
					IsValid           bool   `json:"isValid"`
					WasSignedByGitHub bool   `json:"wasSignedByGitHub"`
					KeyID             string `json:"keyId"`
				} `json:"signature"`
				AssociatedPullRequests struct {
					TotalCount int `json:"totalCount"`
				} `json:"associatedPullRequests"`
			} `json:"object"`
		} `json:"repository"`
	}
	if err := c.query(ctx, provenanceQuery, map[string]any{"owner": owner, "name": name, "oid": sha}, &v); err != nil {
		return provenance{}, err
	}
	o := v.Repository.Object
	if o == nil {
		return provenance{}, fmt.Errorf("GitHub knows no commit %s", sha)
	}
	p := provenance{PullRequests: o.AssociatedPullRequests.TotalCount}
	if o.Signature != nil {
		p.SignatureValid, p.SignedByGitHub, p.KeyID = o.Signature.IsValid, o.Signature.WasSignedByGitHub, o.Signature.KeyID
	}
	return p, nil
}

// pullRequest is one pull request, as REST reports it.
type pullRequest struct {
	Number int `json:"number"`
	Head   struct {
		Ref  string `json:"ref"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
}

// CommitPulls lists the pull requests a commit belongs to: the open ones,
// for a commit the default branch does not hold.
func (c *client) CommitPulls(ctx context.Context, sha string) ([]pullRequest, error) {
	return c.pulls(ctx, c.repoPath("/commits/%s/pulls?per_page=100", sha))
}

// OpenPullsOf lists the open pull requests of this repository's branch head.
func (c *client) OpenPullsOf(ctx context.Context, head string) ([]pullRequest, error) {
	owner, _, _ := strings.Cut(c.repo, "/")
	return c.pulls(ctx, c.repoPath("/pulls?state=open&head=%s&per_page=100", url.QueryEscape(owner+":"+head)))
}

func (c *client) pulls(ctx context.Context, path string) ([]pullRequest, error) {
	var v []pullRequest
	if err := c.do(ctx, http.MethodGet, path, nil, &v); err != nil {
		return nil, err
	}
	if len(v) >= 100 {
		return nil, fmt.Errorf("GET %s: a full page of pull requests: refusing a partial listing", path)
	}
	return v, nil
}

// Comments lists the bodies of a pull request's comments, its first 100.
func (c *client) Comments(ctx context.Context, number int) ([]string, error) {
	var v []struct {
		Body string `json:"body"`
	}
	if err := c.do(ctx, http.MethodGet, c.repoPath("/issues/%d/comments?per_page=100", number), nil, &v); err != nil {
		return nil, err
	}
	var bodies []string
	for _, m := range v {
		bodies = append(bodies, m.Body)
	}
	return bodies, nil
}

func (c *client) Comment(ctx context.Context, number int, body string) error {
	return c.do(ctx, http.MethodPost, c.repoPath("/issues/%d/comments", number), map[string]string{"body": body}, nil)
}

func (c *client) ClosePull(ctx context.Context, number int) error {
	return c.do(ctx, http.MethodPatch, c.repoPath("/pulls/%d", number), map[string]string{"state": "closed"}, nil)
}

// query runs a GraphQL request. An answer that carries `errors` is a
// graphqlError — with data too, it is ambiguous: something may have been
// applied before the error.
func (c *client) query(ctx context.Context, q string, vars map[string]any, data any) error {
	var v struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := c.do(ctx, http.MethodPost, c.graphql, map[string]any{"query": q, "variables": vars}, &v); err != nil {
		return err
	}
	hasData := len(v.Data) > 0 && string(v.Data) != "null" && !allNull(v.Data)
	if len(v.Errors) > 0 {
		ge := &graphqlError{}
		for _, e := range v.Errors {
			ge.Messages = append(ge.Messages, strings.TrimSpace(e.Type+" "+e.Message))
		}
		if hasData {
			return &transportError{Method: http.MethodPost, Path: c.graphql, Err: fmt.Errorf("an answer with data and errors: %w", ge)}
		}
		return ge
	}
	if !hasData {
		return &transportError{Method: http.MethodPost, Path: c.graphql, Err: errors.New("an answer with no data and no error")}
	}
	if err := json.Unmarshal(v.Data, data); err != nil {
		return &transportError{Method: http.MethodPost, Path: c.graphql, Err: fmt.Errorf("decode data: %w", err)}
	}
	return nil
}

// allNull reports whether a GraphQL data object holds only nulls: a
// mutation that failed answers `{"createCommitOnBranch": null}`.
func allNull(raw json.RawMessage) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	for _, v := range m {
		if string(v) != "null" {
			return false
		}
	}
	return true
}

// release is a GitHub Release as this program reads and writes it.
type release struct {
	ID         int64  `json:"id"`
	TagName    string `json:"tag_name"`
	Name       string `json:"name"`
	Body       string `json:"body"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	HTMLURL    string `json:"html_url"`
	Assets     []struct {
		Name string `json:"name"`
	} `json:"assets"`
}

// releaseWrite is every field a create or an edit sends: make_latest is
// never left to GitHub's default, which promotes the release it touches.
type releaseWrite struct {
	TagName    string `json:"tag_name"`
	Name       string `json:"name"`
	Body       string `json:"body"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	MakeLatest string `json:"make_latest"`
}

// ReleaseByTag finds the Release of tag, a draft included: GET
// /releases/tags/{tag} answers 404 for a draft, so the listing is read.
func (c *client) ReleaseByTag(ctx context.Context, tag string) (rel release, found bool, err error) {
	const maxPages = 20
	for page := 1; page <= maxPages; page++ {
		var v []release
		if err := c.do(ctx, http.MethodGet, c.repoPath("/releases?per_page=100&page=%d", page), nil, &v); err != nil {
			return release{}, false, err
		}
		for _, r := range v {
			if r.TagName == tag {
				return r, true, nil
			}
		}
		if len(v) < 100 {
			return release{}, false, nil
		}
	}
	return release{}, false, fmt.Errorf("more than %d pages of Releases: refusing a partial listing", maxPages)
}

func (c *client) CreateRelease(ctx context.Context, w releaseWrite) (release, error) {
	var rel release
	return rel, c.do(ctx, http.MethodPost, c.repoPath("/releases"), w, &rel)
}

// releaseEdit is an edit: the body only when it is set, make_latest always.
type releaseEdit struct {
	Name       string  `json:"name"`
	Body       *string `json:"body,omitempty"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	MakeLatest string  `json:"make_latest"`
}

func (c *client) UpdateRelease(ctx context.Context, id int64, e releaseEdit) (release, error) {
	var rel release
	return rel, c.do(ctx, http.MethodPatch, c.repoPath("/releases/%d", id), e, &rel)
}

// workflowRun is one workflow run, as the listing reports it.
type workflowRun struct {
	ID         int64      `json:"id"`
	Event      string     `json:"event"`
	HeadBranch string     `json:"head_branch"`
	HeadSHA    string     `json:"head_sha"`
	HTMLURL    string     `json:"html_url"`
	CreatedAt  *time.Time `json:"created_at"`
	Status     string     `json:"status"`
	Conclusion string     `json:"conclusion"`
}

// BranchDispatchedRuns lists the newest workflow_dispatch runs of one
// workflow on one branch, created at since or later: the first page, 100
// runs, of a listing GitHub gives newest first. A page that may not reach
// back to since is no refusal: its caller dispatches when no run it holds
// is the one it looks for, and a duplicate run is harmless.
func (c *client) BranchDispatchedRuns(ctx context.Context, workflow, branch string, since time.Time) ([]workflowRun, error) {
	var v struct {
		Runs []workflowRun `json:"workflow_runs"`
	}
	path := c.repoPath("/actions/workflows/%s/runs?event=workflow_dispatch&branch=%s&per_page=100", url.PathEscape(workflow), url.QueryEscape(branch))
	if err := c.do(ctx, http.MethodGet, path, nil, &v); err != nil {
		return nil, err
	}
	var out []workflowRun
	for _, r := range v.Runs {
		if r.CreatedAt != nil && !r.CreatedAt.Before(since) {
			out = append(out, r)
		}
	}
	return out, nil
}

// Contains reports whether commit tip holds commit sha, itself or an
// ancestor, as GitHub compares them; a sha it does not know is held by none.
func (c *client) Contains(ctx context.Context, tip, sha string) (bool, error) {
	var v struct {
		Status string `json:"status"`
	}
	err := c.do(ctx, http.MethodGet, c.repoPath("/compare/%s...%s", sha, tip), nil, &v)
	if statusIs(err, http.StatusNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch v.Status {
	case "ahead", "identical":
		return true, nil
	case "behind", "diverged":
		return false, nil
	}
	return false, fmt.Errorf("compare %s...%s answered the status %q", sha, tip, v.Status)
}

// UnfinishedRuns lists the runs of a workflow not completed yet, among its
// newest 100.
func (c *client) UnfinishedRuns(ctx context.Context, workflow string) ([]workflowRun, error) {
	var v struct {
		Runs []workflowRun `json:"workflow_runs"`
	}
	if err := c.do(ctx, http.MethodGet, c.repoPath("/actions/workflows/%s/runs?per_page=100", url.PathEscape(workflow)), nil, &v); err != nil {
		return nil, err
	}
	var out []workflowRun
	for _, r := range v.Runs {
		if r.Status != "completed" {
			out = append(out, r)
		}
	}
	return out, nil
}

// DispatchedRuns lists the workflow_dispatch runs of one workflow on one
// commit (the newest 100: a release commit gathers a handful).
func (c *client) DispatchedRuns(ctx context.Context, workflow, headSHA string) ([]workflowRun, error) {
	var v struct {
		Total int           `json:"total_count"`
		Runs  []workflowRun `json:"workflow_runs"`
	}
	path := c.repoPath("/actions/workflows/%s/runs?event=workflow_dispatch&head_sha=%s&per_page=100", url.PathEscape(workflow), url.QueryEscape(headSHA))
	if err := c.do(ctx, http.MethodGet, path, nil, &v); err != nil {
		return nil, err
	}
	if v.Total > len(v.Runs) {
		return nil, fmt.Errorf("GET %s: %d runs, more than one page: refusing a partial listing", path, v.Total)
	}
	return v.Runs, nil
}

// actionsRun is a workflow run as GET /actions/runs/{id} answers it.
type actionsRun struct {
	ID         int64  `json:"id"`
	Path       string `json:"path"`
	Event      string `json:"event"`
	HeadBranch string `json:"head_branch"`
	HeadSHA    string `json:"head_sha"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// Run reads one workflow run.
func (c *client) Run(ctx context.Context, id string) (actionsRun, error) {
	var v actionsRun
	err := c.do(ctx, http.MethodGet, c.repoPath("/actions/runs/%s", url.PathEscape(id)), nil, &v)
	return v, err
}

// actionsJob is one job of a run, any attempt.
type actionsJob struct {
	Name        string     `json:"name"`
	RunAttempt  int        `json:"run_attempt"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

// actionsArtifact is one artifact of a run.
type actionsArtifact struct {
	ID        int64      `json:"id"`
	Name      string     `json:"name"`
	Size      int64      `json:"size_in_bytes"`
	Expired   bool       `json:"expired"`
	CreatedAt *time.Time `json:"created_at"`
}

// RunArtifacts lists a run's artifacts named name, refusing a partial
// listing.
func (c *client) RunArtifacts(ctx context.Context, id, name string) ([]actionsArtifact, error) {
	var v struct {
		Total     int               `json:"total_count"`
		Artifacts []actionsArtifact `json:"artifacts"`
	}
	path := c.repoPath("/actions/runs/%s/artifacts?name=%s&per_page=100", url.PathEscape(id), url.QueryEscape(name))
	if err := c.do(ctx, http.MethodGet, path, nil, &v); err != nil {
		return nil, err
	}
	if v.Total > len(v.Artifacts) {
		return nil, fmt.Errorf("GET %s: %d artifacts, more than one page: refusing a partial listing", path, v.Total)
	}
	return v.Artifacts, nil
}

// maxArtifactZip bounds an artifact download: an intent is a few hundred
// bytes.
const maxArtifactZip = 1 << 20

// ArtifactZip downloads an artifact's zip. GitHub answers with a redirect to
// its blob storage; the token is not sent past the API host (the client
// drops Authorization on a redirect to another host, and this one refuses a
// redirect that is not https).
func (c *client) ArtifactZip(ctx context.Context, id int64) ([]byte, error) {
	path := c.repoPath("/actions/artifacts/%d/zip", id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.api+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+c.token)
	hc := *c.http
	apiHost := req.URL.Host
	hc.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return fmt.Errorf("too many redirects")
		}
		if r.URL.Scheme != "https" {
			return fmt.Errorf("refusing a redirect to %s: https only", r.URL.Redacted())
		}
		if r.URL.Host != apiHost {
			r.Header.Del("Authorization")
		}
		return nil
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, &transportError{Method: http.MethodGet, Path: path, Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxArtifactZip+1))
	if err != nil {
		return nil, &transportError{Method: http.MethodGet, Path: path, Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &httpError{Method: http.MethodGet, Path: path, Status: resp.StatusCode, Body: excerpt(string(raw))}
	}
	if len(raw) > maxArtifactZip {
		return nil, fmt.Errorf("GET %s: the artifact is over %d bytes", path, maxArtifactZip)
	}
	return raw, nil
}

// RunJobs lists the jobs of every attempt of a run, refusing a partial
// listing.
func (c *client) RunJobs(ctx context.Context, id string) ([]actionsJob, error) {
	var v struct {
		Total int          `json:"total_count"`
		Jobs  []actionsJob `json:"jobs"`
	}
	path := c.repoPath("/actions/runs/%s/jobs?filter=all&per_page=100", url.PathEscape(id))
	if err := c.do(ctx, http.MethodGet, path, nil, &v); err != nil {
		return nil, err
	}
	if v.Total > len(v.Jobs) {
		return nil, fmt.Errorf("GET %s: %d jobs, more than one page: refusing a partial listing", path, v.Total)
	}
	return v.Jobs, nil
}

func (c *client) Dispatch(ctx context.Context, workflow, ref string, inputs map[string]string) error {
	in := map[string]any{"ref": ref}
	if len(inputs) > 0 {
		in["inputs"] = inputs
	}
	return c.do(ctx, http.MethodPost, c.repoPath("/actions/workflows/%s/dispatches", url.PathEscape(workflow)), in, nil)
}

// fileAddition and fileDeletion are createCommitOnBranch's FileChanges.
type fileAddition struct {
	Path     string `json:"path"`
	Contents string `json:"contents"` // base64
}

type fileDeletion struct {
	Path string `json:"path"`
}

// commitInput is createCommitOnBranch's CreateCommitOnBranchInput. No author
// and no signature are passed: GitHub signs a commit it authors itself.
type commitInput struct {
	Branch struct {
		RepositoryNameWithOwner string `json:"repositoryNameWithOwner"`
		BranchName              string `json:"branchName"`
	} `json:"branch"`
	ExpectedHeadOid string `json:"expectedHeadOid"`
	Message         struct {
		Headline string `json:"headline"`
		Body     string `json:"body"`
	} `json:"message"`
	FileChanges struct {
		Additions []fileAddition `json:"additions"`
		Deletions []fileDeletion `json:"deletions"`
	} `json:"fileChanges"`
}

const createCommitMutation = `mutation($input: CreateCommitOnBranchInput!) {
  createCommitOnBranch(input: $input) { commit { oid } }
}`

// casRefused is GitHub's message when expectedHeadOid is not the branch's
// head: the compare-and-swap refused the commit, nothing was written.
const casRefused = "Expected branch to point to"

func (c *client) CreateCommitOnBranch(ctx context.Context, in commitInput) (string, error) {
	var v struct {
		CreateCommitOnBranch *struct {
			Commit struct {
				Oid string `json:"oid"`
			} `json:"commit"`
		} `json:"createCommitOnBranch"`
	}
	if err := c.query(ctx, createCommitMutation, map[string]any{"input": in}, &v); err != nil {
		return "", err
	}
	if v.CreateCommitOnBranch == nil || !fullSHA.MatchString(v.CreateCommitOnBranch.Commit.Oid) {
		return "", &transportError{Method: http.MethodPost, Path: c.graphql, Err: errors.New("createCommitOnBranch answered no commit")}
	}
	return v.CreateCommitOnBranch.Commit.Oid, nil
}

// apiHosts are the only hosts the job token is sent to. GitHub's upload
// host (uploads.github.com) is not one: this program uploads no file.
var apiHosts = map[string]bool{"api.github.com": true}

// newGitHubClient is the client of the real GitHub: it refuses any API URL
// whose host is not api.github.com.
func newGitHubClient(api, graphql, repo, token string) (*client, error) {
	for _, raw := range []string{api, graphql} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || !apiHosts[u.Host] {
			return nil, fmt.Errorf("refusing API URL %q: the token goes to https://api.github.com only", raw)
		}
	}
	return newClient(api, graphql, repo, token), nil
}

func newClient(api, graphql, repo, token string) *client {
	return &client{
		api:     strings.TrimRight(api, "/"),
		graphql: graphql,
		repo:    repo,
		token:   token,
		http:    &http.Client{Timeout: 2 * time.Minute},
	}
}
