package operatormcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/cli"
	"github.com/iterion-cloud/iterion/pkg/dsl/workflowfile"
	"github.com/iterion-cloud/iterion/pkg/errtrack"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// localTools returns the local_* tool set (board tools excluded — see
// tools_local_board.go).
func localTools() []Tool {
	return []Tool{
		{
			Name:        "local_validate",
			Description: "Parse, compile and validate a local .bot workflow, a .botz bundle or an author document (x.bot.yaml, the YAML twin of a .bot: read into the program it describes, every finding positioned on the document, source_kind \"author\" and bot_path in the result; the run tools refuse a document). Returns the validation result JSON including diagnostics; valid:false is a normal outcome, not a tool error. With exec:true a program that compiles is also run under a dry run (no model, no shell, no workspace) and the result carries `exec`: the references left unresolved, the shell text bash refuses, the nodes and edges no pass reached, the bounded loops the dry run cut short past exec_loop_crossings (loops_cut_short on each pass), the expressions left `inconclusive` on a shaped json value (kind `inconclusive` under findings), and two verdicts — `clean` (nothing to fix, nothing undecided) and `failing` (a pass died or a defect finding stands). The dry run is read-only in effect: it writes to a temporary store it removes, runs no command of the bot (bash -n parses the text), touches no workspace.",
			ReadOnly:    true,
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file_path": {"type": "string", "description": "Path to the .bot file, .botz bundle or author document (x.bot.yaml); relative paths resolve against the server's working directory."},
    "exec": {"type": "boolean", "description": "After a clean compile, run the program under a dry run and return its report as exec."},
    "fixtures": {"type": "string", "description": "Path to a JSON file of node outputs the dry run answers with ({node: output}, or a list of {node, output}); implies exec."},
    "exec_timeout": {"type": "string", "description": "Bound of one pass of the dry run, simulated children included, as a Go duration (default 1m); a pass that runs out of time is said so in the report."},
    "exec_loop_crossings": {"type": "integer", "description": "How often a pass crosses one bounded loop before the dry run declines its back-edge (default 3); a loop cut short is said so in the report (loops_cut_short) and a death that follows is the bound's doing, never the program's; a negative value removes the bound."},
    "vars": {"type": "object", "description": "Launch values for the workflow's vars, keyed by name, as strings the var's type reads (what run --var sets, the key local_run uses): a bot that guards its entry on a var is otherwise refused at the gate on every pass; a var without a default and without a value is shaped; a name no var declares, or a value its type cannot read, is the dry run's error. Implies exec.", "additionalProperties": {"type": "string"}},
    "preset": {"type": "string", "description": "An in-source named preset applied before inputs; implies exec."},
    "connectors": {"type": "boolean", "description": "After a clean compile, resolve every action: node against the connector catalogue installed on THIS machine and return what it cannot serve as connectors: a connector no tier holds (the tiers consulted are named), or an operation the installed package does not declare. Opt-in, because the answer is a property of the install and not of the program: the default result is the same wherever it runs, and these findings never decide valid."}
  },
  "required": ["file_path"],
  "additionalProperties": false
}`),
			handler: handleLocalValidate,
		},
		{
			Name:        "local_bots_list",
			Description: "Discover bots (.bot files and .botz bundles) under the given paths. Default paths: bots, examples (the `iterion bots list` defaults); missing directories are skipped.",
			ReadOnly:    true,
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "paths": {"type": "array", "items": {"type": "string"}, "description": "Directories or .bot files to scan."}
  },
  "additionalProperties": false
}`),
			handler: handleLocalBotsList,
		},
		{
			Name:        "local_runs_list",
			Description: "List runs in the local store, newest first. Optional status/workflow filters.",
			ReadOnly:    true,
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "status":   {"type": "string", "description": "Filter by status: queued, running, paused_waiting_human, paused_operator, finished, failed, failed_resumable, cancelled."},
    "workflow": {"type": "string", "description": "Filter by workflow name (exact match)."},
    "limit":    {"type": "integer", "description": "Max runs to return (default 20, max 200)."}
  },
  "additionalProperties": false
}`),
			handler: handleLocalRunsList,
		},
		{
			Name:        "local_run_get",
			Description: "Fetch one local run's record: status, error, budget, worktree finalization (final_commit/final_branch/merged_into), and for detached runs whether the runner process is still alive. Poll this to follow a run launched with local_run.",
			ReadOnly:    true,
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {"run_id": {"type": "string"}},
  "required": ["run_id"],
  "additionalProperties": false
}`),
			handler: handleLocalRunGet,
		},
		{
			Name:        "local_run_events",
			Description: "Read a local run's structured event stream (events.jsonl). Use since (last seen seq) to tail incrementally.",
			ReadOnly:    true,
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "run_id": {"type": "string"},
    "since":  {"type": "integer", "description": "Only return events with seq >= since."},
    "limit":  {"type": "integer", "description": "Max events to return (default 100, max 1000)."}
  },
  "required": ["run_id"],
  "additionalProperties": false
}`),
			handler: handleLocalRunEvents,
		},
		{
			Name:        "local_run_log",
			Description: "Read a local run's plain-text log (run.log). Returns the last `tail` lines (default 200).",
			ReadOnly:    true,
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "run_id": {"type": "string"},
    "tail":   {"type": "integer", "description": "Number of trailing lines to return (default 200)."}
  },
  "required": ["run_id"],
  "additionalProperties": false
}`),
			handler: handleLocalRunLog,
		},
		{
			Name:        "local_run_report",
			Description: "Generate the chronological markdown report for a local run (same as `iterion report`). The best single call to understand what a finished run did.",
			ReadOnly:    true,
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {"run_id": {"type": "string"}},
  "required": ["run_id"],
  "additionalProperties": false
}`),
			handler: handleLocalRunReport,
		},
		{
			Name:        "local_questions",
			Description: "List a local run's pending async questions (ask_user_async). Answer them with local_answer.",
			ReadOnly:    true,
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {"run_id": {"type": "string"}},
  "required": ["run_id"],
  "additionalProperties": false
}`),
			handler: handleLocalQuestions,
		},
		{
			Name:        "local_run",
			Description: "Launch a local workflow run. The workflow is validated synchronously, then executed by a DETACHED `iterion run` subprocess that survives this MCP session and births the run itself. The tool waits for the first of three events: the birth (born:true, status is the run's own, its document exists), the runner's exit before any birth (an error quoting its exit status and its stderr), or start_timeout (born:false, status \"starting\": the run has no document yet, so local_run_get answers not found and local_run_cancel cannot reach it until the birth; poll local_run_get). Other calls can proceed while you wait. Cancelling this MCP request ends the wait without a reply. A runner already spawned continues independently. Once the runner is spawned, every answer names the file its stderr goes to (runner_stderr in a result, the path in an error), kept after the run. Follow with local_run_get / local_run_events; the run is also visible in a studio bound to the same store.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "file_path":   {"type": "string", "description": "Path to the .bot file or .botz bundle to run."},
    "vars":        {"type": "object", "description": "Workflow vars overrides.", "additionalProperties": {"type": "string"}},
    "timeout":     {"type": "string", "description": "Go-style duration cap for the run (e.g. '30m', '2h')."},
    "merge_into":  {"type": "string", "description": "Worktree finalization target: 'current' (default), 'none', or a branch name."},
    "branch_name": {"type": "string", "description": "Override the persistent storage branch name."},
    "max_cost_usd":          {"type": "number",  "description": "Budget override: max cost in USD."},
    "max_tokens":            {"type": "integer", "description": "Budget override: max tokens."},
    "max_duration":          {"type": "string",  "description": "Budget override: max active duration (e.g. '1h')."},
    "max_iterations":        {"type": "integer", "description": "Budget override: max loop iterations."},
    "max_parallel_branches": {"type": "integer", "description": "Budget override: max parallel branches."},
    "start_timeout":         {"type": "string",  "description": "How long to wait for the runner to birth the run, as a Go duration (default 30s; 0 answers once the runner is spawned and the store read once; no upper bound). Past it the answer is status \"starting\". A negative or unparsable value is refused before anything is launched."}
  },
  "required": ["file_path"],
  "additionalProperties": false
}`),
			handler: handleLocalRun,
		},
		{
			Name:        "local_resume",
			Description: "Resume a paused / failed_resumable / cancelled local run in a detached subprocess. The workflow file defaults to the path captured at launch; pass answers to unblock a run paused on human questions.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "run_id":    {"type": "string"},
    "file_path": {"type": "string", "description": "Workflow file override (defaults to the run's recorded file_path)."},
    "answers":   {"type": "object", "description": "Answers for a run paused on human input, keyed by question/field id.", "additionalProperties": {"type": "string"}},
    "force":     {"type": "boolean", "description": "Allow resume when the .bot source changed since launch, or when steps that already ran may run again (AMBIGUOUS_EFFECT): give it for a replay only once the refusal was shown and accepted. It never accepts the loss of the run's scratch."},
    "accept_scratch_loss": {"type": "boolean", "description": "Allow resume although the run's scratch does not travel (SCRATCH_NOT_PORTABLE): without it, or with an older bank. Give it only once the refusal was shown and the loss accepted."}
  },
  "required": ["run_id"],
  "additionalProperties": false
}`),
			handler: handleLocalResume,
		},
		{
			Name:        "local_run_cancel",
			Description: "Cancel a detached local run by SIGTERM-ing its runner process group (recorded in the run's .pid file). Runs owned by another surface (a studio's in-process run) have no .pid here and must be cancelled from that surface.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {"run_id": {"type": "string"}},
  "required": ["run_id"],
  "additionalProperties": false
}`),
			handler: handleLocalRunCancel,
		},
		{
			Name:        "local_answer",
			Description: "Answer one pending async question on a local run (non-blocking ask_user_async — the run keeps working and picks the answer up at its next turn).",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "run_id":         {"type": "string"},
    "interaction_id": {"type": "string"},
    "answer":         {"type": "string"}
  },
  "required": ["run_id", "interaction_id", "answer"],
  "additionalProperties": false
}`),
			handler: handleLocalAnswer,
		},
	}
}

