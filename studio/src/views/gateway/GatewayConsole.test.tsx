// @vitest-environment jsdom
// The gateway for who administers all of it, over a server that answers like the
// real one.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactElement } from "react";

import { ApiError, apiRequest } from "@/api/client";
import type { GatewayBudget } from "@/api/llmGateway";
import type { GatewayCatalog, GatewayModel, GatewayOrg, GatewayPlatform } from "@/api/llmGatewayPlatform";

const superAdmin = { id: "root", is_super_admin: true, gateway_admin: false };
const me = vi.hoisted(() => ({ user: {} as object, orgs: [{ org_id: "o9", org_name: "Mine" }] }));
const allOrgs = vi.hoisted(() => vi.fn());
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => me }));
vi.mock("@/api/adminRuns", () => ({ listAdminOrgs: allOrgs }));
vi.mock("@/components/shared/useHeaderSlot", () => ({ useHeaderSlot: () => {} }));
vi.mock("@/store/serverInfo", () => ({
  useServerInfoStore: (read: (s: { info: { llm_gateway_enabled: boolean } }) => unknown) => read({ info: { llm_gateway_enabled: true } }),
}));
vi.mock("@/api/client", async () => ({
  ...(await vi.importActual<typeof import("@/api/client")>("@/api/client")),
  apiRequest: vi.fn(),
}));

import GatewayConsole from "./GatewayConsole";
import GatewayPage from "./GatewayPage";
import OrgGatewayTab from "@/views/orgs/OrgGatewayTab";
import { GatewayRole } from "@/views/admin/users/GatewayRole";

const budget = (rev: number, limit?: number): GatewayBudget => ({
  rev, state: rev === 0 ? "unopened" : "open", limits: limit === undefined ? {} : { month: limit }, models: [], quotas: [],
  windows: rev === 0 ? [] : [{ period: "month", window: "m202612", spent: 0, held: 0, top_up: 0, ...(limit === undefined ? {} : { limit, available: limit }) }],
});
const model = (over: Partial<GatewayModel> = {}): GatewayModel => ({
  name: "deep", rev: 5, enabled: false, provider: "scw", upstream: "deep-v4", window: 4000, max_output: 1000, output_field: "max_tokens", efforts: [],
  images: false, allowance_base: 0, allowance_per_item: 0, input_price: 400_000, cached_price: 40_000, output_price: 900_000, lacks: [], ...over,
});

const NOTHING = { calls: 0, failed_calls: 0, input_tokens: 0, cached_tokens: 0, output_tokens: 0, amount: 0, estimated_calls: 0, estimated_amount: 0, corrected: 0 };
// What was used, by what is asked.
const usage: Record<string, number> = { "/api/gateway/usage?by=org": 3e6, "/api/orgs/o1/gateway/usage?by=team": 2e6, "/api/teams/t2/gateway/usage?by=member": 1e6 };

let platform: Record<string, GatewayPlatform>;
let catalog: GatewayCatalog;
let org: GatewayOrg;
let other: GatewayBudget;
let writes: Array<[string, string, Record<string, unknown>]>;
let onWrite: () => unknown;

