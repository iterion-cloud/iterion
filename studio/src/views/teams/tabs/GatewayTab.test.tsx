// @vitest-environment jsdom
// The gateway of a team, over a server that answers like the real one: what an
// administrator sees is what a write carries, and a secret is shown once.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactElement } from "react";

import { ApiError, apiRequest } from "@/api/client";
import type { GatewayBudget, GatewayCallable, GatewayKey, GatewayTeam } from "@/api/llmGateway";

vi.mock("@/api/client", async () => ({
  ...(await vi.importActual<typeof import("@/api/client")>("@/api/client")),
  apiRequest: vi.fn(),
}));

const me = vi.hoisted(() => ({ user: { id: "u1", email: "lucas@example.org" } }));
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => me }));

import { studioBase } from "@/lib/scope";
import { aLiveExpiry } from "@/test/time";
import GatewayTab from "./GatewayTab";
import GatewayPanel from "@/views/account/GatewayPanel";

const month = (limit: number, spent: number) =>
  ({ period: "month", window: "m202612", limit, available: limit - spent, spent, held: 0, top_up: 0, resets_at: aLiveExpiry() });
const budget = (rev: number, limit = 100e6, spent = 0): GatewayBudget =>
  ({ rev, state: "open", limits: { month: limit }, models: [], windows: [month(limit, spent)] });
const key = (id: string, over: Partial<GatewayKey> = {}): GatewayKey =>
  ({ id, rev: 1, name: id, last4: "abcd", state: "active", created_at: "2026-12-01T00:00:00Z", budget: budget(1), ...over });

const callable = (name: string, images = false): GatewayCallable => ({ name, window: 256000, max_output: 8192, images });

let team: GatewayTeam;
let pages: Record<string, { keys: GatewayKey[]; next?: string }>;
let writes: Array<{ method: string; path: string; body: Record<string, unknown> }>;
let onWrite: (path: string, body: Record<string, unknown>) => unknown;
let client: QueryClient;

beforeEach(() => {
  me.user = { id: "u1", email: "lucas@example.org" };
  team = {
    team_id: "t", org_id: "o", above: { platform: "open", org: "open" }, member_keys: false, budget: budget(3, 100e6, 12.5e6),
    members: [{ user_id: "u1", name: "Lucas", email: "lucas@example.org", budget: budget(7, 30e6) }], offered_models: ["m1", "m2"],
    name: "Équipe Démo", member_limits: {}, callable_models: [callable("m1"), callable("m2", true)],
    base_url: "https://llm.example.org/v1",
  };
  pages = { "": { keys: [key("ci")] } };
  writes = [];
  onWrite = () => ({});
  vi.mocked(apiRequest).mockImplementation(async (path: string, init?: RequestInit) => {
    if ((init?.method ?? "GET") !== "GET") {
      const body = init?.body ? JSON.parse(String(init.body)) : {};
      writes.push({ method: init?.method ?? "", path, body });
      return onWrite(path, body);
    }
    if (path === "/api/teams/t2/gateway") return { ...structuredClone(team), team_id: "t2" };
    if (path === "/api/teams/t2/gateway/keys") return { keys: [] };
    if (path.startsWith("/api/teams/t/gateway/keys")) {
      const page = pages[new URL(path, "http://x").searchParams.get("after") ?? ""];
      if (!page) throw new ApiError(503, "API error 503", "llm_gateway_unavailable");
      return structuredClone(page);
    }
    // A copy, as from the network: the page compares what it reads with what it had.
    if (path === "/api/teams/t/gateway") return structuredClone(team);
    if (path === "/api/me/gateway/usage?by=key&team_id=t") {
      const none = { calls: 0, failed_calls: 0, input_tokens: 0, cached_tokens: 0, output_tokens: 0, estimated_calls: 0, estimated_amount: 0, corrected: 0 };
      return { from: "2026-12-01", to: "2026-12-31", today: "2026-12-31", zone: "UTC", by: [], counted_at: "2026-12-31T12:00:00Z", more: 0, lines: [], total: { ...none, amount: 4e6 } };
    }
    if (path.startsWith("/api/me/gateway")) {
      return { base_url: team.base_url, teams: [{ ...team, name: "Team", budget: team.members[0]?.budget, keys: pages[""]?.keys }] };
    }
    throw new Error("unexpected " + path);
  });
});
afterEach(cleanup);

