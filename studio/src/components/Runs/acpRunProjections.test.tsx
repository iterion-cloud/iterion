// @vitest-environment jsdom
// The Studio projections of a run served by a qualified ACP pair, fed the
// event stream and run header a real ACP run emits: __fixtures__/acpRun.*.json
// are written by pkg/runner's TestACPStudioFixtures (sealed run key, launcher
// funding, acp.Host with the in-memory pinned peer), which also fails when
// the committed files drift from what that run emits. The events are the
// stored stream, the view the API serves a viewer allowed every identity
// (the local operator or a super-admin); other viewers receive them without
// credential_fingerprint.
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, renderHook, screen } from "@testing-library/react";

import type { BackendUsage, RunEvent } from "@/api/runs";
import { computeEventDrivenMetrics } from "@/hooks/useRunMetrics";
import { buildRunReport } from "@/hooks/useRunReport";
import { displayModel, modelTooltip } from "@/lib/modelLabel";

import claudeRun from "./__fixtures__/acpRun.claude.json";
import codexRun from "./__fixtures__/acpRun.codex.json";
import { useExecutionCostMeta } from "./detail/useExecutionCostMeta";
import { previewData } from "./eventLog/eventModel";
import BackendsUsedRow from "./runHeader/BackendsUsedRow";

afterEach(cleanup);

interface ACPRunFixture {
  spec: string;
  events: RunEvent[];
  run: { backends_used: BackendUsage[] };
}

const pairs: Array<[string, ACPRunFixture, string]> = [
  ["claude", claudeRun as unknown as ACPRunFixture, "anthropic"],
  ["codex", codexRun as unknown as ACPRunFixture, "openai"],
];

function dataOf(e: RunEvent): Record<string, unknown> {
  return (e.data ?? {}) as Record<string, unknown>;
}

function only(events: RunEvent[], type: string): Record<string, unknown> {
  const matches = events.filter((e) => e.node_id === "work" && e.type === type);
  const [match] = matches;
  if (matches.length !== 1 || !match) {
    throw new Error(`fixture holds ${matches.length} ${type} events for the ACP node, want 1`);
  }
  return dataOf(match);
}

describe.each(pairs)("a run served by the %s ACP pair", (_name, fixture, vendor) => {
  const { spec, events } = fixture;
  const work = events.filter((e) => e.node_id === "work");
  const output = only(events, "node_finished")["output"] as Record<string, unknown>;
  const nodeCost = output["_cost_usd"] as number;
  const nodeTokens = output["_tokens"] as number;
  const step = only(events, "llm_step_finished");

  it("totals cost and tokens once, with the step's input/output split", () => {
    // Fixture precondition: the run was priced.
    expect(nodeCost).toBeGreaterThan(0);
    const m = computeEventDrivenMetrics(events, new Map());
    // node_finished carries the cost flat and in its output, and
    // delegate_finished repeats cost and tokens: one node, one charge.
    expect(m.costUsd).toBe(nodeCost);
    expect(m.totalTokens).toBe(nodeTokens);
    expect(m.inputTokens).toBe(step["input_tokens"]);
    expect(m.outputTokens).toBe(step["output_tokens"]);
    expect(m.llmStepCount).toBe(1);
  });

  it("shows the node's cost, tokens and qualified model in its detail", () => {
    const { result } = renderHook(() => useExecutionCostMeta(work));
    expect(result.current.model).toBe(spec);
    expect(result.current.costUsd).toBe(nodeCost);
    expect(result.current.tokens).toBe(nodeTokens);
  });

  it("books the cost report on the vendor key the pair spends", () => {
    const report = buildRunReport(events);
    expect(report.byProvider.map((b) => b.key)).toEqual([vendor]);
    expect(report.byModel.map((b) => b.key)).toEqual([spec]);
    expect(report.totalCostUsd).toBe(nodeCost);
  });

  it("previews the credential provenance of every step and delegate event", () => {
    const stamped = work.filter((e) => typeof dataOf(e)["credential_channel"] === "string");
    expect(stamped.map((e) => e.type)).toEqual(["llm_step_finished", "delegate_finished"]);
    for (const e of stamped) {
      const data = dataOf(e);
      // Fixture precondition: the synthetic fingerprint the Go test seals.
      expect(data["credential_fingerprint"]).toBe("fp-acp-studio-fixture");
      const preview = previewData(data);
      expect(preview).toContain(`credential_channel=${data["credential_channel"] as string}`);
      expect(preview).toContain(`credential_slot=${vendor}`);
      // The first eight characters, and nothing more of the fingerprint.
      expect(preview).toMatch(/credential_fingerprint=fp-acp-s(\s|$)/);
    }
  });

  it("renders the backend and qualified model the header reports", () => {
    render(<BackendsUsedRow backends={fixture.run.backends_used} />);
    expect(screen.getByText(`claw · ${spec}`)).toBeTruthy();
  });

  it("labels the canvas with the wire id and keeps the route in the tooltip", () => {
    // The canvas reads the served model from llm_request.
    const model = only(events, "llm_request")["model"] as string;
    expect(model).toBe(spec);
    expect(displayModel(model)).toBe(spec.slice("acp/".length));
    expect(modelTooltip(model)).toBe(`model: ${spec}`);
  });
});
