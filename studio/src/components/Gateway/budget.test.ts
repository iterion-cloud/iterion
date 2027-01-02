import { describe, expect, it } from "vitest";

import type { GatewayBudget, GatewayWindow } from "@/api/llmGateway";

import { blockedAbove, limited, onlyFreeAbove, stopText, tightest } from "./budget";
import { expiresAt } from "./expiry";
import { boundsText, draftOf, NO_LIMITS, readLimits } from "./limits";

const window = (period: string, limit?: number, spent = 0, held = 0): GatewayWindow => ({
  period, window: period + "1", spent, held, top_up: 0,
  ...(limit === undefined ? {} : { limit, available: limit - spent - held }),
});
const budget = (b: Partial<GatewayBudget>): GatewayBudget => ({ rev: 1, state: "open", limits: {}, models: [], quotas: [], windows: [], ...b });

describe("what a budget says", () => {
  it("names the limit that stops the calls first, wherever it is", () => {
    const day = window("day", 10, 2);
    const month = window("month", 100, 90, 5);
    for (const windows of [[day, month, window("total")], [window("total"), month, day]]) {
      expect(tightest(budget({ windows }))?.period).toBe("month");
    }
    expect(tightest(budget({ windows: [window("total")] }))).toBeUndefined();
  });

  it("keeps a limit of zero, which is not the absence of one", () => {
    const b = budget({ windows: [window("day", 0), window("week")] });
    expect(limited(b).map((w) => w.period)).toEqual(["day"]);
    expect(tightest(b)?.limit).toBe(0);
  });

  it("says why nothing goes through, a state it does not know included", () => {
    expect(blockedAbove({ platform: "open", org: "open", team: "open" })).toEqual([]);
    expect(blockedAbove({ platform: "open" })).toEqual([]);
    expect(blockedAbove({ platform: "paused", org: "unopened", team: "closed" })).toEqual([
      "The whole gateway is paused.", "The organization has no budget yet.", "The team is closed.",
    ]);
    expect(blockedAbove({ platform: "open", team: "blocked" })).toEqual(["The team admits no call."]);
    expect(onlyFreeAbove({ platform: "exhausted", team: "blocked" })).toBe(false);
    expect(blockedAbove({ platform: "frozen" })).toEqual(["The whole gateway is frozen."]);
    const at = "2026-12-30T00:00:00Z";
    expect(stopText(budget({ stops: [{ stop: "removed", at }, { stop: "audit", at }] }))).toBe("closed when they left the team, audit");
  });
});

describe("the limits of a form", () => {
  it("gives back what it was given", () => {
    const quotas = [{ quota: "searches_day", most: 40, made: 3 }];
    const b = budget({ limits: { day: 0, month: 12_500_000 }, models: ["m"], quotas });
    expect(draftOf(b).amounts).toEqual({ day: "0", week: "", month: "12.5", total: "" });
    expect(readLimits(draftOf(b))).toEqual({ limits: b.limits, quotas: { searches_day: 40 }, models: ["m"] });
    expect(readLimits(NO_LIMITS)).toEqual({ limits: {}, quotas: {}, models: [] });
    expect(boundsText(b)).toBe("€0.00 per day, €12.50 per month, 40 web searches per day");
  });

  it("refuses an amount it cannot read, and names the period", () => {
    const amounts = { ...NO_LIMITS.amounts, week: "1,200" };
    expect(readLimits({ ...NO_LIMITS, amounts })).toEqual({ error: expect.stringContaining("Weekly") });
  });

  it.each(["1.5", "-1", "many", "1 000", "1000000001"])("refuses %o calls, and names the quota", (typed) => {
    expect(readLimits({ ...NO_LIMITS, counts: { calls_minute: typed, searches_day: "" } })).toEqual({ error: expect.stringContaining("Calls per minute") });
  });

  it("takes the highest quota the server takes", () => {
    expect(readLimits({ ...NO_LIMITS, counts: { calls_minute: "1000000000", searches_day: "0" } })).toEqual({
      limits: {}, quotas: { calls_minute: 1e9, searches_day: 0 }, models: [],
    });
  });

  it("never sends a choice of no model, which the server reads as all of them", () => {
    expect(readLimits({ ...NO_LIMITS, only: true })).toEqual({ error: expect.stringContaining("one model") });
    expect(readLimits({ ...NO_LIMITS, only: false, models: ["m"] })).toEqual({ limits: {}, quotas: {}, models: [] });
  });
});

describe("when a key stops", () => {
  it("is never, after some days, or at the end of a day", () => {
    const now = Date.parse("2025-12-30T10:00:00Z");
    expect(expiresAt("", now)).toBeUndefined();
    expect(expiresAt("30", now)).toBe("2026-01-29T10:00:00.000Z");
    expect(expiresAt("2026-01-15", now)).toBe(new Date(2026, 0, 15, 23, 59, 59).toISOString());
    for (const none of ["on", "2026-1-5", "2026-13-45"]) expect(expiresAt(none, now), none).toBeNull();
  });
});
