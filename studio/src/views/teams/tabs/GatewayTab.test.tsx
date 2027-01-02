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
  ({ rev, state: "open", limits: { month: limit }, models: [], quotas: [], windows: [month(limit, spent)] });
const key = (id: string, over: Partial<GatewayKey> = {}): GatewayKey =>
  ({ id, rev: 1, name: id, last4: "abcd", state: "active", created_at: "2026-12-01T00:00:00Z", budget: budget(1), ...over });

const callable = (name: string, images = false): GatewayCallable => ({ name, window: 256000, max_output: 8192, images });

let team: GatewayTeam;
let pages: Record<string, { keys: GatewayKey[]; next?: string }>;
let writes: Array<{ method: string; path: string; body: Record<string, unknown> }>;
let onWrite: (path: string, body: Record<string, unknown>) => unknown;
let client: QueryClient;

beforeEach(() => {
  // What places a menu measures it, which jsdom cannot.
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  me.user = { id: "u1", email: "lucas@example.org" };
  team = {
    team_id: "t", org_id: "o", above: { platform: "open", org: "open" }, member_keys: false, budget: budget(3, 100e6, 12.5e6),
    members: [{ user_id: "u1", name: "Lucas", email: "lucas@example.org", budget: budget(7, 30e6) }], offered_models: ["m1", "m2"],
    name: "Équipe Démo", member_limits: {}, member_quotas: {}, callable_models: [callable("m1"), callable("m2", true)],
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
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function show(what = <GatewayTab teamID="t" />) {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const within = (node: ReactElement) => <QueryClientProvider client={client}>{node}</QueryClientProvider>;
  const { rerender } = render(within(what));
  return (next: ReactElement) => rerender(within(next));
}
const reread = () => act(() => client.invalidateQueries());
const press = async (name: string) => fireEvent.click(await screen.findByRole("button", { name }));
const openMenu = async (name: string) => fireEvent.keyDown(await screen.findByRole("button", { name: `More actions on ${name}` }), { key: "Enter" });
const pick = async (name: string, item: string) => {
  await openMenu(name);
  fireEvent.click(await screen.findByRole("menuitem", { name: item }));
  await screen.findByRole("dialog");
};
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
      ["/api/teams/t/gateway/members/u1/limits", { rev, limits: { month: 50e6 }, quotas: {}, models: [] }]));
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
    expect(screen.getByText(/€30\.00 \+ €12\.00 = €42\.00 until .* It replaces the €5\.00 there is\. Available then: €42\.00\.$/)).toBeTruthy();
    await press("Set the top-up");
    await waitFor(() => expect(writes[0]?.body).toEqual({ rev: 7, period: "month", window: "m202612", amount: 12e6 }));
  });
});

