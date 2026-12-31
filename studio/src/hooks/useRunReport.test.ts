import { describe, expect, it } from "vitest";

import type { RunEvent } from "@/api/runs";
import { buildRunReport } from "./useRunReport";

function nodeFinished(
  nodeId: string,
  data: Record<string, unknown>,
): RunEvent {
  return { type: "node_finished", node_id: nodeId, data } as RunEvent;
}

describe("buildRunReport", () => {
  it("reports no usage for an event stream without LLM nodes", () => {
    const r = buildRunReport([
      nodeFinished("plan", { output: {} }),
      { type: "run_started" } as RunEvent,
    ]);
    expect(r.hasUsage).toBe(false);
    expect(r.hasCost).toBe(false);
  });

  it("aggregates cost and tokens per provider/model/node", () => {
    const r = buildRunReport([
      nodeFinished("synthesize", {
        _cost_usd: 0.5,
        _tokens: 1000,
        output: { _model: "claude-opus-5", _backend: "claude_code" },
      }),
      nodeFinished("judge", {
        _cost_usd: 0.25,
        _tokens: 400,
        output: { _model: "openai/gpt-5.5", _backend: "claw" },
      }),
    ]);
    expect(r.hasCost).toBe(true);
    expect(r.hasUsage).toBe(true);
    expect(r.totalCostUsd).toBeCloseTo(0.75);
    expect(r.totalTokens).toBe(1400);
    expect(r.byProvider.map((b) => b.key)).toEqual(["anthropic", "openai"]);
    expect(r.byNode[0]?.key).toBe("synthesize");
  });

  it("groups the qualified ACP pairs under the vendor key they spend", () => {
    const r = buildRunReport([
      nodeFinished("claude", {
        _cost_usd: 0.5,
        _tokens: 1000,
        output: { _model: "acp/claude-sonnet-4-6", _backend: "claw" },
      }),
      nodeFinished("codex", {
        _cost_usd: 0.25,
        _tokens: 400,
        output: { _model: "acp/gpt-5.4", _backend: "claw" },
      }),
      nodeFinished("future", {
        _cost_usd: 0.1,
        _tokens: 10,
        output: { _model: "acp/unqualified", _backend: "claw" },
      }),
    ]);
    expect(r.byProvider.map((b) => b.key)).toEqual(["anthropic", "openai", "acp"]);
    expect(r.byModel.map((b) => b.key)).toEqual([
      "acp/claude-sonnet-4-6",
      "acp/gpt-5.4",
      "acp/unqualified",
    ]);
  });

  it("does not attribute unqualified ACP specs and keeps trailing-slash prefixes", () => {
    const r = buildRunReport([
      nodeFinished("upper", {
        _cost_usd: 0.5,
        _tokens: 10,
        output: { _model: "ACP/gpt-5.4", _backend: "claw" },
      }),
      nodeFinished("upper-wire", {
        _cost_usd: 0.25,
        _tokens: 10,
        output: { _model: "acp/CLAUDE-SONNET-4-6", _backend: "claw" },
      }),
      nodeFinished("space-prefix", {
        _cost_usd: 0.05,
        _tokens: 10,
        output: { _model: " acp/claude-sonnet-4-6", _backend: "claw" },
      }),
      nodeFinished("slash", {
        _cost_usd: 0.1,
        _tokens: 10,
        output: { _model: "anthropic/", _backend: "claw" },
      }),
    ]);
    expect(r.byProvider.map((b) => b.key)).toEqual(["acp", "anthropic"]);
    expect(r.byProvider[0]?.costUsd).toBeCloseTo(0.8);
    expect(r.byProvider[0]?.count).toBe(3);
  });

  it("keeps a tokens-only run reportable (unpriced model: no _cost_usd)", () => {
    // The exact shape of the feed-watch cloud runs: claude_code with no
    // node-declared model annotated tokens but no cost.
    const r = buildRunReport([
      nodeFinished("synthesize", {
        _tokens: 5995,
        output: { _model: "", _backend: "claude_code" },
      }),
    ]);
    expect(r.hasCost).toBe(false);
    expect(r.hasUsage).toBe(true);
    expect(r.totalTokens).toBe(5995);
    expect(r.byProvider.map((b) => b.key)).toEqual(["anthropic"]);
    expect(r.byNode[0]?.tokens).toBe(5995);
  });

  it("ranks equal-cost buckets by tokens", () => {
    const r = buildRunReport([
      nodeFinished("small", { _tokens: 100, output: {} }),
      nodeFinished("big", { _tokens: 900, output: {} }),
    ]);
    expect(r.byNode.map((b) => b.key)).toEqual(["big", "small"]);
  });
});
