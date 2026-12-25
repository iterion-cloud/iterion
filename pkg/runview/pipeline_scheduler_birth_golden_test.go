package runview

// pipelineLegacyQueuedGolden is what TestPipelineQueuedRootKeepsTheLegacyRecord
// reads on the tree before the pipeline queue moved to the birth port
// (4c28e5e0b), written there with -update-pipeline-legacy-golden=<path> and
// pasted here.
const pipelineLegacyQueuedGolden = `queued:
files: run.json
run.json:
{
  "birth_id": "\u003cminted\u003e",
  "bot_id": "birth-bot",
  "created_at": "\u003cminted\u003e",
  "execution_context": {
    "launch_surface": "runview",
    "lineage": {
      "root_run_id": "queued"
    },
    "policy": "legacy",
    "run_store": {
      "id": "\u003cminted\u003e",
      "kind": "filesystem",
      "namespace": "<dir>/state",
      "required": true
    },
    "version": 1,
    "workflow": {
      "workflow_revision": "24e9e82202e4ef9001b5184eb5e7f72426654f6571dd222dc87ad07eec075da9",
      "workflow_root": "<dir>/birth.bot"
    },
    "workspace": {
      "declared_mode": "none",
      "declared_root": "<workdir>"
    }
  },
  "execution_epoch": "\u003cminted\u003e",
  "file_path": "<dir>/birth.bot",
  "format_version": 1,
  "id": "\u003cminted\u003e",
  "inputs": {
    "target": "prod"
  },
  "iterion_version": "dev",
  "llm_route_policy": {
    "pair_order": [
      "a",
      "b"
    ],
    "triggers": [
      "auth"
    ]
  },
  "merge_claimed_at": "0001-01-01T00:00:00Z",
  "name": "\u003cminted\u003e",
  "pool_attachment": {
    "limits": {},
    "pool_id": "pool-1",
    "scope_id": "platform",
    "strategy": {
      "triggers": null
    }
  },
  "queued_at": "\u003cminted\u003e",
  "status": "queued",
  "updated_at": "\u003cminted\u003e",
  "workflow_name": "service_birth"
}
events.jsonl:
started:
files: .lock artifact_files attempts events.jsonl run.json run.log workspace
run.json:
{
  "admission": {
    "checked_at": "\u003cminted\u003e",
    "code": "context_match",
    "context_version": 1,
    "decision": "allowed",
    "phase": "pre_model",
    "policy": "legacy",
    "reason": "resolved execution context matches the run record",
    "workflow_revision": "24e9e82202e4ef9001b5184eb5e7f72426654f6571dd222dc87ad07eec075da9"
  },
  "attempts": [
    {
      "budget": {
        "max_cost_usd": 7
      },
      "cause": {
        "kind": "started"
      },
      "id": "\u003cminted\u003e",
      "started_at": "\u003cminted\u003e",
      "workflow_hash": "24e9e82202e4ef9001b5184eb5e7f72426654f6571dd222dc87ad07eec075da9"
    }
  ],
  "birth_id": "\u003cminted\u003e",
  "bot_id": "birth-bot",
  "budget": {
    "max_cost_usd": 7
  },
  "budget_overrides": {
    "max_cost_usd": 7
  },
  "checkpoint": {
    "artifact_revisions_known": true,
    "artifact_versions": {},
    "artifacts_known": true,
    "budget_elapsed_ns": "\u003cminted\u003e",
    "correction_accounting": {
      "version": 1
    },
    "interaction_id": "",
    "loop_budget_marks_v": 2,
    "loop_counters": {},
    "node_id": "check",
    "outputs": {
      "check": {
        "ok": true
      }
    },
    "vars": {
      "target": "prod"
    }
  },
  "created_at": "\u003cminted\u003e",
  "execution_context": {
    "launch_surface": "runview",
    "lineage": {
      "root_run_id": "queued"
    },
    "policy": "legacy",
    "run_store": {
      "id": "\u003cminted\u003e",
      "kind": "filesystem",
      "namespace": "<dir>/state",
      "required": true
    },
    "version": 1,
    "workflow": {
      "workflow_revision": "24e9e82202e4ef9001b5184eb5e7f72426654f6571dd222dc87ad07eec075da9",
      "workflow_root": "<dir>/birth.bot"
    },
    "workspace": {
      "declared_mode": "none",
      "declared_root": "<workdir>",
      "mode": "inherited",
      "workspace_id": "\u003cminted\u003e"
    }
  },
  "execution_epoch": "\u003cminted\u003e",
  "execution_grant_epoch": "\u003cminted\u003e",
  "file_path": "<dir>/birth.bot",
  "finished_at": "\u003cminted\u003e",
  "format_version": 1,
  "id": "\u003cminted\u003e",
  "inputs": {
    "target": "prod"
  },
  "iterion_version": "dev",
  "llm_route_policy": {
    "pair_order": [
      "a",
      "b"
    ],
    "triggers": [
      "auth"
    ]
  },
  "merge_claimed_at": "0001-01-01T00:00:00Z",
  "name": "\u003cminted\u003e",
  "outcome_seq": 1,
  "pool_attachment": {
    "limits": {},
    "pool_id": "pool-1",
    "scope_id": "platform",
    "strategy": {
      "triggers": null
    }
  },
  "queued_at": "\u003cminted\u003e",
  "status": "finished",
  "updated_at": "\u003cminted\u003e",
  "work_dir": "<workdir>",
  "workflow_hash": "24e9e82202e4ef9001b5184eb5e7f72426654f6571dd222dc87ad07eec075da9",
  "workflow_name": "service_birth",
  "workflow_source": "vars:\n  target: string = \"main\"\n\nschema checked:\n  ok: bool\n\ncompute check:\n  output: checked\n  expr:\n    ok: \"true\"\n\nworkflow service_birth:\n  worktree: none\n  sandbox: none\n  entry: check\n  check -\u003e done\n"
}
events.jsonl:
{"data":{"attempt":{"budget":{"max_cost_usd":7},"cause":{"kind":"started"},"id":"\u003cminted\u003e","started_at":"\u003cminted\u003e","workflow_hash":"24e9e82202e4ef9001b5184eb5e7f72426654f6571dd222dc87ad07eec075da9"},"engine_version":"dev","workflow_hash":"24e9e82202e4ef9001b5184eb5e7f72426654f6571dd222dc87ad07eec075da9"},"run_id":"queued","seq":0,"timestamp":"\u003cminted\u003e","type":"run_started"}
{"data":{"iteration":0,"kind":"compute"},"node_id":"check","run_id":"queued","seq":1,"timestamp":"\u003cminted\u003e","type":"node_started"}
{"data":{"_in_sandbox":false,"_on_cycle":false,"output":{"ok":true}},"node_id":"check","run_id":"queued","seq":2,"timestamp":"\u003cminted\u003e","type":"node_finished"}
{"data":{"from":"check","to":"done"},"run_id":"queued","seq":3,"timestamp":"\u003cminted\u003e","type":"edge_selected"}
{"data":{"iteration":0},"node_id":"done","run_id":"queued","seq":4,"timestamp":"\u003cminted\u003e","type":"node_started"}
{"data":{"_in_sandbox":false,"_on_cycle":false},"node_id":"done","run_id":"queued","seq":5,"timestamp":"\u003cminted\u003e","type":"node_finished"}
{"run_id":"queued","seq":6,"timestamp":"\u003cminted\u003e","type":"run_finished"}
`