beforeEach(() => {
  me.user = superAdmin;
  allOrgs.mockReset().mockResolvedValue([{ id: "o1", name: "Fabrique" }, { id: "o2", name: "Egapro" }]);
  platform = { "": { budget: budget(3, 500e6), orgs: [{ org_id: "o1", name: "Fabrique", budget: budget(2, 100e6) }] } };
  catalog = {
    providers: [{ id: "scw", rev: 4, name: "Scaleway", base_url: "https://api.example.org/v1", key_last4: "0042", enabled: true, all_orgs: true, orgs: [], failures_unbilled: false }],
    models: [model()],
    rate: { rev: 1, usd: 1_170_000 },
  };
  org = {
    org_id: "o1", above: { platform: "open" }, budget: budget(2, 100e6), offered_models: ["deep"],
    teams: [{ team_id: "t1", name: "Docs", member_keys: false, budget: budget(0) }, { team_id: "t2", name: "Data", member_keys: true, budget: budget(6, 20e6) }],
  };
  other = budget(0);
  writes = [];
  onWrite = () => catalog;
  vi.mocked(apiRequest).mockImplementation(async (path: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    if (method !== "GET") {
      writes.push([method, path, init?.body ? JSON.parse(String(init.body)) : {}]);
      return onWrite();
    }
    if (path === "/api/gateway/catalog") return structuredClone(catalog);
    if (path === "/api/orgs/o1/gateway") return structuredClone(org);
    if (path === "/api/orgs/o2/gateway") return { ...structuredClone(org), org_id: "o2", teams: [], budget: other };
    if (path === "/api/teams/t2/gateway/keys") return { keys: [] };
    if (path.includes("/usage?")) {
      return { from: "2026-12-01", to: "2026-12-31", today: "2026-12-31", zone: "UTC", by: [], counted_at: "2026-12-31T12:00:00Z", more: 0, lines: [], total: { ...NOTHING, amount: usage[path] ?? -1 } };
    }
    if (path === "/api/teams/t2/gateway") {
      return { team_id: "t2", org_id: "o1", above: org.above, member_keys: true, budget: budget(6, 20e6), member_limits: {}, member_quotas: {}, members: [], offered_models: ["deep"], callable_models: [] };
    }
    if (path.startsWith("/api/gateway")) return structuredClone(platform[new URL(path, "http://x").searchParams.get("after") ?? ""]);
    throw new Error("unexpected " + path);
  });
});
afterEach(() => {
  cleanup();
  window.history.replaceState(null, "", "/");
});

const show = (what: ReactElement = <GatewayConsole />) =>
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>{what}</QueryClientProvider>);
const press = async (name: string) => fireEvent.click(await screen.findByRole("button", { name }));
const type = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
const tab = async (name: string) => {
  const it = await screen.findByRole("tab", { name });
  fireEvent.mouseDown(it);
  fireEvent.click(it);
};
const models = async () => {
  show();
  await tab("Models and providers");
};
// The question a click asks, and its answer.
const answer = async (name: string) => fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name }));

describe("the budgets of the platform", () => {
  it("open the gateway to an organization, at the revision zero", async () => {
    show();
    await press("Another organization, by name or ID…▾");
    // One that has a budget is in the list already.
    await screen.findByText("Egapro");
    expect(screen.queryByRole("option", { name: /Fabrique/ })).toBeNull();
    fireEvent.mouseDown(screen.getByText("Egapro"));
    expect(screen.queryByRole("button", { name: "Pause Egapro" })).toBeNull();
    await press("Give a budget to Egapro");
    type("Monthly (€)", "50");
    onWrite = () => budget(1, 50e6);
    await press("Save limits");
    await waitFor(() => expect(writes).toEqual([["PUT", "/api/gateway/orgs/o2/limits", { rev: 0, limits: { month: 50e6 }, quotas: {}, models: [] }]]));
  });

  it("change the budget an organization of another page has, and do not open it again", async () => {
    other = budget(4, 70e6);
    show();
    await press("Another organization, by name or ID…▾");
    fireEvent.mouseDown(await screen.findByText("Egapro"));
    await press("Limits of Egapro");
    onWrite = () => budget(5, 70e6);
    await press("Save limits");
    await waitFor(() => expect(writes[0]?.[2]).toMatchObject({ rev: 4, limits: { month: 70e6 } }));
  });

  it("say that the organizations could not be listed", async () => {
    allOrgs.mockRejectedValue(new ApiError(503, "API error 503"));
    show();
    await screen.findByText(/The list of the organizations could not be read/);
  });

  it("say that nothing bounds the whole, or that nothing leaves", async () => {
    platform = { "": { budget: budget(1), orgs: [] } };
    show();
    await screen.findByText(/Nothing bounds what the gateway spends as a whole/);
    cleanup();
    platform = { "": { budget: budget(0), orgs: [] } };
    show();
    await screen.findByText(/every call is refused until there is one/);
    expect(screen.getByRole("button", { name: "Give a budget to the whole gateway" })).toBeTruthy();
    expect(screen.queryByText(/Nothing bounds/)).toBeNull();
  });

  it("are all read, a page after the other", async () => {
    platform[""] = { budget: budget(3, 5e6), orgs: [{ org_id: "o1", name: "Fabrique", budget: budget(2, 1e6) }], next: "org:o1" };
    platform["org:o1"] = { budget: budget(3, 5e6), orgs: [{ org_id: "o7", budget: budget(2, 1e6) }] };
    show();
    await screen.findByText("o7");
    expect(screen.queryByText(/Reading the other organizations/)).toBeNull();
  });
});

