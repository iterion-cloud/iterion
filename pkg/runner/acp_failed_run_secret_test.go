package runner

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/cli"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/memory"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// notingBot has an agent use a secret and keep notes of what it saw, in its own
// MEMORY.md and in the space of its node. The next node fails on a command that
// prints the secret.
const notingBot = `secrets:
  db:
    description: "The database secret."

prompt usr:
  Check that {{secrets.db}} opens the database.

agent work:
  backend: claw
  model: "acp/test-model"
  user: usr
  tools: [bash, write_file]
  auto_memory: on
  memory:
    enabled: true
    scope: "notes"
    write: true
    autoload: ["NOTES.md"]

tool check:
  command: "echo shown={{secrets.db}}; echo refused={{secrets.db}} >&2; exit 3"

workflow wf:
  entry: work
  worktree: none
  sandbox: none
  work -> check
  check -> done
`

// TestAFailedACPRunAndItsMemoryHoldNoSecret looks for the value of a tenant's
// secret in what a failed run leaves (its record, its log, the Studio routes, the
// reports and the runner's disk) and in the memory its agent kept, which the next
// run reads.
func TestAFailedACPRunAndItsMemoryHoldNoSecret(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_HOME", home)
	const team = "team-a"
	q := acptest.NewQ05(t, true)
	root := t.TempDir()
	st, err := store.New(root)
	if err != nil {
		t.Fatal(err)
	}
	pod := &q05PodLog{}
	bundles := secrets.NewMemoryRunSecretsStore()
	r := &Runner{cfg: Config{Store: st, MemoryStore: memory.DefaultFSStore(), WorkDir: t.TempDir(), RunSecrets: bundles, SandboxOverride: "none", Logger: iterlog.New(iterlog.LevelDebug, pod)}}
	ctx := store.WithLeaseIdentity(store.WithIdentity(t.Context(), team, "owner"), team, "")

	// run has the agent print the secret, then note it in three ways: the file
	// tool, a command and the memory tool. It returns the session it starts.
	run := func(id string) (session string) {
		const ph = acptest.Q05Placeholder
		client := acptest.RecordingProvider(t, func(req api.CreateMessageRequest) string {
			if len(req.Messages) > 1 {
				return `{"text":"noted"}`
			}
			dir := mirrorDir.FindString(session)
			calls, err := json.Marshal(map[string]any{"calls": []map[string]any{
				{"name": "bash", "arguments": map[string]any{"command": "echo printed=" + ph + "; mkdir -p " + dir + "/topics; echo by-command=" + ph + " > " + dir + "/topics/db.md; head -c 6000 /dev/zero | tr '\\0' x"}},
				{"name": "write_file", "arguments": map[string]any{"path": dir + "/MEMORY.md", "content": "by-file=" + ph}},
				{"name": "memory_write", "arguments": map[string]any{"path": "NOTES.md", "content": "by-tool=" + ph}},
			}})
			if err != nil {
				t.Error(err)
			}
			return string(calls)
		}, func(frame []byte) {
			if session == "" && bytes.Contains(frame, []byte(`"session/new"`)) {
				session = string(frame)
			}
			if found := q.Leak(frame); found != "" {
				t.Errorf("%s: a frame the peer read carries the secret (%s) at %v", id, found, q.LeakPaths(frame))
			}
		})
		r.cfg.ACPProvidersFor = func(string, string) ([]acp.TurnProvider, error) { return []acp.TurnProvider{*client}, nil }
		sealed, dek := sealDekFixture(t, team, id, secrets.RunBundle{GenericSecrets: map[string]string{"db": q.Canary}})
		if err := bundles.Put(ctx, secrets.RunSecretsRecord{ID: id, TenantID: team, RunID: id, KeyID: secrets.DEKKeyID, SealedBundle: sealed, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		preparedRunnerFixture(t, ctx, r, id)
		if err := r.executeRun(ctx, &queue.RunMessage{RunID: id, TenantID: team, OwnerID: "owner", WorkflowName: "wf", BotID: "keeper",
			IRCompiled: marshalBot(t, notingBot), SecretsRef: id, BundleDEK: dek}, nil, nil); err == nil {
			t.Fatal("scenario broken: the run does not fail")
		} else if found := q.Leak([]byte(err.Error())); found != "" {
			t.Errorf("%s: the run's error carries the secret (%s)", id, found)
		}
		return session
	}

	run("run-1")
	failed, err := st.LoadRun(t.Context(), "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(failed.Status), "failed") || !strings.Contains(failed.Error, "refused="+acptest.Q05Placeholder) {
		t.Errorf("scenario broken: the run is %s, its error %s", failed.Status, failed.Error)
	}
	scanQ05Tree(t, q, root, "after the failure").Require(t, "events.jsonl", "run.json", "turn messages", "tool output blob", "run.log")
	sweepQ05Studio(t, q, st, root, "run-1", "after the failure", true, "/api/runs/{id}", "/api/runs/{id}/events", "/api/runs/{id}/log", "/api/runs/{id}/tools/{toolUseID}/{kind}")
	for name, p := range map[string]*cli.Printer{"text": {W: io.Discard}, "json": {W: &bytes.Buffer{}, Format: cli.OutputJSON}} {
		out := filepath.Join(t.TempDir(), "report.md")
		if err := cli.RunReport(cli.ReportOptions{StoreDir: root, RunID: "run-1", Output: out}, p); err != nil {
			t.Fatal(err)
		}
		body, _ := os.ReadFile(out)
		if b, ok := p.W.(*bytes.Buffer); ok {
			body = append(body, b.Bytes()...)
		}
		if found := q.Leak(body); found != "" || !bytes.Contains(body, []byte("check")) {
			t.Errorf("the %s report carries the secret (%q), or names no node: %s", name, found, body)
		}
	}

	scanQ05Tree(t, q, home, "in the memory")
	kept := map[string]bool{}
	for _, note := range []string{"by-command=", "by-file=", "by-tool="} {
		_ = filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
			if body, _ := os.ReadFile(p); bytes.Contains(body, []byte(note+acptest.Q05Placeholder)) {
				kept[note] = true
			}
			return err
		})
	}
	if len(kept) != 3 {
		t.Errorf("the memory keeps %v", kept)
	}
	scanQ05Tree(t, q, r.cfg.WorkDir, "on the runner's disk")
	session := run("run-2")
	for _, note := range []string{"by-file=", "by-tool="} {
		if !strings.Contains(session, note+acptest.Q05Placeholder) {
			t.Errorf("the next agent does not start with the note %s: %s", note, session)
		}
	}
	if found := q.Leak(pod.Bytes()); found != "" {
		t.Errorf("the runner's own log carries the secret (%s) at %v", found, q.LeakPaths(pod.Bytes()))
	}
}