// resolvePath anchors a relative path on the server's working directory
// so tool behavior doesn't depend on the MCP client's spawn cwd.
func (s *Server) resolvePath(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(s.WorkDir, p)
}

func handleLocalValidate(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		FilePath          string            `json:"file_path"`
		Exec              bool              `json:"exec"`
		Fixtures          string            `json:"fixtures"`
		ExecTimeout       string            `json:"exec_timeout"`
		ExecLoopCrossings int               `json:"exec_loop_crossings"`
		Vars              map[string]string `json:"vars"`
		Preset            string            `json:"preset"`
		Connectors        bool              `json:"connectors"`
	}
	if err := s.unmarshalArgs("local_validate", raw, &args); err != nil {
		return "", false, err
	}
	if args.FilePath == "" {
		return "", false, fmt.Errorf("file_path is required")
	}
	fixtures := args.Fixtures
	if fixtures != "" {
		fixtures = s.resolvePath(fixtures)
	}
	var execTimeout time.Duration
	if args.ExecTimeout != "" {
		d, err := time.ParseDuration(args.ExecTimeout)
		if err != nil {
			return "", false, fmt.Errorf("exec_timeout: %w", err)
		}
		execTimeout = d
	}
	out, err := captureJSON(func(p *cli.Printer) error {
		return cli.RunValidateWithContext(ctx, s.resolvePath(args.FilePath), p, cli.ValidateOptions{Exec: args.Exec, Fixtures: fixtures, ExecTimeout: execTimeout, ExecLoopCrossings: args.ExecLoopCrossings, Inputs: launchValues(args.Vars), Preset: args.Preset, Connectors: args.Connectors})
	})
	// RunValidate returns "validation failed" AFTER printing the result
	// JSON — an invalid workflow is a normal answer for this tool, so
	// surface the diagnostics-bearing JSON, not an error. A pre-print
	// failure (missing file, unreadable bundle) has no output and stays
	// an error.
	if err != nil && out == "" {
		return "", false, err
	}
	return out, false, nil
}

