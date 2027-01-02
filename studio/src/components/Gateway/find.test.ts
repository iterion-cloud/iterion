import { describe, expect, it } from "vitest";

import type { GatewayBudget } from "@/api/llmGateway";

import { byBudget, byName, fullness, matches } from "./find";

const window = (period: string, spent: number, limit?: number, held = 0) =>
  ({ period, window: period, spent, held, top_up: 0, ...(limit === undefined ? {} : { limit, available: limit - spent - held }) });
const budget = (...windows: Array<ReturnType<typeof window>>): GatewayBudget => ({ rev: 1, state: "open", limits: {}, models: [], quotas: [], windows });

describe("a search", () => {
  it.each([
    ["", true],
    ["hélène", true],
    ["HELENE dur", true],
    ["durand helene", true],
    ["example.org", true],
    ["helene martin", false],
    ["  ", true],
  ])("of %o finds Hélène Durand: %s", (text, found) => {
    expect(matches(text, ["Hélène Durand", undefined, "hd@example.org"])).toBe(found);
  });

  it("does not find a word across two texts", () => {
    expect(matches("ab", ["a", "b"])).toBe(false);
  });
});

describe("an order", () => {
  const rows = [
    { name: "key 10", budget: budget(window("month", 5)) },
    { name: "Key 2", budget: budget(window("day", 9, 10), window("month", 1, 100)) },
    { name: "élan", budget: budget(window("day", 0, 10, 5), window("month", 30, 100)) },
    { name: "none", budget: budget(window("month", 0, 0)) },
  ];
  const [spent, near] = byBudget<(typeof rows)[number]>();
  const names = (compare?: (a: (typeof rows)[number], b: (typeof rows)[number]) => number) => [...rows].sort(compare).map((r) => r.name);

  it("by name reads the numbers and forgets the accents", () => {
    expect(names(byName<(typeof rows)[number]>((r) => r.name).compare)).toEqual(["élan", "Key 2", "key 10", "none"]);
  });

  it("by spending compares the month, whatever the limits", () => {
    expect(names(spent?.compare)).toEqual(["élan", "key 10", "Key 2", "none"]);
  });

  it("by what is left takes the nearest limit, with what is reserved", () => {
    expect(rows.map((r) => fullness(r.budget))).toEqual([-1, 0.9, 0.5, 1]);
    expect(names(near?.compare)).toEqual(["none", "Key 2", "élan", "key 10"]);
  });
});
