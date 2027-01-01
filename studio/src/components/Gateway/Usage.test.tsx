// @vitest-environment jsdom
// Who used the gateway, over a server that answers like the real one: what is asked
// of it, and what each line says.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

import { ApiError, apiRequest } from "@/api/client";
import type { GatewayUsage, GatewayUsageLine, UsageScope } from "@/api/llmGateway";

vi.mock("@/api/client", async () => ({
  ...(await vi.importActual<typeof import("@/api/client")>("@/api/client")),
  apiRequest: vi.fn(),
}));
const saved = vi.hoisted(() => vi.fn());
vi.mock("@/lib/download", () => ({ downloadBlob: saved }));

import { Usage } from "./Usage";
import { cellOf, dayText, daysOf, ordered, waysOf } from "./usageReport";

const sums = { calls: 1, failed_calls: 0, input_tokens: 0, cached_tokens: 0, output_tokens: 0, amount: 0, estimated_calls: 0, estimated_amount: 0, corrected: 0 };
const line = (over: Partial<GatewayUsageLine>): GatewayUsageLine => ({ ...sums, org_id: "o1", team_id: "t1", ...over });

let report: GatewayUsage;
let asked: URL[];
let answer: (url: URL) => unknown;

beforeEach(() => {
  report = {
    from: "2026-12-01", to: "2026-12-31", today: "2026-12-31", zone: "Europe/Paris", by: [], counted_at: "2026-12-31T12:00:00Z", more: 0,
    total: { ...sums, calls: 1234, input_tokens: 2_000_000, cached_tokens: 500_000, output_tokens: 4200, amount: 3_500_000 },
    lines: [line({ user_id: "u1", user_name: "Ada", calls: 1000, failed_calls: 3, amount: 3e6, estimated_calls: 1, estimated_amount: 250_000 }), line({ amount: 500_000 })],
  };
  asked = [];
  answer = () => structuredClone(report);
  saved.mockReset();
  vi.mocked(apiRequest).mockImplementation(async (path: string) => {
    const url = new URL(path, "http://x");
    asked.push(url);
    return answer(url);
  });
});
afterEach(cleanup);

const show = (scope: UsageScope = { level: "team", id: "t1" }) =>
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><Usage scope={scope} /></QueryClientProvider>);
const choose = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
const last = () => { const url = asked[asked.length - 1]; return url ? url.pathname + url.search : ""; };
// The cells of a wide screen: a phone has the calls and the tokens under the name.
const cells = () => screen.getAllByRole("row").slice(1).map((r) => within(r).getAllByRole("cell").map((c) => {
  const wide = c.cloneNode(true) as HTMLElement;
  wide.querySelectorAll(".sm\\:hidden").forEach((e) => e.remove());
  return wide.textContent;
}));

