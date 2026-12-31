package runner

import (
	"bytes"
	"context"
	"crypto/sha512"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/knowledge"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/memory"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/store/storetest"
)

// A cloud subbot child that is no bundle's entry — a nested workflow, a
// workflows/ export — keys its bot memory on its owning bundle's manifest
// name since v5.23.0, or #3209 for an unmarked nested main.bot.
// The runner says so in the run's log, once per
// process for each tenant and pair of keys, and changes nothing: the child
// still runs under the manifest name.

// memoryKeyMoveMark is what every memory-key-move warning says.
const memoryKeyMoveMark = "its bot memory is keyed on"

// memoryKeyMoveWarnings is the lines of log that warn of a memory-key move.
func memoryKeyMoveWarnings(log string) []string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, memoryKeyMoveMark) {
			out = append(out, line)
		}
	}
	return out
}

// moreChildLayouts are entries of a bundle and a loose file, whose memory key
// did not move, and a nested workflow whose manifest name is its workflow's
// own name ("child", agentChildBot's), whose key did not move either.
func moreChildLayouts() []childLayout {
	return []childLayout{
		{"sibling entry", "../sib/extend.bot", "sib", "sibbot", map[string]string{"sib/manifest.yaml": "name: sibbot\n", "sib/main.bot": "", "sib/extend.bot": ""}},
		{"loose file", "../loose/x.bot", "", "", map[string]string{"loose/x.bot": ""}},
		{"nested workflow named as its manifest", "../same/sub/x.bot", "same", "child", map[string]string{"same/manifest.yaml": "name: child\n", "same/main.bot": "", "same/sub/x.bot": ""}},
	}
}

// The key a moved child had is the workflow's name ("child", agentChildBot's)
// as a rule. A nested main.bot, in any case, had its directory's
// name, which the warning names without calling it the workflow's.
func TestSubbotChildWhoseMemoryKeyMovedIsWarnedWithBothKeys(t *testing.T) {
	nestedCapital := childLayout{"nested Main.bot", "../nc/sub/Main.bot", "nc", "ncbot", map[string]string{"nc/manifest.yaml": "name: ncbot\n", "nc/main.bot": "", "nc/sub/Main.bot": ""}}
	for _, tc := range []struct {
		lay    childLayout
		legacy string
		change string
	}{
		{childLayouts()[0], "child", "since v5.23.0 (#3176)"},
		{childLayouts()[1], "child", "since v5.23.0 (#3176)"},
		{childLayouts()[3], "sub", "for a nested main.bot (#3209)"},
		{nestedCapital, "sub", "since v5.23.0 (#3176)"},
	} {
		lay := tc.lay
		t.Run(lay.name, func(t *testing.T) {
			var buf bytes.Buffer
			_ = runSubbotLayoutFixture(t, lay, nil, iterlog.New(iterlog.LevelWarn, &buf))
			got := memoryKeyMoveWarnings(buf.String())
			if len(got) != 1 {
				t.Fatalf("memory-key-move warnings = %q, want exactly one (log: %q)", got, buf.String())
			}
			for _, want := range []string{
				`subbot "` + lay.source + `"`,
				`keyed on "` + lay.manifest + `", its bundle's manifest name, ` + tc.change,
				`was keyed on "` + tc.legacy + `" before:`,
				`written under "` + tc.legacy + `" stays there`,
				"docs/migrations/v8.md#cloud-memory-of-nested-and-exported-subbot-children",
			} {
				if !strings.Contains(got[0], want) {
					t.Fatalf("warning %q does not say %q", got[0], want)
				}
			}
			// The run's log reaches the tenant: it names the source as the
			// parent wrote it, never where this pod keeps it.
			if strings.Contains(got[0], os.TempDir()) {
				t.Fatalf("warning %q names a path of this pod", got[0])
			}
		})
	}
}

func TestSubbotChildWhoseMemoryKeyDidNotMoveIsNotWarned(t *testing.T) {
	for _, lay := range append(moreChildLayouts(), childLayouts()[2]) {
		t.Run(lay.name, func(t *testing.T) {
			var buf bytes.Buffer
			_ = runSubbotLayoutFixture(t, lay, nil, iterlog.New(iterlog.LevelWarn, &buf))
			if got := memoryKeyMoveWarnings(buf.String()); len(got) != 0 {
				t.Fatalf("memory-key-move warnings = %q, want none", got)
			}
		})
	}
}

