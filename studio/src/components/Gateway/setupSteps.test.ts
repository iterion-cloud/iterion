import { describe, expect, it } from "vitest";

import type { GatewayCatalog, GatewayModel, GatewayPlatform, GatewayProvider } from "@/api/llmGatewayPlatform";

import { setupSteps } from "./setupSteps";

const budget = (state: string, ...models: string[]): GatewayPlatform["budget"] => ({ rev: 1, state, limits: {}, models, quotas: [], windows: [] });
const provider = (enabled: boolean, ...orgs: string[]) => ({ id: "scw", enabled, all_orgs: orgs.length === 0, orgs }) as unknown as GatewayProvider;
const model = (name: string, enabled: boolean, ...lacks: string[]) => ({ name, provider: "scw", enabled, lacks }) as GatewayModel;
const catalog = (providers: GatewayProvider[], models: GatewayModel[]): GatewayCatalog => ({ providers, models, rate: { rev: 0, usd: 0 } });
const done = (...a: Parameters<typeof setupSteps>) => setupSteps(...a).map((s) => s.done);
const how = (c: GatewayCatalog, step: number) => setupSteps(budget("open"), [], c)[step]?.how;

describe("what is left before a first call", () => {
  it("is everything at first, and nothing at the end", () => {
    expect(done(budget("unopened"), [], catalog([], []))).toEqual([false, false, false, false]);
    expect(done(budget("open"), [{ org_id: "o", budget: budget("open") }], catalog([provider(true)], [model("m", true)]))).toEqual([true, true, true, true]);
  });

  it("counts no provider that is off, and no model that is off or lacks something", () => {
    expect(done(budget("paused"), [{ org_id: "o", budget: budget("unopened") }], catalog([provider(false)], [model("a", false), model("b", true, "not_certified")])))
      .toEqual([true, false, false, false]);
  });

  it("counts no organization that no provider serves", () => {
    const orgs = [{ org_id: "o", budget: budget("open") }];
    const step = (of: string[], m = model("m", true)) => setupSteps(budget("open"), orgs, catalog([provider(true, ...of)], [m]))[3];
    expect(step(["other"])).toMatchObject({ done: false, on: "models" });
    expect(step(["other"])?.how).toMatch(/^None of those that have one may call a model/);
    expect(step(["other", "o"])?.done).toBe(true);
    // Another provider takes them all, and serves nothing.
    const idle = { ...provider(true), id: "idle" };
    expect(setupSteps(budget("open"), orgs, catalog([idle, provider(true, "other")], [model("m", true)]))[3]?.done).toBe(false);
    // Nothing serves yet: that is another step.
    expect(step(["other"], model("m", false))?.done).toBe(true);
  });

  it("counts no organization whose budgets leave out what serves", () => {
    const last = (whole: string[], own: string[]) =>
      setupSteps(budget("open", ...whole), [{ org_id: "o", budget: budget("open", ...own) }], catalog([provider(true)], [model("m", true), model("n", true)]))[3]?.done;
    expect([last([], []), last(["m"], ["m"]), last(["m"], []), last(["m"], ["n"]), last(["z"], []), last([], ["z"])]).toEqual([true, true, true, false, false, false]);
  });

  it("says what the model that is the nearest to serve lacks", () => {
    expect(how(catalog([provider(true)], [model("far", false, "price_missing", "not_certified"), model("near", false, "not_certified")]), 2))
      .toBe("near does not serve yet: it has not passed its certification.");
    expect(how(catalog([provider(true)], [model("off", false)]), 2)).toBe("off is ready: turn it on.");
    expect(how(catalog([provider(false)], []), 1)).toBe("Turn one on.");
  });
});
