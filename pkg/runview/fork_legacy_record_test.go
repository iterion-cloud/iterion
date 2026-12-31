package runview

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/scripthost"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// forkLegacyRecordOut, when set, makes TestForkKeepsTheLegacyRecordOnALegacyStore
// write each arm's normalized writes to <path>.<arm> instead of comparing
// them: how forkLegacyWrites was generated, on the tree before the fork
// moved to the birth port.
var forkLegacyRecordOut = flag.String("fork-legacy-record-out", "", "write the legacy fork's normalized writes to this path prefix")

// TestForkKeepsTheLegacyRecordOnALegacyStore pins a fork on a store whose
// birth policy births legacy (every release build) to the writes the fork made
// before it moved to the birth port (ADR-181 D5b, Exact P7b): every file the
// fork creates or changes in the store, byte for byte once the values a birth
// mints or a clock stamps are masked (normalizeForkWrites). The expectation,
// forkLegacyWrites, was generated with -fork-legacy-record-out on that tree,
// for the local arm and the repo-targeted arm (the worktree arm only adds the
// checkout, TestForkWorktreeRunsNoRepositoryHook's).
func TestForkKeepsTheLegacyRecordOnALegacyStore(t *testing.T) {
	for _, arm := range []string{"local", "repo"} {
		t.Run(arm, func(t *testing.T) {
			dir := t.TempDir()
			logger := iterlog.Nop()
			st, err := store.New(dir, store.WithLogger(logger))
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			seedLegacyForkParent(t, ctx, st, arm == "repo", true)
			svc, err := NewService(dir, WithLogger(logger))
			if err != nil {
				t.Fatal(err)
			}
			before := snapshotStoreFiles(t, dir)
			res, err := svc.Fork(ctx, ForkSpec{RunID: forkParentID, NodeID: "step2", TurnIndex: 3})
			if err != nil {
				t.Fatalf("Fork: %v", err)
			}
			got := normalizeForkWrites(t, dir, res.NewRunID, before, snapshotStoreFiles(t, dir))
			if *forkLegacyRecordOut != "" {
				if err := os.WriteFile(*forkLegacyRecordOut+"."+arm, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			if want := forkLegacyWrites[arm]; got != want {
				t.Fatalf("the %s fork's writes differ from the legacy fork's:\n--- got\n%s\n--- want\n%s", arm, got, want)
			}
		})
	}
}

// forkParentID is the parent every fork-record fixture forks.
const forkParentID = "run-fork-parent"

// seedLegacyForkParent births on st a legacy parent stating every fact the
// fork carries (stateForkParentFacts), parks it cancelled on
// forkParentCheckpoint and writes its payload (writeForkParentPayload).
func seedLegacyForkParent(t *testing.T, ctx context.Context, st store.RunStore, repoTargeted, pinned bool) {
	t.Helper()
	if _, err := st.CreateRun(ctx, forkParentID, "wf", forkParentInputs()); err != nil {
		t.Fatal(err)
	}
	parent, err := st.LoadRun(ctx, forkParentID)
	if err != nil {
		t.Fatal(err)
	}
	stateForkParentFacts(parent, repoTargeted, pinned)
	parent.Status = store.RunStatusCancelled
	parent.Checkpoint = forkParentCheckpoint()
	if err := st.SaveRun(ctx, parent); err != nil {
		t.Fatal(err)
	}
	writeForkParentPayload(t, ctx, st)
}

// forkParentInputs are the inputs the fixture parent was launched with.
func forkParentInputs() map[string]any { return map[string]any{"x": 1, "label": "alpha"} }

// stateForkParentFacts states on r every fact the fork carries: the launch
// metadata, the bot and bundle, the credential frame, the run-level
// overrides, the issue provenance, the trust, the unjudged fork keys and the
// work directory. pinned adds its commit pin, push allowance and forge
// provider; repoTargeted gives it a repository to clone: the fork's
// repo-targeted arm, the one arm onto which the fork carries the pin, the
// allowance and the provider; otherwise its local arm.
func stateForkParentFacts(r *store.Run, repoTargeted, pinned bool) {
	r.Name = "parent-run"
	r.FilePath = "bots/fixture.bot"
	r.WorkflowHash = "hash-abc"
	r.WorkflowSource = "import \"lib/x.bot\"\n"
	r.WorkflowSources = []store.WorkflowSourceFile{{Path: "main.bot", Text: "import \"lib/x.bot\"\n"}, {Path: "lib/x.bot", Text: "agent a:\n"}}
	r.ArtifactCompatibilityRevision = "rev-1"
	r.Preset = "preset-a"
	r.BundleHash, r.BundlePath, r.BundleName = "bundle-hash", "bundles/b.botz", "b"
	r.BundleVersion, r.BundleWorkflow, r.BundleDisplayName = "1.2.3", "main", "Bundle B"
	r.BotID, r.BotSourceTier, r.BotSourceTenant = "bot-1", store.BotSourceTierTeam, "tenant-src"
	r.LaunchEnv = map[string]string{"ITERION_FIXTURE": "on"}
	r.IterionVersion = "v7.0.0-fixture"
	r.TenantID, r.OwnerID = "team-a", "owner-a"
	r.RunnerPool = "pool-a"
	r.KeyOverrides = map[string]string{"openai_compatible": "key-pinned-K1"}
	r.ContentBoundary = &store.RunContentBoundary{Kind: store.ContentBoundaryTeamGateway, KeyID: "key-pinned-K1", GatewayHost: "gw.example"}
	r.LLMRoutePolicy = &store.RunLLMRoutePolicy{Providers: []string{"openai_compatible"}, PairOrder: []string{"claw+openai_compatible_key"}}
	r.PinnedProviders = []string{"openai_compatible"}
	r.PoolAttachment = &store.RunPoolAttachment{PoolID: "pool-1"}
	r.RunPolicy = &store.RunPolicySnapshot{HumanPauseWarm: "7m0s", Sources: map[string]string{"human_pause_warm": "bot"}}
	r.ModelOverrides = []store.RunModelOverride{{Selector: "step1", Backend: "claw", Provider: "openai_compatible", Model: "openai_compatible/team/m"}}
	r.LaunchModelOverrides = []store.RunModelOverride{{Selector: "*", Effort: "high"}}
	r.PermissionOverride = "accept_edits"
	r.CodemodeOverride = "off"
	r.CodemodeBoundsOverride = &scripthost.Limits{StoreEntries: 7, StoreBytes: 4096}
	r.Source = &store.RunSource{Kind: store.RunSourceKindDispatcher, IssueID: "native:issue-1", IssueIdentifier: "issue-1", IssueTitle: "Ship it", ScheduleID: "nightly", ScheduleName: "Nightly"}
	r.Trust = store.RunTrustFork
	r.ForkAuthorSubject = "author-1"
	if pinned {
		r.RepoSHAExpected = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		r.GitPush = &store.RunGitPush{Mode: "pr_head", Ref: "refs/heads/deps/bump", DefaultBranch: "main"}
		r.CloneForgeProvider = "gitlab"
	}
	r.ForkSuppliedInputs = []string{"label"}
	r.WorkDir = "/fixture/work"
	if repoTargeted {
		r.RepoURL, r.RepoSHA, r.ProjectPath = "https://github.com/o/r.git", "cafebabe", "sub/project"
		r.SecretOverrides = map[string]string{"TOKEN": "secret-row-1"}
	}
}

// forkParentCheckpoint is the fixture parent's pause at step2: upstream
// outputs, a retained exact revision with its dependency, the anchor's own
// stale artifact, loop counters, vars and a session ledger.
func forkParentCheckpoint() *store.Checkpoint {
	return &store.Checkpoint{
		NodeID:           "step2",
		ArtifactVersions: map[string]int{"source": 1, "step1": 1, "legacy": 1},
		Artifacts: map[string]map[string]any{
			"analysis": {"value": "alpha"},
			"draft":    {"value": "stale-anchor-value"},
		},
		ArtifactOwners: map[string]string{"analysis": "step1", "draft": "step2"},
		ArtifactsKnown: true,
		ArtifactRevisions: map[string]store.ArtifactRevisionRef{
			"analysis": {NodeID: "step1", Version: 0},
			"draft":    {NodeID: "step2", Version: 0, Unverified: true},
		},
		Outputs: map[string]map[string]any{
			"step1":  {"value": "alpha"},
			"legacy": {"value": "old-checkpoint"},
		},
		LoopCounters:  map[string]int{"loop-a": 2},
		Vars:          map[string]any{"workflow_var": "v"},
		SessionLedger: []store.SessionLedgerEntry{{SessionID: "sess-1", Tasks: []string{"task-a"}}},
	}
}

// writeForkParentPayload writes, under ctx, the fixture parent's artifacts
// (an exact revision, the source it requires, an inferred legacy root) and
// its claw turn at step2.
func writeForkParentPayload(t *testing.T, ctx context.Context, st store.RunStore) {
	t.Helper()
	for _, a := range []*store.Artifact{
		{RunID: forkParentID, NodeID: "source", Version: 0, Data: map[string]any{"seed": true}},
		{RunID: forkParentID, NodeID: "step1", Version: 0, Data: map[string]any{"value": "alpha"}, Contract: &store.ArtifactContract{
			LogicalRef: "analysis", ProducerNode: "step1", Version: 0,
			Dependencies: []store.ArtifactDependency{{LogicalRef: "source", NodeID: "source", Version: 0, Required: true}},
		}},
		{RunID: forkParentID, NodeID: "legacy", Version: 0, Data: map[string]any{"value": "old-checkpoint"}},
	} {
		if err := st.WriteArtifact(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.AsTurnStore(st).WriteTurn(ctx, &store.TurnCheckpoint{
		RunID: forkParentID, NodeID: "step2", LoopIter: 0, TurnIndex: 3,
		Backend: "claw", FinishReason: "tool_use", SessionID: "sess-1",
		TerminatedBackground: []string{"task-b"},
		MessagesRef:          "step2/0/3.messages.json",
		Messages:             json.RawMessage(`[{"role":"assistant","content":[{"type":"text","text":"hi"}]}]`),
		WrittenAt:            time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
}

// snapshotStoreFiles reads every regular file under root, keyed by its
// slash path relative to root.
func snapshotStoreFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// forkMintedKeys are the JSON keys whose values a birth mints at random.
var forkMintedKeys = map[string]bool{"birth_id": true, "execution_epoch": true}

// normalizeForkWrites renders the files after holds that before did not, or
// held otherwise, in path order: the child's run ID, the store root and the
// minted identities masked, every RFC 3339 instant masked, JSON reindented
// with its keys sorted. A file before held that after lacks is listed too.
func normalizeForkWrites(t *testing.T, root, childID string, before, after map[string][]byte) string {
	t.Helper()
	mask := func(s string) string {
		s = strings.ReplaceAll(s, root, "<root>")
		return strings.ReplaceAll(s, childID, "<child>")
	}
	var paths []string
	for path, data := range after {
		if prev, ok := before[path]; !ok || !bytes.Equal(prev, data) {
			paths = append(paths, path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			paths = append(paths, path)
		}
	}
	slices.SortFunc(paths, func(a, b string) int { return strings.Compare(mask(a), mask(b)) })
	var out strings.Builder
	for _, path := range paths {
		data, ok := after[path]
		if !ok {
			out.WriteString("== " + mask(path) + " (removed)\n")
			continue
		}
		state := "created"
		if _, existed := before[path]; existed {
			state = "changed"
		}
		out.WriteString("== " + mask(path) + " (" + state + ")\n")
		var doc any
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if err := dec.Decode(&doc); err != nil || dec.More() {
			out.WriteString(mask(string(data)) + "\n")
			continue
		}
		text, err := json.MarshalIndent(maskForkJSON(doc, mask), "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		out.Write(text)
		out.WriteString("\n")
	}
	return out.String()
}

// maskForkJSON masks, through v, the values forkMintedKeys names, every
// string that reads as an RFC 3339 instant, and the run ID and root mask
// replaces in each string.
func maskForkJSON(v any, mask func(string) string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			if forkMintedKeys[k] {
				out[k] = "<minted>"
				continue
			}
			out[mask(k)] = maskForkJSON(e, mask)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = maskForkJSON(e, mask)
		}
		return out
	case string:
		if _, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return "<instant>"
		}
		return mask(x)
	}
	return v
}

// forkLegacyWrites are the legacy fork's normalized writes per arm, generated
// with -fork-legacy-record-out on the tree before the fork moved to the birth
// port (TestForkKeepsTheLegacyRecordOnALegacyStore).
var forkLegacyWrites = map[string]string{
	"local": `== .run-write-locks/<child> (created)

== runs/<child>/artifacts/legacy/0.json (created)
{
  "data": {
    "value": "old-checkpoint"
  },
  "node_id": "legacy",
  "run_id": "\u003cchild\u003e",
  "version": 0,
  "written_at": "\u003cinstant\u003e"
}
== runs/<child>/artifacts/source/0.json (created)
{
  "data": {
    "seed": true
  },
  "node_id": "source",
  "run_id": "\u003cchild\u003e",
  "version": 0,
  "written_at": "\u003cinstant\u003e"
}
== runs/<child>/artifacts/step1/0.json (created)
{
  "contract": {
    "dependencies": [
      {
        "logical_ref": "source",
        "node_id": "source",
        "required": true,
        "version": 0
      }
    ],
    "logical_ref": "analysis",
    "producer_node": "step1",
    "version": 0
  },
  "data": {
    "value": "alpha"
  },
  "node_id": "step1",
  "run_id": "\u003cchild\u003e",
  "version": 0,
  "written_at": "\u003cinstant\u003e"
}
== runs/<child>/run.json (created)
{
  "artifact_compatibility_revision": "rev-1",
  "artifact_index": {
    "legacy": 0,
    "source": 0,
    "step1": 0
  },
  "birth_id": "\u003cminted\u003e",
  "bot_id": "bot-1",
  "bot_source_tenant": "tenant-src",
  "bot_source_tier": "team",
  "bundle_display_name": "Bundle B",
  "bundle_hash": "bundle-hash",
  "bundle_name": "b",
  "bundle_path": "bundles/b.botz",
  "bundle_version": "1.2.3",
  "bundle_workflow": "main",
  "cas_version": 6,
  "checkpoint": {
    "artifact_owners": {
      "analysis": "step1"
    },
    "artifact_revisions": {
      "analysis": {
        "node_id": "step1",
        "version": 0
      }
    },
    "artifact_versions": {
      "legacy": 1,
      "source": 1,
      "step1": 1
    },
    "artifacts_known": true,
    "backend_conversation": [
      {
        "content": [
          {
            "text": "hi",
            "type": "text"
          }
        ],
        "role": "assistant"
      }
    ],
    "backend_name": "claw",
    "backend_session_id": "sess-1",
    "interaction_id": "",
    "loop_counters": {
      "loop-a": 2
    },
    "node_id": "step2",
    "outputs": {
      "legacy": {
        "value": "old-checkpoint"
      },
      "step1": {
        "value": "alpha"
      }
    },
    "session_ledger": [
      {
        "session_id": "sess-1",
        "tasks": [
          "task-a",
          "task-b"
        ]
      }
    ],
    "vars": {
      "workflow_var": "v"
    }
  },
  "codemode_bounds_override": {
    "cpu_ns": 0,
    "memory_bytes": 0,
    "result_bytes": 0,
    "script_bytes": 0,
    "store_bytes": 4096,
    "store_entries": 7,
    "tool_calls": 0,
    "tool_result_bytes": 0,
    "wall_ns": 0
  },
  "codemode_override": "off",
  "content_boundary": {
    "gateway_host": "gw.example",
    "key_id": "key-pinned-K1",
    "kind": "team_gateway"
  },
  "created_at": "\u003cinstant\u003e",
  "execution_epoch": "\u003cminted\u003e",
  "file_path": "bots/fixture.bot",
  "fork_anchor": {
    "loop_iter": 0,
    "node_id": "step2",
    "turn_index": 3
  },
  "fork_author_subject": "author-1",
  "fork_supplied_inputs": [
    "label"
  ],
  "forked_from": "run-fork-parent",
  "format_version": 1,
  "id": "\u003cchild\u003e",
  "inputs": {
    "label": "alpha",
    "x": 1
  },
  "iterion_version": "v7.0.0-fixture",
  "key_overrides": {
    "openai_compatible": "key-pinned-K1"
  },
  "launch_env": {
    "ITERION_FIXTURE": "on"
  },
  "launch_model_overrides": [
    {
      "effort": "high",
      "selector": "*"
    }
  ],
  "llm_route_policy": {
    "pair_order": [
      "claw+openai_compatible_key"
    ],
    "providers": [
      "openai_compatible"
    ],
    "triggers": null
  },
  "merge_claimed_at": "\u003cinstant\u003e",
  "model_overrides": [
    {
      "backend": "claw",
      "model": "openai_compatible/team/m",
      "provider": "openai_compatible",
      "selector": "step1"
    }
  ],
  "name": "parent-run · fork @ step2",
  "outcome_seq": 1,
  "owner_id": "owner-a",
  "parent_run_id": "run-fork-parent",
  "permission_override": "accept_edits",
  "pinned_providers": [
    "openai_compatible"
  ],
  "pool_attachment": {
    "limits": {},
    "pool_id": "pool-1",
    "strategy": {
      "triggers": null
    }
  },
  "preset": "preset-a",
  "run_policy": {
    "human_pause_warm": "7m0s",
    "sources": {
      "human_pause_warm": "bot"
    }
  },
  "runner_pool": "pool-a",
  "source": {
    "issue_id": "native:issue-1",
    "issue_identifier": "issue-1",
    "issue_title": "Ship it"
  },
  "source_hash": "hash-abc",
  "status": "cancelled",
  "tenant_id": "team-a",
  "trust": "fork",
  "updated_at": "\u003cinstant\u003e",
  "work_dir": "/fixture/work",
  "workflow_hash": "hash-abc",
  "workflow_name": "wf",
  "workflow_source": "import \"lib/x.bot\"\n",
  "workflow_sources": [
    {
      "path": "main.bot",
      "text": "import \"lib/x.bot\"\n"
    },
    {
      "path": "lib/x.bot",
      "text": "agent a:\n"
    }
  ]
}
`,
	"repo": `== .run-write-locks/<child> (created)

== runs/<child>/artifacts/legacy/0.json (created)
{
  "data": {
    "value": "old-checkpoint"
  },
  "node_id": "legacy",
  "run_id": "\u003cchild\u003e",
  "version": 0,
  "written_at": "\u003cinstant\u003e"
}
== runs/<child>/artifacts/source/0.json (created)
{
  "data": {
    "seed": true
  },
  "node_id": "source",
  "run_id": "\u003cchild\u003e",
  "version": 0,
  "written_at": "\u003cinstant\u003e"
}
== runs/<child>/artifacts/step1/0.json (created)
{
  "contract": {
    "dependencies": [
      {
        "logical_ref": "source",
        "node_id": "source",
        "required": true,
        "version": 0
      }
    ],
    "logical_ref": "analysis",
    "producer_node": "step1",
    "version": 0
  },
  "data": {
    "value": "alpha"
  },
  "node_id": "step1",
  "run_id": "\u003cchild\u003e",
  "version": 0,
  "written_at": "\u003cinstant\u003e"
}
== runs/<child>/run.json (created)
{
  "artifact_compatibility_revision": "rev-1",
  "artifact_index": {
    "legacy": 0,
    "source": 0,
    "step1": 0
  },
  "birth_id": "\u003cminted\u003e",
  "bot_id": "bot-1",
  "bot_source_tenant": "tenant-src",
  "bot_source_tier": "team",
  "bundle_display_name": "Bundle B",
  "bundle_hash": "bundle-hash",
  "bundle_name": "b",
  "bundle_path": "bundles/b.botz",
  "bundle_version": "1.2.3",
  "bundle_workflow": "main",
  "cas_version": 6,
  "checkpoint": {
    "artifact_owners": {
      "analysis": "step1"
    },
    "artifact_revisions": {
      "analysis": {
        "node_id": "step1",
        "version": 0
      }
    },
    "artifact_versions": {
      "legacy": 1,
      "source": 1,
      "step1": 1
    },
    "artifacts_known": true,
    "backend_conversation": [
      {
        "content": [
          {
            "text": "hi",
            "type": "text"
          }
        ],
        "role": "assistant"
      }
    ],
    "backend_name": "claw",
    "backend_session_id": "sess-1",
    "interaction_id": "",
    "loop_counters": {
      "loop-a": 2
    },
    "node_id": "step2",
    "outputs": {
      "legacy": {
        "value": "old-checkpoint"
      },
      "step1": {
        "value": "alpha"
      }
    },
    "session_ledger": [
      {
        "session_id": "sess-1",
        "tasks": [
          "task-a",
          "task-b"
        ]
      }
    ],
    "vars": {
      "workflow_var": "v"
    }
  },
  "clone_forge_provider": "gitlab",
  "codemode_bounds_override": {
    "cpu_ns": 0,
    "memory_bytes": 0,
    "result_bytes": 0,
    "script_bytes": 0,
    "store_bytes": 4096,
    "store_entries": 7,
    "tool_calls": 0,
    "tool_result_bytes": 0,
    "wall_ns": 0
  },
  "codemode_override": "off",
  "content_boundary": {
    "gateway_host": "gw.example",
    "key_id": "key-pinned-K1",
    "kind": "team_gateway"
  },
  "created_at": "\u003cinstant\u003e",
  "execution_epoch": "\u003cminted\u003e",
  "file_path": "bots/fixture.bot",
  "fork_anchor": {
    "loop_iter": 0,
    "node_id": "step2",
    "turn_index": 3
  },
  "fork_author_subject": "author-1",
  "fork_supplied_inputs": [
    "label"
  ],
  "forked_from": "run-fork-parent",
  "format_version": 1,
  "git_push": {
    "default_branch": "main",
    "mode": "pr_head",
    "ref": "refs/heads/deps/bump"
  },
  "id": "\u003cchild\u003e",
  "inputs": {
    "label": "alpha",
    "x": 1
  },
  "iterion_version": "v7.0.0-fixture",
  "key_overrides": {
    "openai_compatible": "key-pinned-K1"
  },
  "launch_env": {
    "ITERION_FIXTURE": "on"
  },
  "launch_model_overrides": [
    {
      "effort": "high",
      "selector": "*"
    }
  ],
  "llm_route_policy": {
    "pair_order": [
      "claw+openai_compatible_key"
    ],
    "providers": [
      "openai_compatible"
    ],
    "triggers": null
  },
  "merge_claimed_at": "\u003cinstant\u003e",
  "model_overrides": [
    {
      "backend": "claw",
      "model": "openai_compatible/team/m",
      "provider": "openai_compatible",
      "selector": "step1"
    }
  ],
  "name": "parent-run · fork @ step2",
  "outcome_seq": 1,
  "owner_id": "owner-a",
  "parent_run_id": "run-fork-parent",
  "permission_override": "accept_edits",
  "pinned_providers": [
    "openai_compatible"
  ],
  "pool_attachment": {
    "limits": {},
    "pool_id": "pool-1",
    "strategy": {
      "triggers": null
    }
  },
  "preset": "preset-a",
  "project_path": "sub/project",
  "repo_sha": "cafebabe",
  "repo_sha_expected": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
  "repo_url": "https://github.com/o/r.git",
  "run_policy": {
    "human_pause_warm": "7m0s",
    "sources": {
      "human_pause_warm": "bot"
    }
  },
  "runner_pool": "pool-a",
  "secret_overrides": {
    "TOKEN": "secret-row-1"
  },
  "source": {
    "issue_id": "native:issue-1",
    "issue_identifier": "issue-1",
    "issue_title": "Ship it"
  },
  "source_hash": "hash-abc",
  "status": "cancelled",
  "tenant_id": "team-a",
  "trust": "fork",
  "updated_at": "\u003cinstant\u003e",
  "workflow_hash": "hash-abc",
  "workflow_name": "wf",
  "workflow_source": "import \"lib/x.bot\"\n",
  "workflow_sources": [
    {
      "path": "main.bot",
      "text": "import \"lib/x.bot\"\n"
    },
    {
      "path": "lib/x.bot",
      "text": "agent a:\n"
    }
  ]
}
`,
}