// layoutTree lays out a parent invoking lay's child under a fresh directory
// and returns the parent's directory.
func layoutTree(t *testing.T, lay childLayout, childBody string) (dir, parentDir string) {
	t.Helper()
	dir = t.TempDir()
	parentDir = filepath.Join(dir, "parent")
	writeSubbotFixture(t, parentDir, "main.bot", strings.Replace(subbotTestParent, `source: "child.bot"`, `source: "`+lay.source+`"`, 1))
	for rel, body := range lay.files {
		if body == "" {
			body = childBody
		}
		writeSubbotFixture(t, filepath.Join(dir, filepath.Dir(rel)), filepath.Base(rel), body)
	}
	return dir, parentDir
}

// spawnChild runs the subbot node of a fresh root run runID of tenant on r,
// and returns the child's error.
func spawnChild(t *testing.T, r *Runner, st store.RunStore, dir, parentDir, source, runID, tenant string, logger *iterlog.Logger) error {
	t.Helper()
	msg := &queue.RunMessage{RunID: runID, TenantID: tenant, OwnerID: "u1", BotID: "parent"}
	storetest.SeedParentRun(t, st, runID)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	invocation, err := store.PrepareRunInvocation(ctx, r.cfg.Store, store.ExistingRunInvocation{ID: runID})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.subbotRunnerFor(msg, parentDir, dir, logger)(invocation.Context, runtime.SubbotRequest{
		Source: source, ParentRunID: runID, NodeID: "run_ticket", ReattachKey: "run_ticket",
	})
	if err == nil {
		t.Fatal("precondition: the child's claw leg fails offline (no credential)")
	}
	return err
}

// One runner says a move once, whatever number of runs spawn the child; a
// move of another tenant is its own.
func TestSubbotChildMemoryKeyMoveIsWarnedOncePerRunnerAndTenant(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	lay := childLayouts()[0]
	r, st := subbotTestRunner(t)
	dir, parentDir := layoutTree(t, lay, agentChildBot(""))
	var buf bytes.Buffer
	logger := iterlog.New(iterlog.LevelWarn, &buf)
	for i, run := range []struct{ id, tenant string }{
		{"run-a1", "t1"},
		{"run-a2", "t1"},
		{"run-b1", "t2"},
		{"run-b2", "t2"},
	} {
		_ = spawnChild(t, r, st, dir, parentDir, lay.source, run.id, run.tenant, logger)
		want := 1
		if i >= 2 {
			want = 2
		}
		if got := memoryKeyMoveWarnings(buf.String()); len(got) != want {
			t.Fatalf("after run %s of tenant %s: memory-key-move warnings = %q, want %d", run.id, run.tenant, got, want)
		}
	}
}

// Past the moves a runner holds, a move is said every time rather than held:
// the set stays bounded and no move goes unsaid.
func TestSubbotChildMemoryKeyMovePastTheBoundIsWarnedEachTime(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	lay := childLayouts()[0]
	r, st := subbotTestRunner(t)
	r.subbotMemoryKeyMoves.held.Store(1 << 30)
	dir, parentDir := layoutTree(t, lay, agentChildBot(""))
	var buf bytes.Buffer
	logger := iterlog.New(iterlog.LevelWarn, &buf)
	for _, id := range []string{"run-1", "run-2"} {
		_ = spawnChild(t, r, st, dir, parentDir, lay.source, id, "t1", logger)
	}
	if got := memoryKeyMoveWarnings(buf.String()); len(got) != 2 {
		t.Fatalf("memory-key-move warnings = %q, want one per run past the bound", got)
	}
	held := 0
	r.subbotMemoryKeyMoves.said.Range(func(any, any) bool { held++; return true })
	if held != 0 {
		t.Fatalf("the runner holds %d moves past its bound, want none", held)
	}
}

// A held move costs a fixed-size digest whatever the length of its keys: a
// manifest name of 64 KiB is said whole in the warning, and held as a
// SHA-384 digest that keeps none of its bytes.
func TestSubbotChildMemoryKeyMoveIsHeldAsADigest(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	long := strings.Repeat("m", 64<<10)
	lay := childLayout{"nested workflow of a long manifest name", "../long/sub/x.bot", "long", long, map[string]string{"long/manifest.yaml": "name: " + long + "\n", "long/main.bot": "", "long/sub/x.bot": ""}}
	r, st := subbotTestRunner(t)
	dir, parentDir := layoutTree(t, lay, agentChildBot(""))
	var buf bytes.Buffer
	_ = spawnChild(t, r, st, dir, parentDir, lay.source, "run-1", "t1", iterlog.New(iterlog.LevelWarn, &buf))
	if got := memoryKeyMoveWarnings(buf.String()); len(got) != 1 || !strings.Contains(got[0], `keyed on "`+long+`"`) {
		t.Fatalf("precondition: one memory-key-move warning naming the long manifest name, got %d", len(got))
	}
	held := 0
	r.subbotMemoryKeyMoves.said.Range(func(key, _ any) bool {
		held++
		if _, ok := key.([sha512.Size384]byte); !ok {
			t.Fatalf("the runner holds a move as a %T, want a SHA-384 digest that keeps none of the keys' bytes", key)
		}
		return true
	})
	if held != 1 {
		t.Fatalf("the runner holds %d moves, want 1", held)
	}
}