describe("a gateway that is not ready", () => {
  it("says what is left, until nothing is", async () => {
    platform = { "": { budget: budget(3, 5e6), orgs: [] } };
    show();
    const card = await screen.findByRole("region", { name: "Before the first call" });
    expect(within(card).getByText("Before the first call: 2 of 4 done")).toBeTruthy();
    expect(within(card).getByText("deep is ready: turn it on.")).toBeTruthy();
    await press("A model that serves: open the models and providers");
    await screen.findByRole("button", { name: "New model" });
    cleanup();
    catalog.models = [model({ enabled: true })];
    platform[""] = { budget: budget(3, 5e6), orgs: [{ org_id: "o1", budget: budget(2, 1e6) }] };
    show();
    await screen.findByText("o1");
    expect(screen.queryByRole("region", { name: "Before the first call" })).toBeNull();
  });
});

describe("a model", () => {
  it("is certified for what was read, once somebody agreed to the price", async () => {
    catalog.models = [model({ lacks: ["not_certified"], certification_cost: 1_230_000 })];
    await models();
    expect((await screen.findByRole("button", { name: "Turn deep on" }) as HTMLButtonElement).disabled).toBe(true);
    await press("Certify deep");
    await answer("Cancel");
    expect(writes).toEqual([]);
    await press("Certify deep");
    await answer("Spend up to €1.23");
    await waitFor(() => expect(writes).toEqual([["POST", "/api/gateway/models/certify", { name: "deep", rev: 5, most: 1_230_000 }]]));
  });

  it("that passed is certified again, once somebody knows what it may lose", async () => {
    const at = "2026-12-29T10:00:00Z";
    catalog.models = [
      model({ enabled: true, certified_at: at, certification_cost: 1_230_000 }),
      model({ name: "unpriced", lacks: ["price_missing"], certified_at: at, uncertifiable: "a price is unknown" }),
      model({ name: "never", lacks: ["not_certified"], certification_cost: 1e6 }),
    ];
    await models();
    await press("Certify deep again");
    await screen.findByText(/up to €1\.23 if no call does, .* cannot serve before another one passes/);
    await answer("Spend up to €1.23");
    await waitFor(() => expect(writes).toEqual([["POST", "/api/gateway/models/certify", { name: "deep", rev: 5, most: 1_230_000 }]]));
    expect(screen.queryByRole("button", { name: /^Certify unpriced/ })).toBeNull();
    expect(screen.getByText(/cannot be certified again as it is: a price is unknown/)).toBeTruthy();
    await press("Certify never");
    await screen.findByText(/no budget of the gateway counts them\.$/);
  });

  it("shows its certification as it goes, and reads it again until it ends", async () => {
    const running = { state: "running", current: true, calls: 500, done: 10, spent: 1000, most: 1e6, started_at: "2026-12-30T10:00:00Z" };
    catalog.models = [model({ lacks: ["not_certified"], certification_cost: 1e6, certification: running })];
    await models();
    await screen.findByRole("progressbar", { name: "Certification" });
    expect((screen.getByRole("button", { name: "Certify deep" }) as HTMLButtonElement).disabled).toBe(true);
    catalog.models = [model({ lacks: ["not_certified"], certification_cost: 1e6, certification: { ...running, state: "failed", why: "it counts 3 tokens too few" } })];
    await screen.findByText(/it counts 3 tokens too few/, undefined, { timeout: 8000 });
  });

  it("says what an interrupted certification cost, and forgets a failure once it changed", async () => {
    const last = { state: "interrupted", current: true, calls: 500, done: 40, spent: 210_000, most: 1e6, started_at: "2026-12-30T10:00:00Z" };
    const lacks = { lacks: ["not_certified"], certification_cost: 1e6 };
    catalog.models = [
      model({ name: "cut", ...lacks, certification: last }),
      model({ name: "changed", ...lacks, certification: { ...last, state: "failed", why: "it counts 3 tokens too few", current: false } }),
      model({ name: "cut-then-changed", ...lacks, certification: { ...last, current: false } }),
      model({ name: "again", certified_at: "2026-12-29T10:00:00Z", certification: { ...last, spent: 330_000 } }),
      model({ name: "large", lacks: ["not_certified"], uncertifiable: "a window of 9000000 tokens cannot be proved" }),
    ];
    await models();
    await screen.findByText(/^Certification interrupted\. At the last count, it had made 40 of 500 calls for €0\.21; the provider may bill more/);
    expect(screen.queryByText(/3 tokens too few/)).toBeNull();
    expect(screen.getByText(/Changed since its last certification, which cost €0\.21/)).toBeTruthy();
    // One that is still valid does not hide the run that came after it.
    const again = screen.getByText("again").closest("li");
    expect(again && within(again).getByText(/^Certified /)).toBeTruthy();
    expect(again && within(again).getByText(/Its last certification was interrupted\..* €0\.33/)).toBeTruthy();
    expect(screen.getByText(/Changed since its last certification, which cost at least €0\.21/)).toBeTruthy();
    expect(screen.getByText(/cannot be certified as it is: a window of 9000000 tokens/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Certify large" })).toBeNull();
  });

  it("is put back for the overrun on the screen, and no other", async () => {
    catalog.models = [model({ enabled: true, lacks: ["suspended"], suspended_at: "2026-12-30T10:00:00Z", suspended_by: "a42", suspended_times: 3 })];
    await models();
    await screen.findByText(/It serves nothing: it is suspended/);
    await press("Put deep back in service");
    await answer("Put it back");
    await waitFor(() => expect(writes[0]?.[2]).toEqual({ name: "deep", rev: 5, suspended_by: "a42", suspended_times: 3 }));
  });

  it("that is on changes its prices alone", async () => {
    catalog.models = [model({ enabled: true, certified_at: "2026-12-30T10:00:00Z" })];
    await models();
    await press("Edit deep");
    for (const label of ["Provider", "Context window (tokens)", "Longest answer (tokens)"]) {
      expect((screen.getByLabelText(label) as HTMLInputElement).disabled, label).toBe(true);
    }
    type("Output (€)", "1.10");
    await press("Save the model");
    await waitFor(() => expect(writes[0]?.[2]).toMatchObject({ rev: 5, window: 4000, output_price: 1_100_000 }));
  });

  it("offers less under its name only when somebody says so", async () => {
    await models();
    await press("Edit deep");
    type("Context window (tokens)", "2000");
    onWrite = () => { throw new ApiError(409, "API error 409", "gateway_model_narrower"); };
    await press("Save the model");
    fireEvent.click(await screen.findByRole("checkbox", { name: "Offer less under the same name" }));
    onWrite = () => catalog;
    await press("Save the model");
    await waitFor(() => expect(writes).toHaveLength(2));
    expect(writes.map((w) => w[2].force)).toEqual([undefined, true]);
  });

  it("changed meanwhile is not saved over", async () => {
    await models();
    await press("Edit deep");
    type("Its ID at the provider", "deep-v5");
    onWrite = () => {
      catalog.models = [model({ rev: 6, upstream: "deep-v4.1" })];
      throw new ApiError(409, "API error 409", "gateway_conflict");
    };
    await press("Save the model");
    await screen.findByText("This model changed while you were editing.");
    expect((screen.getByRole("button", { name: "Save the model" }) as HTMLButtonElement).disabled).toBe(true);
    await press("Start again from it");
    expect((screen.getByLabelText("Its ID at the provider") as HTMLInputElement).value).toBe("deep-v4.1");
  });
});

describe("a provider", () => {
  it("is turned off with all that it was, its key unsaid", async () => {
    await models();
    await press("Turn Scaleway off");
    await answer("Turn off");
    await waitFor(() => expect(writes).toEqual([["PUT", "/api/gateway/providers",
      { id: "scw", rev: 4, name: "Scaleway", base_url: "https://api.example.org/v1", enabled: false, all_orgs: true, failures_unbilled: false }]]));
  });
});

describe("a provider's form", () => {
  it("asks before it cuts anybody, and only then", async () => {
    await models();
    await press("Edit Scaleway");
    fireEvent.click(screen.getByRole("checkbox", { name: "On: its models can serve" }));
    await press("Save the provider");
    await screen.findByText("Every model it serves is refused from now on.");
    const cancel = screen.getAllByRole("button", { name: "Cancel" }); // of the form, then of the question
    fireEvent.click(cancel[cancel.length - 1] as HTMLElement);
    expect(writes).toEqual([]);
    fireEvent.click(screen.getByRole("checkbox", { name: "On: its models can serve" }));
    type("Name", "Scaleway Paris");
    await press("Save the provider");
    await waitFor(() => expect(writes[0]?.[2]).toMatchObject({ name: "Scaleway Paris", enabled: true }));
  });
});

describe("the exchange rate", () => {
  it("is written at the revision that was read, and never as zero", async () => {
    await models();
    const save = () => screen.getByRole("button", { name: "Save the rate" }) as HTMLButtonElement;
    await screen.findByLabelText("Dollars for one euro");
    expect(save().disabled).toBe(true);
    type("Dollars for one euro", "0");
    expect(save().disabled).toBe(true);
    type("Dollars for one euro", "1.2");
    await press("Save the rate");
    await waitFor(() => expect(writes).toEqual([["PUT", "/api/gateway/rate", { rev: 1, usd: 1_200_000 }]]));
  });
});

describe("the organization's tab", () => {
  it("opens the gateway to a team, and pauses only one that has it", async () => {
    show(<OrgGatewayTab orgID="o1" />);
    await screen.findByRole("button", { name: "Pause Data" });
    expect(screen.queryByRole("button", { name: "Pause Docs" })).toBeNull();
    await press("Give a budget to Docs");
    type("Monthly (€)", "10");
    onWrite = () => budget(1, 10e6);
    await press("Save limits");
    await waitFor(() => expect(writes).toEqual([["PUT", "/api/orgs/o1/gateway/teams/t1/limits", { rev: 0, limits: { month: 10e6 }, quotas: {}, models: [] }]]));
  });
});

describe("who has the gateway's role alone", () => {
  it("goes from the whole down to a team without leaving the page, and back", async () => {
    me.user = { id: "u5", is_super_admin: false, gateway_admin: true };
    allOrgs.mockClear();
    show(<GatewayPage />);
    fireEvent.click(await screen.findByRole("link", { name: "Fabrique" }));
    // The list of every organization answers super-admins alone.
    expect(allOrgs).not.toHaveBeenCalled();
    await screen.findByRole("heading", { name: "LLM gateway of o1" });
    fireEvent.click(await screen.findByRole("link", { name: "Data" }));
    await screen.findByRole("heading", { name: "LLM gateway of Data" });
    expect(window.location.search).toBe("?org=o1&team=t2");
    fireEvent.click(screen.getByRole("link", { name: "Every team" }));
    await screen.findByRole("heading", { name: "Budget of the organization" });
    fireEvent.click(screen.getByRole("link", { name: "The whole gateway" }));
    await screen.findByRole("heading", { name: "Budget of the whole gateway" });
    expect(window.location.search).toBe("");
    // Out of both at once: the next organization does not open on this team.
    fireEvent.click(await screen.findByRole("link", { name: "Fabrique" }));
    fireEvent.click(await screen.findByRole("link", { name: "Data" }));
    fireEvent.click(await screen.findByRole("link", { name: "The whole gateway" }));
    await screen.findByRole("heading", { name: "Budget of the whole gateway" });
    expect(window.location.search).toBe("");
  });
});

describe("what was used", () => {
  it("is shown at each level, for this level", async () => {
    show();
    await tab("Usage");
    await screen.findByRole("group", { name: "Spent €3.00" });
    expect(screen.queryByRole("heading", { name: "Budget of the whole gateway" })).toBeNull();
    await tab("Budgets");
    fireEvent.click(await screen.findByRole("link", { name: "Fabrique" }));
    await tab("Usage");
    await screen.findByRole("group", { name: "Spent €2.00" });
    await tab("Budgets");
    fireEvent.click(await screen.findByRole("link", { name: "Data" }));
    await tab("Usage");
    await screen.findByRole("group", { name: "Spent €1.00" });
    await tab("Budgets and keys");
    await screen.findByRole("heading", { name: "Budget of the team" });
  });
});

describe("a model that is suspended", () => {
  it("is said beside the budgets, and leads to the models", async () => {
    const at = { suspended_at: "2026-12-30T10:00:00Z", suspended_by: "a1", suspended_times: 1 };
    catalog.models = [model({ enabled: true, ...at }), model({ name: "wide", enabled: true, ...at }), model({ name: "off", ...at }), model({ name: "well", enabled: true })];
    show();
    await screen.findByText(/^deep, wide are suspended, whatever the budgets have left/);
    await press("See the models");
    await screen.findByText("well");
    expect(screen.queryByText(/whatever the budgets have left/)).toBeNull();
    cleanup();
    catalog.models = [model({ enabled: true })];
    show();
    await screen.findByRole("heading", { name: "Budget of the whole gateway" });
    expect(screen.queryByText(/suspended/)).toBeNull();
  });
});

describe("somebody without the role", () => {
  it("reads nothing of the gateway", async () => {
    me.user = { id: "u6", is_super_admin: false, gateway_admin: false };
    vi.mocked(apiRequest).mockClear();
    show(<GatewayPage />);
    await screen.findByText(/Only an administrator of the LLM gateway sees this page/);
    expect(apiRequest).not.toHaveBeenCalled();
    expect(allOrgs).not.toHaveBeenCalled();
  });
});

describe("the role", () => {
  it("is given after a question, over one organization or everywhere, and taken at once", async () => {
    const user = { id: "u1", email: "lucas@example.org", status: "active", is_super_admin: false, gateway_admin: true };
    const detail = { user, has_password: true, teams: [], sso_links: [], orgs: [{ org_id: "o1", org_name: "Fabrique", role: "member" as const }] };
    const ask = vi.fn(async () => false);
    const run = async (fn: () => Promise<unknown>) => fn();
    show(<GatewayRole detail={detail as never} busy={false} run={run} confirm={ask} />);
    const one = screen.getByRole("checkbox", { name: "Shares the budget of Fabrique between its teams" });
    fireEvent.click(one);
    await waitFor(() => expect(ask).toHaveBeenCalledTimes(1));
    expect(writes).toEqual([]);
    ask.mockResolvedValue(true);
    fireEvent.click(one);
    await waitFor(() => expect(writes).toEqual([["PUT", "/api/admin/users/u1/gateway-admin?org_id=o1", {}]]));
    fireEvent.click(screen.getByRole("checkbox", { name: /Administers the whole gateway/ }));
    await waitFor(() => expect(writes[1]).toEqual(["DELETE", "/api/admin/users/u1/gateway-admin", {}]));
    expect(ask).toHaveBeenCalledTimes(2);
  });
});
