package native_test

import (
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
)

// cardParkKey is the capped key a runner named in a capacity park's run
// Error; a card keeps a copy of that Error as its LastRunError.
const cardParkKey = "fp-card-capped"

const cardParkError = "parked: the capacity place its admission reserved on " + cardParkKey +
	" was taken while the queue redelivered it — the run resumes by itself once a slot frees"

// stampLegacyRunError gives card id a run whose outcome copied cardParkError,
// the way the outcome spine stamped it before it masked the copy.
func stampLegacyRunError(t *testing.T, s *native.Store, id string) {
	t.Helper()
	if err := s.SetLastRun(id, "run-1", ""); err != nil {
		t.Fatalf("SetLastRun: %v", err)
	}
	if err := s.SetRunOutcome(id, "run-1", "failed_resumable", cardParkError, "CRED_SLOT_WAIT", time.Now()); err != nil {
		t.Fatalf("SetRunOutcome: %v", err)
	}
	held, err := s.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if held.LastRunError != cardParkError {
		t.Fatalf("the stamped card does not carry the legacy error (%q) — the fixture, not the mask, is broken", held.LastRunError)
	}
}

func wantCardUnnamed(t *testing.T, surface, body string) {
	t.Helper()
	if strings.Contains(body, cardParkKey) {
		t.Fatalf("%s serves the capped key from the card's run error: %s", surface, body)
	}
	if !strings.Contains(body, "one of its capped credentials") {
		t.Fatalf("%s no longer serves the park's sentence: %s", surface, body)
	}
}

func TestIssueForReadUnnamesTheKeyInALegacyRunError(t *testing.T) {
	carried := &native.Issue{ID: "native:11111111-1111-4111-8111-111111111111", Title: "t", LastRunError: cardParkError}
	masked := native.IssueForRead(carried)
	if masked == carried {
		t.Fatal("IssueForRead returned the record itself for a card whose run error names a key")
	}
	wantCardUnnamed(t, "IssueForRead", masked.LastRunError)
	if carried.LastRunError != cardParkError {
		t.Fatalf("the record was mutated: %q", carried.LastRunError)
	}

	plain := &native.Issue{ID: carried.ID, LastRunError: "provider 401"}
	list := native.IssuesForRead([]*native.Issue{plain, carried, nil})
	if list[0] != plain {
		t.Error("IssuesForRead copied a card with nothing to mask")
	}
	if list[2] != nil {
		t.Error("IssuesForRead changed a nil entry")
	}
	wantCardUnnamed(t, "IssuesForRead", list[1].LastRunError)
}

func TestTheRESTSurfaceServesACardsRunErrorUnnamed(t *testing.T) {
	srv, s := newServerWithStore(t)
	defer srv.Close()
	iss, err := s.Create(native.Issue{Title: "a card whose run parked", State: "ready"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	stampLegacyRunError(t, s, iss.ID)
	wantCardUnnamed(t, "GET /issues/{id}", getBody(t, srv.URL+"/issues/"+iss.ID))
	wantCardUnnamed(t, "GET /issues", getBody(t, srv.URL+"/issues"))
}