// Two moves whose keys run together alike — ("child", "libbot") and
// ("chil", "dlibbot"), of one tenant — are two moves, each said.
func TestSubbotChildMemoryKeyMovesWhoseKeysRunTogetherAlikeAreEachWarned(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	lay := childLayout{"two bundles", "../lib/sub/x.bot", "lib", "libbot", map[string]string{
		"lib/manifest.yaml": "name: libbot\n", "lib/main.bot": "", "lib/sub/x.bot": "",
		"lid/manifest.yaml": "name: dlibbot\n", "lid/main.bot": "", "lid/sub/x.bot": strings.Replace(agentChildBot(""), "workflow child:", "workflow chil:", 1),
	}}
	r, st := subbotTestRunner(t)
	dir, parentDir := layoutTree(t, lay, agentChildBot(""))
	var buf bytes.Buffer
	logger := iterlog.New(iterlog.LevelWarn, &buf)
	_ = spawnChild(t, r, st, dir, parentDir, "../lib/sub/x.bot", "run-1", "t1", logger)
	_ = spawnChild(t, r, st, dir, parentDir, "../lid/sub/x.bot", "run-2", "t1", logger)
	got := memoryKeyMoveWarnings(buf.String())
	if len(got) != 2 {
		t.Fatalf("memory-key-move warnings = %q, want one for each move", got)
	}
	if !strings.Contains(got[1], `keyed on "dlibbot"`) || !strings.Contains(got[1], `was keyed on "chil" before:`) {
		t.Fatalf("second warning %q does not name the move (chil, dlibbot)", got[1])
	}
}

// botSpaceRecorder is a memory store that records the bot of every
// bot-visibility space a run opens.
type botSpaceRecorder struct {
	knowledge.MemoryStore
	mu   sync.Mutex
	bots []string
}

func (s *botSpaceRecorder) record(ref knowledge.SpaceRef) {
	if ref.Visibility != knowledge.VisibilityBot {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bots = append(s.bots, ref.BotID)
}

func (s *botSpaceRecorder) Root(ref knowledge.SpaceRef) (string, error) {
	s.record(ref)
	return s.MemoryStore.Root(ref)
}

func (s *botSpaceRecorder) BuildIndex(ctx context.Context, ref knowledge.SpaceRef) ([]knowledge.IndexEntry, error) {
	s.record(ref)
	return s.MemoryStore.BuildIndex(ctx, ref)
}

func (s *botSpaceRecorder) ListDocuments(ctx context.Context, ref knowledge.SpaceRef, dir string) ([]knowledge.DocumentMeta, error) {
	s.record(ref)
	return s.MemoryStore.ListDocuments(ctx, ref, dir)
}

// The warning changes nothing: the child's bot memory is the space of its
// bundle's manifest name, never its workflow's. The child's agent opens its
// `memory:` space before its model call, which a local recorder refuses —
// never the network.
func TestSubbotChildWhoseMemoryKeyMovedKeepsItsManifestNameKey(t *testing.T) {
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "recorder", http.StatusTeapot)
	}))
	defer vendor.Close()
	t.Setenv("ITERION_LLM_ENDPOINT_ALLOW_PRIVATE", "1")
	t.Setenv("OPENAI_API_KEY", "sk-test-vendor")
	t.Setenv("OPENAI_BASE_URL", vendor.URL)
	t.Setenv("ITERION_HOME", t.TempDir())
	memoryNode := strings.Replace(agentChildBot("  memory:\n    enabled: true\n    scope: \"notes\"\n    visibility: \"bot\"\n    read: true\n"), `"claude-sonnet-4-5"`, `"openai/gpt-6-sol"`, 1)
	for _, lay := range childLayouts() {
		t.Run(lay.name, func(t *testing.T) {
			r, st := subbotTestRunner(t)
			rec := &botSpaceRecorder{MemoryStore: memory.DefaultFSStore()}
			r.cfg.MemoryStore = rec
			dir, parentDir := layoutTree(t, lay, memoryNode)
			_ = spawnChild(t, r, st, dir, parentDir, lay.source, "run-parent", "t1", iterlog.Nop())
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if len(rec.bots) == 0 {
				t.Fatal("precondition: the child's agent opens its bot memory before its offline call fails")
			}
			for _, bot := range rec.bots {
				if bot != lay.manifest {
					t.Fatalf("the child opened bot spaces %q, want %q alone (its bundle's manifest name)", rec.bots, lay.manifest)
				}
			}
		})
	}
}