func handleLocalBotsList(_ context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		Paths []string `json:"paths"`
	}
	if err := s.unmarshalArgs("local_bots_list", raw, &args); err != nil {
		return "", false, err
	}
	paths := args.Paths
	if len(paths) == 0 {
		paths = []string{"bots", "examples"}
	}
	existing := make([]string, 0, len(paths))
	for _, p := range paths {
		rp := s.resolvePath(p)
		if _, err := os.Stat(rp); err == nil {
			existing = append(existing, rp)
		}
	}
	if len(existing) == 0 {
		return fmt.Sprintf("[]\n(no bot paths found under %s: looked for %s)", s.WorkDir, strings.Join(paths, ", ")), false, nil
	}
	var buf, warnBuf strings.Builder
	if err := cli.BotsList(cli.BotsListOptions{Paths: existing, Format: "json", ErrW: &warnBuf}, &buf); err != nil {
		return "", false, err
	}
	out := strings.TrimSpace(buf.String())
	// The operator driving iterion through MCP must also SEE a skipped
	// bundle: the warnings ride after the JSON payload as plain text (the
	// tool result is LLM-consumed, not machine-parsed).
	if warnings := strings.TrimSpace(warnBuf.String()); warnings != "" {
		out += "\n" + warnings
	}
	return out, false, nil
}

