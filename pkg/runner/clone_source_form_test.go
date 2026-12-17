package runner

import (
	"os"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/queue"
)

// The workspace preparation clones the source its validation judged: a
// repository URL whose scheme is spelled in upper case, or padded, is
// cloned as the lower-case, trimmed URL, and every later git call of the
// run reads that same form from the message.
func TestPrepareRepoWorkspace_ClonesTheSourceItValidated(t *testing.T) {
	r, _ := forgeRunner(t)
	repoURL, _, _, logPath := recordingGitForge(t)
	spelled := "  HTTPS" + strings.TrimPrefix(repoURL, "https") + " "
	msg := &queue.RunMessage{RunID: "run-source-form", RepoURL: spelled, RepoSHA: "main"}
	ctx := cloneCredCtx(t, "forge_token", repoURL)
	dir, _, err := r.prepareRepoWorkspace(ctx, msg)
	if err != nil {
		t.Fatalf("prepareRepoWorkspace(%q): %v", spelled, err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("no workspace was cloned: %v", err)
	}
	if msg.RepoURL != repoURL {
		t.Fatalf("the run's later git calls read %q, want %q", msg.RepoURL, repoURL)
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	clones := 0
	for _, line := range strings.Split(string(log), "\n") {
		argv, _, _ := strings.Cut(line, "\t")
		if !strings.Contains(" "+argv+" ", " clone ") {
			continue
		}
		clones++
		if !strings.Contains(argv, " -- "+repoURL+" ") {
			t.Fatalf("git clone argv %q does not name %q", argv, repoURL)
		}
	}
	if clones == 0 {
		t.Fatalf("the recording git logged no clone:\n%s", log)
	}
}
