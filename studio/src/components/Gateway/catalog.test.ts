import { describe, expect, it } from "vitest";

import type { GatewayModel, GatewayProvider } from "@/api/llmGatewayPlatform";

import { cuts, lacksText, modelDraft, providerDraft, readModel, readProvider } from "./catalog";

const provider: GatewayProvider = {
  id: "scw", rev: 4, name: "Scaleway", base_url: "https://api.example.org/v1", key_last4: "0042", enabled: true, all_orgs: false, orgs: ["o1"], failures_unbilled: true,
};
const model: GatewayModel = {
  name: "m", rev: 2, enabled: false, provider: "scw", upstream: "u", window: 4000, max_output: 1000, output_field: "max_completion_tokens",
  efforts: ["low", "high"], images: true, allowance_base: 100, allowance_per_item: 3, input_price: 400_000, cached_price: 0, lacks: ["price_missing", "moon"],
};

describe("a provider's form", () => {
  it("sends back what it was given, and never a key nobody typed", () => {
    expect(readProvider(providerDraft(provider), provider)).toEqual({
      id: "scw", rev: 4, name: "Scaleway", base_url: "https://api.example.org/v1", enabled: true, all_orgs: false, orgs: ["o1"], failures_unbilled: true,
    });
  });

  it("asks for the key again with another address, and for whom it serves", () => {
    const d = providerDraft(provider);
    expect(readProvider({ ...d, baseURL: "https://other.example.org" }, provider)).toEqual({ error: expect.stringContaining("paste it again") });
    expect(readProvider({ ...d, baseURL: "https://other.example.org", key: "k" }, provider)).toMatchObject({ key: "k" });
    expect(readProvider({ ...d, orgs: [] }, provider)).toEqual({ error: expect.stringContaining("one organization") });
    // An organization that was chosen is not sent once it serves them all.
    expect(readProvider({ ...d, allOrgs: true }, provider)).not.toHaveProperty("orgs");
    expect(readProvider({ ...providerDraft(), id: "x", baseURL: "https://x.example.org" })).toEqual({ error: expect.stringContaining("key") });
  });
});

describe("a change of provider", () => {
  it("says whose calls it refuses", () => {
    const now = { ...provider, orgs: ["o1"] };
    const name = (o: string) => o.toUpperCase();
    expect(cuts(provider, now, name)).toBeNull();
    expect(cuts(provider, { ...now, orgs: ["o1", "o2"] }, name)).toBeNull();
    expect(cuts(provider, { ...now, all_orgs: true }, name)).toBeNull();
    expect(cuts({ ...provider, orgs: ["o1", "o2"] }, now, name)).toContain("O2");
    expect(cuts({ ...provider, all_orgs: true, orgs: [] }, now, name)).toContain("Only O1");
    expect(cuts(provider, { ...now, enabled: false }, name)).toContain("Every model");
    // One that is off refuses them all already.
    expect(cuts({ ...provider, enabled: false }, { ...now, orgs: [] }, name)).toBeNull();
  });
});

describe("a model's form", () => {
  it("sends back what it was given, an unknown price left out and a free one kept", () => {
    expect(readModel(modelDraft(model), model, false)).toEqual({
      name: "m", rev: 2, provider: "scw", upstream: "u", window: 4000, max_output: 1000, output_field: "max_completion_tokens",
      efforts: ["low", "high"], images: true, allowance_base: 100, allowance_per_item: 3, input_price: 400_000, cached_price: 0,
    });
  });

  it("creates at the revision zero, and forces only when told", () => {
    const d = { ...modelDraft(), name: " deep ", provider: "scw", upstream: "u", window: "4000", maxOutput: "10" };
    expect(readModel(d, undefined, false)).toMatchObject({ name: "deep", rev: 0, efforts: [] });
    expect(readModel(d, undefined, false)).not.toHaveProperty("force");
    expect(readModel(d, undefined, true)).toMatchObject({ force: true });
  });

  it("refuses what is not a number of tokens or a price", () => {
    const d = modelDraft(model);
    for (const wrong of [
      { window: "128k" }, { window: "0" }, { maxOutput: "" }, { allowanceBase: "-1" }, { allowancePerItem: "" },
      { prices: { ...d.prices, output: "1,200" } }, { upstream: " " }, { provider: "" }, { name: "" },
    ]) {
      expect(readModel({ ...d, ...wrong }, model, false), JSON.stringify(wrong)).toHaveProperty("error");
    }
  });

  it("says what it lacks, a reason it does not know included", () => {
    expect(lacksText(model)).toBe("a price is missing, moon");
  });
});