describe("a report of the usage", () => {
  it("is asked at its level, for this month, by what matters there", async () => {
    for (const [scope, want] of [
      [{ level: "platform" }, "/api/gateway/usage?by=org"],
      [{ level: "org", id: "o1" }, "/api/orgs/o1/gateway/usage?by=team"],
      [{ level: "team", id: "t1" }, "/api/teams/t1/gateway/usage?by=member"],
      [{ level: "mine", id: "t1" }, "/api/me/gateway/usage?by=key&team_id=t1"],
    ] as Array<[UsageScope, string]>) {
      show(scope);
      await screen.findByText("Dec 1, 2026 to Dec 31, 2026");
      expect(last()).toBe(want);
      cleanup();
    }
  });

  it("says who, how much, and what is not sure of it", async () => {
    report.total = { ...report.total, estimated_calls: 2, estimated_amount: 1e6, corrected: -250_000 };
    report.certifications = [{ day: "2026-12-30", model: "deep", calls: 500, amount: 1_210_000, ended: true }, { day: "2026-12-31", model: "deep", calls: 9, amount: 10_000, ended: false }];
    report.more = 7;
    show();
    await screen.findByRole("group", { name: "Spent €3.50" });
    expect(cells()).toEqual([
      ["Ada", "€3.00€0.25 estimated", "1,0003 failed", "0", "0"],
      ["Keys of the team and its bots", "€0.50", "1", "0", "0"],
    ]);
    screen.getByText("1,000 calls, 0 tokens in, 0 out");
    expect(screen.getAllByText("€3.00")).toHaveLength(2); // its column, and the phone's
    screen.getByText("Input tokens, 25% cached");
    screen.getByText("2.00M");
    screen.getByText(/^€1\.00 is estimated: nobody said what 2 calls used/);
    screen.getByText(/too late for the budgets that some calls cost €0\.25 less\./);
    screen.getByText(/^Certifying deep cost about €1\.22 more, which no budget counts\. One of them did not end/);
    screen.getByText(/^7 more lines, which cost less, are in the total alone\. The CSV file has them\./);
    cleanup();
    report.more = 49_999;
    show();
    await screen.findByText(/^49,999 more lines, .* too many for a CSV file/);
  });

  it("keeps the day it is when an older answer comes last", async () => {
    let release: (v: unknown) => void = () => {};
    const late = new Promise((resolve) => { release = resolve; });
    answer = (url) => (url.searchParams.get("by") === "member" ? late : { ...structuredClone(report), today: "2027-01-01" });
    show();
    await waitFor(() => expect(asked.length).toBe(1));
    choose("Group by", "model");
    await screen.findByText("Dec 1, 2026 to Dec 31, 2026");
    release(structuredClone(report)); // asked for on the day before
    await late;
    await new Promise((resolve) => setTimeout(resolve, 20));
    choose("Period", "last");
    await waitFor(() => expect(asked.length).toBe(3));
    expect(last()).toBe("/api/teams/t1/gateway/usage?from=2026-12-01&to=2026-12-31&by=model");
    // A clock that was wrong, then put right.
    answer = () => ({ ...structuredClone(report), today: "2026-12-05" });
    choose("Group by", "day");
    await waitFor(() => expect(last()).toBe("/api/teams/t1/gateway/usage?from=2026-11-01&to=2026-11-30&by=day"));
  });

  it("says on a phone whom the second thing belongs to", async () => {
    report.lines = [line({ model: "deep", user_name: "Ada", team_name: "Docs" })];
    show({ level: "platform" });
    await screen.findByText("Dec 1, 2026 to Dec 31, 2026");
    choose("Group by", "model");
    choose("Then by", "member");
    await waitFor(() => expect(cells()[0]?.slice(0, 2)).toEqual(["deep", "AdaDocs"]));
    expect(document.querySelector(".sm\\:hidden")?.textContent).toMatch(/^AdaDocs€0\.00/);
  });

  it("asks for other days in the time of the budgets, whatever the browser's", async () => {
    report.today = "2027-01-01";
    show();
    await screen.findByText("Ada");
    choose("Period", "last");
    await waitFor(() => expect(last()).toBe("/api/teams/t1/gateway/usage?from=2026-12-01&to=2026-12-31&by=member"));
    choose("Period", "week");
    await waitFor(() => expect(last()).toBe("/api/teams/t1/gateway/usage?from=2026-12-26&to=2027-01-01&by=member"));
    choose("Period", "days");
    // From those on the screen.
    expect((screen.getByLabelText("From") as HTMLInputElement).value).toBe("2026-12-01");
    choose("From", "2026-11-05");
    await waitFor(() => expect(last()).toBe("/api/teams/t1/gateway/usage?from=2026-11-05&to=2026-12-31&by=member"));
    const before = asked.length;
    choose("To", "2026-11-04");
    await screen.findByText("The last day is before the first one.");
    choose("To", "");
    expect(screen.queryByText("The last day is before the first one.")).toBeNull();
    expect(asked.length).toBe(before);
    expect((screen.getByRole("button", { name: "Download CSV" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("tells two things apart, and keeps the lines read as they were asked", async () => {
    show();
    await screen.findByText("Ada");
    let release: (v: unknown) => void = () => {};
    answer = () => new Promise((resolve) => { release = resolve; });
    choose("Then by", "model");
    await waitFor(() => expect(last()).toBe("/api/teams/t1/gateway/usage?by=member%2Cmodel"));
    expect(screen.queryByRole("columnheader", { name: "Model" })).toBeNull();
    screen.getByText("Ada");
    expect(document.querySelector("[aria-busy=true] table")).not.toBeNull();
    release({ ...report, lines: [line({ user_name: "Ada", model: "deep" })] });
    await screen.findByRole("columnheader", { name: "Model" });
    expect(cells()[0]?.slice(0, 2)).toEqual(["Ada", "deep"]);
    expect(document.querySelector("[aria-busy=true]")).toBeNull();
    // The same thing twice is once.
    answer = () => structuredClone(report);
    choose("Group by", "model");
    await waitFor(() => expect(last()).toBe("/api/teams/t1/gateway/usage?by=model"));
    expect((screen.getByLabelText("Then by") as HTMLSelectElement).value).toBe("");
  });

  it("is saved whole, for the days on the screen", async () => {
    // This month, on a page that stays open until the next one.
    report = { ...report, from: "2026-11-01", to: "2026-11-30" };
    show({ level: "org", id: "o1" });
    await screen.findByText("Nov 1, 2026 to Nov 30, 2026");
    answer = () => "team,calls\nDocs,1\n";
    fireEvent.click(screen.getByRole("button", { name: "Download CSV" }));
    await waitFor(() => expect(saved).toHaveBeenCalledOnce());
    expect(Object.fromEntries(asked[1]?.searchParams ?? [])).toEqual({ from: "2026-11-01", to: "2026-11-30", by: "team", format: "csv" });
    expect(asked[1]?.pathname).toBe("/api/orgs/o1/gateway/usage");
    const [blob, name] = saved.mock.calls[0] as [Blob, string];
    expect(name).toBe("llm-gateway-usage-2026-11-01-2026-11-30.csv");
    expect(blob.size).toBe(18);
    answer = () => { throw new ApiError(400, "API error 400: 60000 lines, more than the 50000 of a file", "gateway_invalid"); };
    fireEvent.click(screen.getByRole("button", { name: "Download CSV" }));
    await screen.findByText(/60000 lines, more than the 50000 of a file/);
    expect(saved).toHaveBeenCalledOnce();
  });

  it("says that nothing was counted, that nobody used it, and that it was not read", async () => {
    report = { ...report, counted_at: undefined, lines: [], total: { ...sums, calls: 0 } };
    show();
    await screen.findByText(/^Nothing was counted yet\./);
    expect(screen.queryByText("Spent")).toBeNull();
    cleanup();
    report.counted_at = "2026-12-31T12:00:00Z";
    show();
    await screen.findByText("Nobody used the gateway in these days.");
    expect((screen.getByRole("button", { name: "Download CSV" }) as HTMLButtonElement).disabled).toBe(true);
    cleanup();
    answer = () => { throw new ApiError(503, "API error 503", "llm_gateway_unavailable"); };
    show();
    await screen.findByText(/^What was used could not be read\. The gateway did not answer\./);
  });
});

describe("the days of a period", () => {
  it("cross the months and the years", () => {
    const none = { from: "", to: "" };
    expect(daysOf("month", "2026-12-31", none)).toEqual({});
    expect(daysOf("last", "2026-01-31", none)).toEqual({ from: "2025-12-01", to: "2025-12-31" });
    expect(daysOf("last", "2028-03-31", none)).toEqual({ from: "2028-02-01", to: "2028-02-29" });
    expect(daysOf("week", "2026-03-02", none)).toEqual({ from: "2026-02-24", to: "2026-03-02" });
    expect(dayText("2026-12-31")).toBe("Dec 31, 2026");
  });
});

describe("a line", () => {
  const l = line({ org_name: "Fabrique", team_name: "Docs", user_id: "u1", user_name: "Ada", key_id: "k1", key_name: "ada/opencode", key_last4: "wxyz", model: "deep", provider: "scw", day: "2026-12-31" });
  const platform: UsageScope = { level: "platform" };
  const team: UsageScope = { level: "team", id: "t1" };

  it("says where it belongs, when the page does not", () => {
    expect(cellOf("team", l, platform)).toEqual({ name: "Docs", of: "Fabrique" });
    expect(cellOf("team", l, { level: "org", id: "o1" })).toEqual({ name: "Docs", of: undefined });
    expect(cellOf("member", l, platform)).toEqual({ name: "Ada", of: "Docs" });
    expect(cellOf("member", l, { level: "org", id: "o1" })).toEqual({ name: "Ada", of: "Docs" });
    expect(cellOf("member", l, team)).toEqual({ name: "Ada", of: undefined });
    expect(cellOf("key", l, platform)).toEqual({ name: "ada/opencode", of: "Ada, Docs" });
    expect(cellOf("key", l, team)).toEqual({ name: "ada/opencode", of: "Ada" });
    expect(cellOf("key", l, { level: "mine", id: "t1" })).toEqual({ name: "ada/opencode", of: undefined });
    expect(["org", "model", "provider", "day"].map((w) => cellOf(w as "org", l, platform).name)).toEqual(["Fabrique", "deep", "scw", "Dec 31, 2026"]);
  });

  it("says its ID once its name is gone", () => {
    const gone = line({ user_id: "u1", key_id: "k1" });
    expect(cellOf("org", gone, platform).name).toBe("o1");
    expect(cellOf("team", gone, platform)).toEqual({ name: "t1", of: "o1" });
    expect(cellOf("member", gone, team).name).toBe("u1");
    expect(cellOf("key", gone, team)).toEqual({ name: "k1", of: "u1" });
    expect(cellOf("key", { ...gone, key_last4: "wxyz", user_id: undefined, bot: "revi" }, team)).toEqual({ name: "…wxyz", of: "Bot revi" });
    expect(cellOf("key", { ...gone, user_id: undefined }, team).of).toBe("The team");
  });

  it("comes in the order of the days, and else of what it cost", () => {
    const lines = [line({ day: "2026-12-30" }), line({ day: "2026-12-31" }), line({ day: "2026-12-29" })];
    expect(ordered("day", lines).map((x) => x.day)).toEqual(["2026-12-31", "2026-12-30", "2026-12-29"]);
    expect(ordered("model", lines)).toBe(lines);
  });

  it("is told apart by what its level has", () => {
    expect(waysOf(platform)[0]).toBe("org");
    expect(waysOf(team)).not.toContain("team");
    expect(waysOf({ level: "mine", id: "t1" })).toEqual(["key", "model", "day"]);
  });
});
