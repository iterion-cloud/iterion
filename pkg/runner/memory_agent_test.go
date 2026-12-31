package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/automemory"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/knowledge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/memory"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const rememberingBot = `agent work:
  backend: claw
  model: "acp/test-model"
  user: "Work."
  tools: [read_file]
%s
workflow wf:
  worktree: none
  entry: work
  work -> done
`

// ownMemory has the agent keep a MEMORY.md of its own.
const ownMemory = "  auto_memory: on\n"

// mirrorDir finds the directory an agent is told its MEMORY.md is in.
var mirrorDir = regexp.MustCompile("/[^\"\\\\` ]*/" + automemory.StateDirName + "/[^\"\\\\` ]+")

// callAsAgent runs rememberingBot for a team and has its agent call one tool.
// It returns the session the agent starts, instructions included, and the
// result of the call. $DIR in args is the directory of the agent's MEMORY.md.
func callAsAgent(t *testing.T, ctx context.Context, r *Runner, team, id, memory, tool, args string) (session, result string) {
	t.Helper()
	return callAsAgentIn(t, ctx, r, "", team, id, memory, tool, args)
}

// callAsAgentIn is callAsAgent in a clone of repoURL.
func callAsAgentIn(t *testing.T, ctx context.Context, r *Runner, repoURL, team, id, memory, tool, args string) (session, result string) {
	t.Helper()
	ctx = store.WithLeaseIdentity(store.WithIdentity(ctx, team, "owner"), team, "")
	client := acptest.RecordingProvider(t, func(req api.CreateMessageRequest) string {
		if len(req.Messages) == 1 {
			return `{"calls":[{"name":"` + tool + `","arguments":` + strings.ReplaceAll(args, "$DIR", mirrorDir.FindString(session)) + `}]}`
		}
		body, err := json.Marshal(req.Messages[len(req.Messages)-1].Content)
		if err != nil {
			t.Error(err)
		}
		result = string(body)
		return `{"text":"done"}`
	}, func(frame []byte) {
		if session == "" && strings.Contains(string(frame), `"session/new"`) {
			session = string(frame)
		}
	})
	r.cfg.ACPProvidersFor = func(string, string) ([]acp.TurnProvider, error) { return []acp.TurnProvider{*client}, nil }
	preparedRunnerFixture(t, ctx, r, id)
	if err := r.executeRun(ctx, &queue.RunMessage{RunID: id, TenantID: team, OwnerID: "owner", WorkflowName: "wf", BotID: "keeper", RepoURL: repoURL,
		IRCompiled: marshalBot(t, fmt.Sprintf(rememberingBot, memory))}, nil, nil); err != nil {
		t.Fatalf("a run of %s: %v", team, err)
	}
	if session == "" || result == "" {
		t.Fatalf("a run of %s starts with %q and gets %q", team, session, result)
	}
	return session, result
}

// TestAnAgentReadsBackItsNotes has an agent keep a note in a topic file beside
// its MEMORY.md, as it is told to, and the agent of the next run read it. The
// directory is outside the workspace of either run.
func TestAnAgentReadsBackItsNotes(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{Store: st, MemoryStore: memory.DefaultFSStore(), WorkDir: t.TempDir(), SandboxOverride: "none", Logger: iterlog.Nop()}}
	callAsAgent(t, t.Context(), r, "team-a", "run-1", ownMemory, "write_file", `{"path":"$DIR/topics/deploy.md","content":"deploy on monday"}`)
	if _, got := callAsAgent(t, t.Context(), r, "team-a", "run-2", ownMemory, "read_file", `{"path":"$DIR/topics/deploy.md"}`); !strings.Contains(got, "deploy on monday") {
		t.Errorf("the next run reads %s", got)
	}
}

// TestABotRemembersARepository runs one bot in fresh clones of a repository. It
// finds the notes it kept there, whichever URL the repository is cloned from,
// and a run without a repository does not.
func TestABotRemembersARepository(t *testing.T) {
	forge := noStoreForge(t)
	r, _ := forgeRunner(t)
	r.cfg.MemoryStore, r.cfg.SandboxOverride = memory.DefaultFSStore(), "none"
	ctx := cloneCredCtx(t, "forge_token", forge.URL())
	for name, m := range map[string]struct{ block, write, read, path string }{
		"own":     {ownMemory, "write_file", "read_file", "$DIR/MEMORY.md"},
		"space":   {"  memory:\n    enabled: true\n    scope: \"notes\"\n    write: true\n", "memory_write", "memory_read", "NOTES.md"},
		"visible": {"  memory:\n    enabled: true\n    scope: \"notes\"\n    write: true\n    visibility: \"bot\"\n", "memory_write", "memory_read", "NOTES.md"},
	} {
		t.Run(name, func(t *testing.T) {
			callAsAgentIn(t, ctx, r, forge.URL(), "team-a", name+"-1", m.block, m.write, `{"path":"`+m.path+`","content":"deploy on monday"}`)
			if _, got := callAsAgentIn(t, ctx, r, strings.TrimSuffix(forge.URL(), ".git"), "team-a", name+"-2", m.block, m.read, `{"path":"`+m.path+`"}`); !strings.Contains(got, "deploy on monday") {
				t.Errorf("the next run on the repository reads %s", got)
			}
			if _, got := callAsAgent(t, t.Context(), r, "team-a", name+"-3", m.block, m.read, `{"path":"`+m.path+`"}`); strings.Contains(got, "deploy on monday") {
				t.Errorf("a run without the repository reads %s", got)
			}
		})
	}
}

