import { describe, expect, it } from "vitest";

import { MOST, part, personPart, suggestedName } from "./keyName";

describe("the convention of the names of the keys", () => {
  it("writes a part in lower case, without what a name splits on", () => {
    const written: Record<string, string> = {
      "Équipe Démo": "equipe-demo",
      "a/b\\c": "a-b-c",
      "  revi_2 ": "revi-2",
      "gpt-5.1": "gpt-5.1",
      "..": "",
      "/": "",
      "日本": "",
    };
    for (const [from, to] of Object.entries(written)) expect(part(from), from).toBe(to);
  });

  it("calls somebody what their address does, and by their name without one", () => {
    expect(personPart({ email: "Zoé.Martin+work@example.org", name: "Zoé" })).toBe("zoe.martin");
    expect(personPart({ name: "Zoé Martin" })).toBe("zoe-martin");
    expect(personPart({})).toBe("");
  });

  it("has three parts, or is not suggested", () => {
    const zoe = { person: { email: "zoe.martin@example.org" } };
    expect(suggestedName("Data", zoe, "opencode")).toBe("data/zoe.martin/opencode");
    expect(suggestedName("Data", { bot: "iterion.revi" }, "ignored")).toBe("services/iterion.revi/data");
    expect(suggestedName("Data", { service: "ci" }, "")).toBe("services/ci/data");
    for (const missing of [suggestedName("", zoe, "opencode"), suggestedName("Data", { person: {} }, "opencode"), suggestedName("Data", zoe, " "), suggestedName("Data", { bot: "" }, "")]) {
      expect(missing).toBe("");
    }
    const most = "x".repeat(MOST - "services//data".length);
    expect(suggestedName("Data", { bot: most }, "")).toHaveLength(MOST);
    expect(suggestedName("Data", { bot: most + "x" }, "")).toBe("");
  });
});
