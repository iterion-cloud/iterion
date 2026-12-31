package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy/gitproxytest"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The public routes of a repo-targeted merge in the cloud egress
// configuration (strict merge egress, the forge served over https on
// loopback under the operator's private-host hatch): POST /merge on a run
// whose target branch points the link p at a file of the server and whose
// storage branch moves p elsewhere, then GET /merge/conflicts. The response
// lists p with the refusal of a symbolic link and never carries the bytes of
// the server's file. The forge is named by the loopback address it listens
// on: the merge's resolver is not reachable from this package, and a host
// may answer localhost with ::1 first.
func TestRepoTargetedMergeConflictRouteServesNoFileALinkNames(t *testing.T) {
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "ftp_proxy", "FTP_PROXY", "all_proxy", "ALL_PROXY"} {
		t.Setenv(k, "")
	}
	t.Setenv("GIT_SSL_NO_VERIFY", "1")
	t.Setenv("ITERION_RUNNER_CLONE_ALLOW_PRIVATE", "1")

	const canary = "SERVER-FILE-READ-THROUGH-A-LINK"
	secret := filepath.Join(t.TempDir(), "server-file.txt")
	if err := os.WriteFile(secret, []byte(canary+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	bare := filepath.Join(root, "forge.git")
	gittest.Run(t, root, "init", "--bare", "--initial-branch=trunk", bare)
	work := filepath.Join(root, "seed")
	gittest.Run(t, root, "clone", bare, work)
	gittest.Run(t, work, "checkout", "-b", "trunk")
	link := func(target string) {
		t.Helper()
		p := filepath.Join(work, "p")
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, work, "add", "p")
	}
	link("base-target")
	gittest.Run(t, work, "commit", "-m", "base")
	base := gittest.Run(t, work, "rev-parse", "HEAD")
	link(secret)
	gittest.Run(t, work, "commit", "-m", "trunk")
	gittest.Run(t, work, "push", "origin", "trunk")
	gittest.Run(t, work, "checkout", "-b", "iterion/run/x", base)
	link("other-target")
	gittest.Run(t, work, "commit", "-m", "run")
	gittest.Run(t, work, "push", "origin", "iterion/run/x")
	storageSHA := gittest.Run(t, work, "rev-parse", "HEAD")

	origin, _ := gitproxytest.GitOrigin(t, root, "", true)

	srv, hs := newTestServer(t)
	runview.WithStrictMergeEgress()(srv.runs)
	st, err := store.New(srv.cfg.StoreDir)
	if err != nil {
		t.Fatal(err)
	}
	const runID = "run-merge-link-conflict"
	if _, err := st.CreateRun(context.Background(), runID, "wf", nil); err != nil {
		t.Fatal(err)
	}
	r, err := st.LoadRun(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	r.Status = store.RunStatusFinished
	r.RepoURL = "https://127.0.0.1:" + gitproxytest.Port(t, origin) + "/forge.git"
	r.RepoSHA = "trunk"
	r.FinalBranch = "iterion/run/x"
	r.FinalCommit = storageSHA
	if err := st.SaveRun(context.Background(), r); err != nil {
		t.Fatal(err)
	}

	resp := postJSON(t, hs.URL+"/api/runs/"+runID+"/merge", map[string]any{"merge_strategy": "squash"})
	if body := readBody(t, resp); resp.StatusCode != http.StatusConflict {
		t.Fatalf("fixture: POST /merge = %d %s, want 409", resp.StatusCode, strings.TrimSpace(body))
	}
	get := httpGet(t, hs.URL+"/api/runs/"+runID+"/merge/conflicts")
	body := readBody(t, get)
	if strings.Contains(body, canary) {
		t.Fatalf("GET /merge/conflicts served the bytes of the file a link names: %s", body)
	}
	if get.StatusCode != http.StatusOK {
		t.Fatalf("GET /merge/conflicts = %d %s", get.StatusCode, body)
	}
	var out struct {
		Files []struct {
			Path    string `json:"path"`
			ReadErr string `json:"read_err"`
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if len(out.Files) != 1 || out.Files[0].Path != "p" || !strings.Contains(out.Files[0].ReadErr, "symbolic link") {
		t.Fatalf("conflicts = %s, want p with the refusal of a symbolic link", body)
	}
}