// TestMemoryOfAnAgentIsItsTeams runs one bot for two teams on one runner. What
// an agent notes is there for the next run of its team, in the space its node
// declares and in its own MEMORY.md, and an agent of the other team neither
// sees it nor overwrites it.
func TestMemoryOfAnAgentIsItsTeams(t *testing.T) {
	t.Setenv("ITERION_HOME", t.TempDir())
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	teamsKeepTheirMemoryApart(t, t.Context(), st, perTeam{memory.DefaultFSStore()}, "", "bot")
}

func teamsKeepTheirMemoryApart(t *testing.T, ctx context.Context, st store.RunStore, memories knowledge.MemoryStore, visibilities ...string) {
	r := &Runner{cfg: Config{Store: st, MemoryStore: memories, WorkDir: t.TempDir(), SandboxOverride: "none", Logger: iterlog.Nop()}}
	type kept struct{ name, block, read, write, path string }
	cases := []kept{{"own", ownMemory, "read_file", "write_file", "$DIR/MEMORY.md"}}
	for _, visibility := range visibilities {
		name := "space-" + strings.ReplaceAll(visibility, "_", "-")
		// A scope of its own: without a visibility, the space is one of the project.
		block := "  memory:\n    enabled: true\n    scope: \"" + name + "\"\n    read: true\n    write: true\n    autoload: [\"NOTES.md\"]\n"
		if visibility != "" {
			block += "    visibility: \"" + visibility + "\"\n"
		}
		cases = append(cases, kept{name, block, "memory_read", "memory_write", "NOTES.md"})
	}
	for _, m := range cases {
		t.Run(m.name, func(t *testing.T) {
			read := func(team, id string) string {
				session, result := callAsAgent(t, ctx, r, team, id, m.block, m.read, `{"path":"`+m.path+`"}`)
				return "starts with " + session + " and reads " + result
			}
			write := func(team, id string) {
				callAsAgent(t, ctx, r, team, id, m.block, m.write, `{"path":"`+m.path+`","content":"a note of `+team+`"}`)
			}
			write("team-a", m.name+"-a1")
			if got := read("team-b", m.name+"-b1"); strings.Contains(got, "a note of") {
				t.Errorf("an agent of team-b %s", got)
			}
			write("team-b", m.name+"-b2")
			for team, other := range map[string]string{"team-a": "team-b", "team-b": "team-a"} {
				if got := read(team, m.name+"-"+team); strings.Count(got, "a note of "+team) != 2 || strings.Contains(got, "a note of "+other) {
					t.Errorf("an agent of %s %s", team, got)
				}
			}
		})
	}
}

// perTeam keeps the spaces of each team apart, and refuses one without a team,
// as the store of a cloud deployment does.
type perTeam struct{ knowledge.MemoryStore }

func (p perTeam) of(ref knowledge.SpaceRef) (knowledge.SpaceRef, error) {
	if ref.TenantID == "" {
		return ref, fmt.Errorf("space %q has no team", ref.Name)
	}
	ref.Name = ref.TenantID + "." + ref.Name
	return ref, nil
}

func (p perTeam) Root(ref knowledge.SpaceRef) (string, error) {
	ref, err := p.of(ref)
	return ref.Name, err
}

func (p perTeam) BuildIndex(ctx context.Context, ref knowledge.SpaceRef) ([]knowledge.IndexEntry, error) {
	ref, err := p.of(ref)
	if err != nil {
		return nil, err
	}
	return p.MemoryStore.BuildIndex(ctx, ref)
}

func (p perTeam) Autoload(ctx context.Context, ref knowledge.SpaceRef, patterns []string) ([]knowledge.AutoloadEntry, error) {
	ref, err := p.of(ref)
	if err != nil {
		return nil, err
	}
	return p.MemoryStore.Autoload(ctx, ref, patterns)
}

func (p perTeam) ListDocuments(ctx context.Context, ref knowledge.SpaceRef, dir string) ([]knowledge.DocumentMeta, error) {
	ref, err := p.of(ref)
	if err != nil {
		return nil, err
	}
	return p.MemoryStore.ListDocuments(ctx, ref, dir)
}

func (p perTeam) ReadDocument(ctx context.Context, ref knowledge.SpaceRef, path string) (knowledge.Document, error) {
	ref, err := p.of(ref)
	if err != nil {
		return knowledge.Document{}, err
	}
	return p.MemoryStore.ReadDocument(ctx, ref, path)
}

func (p perTeam) WriteDocument(ctx context.Context, ref knowledge.SpaceRef, in knowledge.DocumentInput) (knowledge.DocumentMeta, error) {
	ref, err := p.of(ref)
	if err != nil {
		return knowledge.DocumentMeta{}, err
	}
	return p.MemoryStore.WriteDocument(ctx, ref, in)
}

func (p perTeam) DeleteDocument(ctx context.Context, ref knowledge.SpaceRef, path string) error {
	ref, err := p.of(ref)
	if err != nil {
		return err
	}
	return p.MemoryStore.DeleteDocument(ctx, ref, path)
}
