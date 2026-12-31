// @vitest-environment jsdom
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ShareEditor } from "@/views/configEditorShell/ShareEditor";

afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

for (const unavailable of ["absent", "error"] as const) {
  it(`hides unavailable satellites (${unavailable}) without preventing their reads or the config editor`, async () => {
    const response = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
    const fetcher = vi.fn(async (url: string) => {
      if (url.endsWith("/config")) return response({ config: { note: "Original" }, sha: "rev-1", allowed_paths: ["note"], read_only: false });
      if (url.endsWith("/schedule")) return unavailable === "error" ? response({ error: "Unavailable" }, 503) : response({ exists: false });
      if (url.endsWith("/runs")) return unavailable === "error" ? response({ error: "Unavailable" }, 503) : response({ runs: [] });
      throw new Error(`Unexpected request ${url}`);
    });
    vi.stubGlobal("fetch", fetcher);
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { container } = render(<QueryClientProvider client={client}><ShareEditor teamID="fixture-team" share={{ id: "fixture-share", bot_id: "fixture", label: "Fixture", category: "demo", read_only: false, config_path: "fixture.json" }} /></QueryClientProvider>);
    await screen.findByRole("textbox", { name: "note" });
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(fetcher.mock.calls.some(([url]) => url.endsWith("/schedule"))).toBe(true);
    expect(fetcher.mock.calls.some(([url]) => url.endsWith("/runs"))).toBe(true);
    for (const title of ["Cadence", "Recent activity"]) {
      const summary = [...container.querySelectorAll("summary")].find(el => el.textContent?.trim() === title)!;
      expect(summary.closest("[hidden]")).not.toBeNull();
    }
    expect(screen.getByText("Configuration reference").closest("[hidden]")).toBeNull();
  });
}

for (const lateBy of [0, 100]) {
  it(`reveals satellites when their delayed data arrives and hides activity again when it becomes empty (satellite requests ${lateBy} ms late)`, async () => {
    // The satellites' answers exist before the render: the test resolves them
    // whenever ShareEditor gets round to asking, before or after its editor shows.
    const deferred = () => { let resolve!: (response: Response) => void; const promise = new Promise<Response>(r => { resolve = r; }); return { promise, resolve }; };
    const schedule = deferred();
    const runs = deferred();
    const late = () => new Promise<void>(resolve => setTimeout(resolve, lateBy));
    const response = (body: unknown) => new Response(JSON.stringify(body));
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url.endsWith("/config")) return response({ config: { note: "Original" }, sha: "rev-1", allowed_paths: ["note"], read_only: false });
      if (url.endsWith("/schedule")) { if (lateBy) await late(); return schedule.promise; }
      if (url.endsWith("/runs")) { if (lateBy) await late(); return runs.promise; }
      throw new Error(`Unexpected request ${url}`);
    }));
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const { container } = render(<QueryClientProvider client={client}><ShareEditor teamID="fixture-team" share={{ id: "fixture-share", bot_id: "fixture", label: "Fixture", category: "demo", read_only: false, config_path: "fixture.json" }} /></QueryClientProvider>);
    await screen.findByRole("textbox", { name: "note" });
    const summaries = [...container.querySelectorAll("summary")].filter(el => ["Cadence", "Recent activity"].includes(el.textContent?.trim() || ""));
    expect(summaries).toHaveLength(2);
    for (const summary of summaries) expect(summary.closest("[hidden]")).not.toBeNull();
    schedule.resolve(response({ exists: true, cron: "0 8 * * *" }));
    runs.resolve(response({ runs: [{ status: "finished", created_at: "2026-12-01T10:00:00Z" }] }));
    await waitFor(() => { for (const summary of summaries) expect(summary.closest("[hidden]")).toBeNull(); });
    client.setQueryData(["config-editor-runs", "fixture-team", "fixture-share"], []);
    await waitFor(() => expect(summaries[1]!.closest("[hidden]")).not.toBeNull());
    expect(summaries[0]!.closest("[hidden]")).toBeNull();
  });
}
