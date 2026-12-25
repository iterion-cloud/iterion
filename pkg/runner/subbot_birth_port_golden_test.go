package runner

// subbotLegacyChildGolden is what TestSubbotChildKeepsTheLegacyRecord reads
// on the tree before the sub-bot birth moved to the birth port (4c28e5e0b),
// written there with -update-subbot-legacy-golden=<path> and pasted here.
const subbotLegacyChildGolden = `files: .lock artifact_files attempts events.jsonl run.json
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
    "workflow_revision": "a848a2888e7d6fb2eca58be273524c3de14bb4d6717d1eeb0e163ecedbc5b989"
  },
  "attempts": [
    {
      "cause": {
        "kind": "started"
      },
      "id": "\u003cminted\u003e",
      "started_at": "\u003cminted\u003e",
      "workflow_hash": "a848a2888e7d6fb2eca58be273524c3de14bb4d6717d1eeb0e163ecedbc5b989"
    }
  ],
  "birth_id": "\u003cminted\u003e",
  "cas_version": 8,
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
    "vars": {}
  },
  "created_at": "\u003cminted\u003e",
  "execution_context": {
    "launch_surface": "runner-subbot",
    "lineage": {
      "parent_node_id": "child",
      "parent_run_id": "parent",
      "root_run_id": "parent"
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
      "workflow_revision": "a848a2888e7d6fb2eca58be273524c3de14bb4d6717d1eeb0e163ecedbc5b989",
      "workflow_root": "<dir>/child.bot"
    },
    "workspace": {
      "declared_mode": "none",
      "declared_root": "<dir>",
      "mode": "inherited",
      "workspace_id": "\u003cminted\u003e"
    }
  },
  "execution_epoch": "\u003cminted\u003e",
  "execution_grant_epoch": "\u003cminted\u003e",
  "file_path": "<dir>/child.bot",
  "finished_at": "\u003cminted\u003e",
  "format_version": 1,
  "id": "\u003cminted\u003e",
  "inputs": {
    "target": "prod"
  },
  "iterion_version": "dev",
  "merge_claimed_at": "0001-01-01T00:00:00Z",
  "name": "\u003cminted\u003e",
  "outcome_seq": 1,
  "owner_id": "synthetic-owner",
  "parent_node_id": "child",
  "parent_run_id": "parent",
  "sandbox_override": "none",
  "status": "finished",
  "tenant_id": "synthetic-tenant",
  "updated_at": "\u003cminted\u003e",
  "work_dir": "<dir>",
  "workflow_hash": "a848a2888e7d6fb2eca58be273524c3de14bb4d6717d1eeb0e163ecedbc5b989",
  "workflow_name": "probe",
  "workflow_source": "schema checked:\n  ok: bool\ncompute check:\n  output: checked\n  expr:\n    ok: \"true\"\nworkflow probe:\n  worktree: none\n  sandbox: none\n  entry: check\n  check -\u003e done\n"
}
events.jsonl:
{"data":{"attempt":{"cause":{"kind":"started"},"id":"\u003cminted\u003e","started_at":"\u003cminted\u003e","workflow_hash":"a848a2888e7d6fb2eca58be273524c3de14bb4d6717d1eeb0e163ecedbc5b989"},"engine_version":"dev","workflow_hash":"a848a2888e7d6fb2eca58be273524c3de14bb4d6717d1eeb0e163ecedbc5b989"},"run_id":"<child>","seq":0,"timestamp":"\u003cminted\u003e","type":"run_started"}
{"data":{"iteration":0,"kind":"compute"},"node_id":"check","run_id":"<child>","seq":1,"timestamp":"\u003cminted\u003e","type":"node_started"}
{"data":{"_in_sandbox":false,"_on_cycle":false,"output":{"ok":true}},"node_id":"check","run_id":"<child>","seq":2,"timestamp":"\u003cminted\u003e","type":"node_finished"}
{"data":{"from":"check","to":"done"},"run_id":"<child>","seq":3,"timestamp":"\u003cminted\u003e","type":"edge_selected"}
{"data":{"iteration":0},"node_id":"done","run_id":"<child>","seq":4,"timestamp":"\u003cminted\u003e","type":"node_started"}
{"data":{"_in_sandbox":false,"_on_cycle":false},"node_id":"done","run_id":"<child>","seq":5,"timestamp":"\u003cminted\u003e","type":"node_finished"}
{"run_id":"<child>","seq":6,"timestamp":"\u003cminted\u003e","type":"run_finished"}
files: run.json
run.json:
{
  "birth_id": "\u003cminted\u003e",
  "cas_version": 3,
  "created_at": "\u003cminted\u003e",
  "execution_epoch": "\u003cminted\u003e",
  "format_version": 1,
  "id": "\u003cminted\u003e",
  "iterion_version": "dev",
  "merge_claimed_at": "0001-01-01T00:00:00Z",
  "status": "running",
  "updated_at": "\u003cminted\u003e",
  "workflow_name": "parent"
}
events.jsonl:
`
