package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
)

const cliParkKey = "fp-cli-capped"

// `iterion issue show` (human and --json) and `iterion issue list --json`
// print a card's copy of its run's Error with the capped key a runner named
// there unnamed.
func TestIterionIssueNeverPrintsTheKeyInACardsRunError(t *testing.T) {
	storeDir := t.TempDir()
	s, err := native.NewStore(filepath.Join(storeDir, "dispatcher"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	iss, err := s.Create(native.Issue{Title: "a card whose run parked", State: "ready"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := s.SetLastRun(iss.ID, "run-1", ""); err != nil {
		t.Fatalf("SetLastRun: %v", err)
	}
	legacy := "parked: the capacity place its admission reserved on " + cliParkKey + " was taken while the queue redelivered it"
	if err := s.SetRunOutcome(iss.ID, "run-1", "failed_resumable", legacy, "CRED_SLOT_WAIT", time.Now()); err != nil {
		t.Fatalf("SetRunOutcome: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	common := IssueCommonOptions{StoreDir: storeDir}
	var human, showJSON, listJSON bytes.Buffer
	if err := RunIssueShow(&Printer{W: &human, Format: OutputHuman}, IssueRefOptions{IssueCommonOptions: common, IDOrPrefix: iss.ID}); err != nil {
		t.Fatalf("RunIssueShow: %v", err)
	}
	if err := RunIssueShow(&Printer{W: &showJSON, Format: OutputJSON}, IssueRefOptions{IssueCommonOptions: common, IDOrPrefix: iss.ID}); err != nil {
		t.Fatalf("RunIssueShow --json: %v", err)
	}
	if err := RunIssueList(&Printer{W: &listJSON, Format: OutputJSON}, IssueListOptions{IssueCommonOptions: common}); err != nil {
		t.Fatalf("RunIssueList --json: %v", err)
	}
	for _, out := range []struct{ what, body string }{
		{"issue show", human.String()}, {"issue show --json", showJSON.String()}, {"issue list --json", listJSON.String()},
	} {
		if strings.Contains(out.body, cliParkKey) {
			t.Fatalf("%s prints the capped key: %s", out.what, out.body)
		}
		if !strings.Contains(out.body, "one of its capped credentials") {
			t.Fatalf("%s lost the park's sentence: %s", out.what, out.body)
		}
	}
}