describe("the money of a budget", () => {
  const amounts = (name: string) => [...(screen.getByRole("heading", { name }).closest("[class*=rounded]") ?? document.body).querySelectorAll("dl > div")].map((d) => d.textContent);

  it("is what was spent, what calls hold, and what is left", async () => {
    team.budget = { ...budget(3, 100e6, 12.5e6), windows: [{ ...month(100e6, 12.5e6), held: 2e6, available: 85.5e6 }] };
    show();
    await screen.findByText("Budget of the team");
    expect(amounts("Budget of the team")).toEqual(["Spent€12.50", "Reserved€2.00", "Available€85.50"]);
    expect(screen.getByText(/What they do not use comes back/)).toBeTruthy();
  });

  it("is still there under a limit of zero", async () => {
    team.budget = { ...budget(3, 0, 12.5e6), windows: [{ ...month(0, 12.5e6), available: 0 }] };
    show();
    await screen.findByText("No spending allowed");
    expect(amounts("Budget of the team")).toEqual(["Spent€12.50", "Reserved€0.00", "Available€0.00"]);
  });

  it("is compared by the month in a list, whatever the limit that is the nearest", async () => {
    const day = { ...month(3e6, 1e6), period: "day", window: "d20261231" };
    pages[""] = { keys: [key("ci", { budget: { ...budget(1), windows: [day, month(100e6, 40e6)] } })] };
    show();
    const row = (await screen.findByText("ci")).closest("li");
    expect(row && within(row).getByText("€40.00")).toBeTruthy();
    expect(row && within(row).getByText("€2.00 left")).toBeTruthy();
  });

  it("says what a top-up leaves of a budget that is over its limit", async () => {
    const [m] = team.members;
    if (m) m.budget = { ...budget(7, 10e6), windows: [{ ...month(10e6, 15e6), available: 0 }] };
    show();
    await press("Top up Lucas");
    type("Extra for this period, in total (€)", "3");
    expect(screen.getByText(/Available then: €0\.00\.$/)).toBeTruthy();
    type("Extra for this period, in total (€)", "8");
    expect(screen.getByText(/Available then: €3\.00\.$/)).toBeTruthy();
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
    await pick("ci", "Rotate the secret…");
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
    expect(writes[0]?.body).toEqual({ request: expect.any(String), name: "docs", bot: "revi", limits: {}, quotas: {}, models: [] });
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

describe("the quotas of a budget", () => {
  it("say what a minute admits, and what a day has used", async () => {
    team.budget = { ...team.budget, quotas: [{ quota: "calls_minute", most: 60, made: 60, resets_at: aLiveExpiry() }, { quota: "searches_day", most: 5, made: 3, resets_at: aLiveExpiry() }] };
    show();
    const quotas = await screen.findByRole("list", { name: "Quotas" });
    expect(quotas.textContent).toMatch(/^Calls per minute: 60 at mostWeb searches per day: 3 of 5, starts again .+$/);
  });

  it("say that none is allowed, where nothing starts again", async () => {
    team.budget = { ...team.budget, quotas: [{ quota: "calls_minute", most: 0, made: 0, resets_at: aLiveExpiry() }] };
    show();
    expect((await screen.findByRole("list", { name: "Quotas" })).textContent).toBe("Calls per minute: none allowed");
  });

  it("are in the lists, where a budget without a limit is not a free one", async () => {
    const held = { ...budget(7), limits: {}, windows: [], quotas: [{ quota: "calls_minute", most: 0, made: 0, resets_at: aLiveExpiry() }] };
    team.members = [{ user_id: "u1", name: "Lucas", email: "lucas@example.org", budget: held }];
    show();
    await screen.findByText("At most 0 calls per minute");
    expect(screen.queryByText("No limit of its own")).toBeNull();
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
    expect(writes).toEqual([{ method: "PUT", path: "/api/teams/t/gateway/member-limits", body: { rev: 3, member_limits: { month: 50e6 }, member_quotas: {} } }]);
  });

  it("bounds a number of calls too, which limits no spending", async () => {
    team = { ...team, member_quotas: { calls_minute: 30 } };
    show();
    await screen.findByText(/30 calls per minute, and no limit in euros/);
    await press("Edit the default quota");
    expect((screen.getByLabelText("Calls per minute") as HTMLInputElement).value).toBe("30");
    type("Calls per minute", "");
    type("Web searches per day", "many");
    await press("Save the default quota");
    await screen.findByText(/Web searches per day: write a whole number/);
    expect(writes).toEqual([]);
    type("Web searches per day", "40");
    await press("Save the default quota");
    await waitFor(() => expect(writes[0]?.body).toEqual({ rev: 3, member_limits: {}, member_quotas: { searches_day: 40 } }));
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
    await waitFor(() => expect(writes[0]?.body).toEqual({ rev: 4, member_limits: { day: 2e6 }, member_quotas: {} }));
  });

  it("is what the form of a member without a key starts from", async () => {
    const coming: GatewayBudget = { rev: 0, state: "unopened", limits: { month: 50e6, total: 900e6 }, models: [], quotas: [], windows: [] };
    team.members = [{ user_id: "u1", name: "Lucas", budget: coming }, { user_id: "u2", name: "Emma", budget: { ...coming, limits: {} } }];
    show();
    await screen.findByText("No key yet. Starts with €50.00 per month, €900.00 in total.");
    expect(screen.getByText("No key yet. Starts without a limit of their own.")).toBeTruthy();
    await press("Limits of Lucas");
    type("Daily (€)", "5");
    await press("Save limits");
    await waitFor(() => expect(writes[0]?.body).toEqual({ rev: 0, limits: { day: 5e6, month: 50e6, total: 900e6 }, quotas: {}, models: [] }));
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
  it("is read to its end, and keeps the ended ones aside", async () => {
    pages = {
      "": { keys: [key("old", { state: "revoked" })], next: "old" },
      old: { keys: [key("late", { created_at: "2026-12-20T00:00:00Z" }), key("early")] },
    };
    show();
    await screen.findByText("late");
    expect(screen.queryByText("old")).toBeNull();
    expect(screen.queryByText(/No key yet|Reading the other keys/)).toBeNull();
    const text = document.body.textContent ?? "";
    expect(text.indexOf("late")).toBeLessThan(text.indexOf("early"));
    fireEvent.click(screen.getByRole("checkbox", { name: "Show the revoked and expired ones (1)" }));
    const row = (await screen.findByText("old")).closest("li");
    expect(row && within(row).queryAllByRole("button")).toEqual([]);
  });
});

describe("a long list", () => {
  const people = Array.from({ length: 60 }, (_, i) => ({ user_id: `p${i}`, name: `Person ${i}`, budget: budget(1, 100e6, i * 1e6) }));
  const list = (what: string) => screen.getByLabelText(`Search the ${what}`).closest("section, div[class*=rounded]") ?? document.body;
  const shown = (what: string) => [...list(what).querySelectorAll("li")].map((li) => li.querySelector("span")?.textContent);

  it("has no field to search a handful of rows", async () => {
    show();
    await screen.findByText("Lucas");
    expect(screen.queryByRole("searchbox")).toBeNull();
  });

  it("finds a member, puts the dearest first, and draws the rest on demand", async () => {
    team.members = people;
    show();
    await screen.findByText("Person 0");
    expect(shown("members")).toHaveLength(50);
    fireEvent.click(screen.getByRole("button", { name: "Show 10 more" }));
    expect(shown("members")).toHaveLength(60);
    expect(screen.queryByRole("button", { name: /^Show \d+ more/ })).toBeNull();
    fireEvent.change(screen.getByLabelText("Order of the members"), { target: { value: "1" } });
    expect(shown("members").slice(0, 2)).toEqual(["Person 59", "Person 58"]);
    type("Search the members", "PERSON 42");
    expect(shown("members")).toEqual(["Person 42"]);
    expect(screen.getByText("1 of 60 members")).toBeTruthy();
    type("Search the members", "nobody");
    expect(shown("members")).toEqual([]);
    await press("Clear the search");
    expect(shown("members")).toHaveLength(60);
  });

  it("shows the keys of a member from their line, and counts those that work", async () => {
    pages[""] = { keys: [
      key("laptop", { member: "u1" }), key("phone", { member: "u1" }), key("gone", { member: "u1", state: "revoked" }),
      key("Lucas's bot", { bot: "reviewer" }), key("theirs", { member: "u2" }), key("a"), key("b"),
    ] };
    // Another one has the same name.
    team.members.push({ user_id: "u2", name: "Lucas", email: "other@example.org", budget: budget(1) });
    show();
    await press("Show the 2 keys of Lucas");
    const region = screen.getByRole("region", { name: "Keys" });
    const names = () => [...region.querySelectorAll("li")].map((li) => li.querySelector("span")?.textContent).sort();
    expect(names()).toEqual(["laptop", "phone"]);
    expect(document.activeElement).toBe(region);
    await press("Show every key");
    expect(names()).toHaveLength(6);
    type("Search the keys", "bot REVIEWER");
    expect(names()).toEqual(["Lucas's bot"]);
  });

  it.each([
    ["other keys came before it", () => key("k0", { rev: 2 })],
    ["it ended", () => key("k0", { rev: 2, state: "revoked" })],
  ])("keeps a row with a form open on it, once %s", async (_, now) => {
    const day = (n: number) => ({ created_at: `2026-11-${String(1 + (n % 28)).padStart(2, "0")}T00:00:${String(n % 60).padStart(2, "0")}Z` });
    const others = Array.from({ length: 49 }, (_x, i) => key(`k${i + 1}`, day(i + 1)));
    pages[""] = { keys: [...others, key("k0", { created_at: "2026-10-01T00:00:00Z" })] };
    show();
    await press("Limits of k0");
    type("Monthly (€)", "7");
    pages[""] = { keys: [key("k-new"), key("k-newer"), ...others, { ...now(), created_at: "2026-10-01T00:00:00Z" }] };
    await reread();
    await screen.findByText("k-newer");
    expect((screen.getByLabelText("Monthly (€)") as HTMLInputElement).value).toBe("7");
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(screen.getByText("k0")).toBeTruthy();
    // It goes back to its place once somebody looks for something else.
    type("Search the keys", "k");
    expect(screen.queryByText("k0")).toBeNull();
  });

  it("goes on after a page that failed, once asked", async () => {
    pages = { "": { keys: [key("first")], next: "first" } };
    show();
    await screen.findByText(/The keys could not be read/);
    expect(screen.getByText("first")).toBeTruthy();
    expect(screen.queryByText(/Reading the other keys/)).toBeNull();
    // It is not asked again and again meanwhile.
    const asked = () => vi.mocked(apiRequest).mock.calls.filter(([path]) => path.endsWith("after=first")).length;
    const before = asked();
    await act(() => new Promise((resolve) => setTimeout(resolve, 50)));
    expect([before, asked()]).toEqual([1, 1]);
    pages.first = { keys: [key("last")] };
    await press("Try again");
    await screen.findByText("last");
    expect(screen.queryByText(/could not be read/)).toBeNull();
  });
});

describe("the previous secret of a key", () => {
  it("stops before its time only once that was confirmed", async () => {
    pages[""] = { keys: [key("ci", { former_secret_until: aLiveExpiry() })] };
    show();
    const answer = async (name: string) => fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name }));
    await press("Stop the previous secret of ci now");
    await answer("Cancel");
    expect(writes).toEqual([]);
    await press("Stop the previous secret of ci now");
    await answer("Stop it");
    await waitFor(() => expect(writes[0]?.path).toBe("/api/teams/t/gateway/keys/ci/end-overlap"));
  });
});

describe("a form that the menu opened", () => {
  it("does not open again when the menu is only closed", async () => {
    show();
    await screen.findByRole("button", { name: "Limits of ci" });
    expect(screen.queryByRole("button", { name: "Top up ci" })).toBeNull();
    await pick("ci", "Edit the name or the end…");
    await press("Cancel");
    await openMenu("ci");
    fireEvent.keyDown(await screen.findByRole("menu"), { key: "Escape" });
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("button", { name: "More actions on ci" })));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it.each(["Edit the name or the end…", "Revoke…"])("gives the focus back to the button of the menu: %s", async (item) => {
    show();
    await pick("ci", item);
    const dialog = await screen.findByRole("dialog");
    await waitFor(() => expect(dialog.contains(document.activeElement)).toBe(true));
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("button", { name: "More actions on ci" })));
  });
});

describe("two keys of one name", () => {
  it("are told apart in the buttons and in the forms", async () => {
    pages[""] = { keys: [key("k1", { name: "ci", last4: "aaaa" }), key("k2", { name: "ci", last4: "bbbb" }), key("docs")] };
    show();
    await pick("ci (…bbbb)", "Revoke…");
    await screen.findByText("Revoke ci (…bbbb)?");
    fireEvent.click(screen.getByRole("button", { name: "Revoke" }));
    await waitFor(() => expect(writes[0]?.path).toBe("/api/teams/t/gateway/keys/k2"));
    expect(screen.getByRole("button", { name: "Limits of docs" })).toBeTruthy();
  });
});

describe("the state of a key", () => {
  it.each([
    [{}, ["Active"]],
    [{ budget: { ...budget(1), state: "paused" } }, ["Paused"]],
    [{ state: "disabled", budget: { ...budget(1), state: "paused" } }, ["Disabled"]],
  ])("is one word: %o", async (over, said) => {
    pages[""] = { keys: [key("ci", over)] };
    show();
    const row = (await screen.findByText("ci")).closest("li");
    expect(["Active", "Paused", "Disabled"].filter((s) => row && within(row).queryByText(s))).toEqual(said);
  });
});

describe("a key that ends under somebody's eyes", () => {
  it.each([
    ["Edit the name or the end…", "Save"],
    ["Rotate the secret…", "Get a new secret"],
    ["Limits of ci", "Save limits"],
    ["Top up…", "Set the top-up"],
  ])("keeps the form of %s, which says why it was refused", async (open, submit) => {
    show();
    await (open.endsWith("…") ? pick("ci", open) : press(open));
    if (open === "Top up…") type("Extra for this period, in total (€)", "5");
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
  it("stays on the screen when it ends as another page brings it, for who is in its row", async () => {
    pages = { "": { keys: [key("first"), key("moved")], next: "moved" }, moved: { keys: [key("last")] } };
    show();
    await screen.findByText("last");
    act(() => screen.getByRole("button", { name: "Pause moved" }).focus());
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
    await openMenu("ci");
    expect((await screen.findAllByRole("menuitem")).map((i) => i.textContent)).toEqual(["Top up…", "Edit the name or the end…", "Revoke…"]);
  });

  it("gets none from a rotation that was open already", async () => {
    show();
    await pick("ci", "Rotate the secret…");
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
    team.budget = { rev: 0, state: "unopened", limits: {}, models: [], quotas: [], windows: [] };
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
  it("shows the first keys at once, and the others as they come", async () => {
    let release = () => {};
    const others = new Promise<void>((resolve) => { release = resolve; });
    const real = vi.mocked(apiRequest).getMockImplementation();
    vi.mocked(apiRequest).mockImplementation(async (path: string, init?: RequestInit) => {
      const after = new URL(path, "http://x").searchParams.get("after");
      if (path.startsWith("/api/me/gateway") && after !== null) await others;
      const answer = await real?.(path, init);
      if (!path.startsWith("/api/me/gateway")) return answer;
      const [mine] = (answer as { teams: object[] }).teams;
      return { teams: [after === "ci" ? { ...mine, keys: [key("second")] } : { ...mine, next: "ci" }] };
    });
    show(<GatewayPanel />);
    await screen.findByText("ci");
    expect(screen.getByText("Reading the other keys…")).toBeTruthy();
    expect(screen.queryByText("second")).toBeNull();
    release();
    await screen.findByText("second");
    expect(screen.getByText("ci")).toBeTruthy();
    expect(screen.queryByText("Reading the other keys…")).toBeNull();
  });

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
    team.members = [{ user_id: "u1", name: "Lucas", budget: { rev: 0, state: "unopened", limits, models: [], quotas: [], windows: [] } }];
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
