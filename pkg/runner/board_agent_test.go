package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dispatcher/native"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const boardBot = `agent work:
  backend: claw
  model: "acp/test-model"
  user: "Work."
  capabilities: [board.read, board.create]
  tools: [read_file, "mcp.iterion_board.*"]

workflow wf:
  worktree: none
  entry: work
  work -> done
`

// TestAgentsWorkOnTheBoardOfTheirTeam runs one bot for three teams on one
// runner. A ticket an agent files is on its team's board, where the next run
// of the team finds it, and the runner's own disk holds no board. An agent of
// a team this runner serves no board for is refused, not given another one.
func TestAgentsWorkOnTheBoardOfTheirTeam(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	boards := map[string]*native.Store{}
	for _, team := range []string{"team-a", "team-b"} {
		if boards[team], err = native.NewStore(t.TempDir()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = boards[team].Close() })
	}
	base := t.TempDir()
	r := &Runner{cfg: Config{Store: st, WorkDir: base, SandboxOverride: "none", Logger: iterlog.Nop(), BoardFor: func(team string) native.BoardStore {
		if board := boards[team]; board != nil {
			return board
		}
		return nil
	}}}
	// run has an agent of the team call one board tool, and returns its result.
	run := func(team, id, tool, args string) (result string, err error) {
		t.Helper()
		ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), team, "owner"), team, "")
		client := acptest.Provider(t, func(req api.CreateMessageRequest) string {
			if len(req.Messages) > 1 {
				body, err := json.Marshal(req.Messages[len(req.Messages)-1].Content)
				if err != nil {
					t.Error(err)
				}
				result = string(body)
				return `{"text":"done"}`
			}
			for _, offer := range req.Tools {
				if strings.HasSuffix(offer.Name, tool) {
					return `{"calls":[{"name":"` + offer.Name + `","arguments":` + args + `}]}`
				}
			}
			t.Errorf("%s is not offered to an agent of %s", tool, team)
			return `{"text":"done"}`
		})
		r.cfg.ACPProvidersFor = func(string, string) ([]acp.TurnProvider, error) { return []acp.TurnProvider{*client}, nil }
		preparedRunnerFixture(t, ctx, r, id)
		doc, err := st.LoadRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		doc.Source = &store.RunSource{IssueID: "native:the-ticket-of-" + id}
		if err := st.SaveRun(ctx, doc); err != nil {
			t.Fatal(err)
		}
		err = r.executeRun(ctx, &queue.RunMessage{RunID: id, TenantID: team, OwnerID: "owner", WorkflowName: "wf", IRCompiled: marshalBot(t, boardBot)}, nil, nil)
		return result, err
	}

	if _, err := run("team-a", "run-a1", "create_issue", `{"title":"a ticket of team-a"}`); err != nil {
		t.Fatal(err)
	}
	for team, want := range map[string]int{"team-a": 1, "team-b": 0} {
		issues, err := boards[team].List(native.ListFilter{})
		if err != nil || len(issues) != want {
			t.Errorf("the board of %s holds %d tickets (%v), want %d", team, len(issues), err, want)
		}
		if want == 1 && len(issues) == 1 && issues[0].ParentID != "native:the-ticket-of-run-a1" {
			t.Errorf("the ticket is filed under %q, not under the one its run works on", issues[0].ParentID)
		}
	}
	// A state the board does not have is an answer to the agent, not the end
	// of its run.
	if got, err := run("team-a", "run-a3", "create_issue", `{"title":"never","state":"nowhere"}`); err != nil || !strings.Contains(got, "this board has: ") {
		t.Errorf("a ticket in a state the board lacks: %s (%v)", got, err)
	}
	for id, tc := range map[string]struct {
		team string
		want bool
	}{"run-a2": {"team-a", true}, "run-b": {"team-b", false}} {
		got, err := run(tc.team, id, "list_issues", `{}`)
		if err != nil || got == "" || strings.Contains(got, "a ticket of team-a") != tc.want || strings.Contains(got, `"is_error":true`) {
			t.Errorf("an agent of %s lists %s (%v)", tc.team, got, err)
		}
	}
	if got, err := run("team-c", "run-c", "list_issues", `{}`); err == nil || !strings.Contains(err.Error(), "iterion_board") {
		t.Errorf("an agent of a team without a board: %s (%v)", got, err)
	}
	if _, err := os.Stat(filepath.Join(base, "dispatcher")); !os.IsNotExist(err) {
		t.Errorf("a board on the runner's own disk: %v", err)
	}
}