// runSummary is the compact per-run projection local_runs_list returns.
type runSummary struct {
	ID           string     `json:"id"`
	Name         string     `json:"name,omitempty"`
	WorkflowName string     `json:"workflow_name"`
	Bot          string     `json:"bot,omitempty"`
	Status       string     `json:"status"`
	CreatedAt    time.Time  `json:"created_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	Error        string     `json:"error,omitempty"`
}

func handleLocalRunsList(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		Status   string `json:"status"`
		Workflow string `json:"workflow"`
		Limit    int    `json:"limit"`
	}
	if err := s.unmarshalArgs("local_runs_list", raw, &args); err != nil {
		return "", false, err
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	st, err := s.store()
	if err != nil {
		return "", false, err
	}
	ids, err := st.ListRuns(ctx)
	if err != nil {
		return "", false, err
	}
	summaries := make([]runSummary, 0, len(ids))
	var loadErrs int
	for _, id := range ids {
		listed, err := store.ObserveListedRun(ctx, st, id)
		if err != nil {
			loadErrs++
			continue
		}
		r := listed.Run
		if args.Status != "" && string(r.Status) != args.Status {
			continue
		}
		if args.Workflow != "" && r.WorkflowName != args.Workflow {
			continue
		}
		bot := r.BundleDisplayName
		if bot == "" {
			bot = r.BundleName
		}
		summaries = append(summaries, runSummary{
			ID:           r.ID,
			Name:         r.Name,
			WorkflowName: r.WorkflowName,
			Bot:          bot,
			Status:       string(r.Status),
			CreatedAt:    r.CreatedAt,
			FinishedAt:   r.FinishedAt,
			Error:        r.Error,
		})
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].CreatedAt.After(summaries[j].CreatedAt) })
	total := len(summaries)
	if len(summaries) > limit {
		summaries = summaries[:limit]
	}
	out, err := marshalText(map[string]any{
		"runs":       summaries,
		"total":      total,
		"unreadable": loadErrs,
		"store_dir":  s.StoreDir,
		"truncated":  total > limit,
	})
	if err != nil {
		return "", false, err
	}
	return out, false, nil
}

func handleLocalRunGet(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		RunID string `json:"run_id"`
	}
	if err := s.unmarshalArgs("local_run_get", raw, &args); err != nil {
		return "", false, err
	}
	if args.RunID == "" {
		return "", false, fmt.Errorf("run_id is required")
	}
	st, err := s.store()
	if err != nil {
		return "", false, err
	}
	_, r, err := store.ObserveRunFrom(ctx, st, args.RunID, store.LockFreeObservation())
	if err != nil {
		return "", false, err
	}
	view := map[string]any{
		"id":            r.ID,
		"name":          r.Name,
		"workflow_name": r.WorkflowName,
		"file_path":     r.FilePath,
		"status":        string(r.Status),
		"created_at":    r.CreatedAt,
		"updated_at":    r.UpdatedAt,
		"store_dir":     s.StoreDir,
	}
	if r.FinishedAt != nil {
		view["finished_at"] = *r.FinishedAt
	}
	if r.Error != "" {
		view["error"] = r.Error
	}
	if r.Budget != nil {
		view["budget"] = r.Budget
	}
	if r.BundleName != "" {
		view["bundle_name"] = r.BundleName
	}
	if r.BundleDisplayName != "" {
		view["bot"] = r.BundleDisplayName
	}
	if r.WorkDir != "" {
		view["work_dir"] = r.WorkDir
		view["worktree"] = r.Worktree
	}
	if r.FinalCommit != "" {
		view["final_commit"] = r.FinalCommit
	}
	if r.FinalBranch != "" {
		view["final_branch"] = r.FinalBranch
	}
	if r.MergedInto != "" {
		view["merged_into"] = r.MergedInto
	}
	if r.MergeStatus != "" {
		view["merge_status"] = string(r.MergeStatus)
	}
	view["resumable"] = r.Status.CanOperatorResume()

	// Liveness of a "running" doc: the run flock is the oracle (held ⇔
	// some live process is executing the run; the OS drops it on any
	// death, unlike a .pid whose number can be recycled). Reported,
	// never silently repaired — resume or cancel explicitly.
	if r.Status == store.RunStatusRunning {
		// A second probe must not read our transient lock as a live
		// runner. Resume and cancel use this same gate.
		s.spawnGate.Lock()
		held, err := runHeldByLiveProcess(ctx, st, r.ID)
		s.spawnGate.Unlock()
		if err != nil {
			return "", false, err
		}
		view["executing"] = held
		if pid, _, err := detachedRunnerState(st, r.ID); err == nil && pid > 0 {
			view["runner_pid"] = pid
		}
		if !held {
			view["warning"] = "run doc says running but no live process holds its lock — the runner likely died; resume it (local_resume) or cancel it (local_run_cancel) to mark it failed_resumable"
		}
	}
	out, err := marshalText(view)
	if err != nil {
		return "", false, err
	}
	return out, false, nil
}

func handleLocalRunEvents(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		RunID string `json:"run_id"`
		Since int64  `json:"since"`
		Limit int    `json:"limit"`
	}
	if err := s.unmarshalArgs("local_run_events", raw, &args); err != nil {
		return "", false, err
	}
	if args.RunID == "" {
		return "", false, fmt.Errorf("run_id is required")
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	st, err := s.store()
	if err != nil {
		return "", false, err
	}
	readCtx, err := doorReadContext(ctx, st, args.RunID)
	if err != nil {
		return "", false, err
	}
	events, err := st.LoadEventsRange(readCtx, args.RunID, args.Since, 0, limit)
	if err != nil {
		return "", false, err
	}
	out, err := marshalText(map[string]any{"events": events, "count": len(events)})
	if err != nil {
		return "", false, err
	}
	return out, false, nil
}

// doorReadContext reads the run a local tool is asked about through the read
// door, for a tool that then reads the run's stream or log: that read is made
// under the context returned, bound to the run that was read. The tool writes
// nothing to the run, so the header is observed without the run's write lock
// (store.LockFreeObservation). A run the store never held keeps the answer
// its bare read gave (an empty stream, no log yet): the bare context is
// returned for it. Every other refusal of the door is the tool's own.
func doorReadContext(ctx context.Context, st store.RunStore, runID string) (context.Context, error) {
	bound, _, err := store.ObserveRunFrom(ctx, st, runID, store.LockFreeObservation())
	if err != nil {
		if errors.Is(err, store.ErrRunNotFound) {
			return ctx, nil //nolint:nilerr // a run the store never held keeps its bare read's answer
		}
		return nil, err
	}
	return bound, nil
}

// localRunLogCap bounds the bytes a single local_run_log call returns so
// a multi-MB run.log can't blow up the client's context window.
const localRunLogCap = 128 * 1024

func handleLocalRunLog(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		RunID string `json:"run_id"`
		Tail  int    `json:"tail"`
	}
	if err := s.unmarshalArgs("local_run_log", raw, &args); err != nil {
		return "", false, err
	}
	if args.RunID == "" {
		return "", false, fmt.Errorf("run_id is required")
	}
	tail := args.Tail
	if tail <= 0 {
		tail = 200
	}
	st, err := s.store()
	if err != nil {
		return "", false, err
	}
	logs := store.AsRunLogStore(st)
	if logs == nil {
		return "", false, fmt.Errorf("run store %s does not persist run logs", s.StoreDir)
	}
	readCtx, err := doorReadContext(ctx, st, args.RunID)
	if err != nil {
		return "", false, err
	}
	size, err := logs.RunLogSize(readCtx, args.RunID)
	if err != nil {
		return "", false, err
	}
	if size == 0 {
		return "(run produced no log yet)", false, nil
	}
	// Read at most the trailing cap window — tailing lines never needs
	// the full file.
	from := int64(0)
	if size > localRunLogCap {
		from = size - localRunLogCap
	}
	data, err := logs.ReadRunLogRange(readCtx, args.RunID, from, 0)
	if err != nil {
		return "", false, err
	}
	lines := strings.Split(string(data), "\n")
	truncatedByWindow := from > 0
	if len(lines) > tail {
		lines = lines[len(lines)-tail:]
		truncatedByWindow = true
	}
	text := strings.Join(lines, "\n")
	if truncatedByWindow {
		text = fmt.Sprintf("(truncated: showing the last %d lines of %d logged bytes)\n%s", len(lines), size, text)
	}
	return text, false, nil
}

func handleLocalRunReport(_ context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		RunID string `json:"run_id"`
	}
	if err := s.unmarshalArgs("local_run_report", raw, &args); err != nil {
		return "", false, err
	}
	if args.RunID == "" {
		return "", false, fmt.Errorf("run_id is required")
	}
	// RunReport writes markdown to a file (stdout only carries the
	// confirmation line), so route it through a temp file to return the
	// report body itself.
	tmp, err := os.CreateTemp("", "iterion-mcp-report-*.md")
	if err != nil {
		return "", false, err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := captureHuman(func(p *cli.Printer) error {
		return cli.RunReport(cli.ReportOptions{RunID: args.RunID, StoreDir: s.StoreDir, Output: tmpPath}, p)
	}); err != nil {
		return "", false, err
	}
	md, err := os.ReadFile(tmpPath)
	if err != nil {
		return "", false, err
	}
	return string(md), false, nil
}

func handleLocalQuestions(_ context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		RunID string `json:"run_id"`
	}
	if err := s.unmarshalArgs("local_questions", raw, &args); err != nil {
		return "", false, err
	}
	if args.RunID == "" {
		return "", false, fmt.Errorf("run_id is required")
	}
	out, err := captureJSON(func(p *cli.Printer) error {
		return cli.RunQuestions(cli.QuestionsOptions{RunID: args.RunID, StoreDir: s.StoreDir}, p)
	})
	if err != nil {
		return "", false, err
	}
	return out, false, nil
}

func handleLocalAnswer(_ context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		RunID         string `json:"run_id"`
		InteractionID string `json:"interaction_id"`
		Answer        string `json:"answer"`
	}
	if err := s.unmarshalArgs("local_answer", raw, &args); err != nil {
		return "", false, err
	}
	// An empty answer is legitimate ("press enter to skip") — the CLI
	// accepts `--answer key=`, so this surface must too.
	if args.RunID == "" || args.InteractionID == "" {
		return "", false, fmt.Errorf("run_id and interaction_id are required")
	}
	out, err := captureJSON(func(p *cli.Printer) error {
		return cli.RunAnswer(cli.AnswerOptions{
			RunID:         args.RunID,
			InteractionID: args.InteractionID,
			Answer:        args.Answer,
			StoreDir:      s.StoreDir,
		}, p)
	})
	if err != nil {
		return "", false, err
	}
	return out, false, nil
}

// defaultLocalRunStartTimeout is how long local_run waits for its detached
// runner to birth the run when the call gives no start_timeout.
const defaultLocalRunStartTimeout = 30 * time.Second

// localRunBirthPoll is how often local_run reads the store while it waits
// for the birth. It paces the wait and bounds nothing: the birth, the
// runner's exit, start_timeout or the end of the call's context stops it,
// whichever comes first (awaitRunnerBirth).
const localRunBirthPoll = 50 * time.Millisecond

// localRunStarting is local_run's status when start_timeout passed before
// the runner birthed the run: the run has no document yet.
const localRunStarting = "starting"

// localRunStderrTail is how many trailing bytes of the runner's stderr an
// answer quotes; the whole of it stays in the file the answer names.
const localRunStderrTail = 4096

// errRunnerExitedBeforeBirth is local_run's refusal when its detached runner
// ended before it birthed the run: no run document exists, and the runner's
// stderr says why.
var errRunnerExitedBeforeBirth = errors.New("the detached runner exited before it birthed the run")

func handleLocalRun(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		FilePath            string            `json:"file_path"`
		Vars                map[string]string `json:"vars"`
		Timeout             string            `json:"timeout"`
		MergeInto           string            `json:"merge_into"`
		BranchName          string            `json:"branch_name"`
		MaxCostUSD          float64           `json:"max_cost_usd"`
		MaxTokens           int               `json:"max_tokens"`
		MaxDuration         string            `json:"max_duration"`
		MaxIterations       int               `json:"max_iterations"`
		MaxParallelBranches int               `json:"max_parallel_branches"`
		StartTimeout        string            `json:"start_timeout"`
	}
	if err := s.unmarshalArgs("local_run", raw, &args); err != nil {
		return "", false, err
	}
	if args.FilePath == "" {
		return "", false, fmt.Errorf("file_path is required")
	}
	startTimeout, err := localRunStartTimeout(args.StartTimeout)
	if err != nil {
		return "", false, err
	}
	filePath := s.resolvePath(args.FilePath)
	// A draft is refused before the pre-flight, on its own: validate reads
	// an author document, and a run must never follow from one.
	if workflowfile.IsAuthorDocument(filePath) {
		return "", false, bundle.AuthorDocumentError(filePath)
	}

	// Synchronous pre-flight: reject an invalid workflow here with the
	// full diagnostics instead of letting the detached runner die out of
	// sight (same rationale as the studio's launchDetached pre-compile).
	validateOut, verr := captureJSON(func(p *cli.Printer) error {
		return cli.RunValidateWithContext(ctx, filePath, p, cli.ValidateOptions{})
	})
	if verr != nil {
		if validateOut != "" {
			return "workflow validation failed:\n" + validateOut, true, nil
		}
		return "", false, verr
	}
	var vres cli.ValidateResult
	if err := json.Unmarshal([]byte(validateOut), &vres); err != nil {
		return "", false, fmt.Errorf("parse validation result: %w", err)
	}

	st, err := s.store()
	if err != nil {
		return "", false, err
	}
	runID, err := store.GenerateRunID()
	if err != nil {
		return "", false, err
	}

	// The runner births the run itself: an `iterion run --background` whose
	// --run-id names no document births it from the launch preimage of the
	// engine it runs (ADR-181 D5), under the store's birth policy, as a
	// fresh `iterion run` does. This server writes no run document; it keeps
	// the runner's stderr, the one witness of a runner that ends before the
	// birth.
	spec := runnerSpec{
		Command:  runnerCommandRun,
		RunID:    runID,
		FilePath: filePath,
		StoreDir: s.StoreDir,
		Vars:     args.Vars,
		Timeout:  args.Timeout,

		MergeInto:           args.MergeInto,
		BranchName:          args.BranchName,
		MaxCostUSD:          args.MaxCostUSD,
		MaxTokens:           args.MaxTokens,
		MaxDuration:         args.MaxDuration,
		MaxIterations:       args.MaxIterations,
		MaxParallelBranches: args.MaxParallelBranches,
	}
	s.spawnGate.Lock()
	if err := ctx.Err(); err != nil {
		s.spawnGate.Unlock()
		return "", false, err
	}
	stderr, stderrPath, err := openRunnerStderr(st.Root(), runID)
	if err != nil {
		s.spawnGate.Unlock()
		return "", false, fmt.Errorf("run %s: %w", runID, err)
	}
	pid, exited, warn, err := spawnDetachedRunner(st, spec, stderr)
	s.spawnGate.Unlock()
	// The runner holds a handle of its own on the file.
	closeErr := stderr.Close()
	if err != nil {
		return "", false, fmt.Errorf("start the runner of run %s: %w (runner stderr: %s)", runID, err, stderrPath)
	}
	var warnings []string
	if warn != "" {
		warnings = append(warnings, warn)
	}
	if closeErr != nil {
		warnings = append(warnings, fmt.Sprintf("closing this server's handle on the runner's stderr file failed: %v", closeErr))
	}

	outcome, err := awaitRunnerBirth(ctx, observeLaunchedRun(st, runID), exited, startTimeout)
	if err != nil {
		if errors.Is(err, errRunnerExitedBeforeBirth) {
			return "", false, fmt.Errorf("run %s: %w; no run document exists; the runner's stderr (%s) ends with:\n%s", runID, err, stderrPath, runnerStderrTail(stderrPath))
		}
		return "", false, fmt.Errorf("run %s (runner pid %d, runner stderr %s): %w", runID, pid, stderrPath, err)
	}

	result := launchAnswer(launchedRunner{runID: runID, pid: pid, stderrPath: stderrPath}, outcome, startTimeout, warnings)
	result["workflow"] = vres.WorkflowName
	result["store_dir"] = s.StoreDir
	out, err := marshalText(result)
	if err != nil {
		return "", false, err
	}
	return out, false, nil
}

// launchedRunner is the runner local_run spawned for a run: the run's ID,
// the runner's pid and the file its stderr goes to.
type launchedRunner struct {
	runID      string
	pid        int
	stderrPath string
}

// launchAnswer is local_run's answer about runner once its wait met
// outcome, warnings being what the spawn already warned of: born with the
// run's own status, warned of a runner that ended with it
// (exitedAfterBirth); or status localRunStarting past startTimeout, warned
// that the run has no document yet.
func launchAnswer(runner launchedRunner, outcome launchOutcome, startTimeout time.Duration, warnings []string) map[string]any {
	result := map[string]any{
		"run_id":        runner.runID,
		"runner_pid":    runner.pid,
		"runner_stderr": runner.stderrPath,
		"detached":      true,
		"born":          outcome.run != nil,
	}
	if outcome.run != nil {
		result["status"] = string(outcome.run.Status)
		result["follow"] = "poll local_run_get / local_run_events (since=<last seq>); the run survives this MCP session"
		warnings = append(warnings, exitedAfterBirth(outcome, runner.pid, runner.stderrPath)...)
	} else {
		result["status"] = localRunStarting
		result["follow"] = "poll local_run_get until it finds the run, then local_run_events (since=<last seq>); the run survives this MCP session"
		warnings = append(warnings, fmt.Sprintf("the runner (pid %d) had not birthed run %s when start_timeout (%s) passed: the run has no document yet, so local_run_get answers not found and local_run_cancel cannot reach it until the birth; poll local_run_get, and read %s if the run never appears", runner.pid, runner.runID, startTimeout, runner.stderrPath))
	}
	if len(warnings) > 0 {
		result["warning"] = strings.Join(warnings, "; ")
	}
	return result
}

// localRunStartTimeout reads local_run's start_timeout, a Go duration:
// defaultLocalRunStartTimeout when the call gives none, 0 to answer once the
// runner is spawned and the store read once. A negative or unparsable value
// is refused, before any effect; no value is too large.
func localRunStartTimeout(raw string) (time.Duration, error) {
	if raw == "" {
		return defaultLocalRunStartTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("start_timeout: %w", err)
	}
	if d < 0 {
		return 0, fmt.Errorf("start_timeout %s is negative: give how long to wait for the runner to birth the run, or 0 to answer at once", raw)
	}
	return d, nil
}

// observeLaunchedRun reads run runID of st through the read door, without
// the run's write lock (store.LockFreeObservation): local_run writes nothing
// to the run it waits for.
func observeLaunchedRun(st store.RunStore, runID string) func(context.Context) (*store.Run, error) {
	return func(ctx context.Context) (*store.Run, error) {
		_, r, err := store.ObserveRunFrom(ctx, st, runID, store.LockFreeObservation())
		return r, err
	}
}

// launchOutcome is what local_run's wait met: the run once born, nil when
// the deadline passed first; and the runner's exit when it reached the wait
// with the birth, nil while the runner lives or when its exit had not
// reached the wait by the birth's observation.
type launchOutcome struct {
	run  *store.Run
	exit *runnerExit
}

// awaitRunnerBirth waits for the first of three events once local_run
// spawned a run's runner, reading the run through observe:
//   - the birth: observe returns the run, which is returned with the
//     runner's exit when it is already pending;
//   - the runner's exit, which exited delivers: the store is read once more
//     first, since a runner can birth a small run and end before this wait
//     reads the store, and the run born is returned with that exit; a run
//     still unborn is errRunnerExitedBeforeBirth, with the runner's exit
//     status;
//   - the deadline, timeout after the call: the store is read once more and
//     a pending exit taken first, so a runner that ended unborn is answered
//     as such; a run still unborn under a live runner is no run and no
//     error.
//
// Only store.ErrRunNotFound, with no other cause, means "not born yet": any
// other error of observe is returned. A cancelled MCP request ends this
// wait through ctx. The detached runner and its reaper remain independent.
func awaitRunnerBirth(ctx context.Context, observe func(context.Context) (*store.Run, error), exited <-chan runnerExit, timeout time.Duration) (launchOutcome, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	poll := time.NewTicker(localRunBirthPoll)
	defer poll.Stop()
	for {
		if r, err := observeBirth(ctx, observe); r != nil || err != nil {
			return bornWithPendingExit(r, exited), err
		}
		select {
		case exit := <-exited:
			return bornBeforeExit(ctx, observe, exit)
		case <-deadline.C:
			if exit, ok := pendingExit(exited); ok {
				return bornBeforeExit(ctx, observe, exit)
			}
			r, err := observeBirth(ctx, observe)
			return bornWithPendingExit(r, exited), err
		case <-ctx.Done():
			return launchOutcome{}, ctx.Err()
		case <-poll.C:
		}
	}
}

// bornWithPendingExit is the outcome of observing r: born when r is a run,
// with the runner's exit when it is already pending on exited.
func bornWithPendingExit(r *store.Run, exited <-chan runnerExit) launchOutcome {
	if r == nil {
		return launchOutcome{}
	}
	outcome := launchOutcome{run: r}
	if exit, ok := pendingExit(exited); ok {
		outcome.exit = &exit
	}
	return outcome
}

// pendingExit takes the runner's exit from exited when the reaper already
// delivered it, without waiting.
func pendingExit(exited <-chan runnerExit) (runnerExit, bool) {
	select {
	case exit := <-exited:
		return exit, true
	default:
		return runnerExit{}, false
	}
}

// bornBeforeExit answers a runner's exit: the run it birthed before it
// ended, read once more, with that exit; or errRunnerExitedBeforeBirth with
// its exit status, and why its reaper left something of it behind.
func bornBeforeExit(ctx context.Context, observe func(context.Context) (*store.Run, error), exit runnerExit) (launchOutcome, error) {
	r, err := observeBirth(ctx, observe)
	switch {
	case err != nil:
		return launchOutcome{}, err
	case r != nil:
		return launchOutcome{run: r, exit: &exit}, nil
	case exit.cleanup != nil:
		return launchOutcome{}, fmt.Errorf("%w: %s; its reaper's cleanup failed: %w", errRunnerExitedBeforeBirth, exit, exit.cleanup)
	default:
		return launchOutcome{}, fmt.Errorf("%w: %s", errRunnerExitedBeforeBirth, exit)
	}
}

// exitedAfterBirth is what local_run warns of a runner whose exit reached
// its wait with the birth: a non-zero exit status, after which no process
// executes the run whatever status it reads, and a .pid its reaper could not
// remove. A zero exit status with the .pid removed says nothing: a small run
// ends, or pauses, before the wait reads it.
func exitedAfterBirth(outcome launchOutcome, pid int, stderrPath string) []string {
	if outcome.run == nil || outcome.exit == nil {
		return nil
	}
	var warnings []string
	if outcome.exit.err != nil {
		warnings = append(warnings, fmt.Sprintf("the runner (pid %d) ended with %s after it birthed run %s: no process executes the run any more, whatever status it reads; its stderr (%s) says why", pid, outcome.exit, outcome.run.ID, stderrPath))
	}
	if outcome.exit.cleanup != nil {
		warnings = append(warnings, fmt.Sprintf("the runner's reaper could not remove its .pid: %v", outcome.exit.cleanup))
	}
	return warnings
}

// observeBirth reads the run through observe: the run once born, nil and no
// error while the store holds no run of that ID (runNotBorn), and any other
// error as observe returned it.
func observeBirth(ctx context.Context, observe func(context.Context) (*store.Run, error)) (*store.Run, error) {
	r, err := observe(ctx)
	switch {
	case err == nil && r == nil:
		return nil, errors.New("the store's observation of the run returned neither a run nor an error")
	case err == nil:
		return r, nil
	case runNotBorn(err):
		return nil, nil
	default:
		return nil, err
	}
}

// runNotBorn reports a read of a run the store holds no run of: an
// error that is store.ErrRunNotFound with no other cause, the reading
// cliRunTrust gives a fresh --run-id. A not-found beside another cause (a
// permission refused) is that cause's error, not an absence.
func runNotBorn(err error) bool {
	return errors.Is(err, store.ErrRunNotFound) && errtrack.AllLeafCauses(err, func(cause error) bool {
		return errors.Is(cause, store.ErrRunNotFound) || errors.Is(cause, fs.ErrNotExist)
	})
}

// runnerStderrTail quotes the last localRunStderrTail bytes of the runner's
// stderr file at path, or says why it cannot.
func runnerStderrTail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Sprintf("(unreadable: %v)", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Sprintf("(unreadable: %v)", err)
	}
	from := int64(0)
	if info.Size() > localRunStderrTail {
		from = info.Size() - localRunStderrTail
	}
	data := make([]byte, info.Size()-from)
	if _, err := f.ReadAt(data, from); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Sprintf("(unreadable: %v)", err)
	}
	text := strings.TrimSpace(string(data))
	switch {
	case text == "":
		return "(empty)"
	case from > 0:
		return fmt.Sprintf("(the last %d of %d bytes)\n%s", len(data), info.Size(), text)
	default:
		return text
	}
}

func handleLocalResume(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		RunID    string            `json:"run_id"`
		FilePath string            `json:"file_path"`
		Answers  map[string]string `json:"answers"`
		Force    bool              `json:"force"`
		// AcceptScratchLoss is the consent Force never gives.
		AcceptScratchLoss bool `json:"accept_scratch_loss"`
	}
	if err := s.unmarshalArgs("local_resume", raw, &args); err != nil {
		return "", false, err
	}
	if args.RunID == "" {
		return "", false, fmt.Errorf("run_id is required")
	}
	st, err := s.store()
	if err != nil {
		return "", false, err
	}
	// The run is read through the read door (store.ObserveRunFrom), without
	// the run's write lock (store.LockFreeObservation): the resume that
	// follows is a runner of its own, no write under the binding it observed.
	_, r, err := store.ObserveRunFrom(ctx, st, args.RunID, store.LockFreeObservation())
	if err != nil {
		return "", false, err
	}
	if !r.Status.CanOperatorResume() {
		return "", false, fmt.Errorf("run %s has status %s — only paused, failed_resumable or cancelled runs can be resumed", r.ID, r.Status)
	}
	filePath := s.resolvePath(args.FilePath)
	if filePath == "" {
		filePath = r.FilePath
	}
	if filePath == "" {
		return "", false, fmt.Errorf("run %s recorded no workflow file path — pass file_path explicitly", r.ID)
	}
	if workflowfile.IsAuthorDocument(filePath) {
		return "", false, bundle.AuthorDocumentError(filePath)
	}

	// The live-runner check and the spawn must be one atomic section:
	// two concurrent resumes would otherwise both pass the check, and
	// the loser's .pid write would clobber the winner's.
	s.spawnGate.Lock()
	defer s.spawnGate.Unlock()
	if pid, alive, err := detachedRunnerState(st, r.ID); err == nil && pid > 0 && alive {
		return "", false, fmt.Errorf("run %s already has a live runner process (pid %d)", r.ID, pid)
	}
	held, err := runHeldByLiveProcess(ctx, st, r.ID)
	if err != nil {
		return "", false, err
	}
	if held {
		return "", false, fmt.Errorf("run %s is held by a live process (its run lock is taken) — it is already executing", r.ID)
	}

	spec := runnerSpec{
		Command:           runnerCommandResume,
		RunID:             args.RunID,
		FilePath:          filePath,
		StoreDir:          s.StoreDir,
		Answers:           args.Answers,
		Force:             args.Force,
		AcceptScratchLoss: args.AcceptScratchLoss,
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	pid, _, warn, err := spawnDetachedRunner(st, spec, nil)
	if err != nil {
		return "", false, fmt.Errorf("start runner: %w", err)
	}
	result := map[string]any{
		"run_id":     args.RunID,
		"status":     "resuming",
		"runner_pid": pid,
		"detached":   true,
		"follow":     "poll local_run_get / local_run_events",
	}
	if warn != "" {
		result["warning"] = warn
	}
	out, err := marshalText(result)
	if err != nil {
		return "", false, err
	}
	return out, false, nil
}

func handleLocalRunCancel(ctx context.Context, s *Server, raw json.RawMessage) (string, bool, error) {
	var args struct {
		RunID string `json:"run_id"`
	}
	if err := s.unmarshalArgs("local_run_cancel", raw, &args); err != nil {
		return "", false, err
	}
	if args.RunID == "" {
		return "", false, fmt.Errorf("run_id is required")
	}
	st, err := s.store()
	if err != nil {
		return "", false, err
	}
	// Keep the liveness probe, signal or repair together with respect
	// to other probes and spawns in this server.
	s.spawnGate.Lock()
	defer s.spawnGate.Unlock()
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	// The run is read through the read door (store.ObserveRunFrom): the
	// repair below writes the run under the binding that read observed.
	bound, r, err := store.ObserveRunFrom(ctx, st, args.RunID)
	if err != nil {
		return "", false, err
	}
	if r.Status.IsTerminal() {
		return "", false, fmt.Errorf("run %s is already %s", r.ID, r.Status)
	}
	if r.Status.IsPaused() {
		return "", false, fmt.Errorf("run %s is paused (%s) — no runner process is executing it; answer/resume it (local_resume) instead of cancelling", r.ID, r.Status)
	}
	pid, alive, pidErr := detachedRunnerState(st, r.ID)
	if pidErr != nil {
		return "", false, fmt.Errorf("read run %s's .pid: %w", r.ID, pidErr)
	}

	// The run flock is the ownership/liveness oracle: it is held for
	// exactly as long as SOME live process executes the run, and a
	// recycled PID can never hold it. Signalling is allowed only when
	// both agree (lock held AND the recorded pid is alive) — a bare
	// pidAlive check could SIGTERM an innocent process group that
	// inherited a stale .pid's recycled number.
	held, err := runHeldByLiveProcess(ctx, st, r.ID)
	if err != nil {
		return "", false, err
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	switch {
	case held && pid > 0 && alive:
		if err := terminateProcessGroup(pid); err != nil {
			return "", false, fmt.Errorf("signal runner process group %d: %w", pid, err)
		}
		out, err := marshalText(map[string]any{
			"run_id":     r.ID,
			"runner_pid": pid,
			"signalled":  "SIGTERM (process group)",
			"follow":     "poll local_run_get until status becomes cancelled",
		})
		if err != nil {
			return "", false, err
		}
		return out, false, nil

	case held:
		return "", false, fmt.Errorf("run %s is executing (its run lock is held) but not via a runner this store recorded — cancel it from its owning surface (studio, or the terminal running it)", r.ID)

	case pid > 0 && !alive:
		// Stale .pid: the runner died without reaching a terminal
		// status (SIGKILL, reboot). Explicit repair, reported in full:
		// the cancel intent is "make it not-running", and leaving a
		// dead run marked running forever would be the silent lie. The
		// .pid is removed under the binding the read observed
		// (store.ContextPIDStore): an Exact run's metadata refuses an
		// unbound writer.
		pids := store.AsContextPIDStore(st)
		if pids == nil {
			return "", false, fmt.Errorf("remove stale .pid of run %s: store %T keeps no .pid under a run's binding", r.ID, st)
		}
		if rmErr := pids.RemovePIDFileContext(bound, r.ID); rmErr != nil {
			return "", false, fmt.Errorf("remove stale .pid of run %s: %w", r.ID, rmErr)
		}
		msg := fmt.Sprintf("runner process (pid %d) died without reaching a terminal status; marked failed_resumable by local_run_cancel", pid)
		// Once the stale PID is gone a retry can no longer identify
		// this repair. Finish it even if the client stopped waiting.
		if uerr := st.UpdateRunStatus(context.WithoutCancel(bound), r.ID, store.RunStatusFailedResumable, msg); uerr != nil {
			return "", false, fmt.Errorf("mark run %s failed_resumable: %w", r.ID, uerr)
		}
		out, err := marshalText(map[string]any{
			"run_id":    r.ID,
			"status":    string(store.RunStatusFailedResumable),
			"repaired":  msg,
			"stale_pid": pid,
			"follow":    "resume it with local_resume if the work should continue",
		})
		if err != nil {
			return "", false, err
		}
		return out, false, nil

	case pid > 0:
		// .pid process alive but nothing holds the run lock: either the
		// runner is still booting (pre-lock window) or the pid number
		// was recycled by an unrelated process. Signalling would risk
		// killing a stranger — refuse, explicitly.
		return "", false, fmt.Errorf("run %s is in an ambiguous state: recorded pid %d is alive but no process holds the run lock (runner starting up, or recycled pid) — retry in a moment; refusing to signal", r.ID, pid)

	default:
		return "", false, fmt.Errorf("run %s has no live process and no .pid recorded in this store — if the doc is stale, resume it (local_resume) or inspect events", r.ID)
	}
}

// detachedRunnerState reads a run's .pid file and probes liveness.
// pid == 0 with a nil error means "no detached runner recorded" —
// either the store keeps no PID files or this run has none
// (ReadPIDFile reports a missing file as (0, nil)).
func detachedRunnerState(st *store.FilesystemRunStore, runID string) (pid int, alive bool, err error) {
	pidS := store.AsPIDStore(st)
	if pidS == nil {
		return 0, false, nil
	}
	pid, err = pidS.ReadPIDFile(runID)
	if err != nil {
		return 0, false, err
	}
	return pid, pidAlive(pid) == nil, nil
}

// runHeldByLiveProcess reports whether some live process currently
// holds the run's flock — the engine takes it for the whole execution,
// and the OS releases it on any process death, so unlike a .pid number
// it cannot go stale or be recycled. Probing = try to acquire
// non-blocking; on success release immediately.
func runHeldByLiveProcess(ctx context.Context, st *store.FilesystemRunStore, runID string) (bool, error) {
	lock, err := store.LockRunForProbe(ctx, st, runID)
	if errors.Is(err, store.ErrFileLockBusy) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, lock.Unlock()
}

// launchValues is the tool's `vars` object as the dry run takes it: the
// strings the var's type reads, the key `local_run` uses too.
func launchValues(vars map[string]string) map[string]any {
	if len(vars) == 0 {
		return nil
	}
	out := make(map[string]any, len(vars))
	for k, v := range vars {
		out[k] = v
	}
	return out
}