function show(what = <GatewayTab teamID="t" />) {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const within = (node: ReactElement) => <QueryClientProvider client={client}>{node}</QueryClientProvider>;
  const { rerender } = render(within(what));
  return (next: ReactElement) => rerender(within(next));
}
const reread = () => act(() => client.invalidateQueries());
const press = async (name: string) => fireEvent.click(await screen.findByRole("button", { name }));
const type = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });

describe("the limits of a budget", () => {
  it("carry the revision that was read, and never go over a change unseen", async () => {
    show();
    await press("Limits of Lucas");
    type("Monthly (€)", "50");
    onWrite = () => {
      const [m] = team.members;
      if (m) m.budget = budget(8, 40e6); // somebody else's
      throw new ApiError(409, "API error 409", "gateway_conflict");
    };
    await press("Save limits");
    await screen.findByText("This budget changed while you were editing");
    expect(screen.getByText(/€40\.00 per month; every model/)).toBeTruthy();
    expect((screen.getByRole("button", { name: "Save limits" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByLabelText("Monthly (€)") as HTMLInputElement).value).toBe("50");

    onWrite = () => budget(9, 50e6);
    await press("Keep mine");
    await press("Save limits");
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(writes.map((w) => [w.path, w.body])).toEqual([7, 8].map((rev) =>
      ["/api/teams/t/gateway/members/u1/limits", { rev, limits: { month: 50e6 }, models: [] }]));
  });

  it("are not sent when they cannot be read", async () => {
    show();
    await press("Limits of Lucas");
    type("Monthly (€)", "1,200");
    await press("Save limits");
    await screen.findByText(/Monthly: write an amount/);
    expect(writes).toEqual([]);
  });

  it("are topped up for the period on the screen, with the total that replaces the other", async () => {
    const [m] = team.members;
    if (m) m.budget = { ...budget(7, 35e6), limits: { month: 30e6 }, windows: [{ ...month(35e6, 0), top_up: 5e6 }] };
    show();
    await press("Top up Lucas");
    expect((screen.getByLabelText("Extra for this period, in total (€)") as HTMLInputElement).value).toBe("5");
    type("Extra for this period, in total (€)", "12");
    expect(screen.getByText(/€30\.00 \+ €12\.00 = €42\.00 until .* It replaces the €5\.00 there is\./)).toBeTruthy();
    await press("Set the top-up");
    await waitFor(() => expect(writes[0]?.body).toEqual({ rev: 7, period: "month", window: "m202612", amount: 12e6 }));
  });
});

describe("what somebody else changed meanwhile", () => {
  it("is shown before a top-up replaces theirs", async () => {
    show();
    await press("Top up Lucas");
    type("Extra for this period, in total (€)", "12");
    const [m] = team.members;
    if (m) m.budget = { ...budget(8, 50e6), limits: { month: 30e6 }, windows: [{ ...month(50e6, 0), top_up: 20e6 }] };
    await reread();
    await screen.findByText("This budget changed while you were editing.");
    expect((screen.getByRole("button", { name: "Set the top-up" }) as HTMLButtonElement).disabled).toBe(true);
    await press("Start again from it");
    expect((screen.getByLabelText("Extra for this period, in total (€)") as HTMLInputElement).value).toBe("20");
    type("Extra for this period, in total (€)", "25");
    await press("Set the top-up");
    await waitFor(() => expect(writes[0]?.body).toMatchObject({ rev: 8, amount: 25e6 }));
  });

  it("is shown before a rotation stops a secret they gave", async () => {
    show();
    await press("Rotate ci");
    pages[""] = { keys: [key("ci", { rev: 2, former_secret_until: aLiveExpiry() })] };
    await reread();
    await screen.findByText("This key changed while you were editing.");
    expect((screen.getByRole("button", { name: "Get a new secret" }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText(/stops now\./)).toBeTruthy();
    await press("Start again from it");
    onWrite = () => ({ key: key("ci", { rev: 3 }), secret: "itgw_other" });
    await press("Get a new secret");
    await waitFor(() => expect(writes[0]?.body).toEqual({ rev: 2, overlap_seconds: 86400 }));
  });
});

describe("a pause", () => {
  it("is one click, and what failed is said where the list is", async () => {
    show();
    onWrite = () => { throw new ApiError(503, "API error 503", "llm_gateway_unavailable"); };
    await press("Pause ci");
    await screen.findByText(/may have been done/);
    expect(writes).toEqual([{ method: "PUT", path: "/api/teams/t/gateway/keys/ci/pause", body: { paused: true, rev: 1 } }]);
  });
});

describe("a new key", () => {
  const issued = { key: key("k9", { name: "docs", last4: "WXYZ" }), secret: "itgw_not_a_real_secret_WXYZ" };

  it("is asked for again under the same request until one is known to be made", async () => {
    show();
    await press("New key");
    type("Name", "docs");
    onWrite = () => { throw new TypeError("Failed to fetch"); };
    await press("Create the key");
    await screen.findByText(/may have been done/);
    onWrite = () => { throw new ApiError(409, "API error 409", "gateway_key_exists"); };
    await press("Create the key");
    await screen.findByText(/did create the key/);
    expect(screen.queryByRole("button", { name: "Create the key" })).toBeNull();
    onWrite = () => issued;
    await press("Create another key");
    await press("Create the key");
    await screen.findByText(issued.secret);
    const [first, second, third] = writes.map((w) => w.body.request);
    expect(second).toBe(first);
    expect(third).not.toBe(first);
  });

  it("stays the same request when its form was closed, or the page left, after a lost answer", async () => {
    show();
    const once = async (name: string) => {
      await press("New key");
      type("Name", name);
      await press("Create the key");
    };
    onWrite = () => { throw new TypeError("Failed to fetch"); };
    await once("docs");
    await screen.findByText(/may have been done/);
    await press("Cancel");
    cleanup();
    show();
    onWrite = () => issued;
    await once("docs");
    await press("I saved it, close");
    // That one was answered: the next is another.
    await once("other");
    await screen.findByText(issued.secret);
    const [first, second, third] = writes.map((w) => w.body.request);
    expect(second).toBe(first);
    expect(third).not.toBe(first);
  });

  it("is another request for another key, or for another person", async () => {
    show();
    onWrite = () => { throw new TypeError("Failed to fetch"); };
    const once = async (name: string, bot?: string) => {
      await press("New key");
      type("Name", name);
      if (bot) {
        fireEvent.click(screen.getByRole("radio", { name: "A bot" }));
        type("Bot", bot);
      }
      await press("Create the key");
      await screen.findByText(/may have been done/);
      await press("Cancel");
    };
    await once("nightly");
    await once("weekly");
    await once("nightly", "revi");
    me.user = { id: "u2", email: "emma@example.org" };
    await once("nightly");
    me.user = { id: "u1", email: "lucas@example.org" };
    await once("nightly");
    const requests = writes.map((w) => w.body.request);
    expect(new Set(requests).size).toBe(4);
    expect(requests[4]).toBe(requests[0]);
  });

  it("is the same request whatever was written and is not sent", async () => {
    show();
    onWrite = () => { throw new TypeError("Failed to fetch"); };
    await press("New key");
    type("Name", "hidden");
    fireEvent.click(screen.getByRole("radio", { name: /One member/ }));
    type("Member", "u1");
    fireEvent.click(screen.getByRole("radio", { name: /The team/ }));
    type("Monthly (€)", "12.50");
    await press("Create the key");
    await screen.findByText(/may have been done/);
    await press("Cancel");
    await press("New key");
    type("Name", " hidden ");
    type("Monthly (€)", "12.5");
    await press("Create the key");
    await waitFor(() => expect(writes).toHaveLength(2));
    expect(writes[1]?.body).toEqual(writes[0]?.body);
  });

  it("is the same request a moment later, for the same number of days", async () => {
    show();
    onWrite = () => { throw new TypeError("Failed to fetch"); };
    await press("New key");
    type("Name", "monthly");
    type("Stops working", "30");
    await press("Create the key");
    await screen.findByText(/may have been done/);
    await new Promise((r) => setTimeout(r, 5));
    await press("Create the key");
    await waitFor(() => expect(writes).toHaveLength(2));
    expect(writes[1]?.body.expires_at).not.toBe(writes[0]?.body.expires_at);
    expect(writes[1]?.body.request).toBe(writes[0]?.body.request);
  });

  it("does not show its secret in another team", async () => {
    const go = show();
    await press("New key");
    type("Name", "docs");
    onWrite = () => issued;
    await press("Create the key");
    await screen.findByText(issued.secret);
    go(<GatewayTab teamID="t2" />);
    await screen.findByText("No key yet. Create one for a service, a member or a bot.");
    expect(document.body.innerHTML).not.toContain(issued.secret);
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("shows its secret once, and nothing keeps it", async () => {
    show();
    await press("New key");
    type("Name", "docs");
    onWrite = () => issued;
    await press("Create the key");
    await screen.findByText(issued.secret);
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    expect(screen.getByText(issued.secret)).toBeTruthy();
    // What is copied asks for the key in the terminal: it does not hold it.
    const dialog = within(screen.getByRole("dialog"));
    for (const [tool, texts] of [["curl", 1], ["opencode", 2]] as const) {
      fireEvent.mouseDown(dialog.getByRole("tab", { name: tool }), { button: 0 });
      const shown = [...screen.getByRole("dialog").querySelectorAll("pre")].map((p) => p.textContent ?? "");
      expect(shown).toHaveLength(texts);
      expect(shown.join()).not.toContain(issued.secret);
    }
    await press("I saved it, close");
    expect(document.body.innerHTML).not.toContain(issued.secret);
    expect(JSON.stringify(client.getQueryCache().getAll().map((q) => q.state))).not.toContain(issued.secret);
    expect(JSON.stringify(client.getMutationCache().getAll().map((m) => m.state))).not.toContain(issued.secret);
  });

  it("goes to who uses it, and to nobody by mistake", async () => {
    show();
    await press("New key");
    type("Name", "docs");
    fireEvent.click(screen.getByRole("radio", { name: /One member/ }));
    await press("Create the key");
    await screen.findByText("Choose the member who uses the key.");
    expect(writes).toEqual([]);
    type("Member", "u1");
    // A choice that is not on the screen any more is not sent.
    fireEvent.click(screen.getByRole("radio", { name: "A bot" }));
    type("Bot", " revi ");
    onWrite = () => issued;
    await press("Create the key");
    await screen.findByText(issued.secret);
    expect(writes[0]?.body).toEqual({ request: expect.any(String), name: "docs", bot: "revi", limits: {}, models: [] });
  });
});

describe("the name of a new key", () => {
  const name = () => (screen.getByLabelText("Name") as HTMLInputElement).value;

  it("is suggested from who uses it and what for", async () => {
    show();
    await press("New key");
    expect(name()).toBe("");
    type("Service", "CI documentation");
    expect(name()).toBe("services/ci-documentation/equipe-demo");
    fireEvent.click(screen.getByRole("radio", { name: "A bot" }));
    expect(name()).toBe("");
    type("Bot", "review-pr");
    expect(name()).toBe("services/review-pr/equipe-demo");
    fireEvent.click(screen.getByRole("radio", { name: /One member/ }));
    type("Tool", "opencode");
    expect(name()).toBe("");
    type("Member", "u1");
    expect(name()).toBe("equipe-demo/lucas/opencode");
    onWrite = () => ({ key: key("k9"), secret: "itgw_x" });
    await press("Create the key");
    await screen.findByText("itgw_x");
    expect(writes[0]?.body).toMatchObject({ name: "equipe-demo/lucas/opencode", member: "u1" });
  });

  it("stays as somebody wrote it, until they take the suggestion back", async () => {
    show();
    await press("New key");
    type("Service", "ci");
    type("Name", "mine");
    type("Service", "nightly");
    expect(name()).toBe("mine");
    await press("Use the suggested name");
    expect(name()).toBe("services/nightly/equipe-demo");
  });
});

describe("the default quota of a new member", () => {
  it("says what its absence means, and is written over the revision that was read", async () => {
    show();
    await screen.findByText(/One of them alone may spend the whole budget/);
    await press("Edit the default quota");
    type("Monthly (€)", "lots");
    await press("Save the default quota");
    await screen.findByText(/Monthly: write an amount/);
    expect(writes).toEqual([]);
    type("Monthly (€)", "50");
    onWrite = () => {
      team = { ...team, member_limits: { month: 50e6 }, budget: budget(4, 100e6, 12.5e6) };
      return team.budget;
    };
    await press("Save the default quota");
    await screen.findByText("€50.00 per month");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(writes).toEqual([{ method: "PUT", path: "/api/teams/t/gateway/member-limits", body: { rev: 3, member_limits: { month: 50e6 } } }]);
  });

  it("is never written over a change unseen", async () => {
    show();
    await press("Edit the default quota");
    type("Weekly (€)", "9");
    team = { ...team, member_limits: { day: 2e6 }, budget: budget(4) };
    await reread();
    await screen.findByText(/This team's budget changed while you were editing/);
    expect((screen.getByRole("button", { name: "Save the default quota" }) as HTMLButtonElement).disabled).toBe(true);
    await press("Start again from it");
    expect((screen.getByLabelText("Daily (€)") as HTMLInputElement).value).toBe("2");
    expect((screen.getByLabelText("Weekly (€)") as HTMLInputElement).value).toBe("");
    await press("Save the default quota");
    await waitFor(() => expect(writes[0]?.body).toEqual({ rev: 4, member_limits: { day: 2e6 } }));
  });

  it("is what the form of a member without a key starts from", async () => {
    const coming: GatewayBudget = { rev: 0, state: "unopened", limits: { month: 50e6, total: 900e6 }, models: [], windows: [] };
    team.members = [{ user_id: "u1", name: "Lucas", budget: coming }, { user_id: "u2", name: "Emma", budget: { ...coming, limits: {} } }];
    show();
    await screen.findByText("No key yet. Starts with €50.00 per month, €900.00 in total.");
    expect(screen.getByText("No key yet. Starts without a limit of their own.")).toBeTruthy();
    await press("Limits of Lucas");
    type("Daily (€)", "5");
    await press("Save limits");
    await waitFor(() => expect(writes[0]?.body).toEqual({ rev: 0, limits: { day: 5e6, month: 50e6, total: 900e6 }, models: [] }));
  });
});

describe("what a tool needs", () => {
  const config = () => JSON.parse(screen.getByLabelText("the opencode configuration").textContent ?? "") as {
    model?: string;
    providers: Record<string, { settings: { baseURL: string; apiKey: string }; models: Record<string, unknown> }>;
  };

  it("is a configuration with every model that may be called, and the key in a file of its own", async () => {
    show();
    await screen.findByLabelText("the opencode configuration");
    expect(config()).toEqual({
      $schema: "https://opencode.ai/config.json",
      model: "llm-gateway/m1",
      providers: {
        "llm-gateway": {
          name: "LLM gateway",
          package: "@opencode/ai/providers/openai-compatible",
          settings: { baseURL: "https://llm.example.org/v1", apiKey: "{file:~/.config/opencode/llm-gateway.key}" },
          models: {
            m1: { modelID: "m1", capabilities: { tools: true, input: ["text"], output: ["text"] }, limit: { context: 256000, output: 8192 } },
            m2: { modelID: "m2", capabilities: { tools: true, input: ["text", "image"], output: ["text"] }, limit: { context: 256000, output: 8192 } },
          },
        },
      },
    });
  });

  it("leaves out what the key, or its member, may not call", async () => {
    const [m] = team.members;
    if (m) m.budget = { ...m.budget, models: ["m2", "gone"] };
    show();
    const create = async (secret: string, over: Partial<GatewayKey>) => {
      await press("New key");
      type("Name", "docs");
      onWrite = () => ({ key: key("k9", over), secret });
      await press("Create the key");
      const dialog = within((await screen.findByText(secret)).closest("[role=dialog]") as HTMLElement);
      const text = dialog.queryByLabelText("the opencode configuration")?.textContent;
      await press("I saved it, close");
      return text ? Object.keys((JSON.parse(text) as ReturnType<typeof config>).providers["llm-gateway"]?.models ?? {}) : [];
    };
    expect(await create("itgw_1", {})).toEqual(["m1", "m2"]);
    expect(await create("itgw_2", { member: "u1" })).toEqual(["m2"]);
    expect(await create("itgw_3", { budget: { ...budget(1), models: ["m1"] } })).toEqual(["m1"]);
    expect(await create("itgw_4", { member: "u1", budget: { ...budget(1), models: ["m1"] } })).toEqual([]);
  });

  it("says what is missing instead of half a configuration", async () => {
    team.callable_models = [];
    show();
    await screen.findByText(/No model can be called yet/);
    cleanup();
    team = { ...team, callable_models: [callable("m1")], base_url: undefined };
    show();
    await screen.findByText(/address of the gateway is not set/);
  });

  it("is a link to send to the members, once they may create keys", async () => {
    show();
    await screen.findByText("Members");
    expect(screen.queryByRole("button", { name: "copy the link to send them" })).toBeNull();
    team.member_keys = true;
    await reread();
    const writeText = vi.fn(async () => {});
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
    await press("copy the link to send them");
    await waitFor(() => expect(writeText).toHaveBeenCalledWith(`${window.location.origin}${studioBase()}/account?tab=gateway`));
  });
});

describe("a secret the browser does not copy", () => {
  it("says to copy it by hand, before it is gone", async () => {
    show();
    await press("New key");
    type("Name", "docs");
    onWrite = () => ({ key: key("k9"), secret: "itgw_x" });
    await press("Create the key");
    await screen.findByText("itgw_x");
    const writeText = vi.fn().mockRejectedValueOnce(new DOMException("denied", "NotAllowedError")).mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
    await press("copy the key");
    await screen.findByText(/copy it by hand before you close this/);
    await press("copy the key");
    await waitFor(() => expect(screen.queryByText(/copy it by hand/)).toBeNull());
  });
});

describe("the list of keys", () => {
  it("goes page by page, and keeps the ended ones aside", async () => {
    pages = {
      "": { keys: [key("old", { state: "revoked" })], next: "old" },
      old: { keys: [key("late", { created_at: "2026-12-20T00:00:00Z" }), key("early")] },
    };
    show();
    await press("More keys");
    await screen.findByText("late");
    expect(screen.queryByText("old")).toBeNull();
    expect(screen.queryByText(/No key yet/)).toBeNull();
    const text = document.body.textContent ?? "";
    expect(text.indexOf("late")).toBeLessThan(text.indexOf("early"));
    fireEvent.click(screen.getByRole("checkbox", { name: "Show the revoked and expired ones" }));
    const row = (await screen.findByText("old")).closest("li");
    expect(row && within(row).queryAllByRole("button")).toEqual([]);
  });
});

describe("a key that ends under somebody's eyes", () => {
  it.each([
    ["Edit ci", "Save"],
    ["Rotate ci", "Get a new secret"],
    ["Limits of ci", "Save limits"],
    ["Top up ci", "Set the top-up"],
  ])("keeps the form of %s, which says why it was refused", async (open, submit) => {
    show();
    await press(open);
    if (open === "Top up ci") type("Extra for this period, in total (€)", "5");
    onWrite = () => {
      pages[""] = { keys: [key("ci", { rev: 2, state: "revoked" })] };
      throw new ApiError(409, "API error 409", "gateway_key_revoked");
    };
    await press(submit);
    await screen.findByText("This key is revoked. Nothing can be changed any more.");
    expect((screen.getByRole("button", { name: submit }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryByRole("button", { name: "Start again from it" })).toBeNull();
    await press("Cancel");
    // It stays in the list too, without anything left to press.
    const row = screen.getByText("ci").closest("li");
    expect(row && within(row).getByText("Revoked")).toBeTruthy();
    expect(row && within(row).queryAllByRole("button")).toEqual([]);
  });
});

describe("a key of a page further", () => {
  it("stays on the screen when it ends as another page brings it", async () => {
    pages = { "": { keys: [key("first"), key("moved")], next: "moved" }, moved: { keys: [key("last")] } };
    show();
    await press("More keys");
    await screen.findByText("last");
    pages = {
      "": { keys: [key("new"), key("first")], next: "first" },
      first: { keys: [key("moved", { rev: 2, state: "revoked" }), key("never-seen", { state: "revoked" }), key("last")] },
    };
    await reread();
    await screen.findByText("new");
    const row = (await screen.findByText("moved")).closest("li");
    expect(row && within(row).getByText("Revoked")).toBeTruthy();
    expect(screen.queryByText("never-seen")).toBeNull();
  });
});

describe("a disabled key", () => {
  it("gets no other secret, which no call could use", async () => {
    pages[""] = { keys: [key("ci", { state: "disabled" })] };
    show();
    await screen.findByText("Its team changed organization. Create another key.");
    expect(screen.queryByRole("button", { name: "Rotate ci" })).toBeNull();
    expect(screen.getByRole("button", { name: "Revoke ci" })).toBeTruthy();
  });

  it("gets none from a rotation that was open already", async () => {
    show();
    await press("Rotate ci");
    pages[""] = { keys: [key("ci", { rev: 2, state: "disabled" })] };
    await reread();
    await within(await screen.findByRole("dialog")).findByText("Its team changed organization. Create another key.");
    expect((screen.getByRole("button", { name: "Get a new secret" }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryByRole("button", { name: "Start again from it" })).toBeNull();
  });
});

describe("a list that could not be read again", () => {
  it("says that it may be old", async () => {
    show();
    await screen.findByText("ci");
    expect(screen.queryByText(/may be old/)).toBeNull();
    pages = {};
    await reread();
    await screen.findByText("The keys could not be read. What you see may be old.");
    expect(screen.getByText("ci")).toBeTruthy();
  });
});

describe("a team without access", () => {
  it("is told who gives it", async () => {
    team.budget = { rev: 0, state: "unopened", limits: {}, models: [], windows: [] };
    show();
    await screen.findByText("Not open to this team");
    expect(screen.queryByRole("button", { name: "New key" })).toBeNull();
  });

  it("is told what refuses above it", async () => {
    team.above = { platform: "open", org: "paused" };
    show();
    await screen.findByText("The organization is paused.");
    expect(screen.getByText("No call goes through now")).toBeTruthy();
    team.above = { platform: "open", org: "exhausted" };
    await reread();
    await screen.findByText("The organization has nothing left to spend for now.");
    expect(screen.getByText("Only free calls go through now")).toBeTruthy();
    team.above = { platform: "paused", org: "exhausted" };
    await reread();
    await screen.findByText("No call goes through now");
  });
});

describe("the page of a member", () => {
  it.each([
    [["removed"], "An administrator of the team opens it again."],
    [["account"], "It opens again by itself once your account, the team and the organization are active."],
    [["account", "removed"], "An administrator of the team opens it again, once your account, the team and the organization are active."],
    [["inactive", "paused"], "An administrator of the team opens it again, once your account, the team and the organization are active."],
  ])("says who opens again an access closed by %s", async (stops, who) => {
    const closed: GatewayBudget = { ...budget(7), state: "closed", stops: stops.map((stop) => ({ stop, at: "2026-12-30T10:00:00Z" })) };
    team.members = [{ user_id: "u1", name: "Lucas", email: "lucas@example.org", budget: closed }];
    show(<GatewayPanel />);
    await screen.findByText((text) => text.endsWith(who));
  });

  it.each([
    [{ month: 50e6 }, "Your first key comes with €50.00 per month."],
    [{}, "Your first key comes without a limit of your own."],
  ])("says what a first key comes with: %o", async (limits, said) => {
    team.members = [{ user_id: "u1", name: "Lucas", budget: { rev: 0, state: "unopened", limits, models: [], windows: [] } }];
    show(<GatewayPanel />);
    await screen.findByText(said);
    expect(screen.queryByText(/spent this month/)).toBeNull();
  });

  it("shows what they used themselves once they ask", async () => {
    show(<GatewayPanel />);
    await press("Show");
    await screen.findByRole("group", { name: "Spent €4.00" });
    await press("Hide");
    expect(screen.queryByRole("group", { name: "Spent €4.00" })).toBeNull();
  });

  it("offers a key only where the team lets them, and no budget to change", async () => {
    show(<GatewayPanel />);
    await screen.findByText(/does not let its members create keys/);
    expect(screen.queryByRole("button", { name: "New key" })).toBeNull();
    for (const name of ["Limits of ci", "Pause ci", "Top up ci", "Edit ci"]) expect(screen.queryByRole("button", { name })).toBeNull();
    expect(screen.getByRole("button", { name: "Rotate ci" })).toBeTruthy();
    cleanup();

    team.member_keys = true;
    show(<GatewayPanel />);
    await press("New key");
    expect(screen.queryByRole("radio", { name: "A bot" })).toBeNull();
    expect(screen.queryByLabelText("Monthly (€)")).toBeNull();
    type("Tool", "opencode");
    expect((screen.getByLabelText("Name") as HTMLInputElement).value).toBe("team/lucas/opencode");
    type("Name", "laptop");
    onWrite = () => ({ key: key("k9"), secret: "itgw_x" });
    await press("Create the key");
    await screen.findByText("itgw_x");
    // Said, or the key of who also administers the team would be the team's.
    expect(writes[0]?.body).toEqual({ request: expect.any(String), name: "laptop", member: "u1" });
  });
});
