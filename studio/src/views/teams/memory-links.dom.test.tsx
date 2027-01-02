// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { Route, Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";
import { apiRequest, publishExplicitTeam } from "@/api/client";
import { memoryDocumentURL } from "@/api/memory";
import { signInReturnTo, signInURL } from "@/auth/returnTo";
import { routeTitleFor } from "@/lib/routeTitles";
import MemoryDocumentPage from "./MemoryDocumentPage";
import MemoryTab from "./tabs/MemoryTab";

const { download, fetchBots } = vi.hoisted(() => ({ download: vi.fn(), fetchBots: vi.fn() }));
vi.mock("@/lib/download", () => ({ downloadBlob: download }));
vi.mock("@/auth/AuthContext", () => ({
  useAuth: () => ({ activeTeamID: "b", orgs: [{ org_name: "Example", teams: [{ team_id: "a", team_name: "Team A", role: "viewer" }] }] }),
}));
vi.mock("@/store/bots", () => {
  const store = { fetch: fetchBots, bots: [{ name: "stale-team-a" }] };
  return { useBotsStore: (select: (s: typeof store) => unknown) => select(store) };
});

vi.mock("@/components/ui/Combobox", () => ({
  Combobox: ({ options }: { options: { value: string }[] }) =>
    <ul>{options.map(({ value }) => <li key={value}>{value}</li>)}</ul>,
}));

const ref = { name: "notes", visibility: "org" } as const;
const path = "/teams/a/memory/notes/start/index.md";

function open(location = path) {
  const router = memoryLocation({ path: location });
  render(<Router hook={router.hook}><Route path="/teams/:id/memory/:space/*" component={MemoryDocumentPage} /></Router>);
  return router;
}

afterEach(() => {
  cleanup();
  publishExplicitTeam(null);
  vi.unstubAllGlobals();
});

it("preserves the team, space and nested path through sign-in", () => {
  const link = memoryDocumentURL("a", ref, "start/index.md") ?? "";
  expect(link).toBe(window.location.origin + "/studio" + path);
  const login = new URL(signInURL(new URL(link).pathname), window.location.origin);
  expect(signInReturnTo(login)).toBe("/studio" + path);
  expect(routeTitleFor(path)?.title).toBe("Shared memory document");
  expect(routeTitleFor("/teams/a")?.title).toBe("Team");
  for (const invalid of ["../doc", "a//b", "a/..", "%2f", "index.md?user=someone"]) {
    expect(memoryDocumentURL("a", ref, invalid)).toBeNull();
  }
  expect(memoryDocumentURL("", ref, "index.md")).toBeNull();
  expect(memoryDocumentURL("a", { ...ref, visibility: "user" }, "index.md")).toBeNull();
  expect(memoryDocumentURL("a", { ...ref, project: "p" }, "index.md")).toBeNull();
});

it("addresses only the requested team and renders the Markdown as inert text", async () => {
  publishExplicitTeam("b");
  const calls: string[] = [];
  vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
    calls.push(new Headers(init?.headers).get("X-Iterion-Team") ?? "");
    if (url === "/api/probe") return Response.json({});
    expect(init?.cache).toBe("no-store");
    expect(url).toBe("/api/memory/doc?name=notes&visibility=org&path=start%2Findex.md");
    return new Response("<img src=x>");
  }));
  open();
  expect((await screen.findByText("<img src=x>")).tagName).toBe("PRE");
  expect(screen.queryByRole("img")).toBeNull();
  await apiRequest("/api/probe");
  expect(calls).toEqual(["a", "b"]);
});

it.each([403, 404])("never falls back to the active team on HTTP %d", async (status) => {
  publishExplicitTeam("b");
  const mock = vi.fn(async () => Response.json({ error: "server detail" }, { status }));
  vi.stubGlobal("fetch", mock);
  open();
  await screen.findByText(status === 403 ? /cannot read/ : /was not found/);
  expect(mock).toHaveBeenCalledTimes(1);
  expect(screen.queryByText(/server detail/)).toBeNull();
});

it("discards previous results when navigating between team links", async () => {
  let finish!: (r: Response) => void;
  vi.stubGlobal("fetch", vi.fn()
    .mockResolvedValueOnce(new Response("First"))
    .mockImplementationOnce(() => new Promise<Response>(resolve => { finish = resolve; }))
    .mockResolvedValueOnce(new Response("Last")));
  const router = open();
  await screen.findByText("First");
  act(() => router.navigate("/teams/b/memory/notes/index.md"));
  expect(screen.queryByText("First")).toBeNull();
  act(() => router.navigate("/teams/c/memory/notes/index.md"));
  await screen.findByText("Last");
  await act(async () => finish(new Response("Late")));
  expect(screen.queryByText("Late")).toBeNull();
  expect(screen.getByText("Last")).toBeTruthy();
});

it("binds listing, preview, export and copy to the displayed team and loaded space", async () => {
  publishExplicitTeam("b");
  const calls: string[] = [];
  const copy = vi.fn().mockResolvedValue(undefined);
  const previous = Object.getOwnPropertyDescriptor(navigator, "clipboard");
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: copy } });
  vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
    const target = new URL(url, window.location.origin);
    expect(target.searchParams.get("name")).toBe("default");
    expect(new Headers(init?.headers).get("X-Iterion-Team")).toBe("a");
    calls.push(target.pathname);
    if (target.pathname.endsWith("/docs")) return Response.json({ documents: [{ path: "index.md", size: 2 }] });
    if (target.pathname.endsWith("/usage")) return Response.json({ used_bytes: 2, quota_bytes: 9 });
    return new Response("OK");
  }));
  try {
    render(<MemoryTab teamID="a" />);
    const row = await screen.findByText("index.md");
    fireEvent.change(screen.getByPlaceholderText("default"), { target: { value: "next" } });
    fireEvent.click(row);
    await screen.findByText("OK");
    fireEvent.click(screen.getByRole("button", { name: /Copy team link/ }));
    await waitFor(() => expect(copy).toHaveBeenCalledWith(window.location.origin + "/studio/teams/a/memory/default/index.md"));
    fireEvent.click(screen.getByRole("button", { name: /Export space/ }));
    await waitFor(() => expect(download).toHaveBeenCalledWith(
      expect.objectContaining({ size: 2 }), "memory-export.tar.gz",
    ));
    expect(calls.sort()).toEqual(["/api/memory/doc", "/api/memory/docs", "/api/memory/export", "/api/memory/usage"]);
  } finally {
    if (previous) Object.defineProperty(navigator, "clipboard", previous);
    else Reflect.deleteProperty(navigator, "clipboard");
  }
});

it("does not fetch another team's bots or retain a hidden bot qualifier", async () => {
  fetchBots.mockClear();
  const mock = vi.fn(async (url: string) => url.includes("/docs?")
    ? Response.json({ documents: [{ path: "guide.md", size: 2 }] })
    : Response.json({ used_bytes: 2, quota_bytes: 9 }));
  vi.stubGlobal("fetch", mock);
  render(<MemoryTab teamID="a" />);
  await screen.findByText("guide.md");
  expect(fetchBots).not.toHaveBeenCalled();
  const select = screen.getByLabelText("Visibility");
  fireEvent.change(select, { target: { value: "bot" } });
  fireEvent.change(screen.getByPlaceholderText("Pick or type a bot id"), { target: { value: "helper" } });
  fireEvent.change(select, { target: { value: "org" } });
  fireEvent.click(screen.getByRole("button", { name: "Load" }));
  await screen.findByText("guide.md");
  expect(mock.mock.calls).toHaveLength(4);
  expect(mock.mock.calls.every(([url]) => !url.includes("bot="))).toBe(true);
});

it("keeps the end of a long document in a scrollable reader", async () => {
  const long = "first line\n".repeat(200) + "last line";
  vi.stubGlobal("fetch", vi.fn(async () => new Response(long)));
  open();
  const last = await screen.findByText(/last line/);
  expect(last.closest("article")?.classList.contains("overflow-auto")).toBe(true);
  expect(last.closest("article")?.classList.contains("h-full")).toBe(true);
});

it("ignores an earlier team's cached bots after a team switch", async () => {
  const teams: (string | null)[] = [];
  vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
    if (url === "/api/v1/bots") {
      teams.push(new Headers(init?.headers).get("X-Iterion-Team"));
      return Response.json({ bots: [{ name: "bot-b" }] });
    }
    return url.includes("/docs?")
      ? Response.json({ documents: [{ path: "guide.md", size: 2 }] })
      : Response.json({ used_bytes: 2, quota_bytes: 9 });
  }));
  publishExplicitTeam("a");
  render(<MemoryTab teamID="b" />);
  await screen.findByText("guide.md");
  expect(teams).toEqual([]);
  fireEvent.change(screen.getByLabelText("Visibility"), { target: { value: "bot" } });
  expect(screen.queryByText("stale-team-a")).toBeNull();
  await screen.findByText("bot-b");
  expect(teams).toEqual(["b"]);
});

it("never offers a pane-local address as a share link", async () => {
  vi.stubGlobal("__ITERION_SCOPE__", "/x/local");
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    if (url.includes("/docs?")) return Response.json({ documents: [{ path: "guide.md", size: 2 }] });
    if (url.includes("/usage?")) return Response.json({ used_bytes: 2, quota_bytes: 9 });
    return new Response("Workspace body");
  }));
  render(<MemoryTab teamID="a" />);
  fireEvent.click(await screen.findByText("guide.md"));
  await screen.findByText("Workspace body");
  expect(screen.queryByRole("button", { name: /Copy team link/ })).toBeNull();
});

it.each(["bot", "project"])("requires a project before browsing %s memory", async visibility => {
  const calls: string[] = [];
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    calls.push(url);
    return url.includes("/docs?")
      ? Response.json({ documents: [{ path: "guide.md", size: 2 }] })
      : Response.json({ used_bytes: 2, quota_bytes: 9 });
  }));
  render(<MemoryTab teamID="a" />);
  await screen.findByText("guide.md");
  fireEvent.change(screen.getByLabelText("Visibility"), { target: { value: visibility } });
  if (visibility === "bot") {
    fireEvent.change(screen.getByPlaceholderText("Pick or type a bot id"), { target: { value: "helper" } });
  }
  fireEvent.click(screen.getByRole("button", { name: "Load" }));
  expect(calls).toHaveLength(2);
  fireEvent.change(screen.getByLabelText("Project (required)"), { target: { value: "sample" } });
  fireEvent.click(screen.getByRole("button", { name: "Load" }));
  await screen.findByText("guide.md");
  expect(calls).toHaveLength(4);
  for (const url of calls.slice(2)) {
    const query = new URL(url, window.location.origin).searchParams;
    expect(query.get("project")).toEqual("sample");
    expect(query.get("bot")).toEqual(visibility === "bot" ? "helper" : null);
  }
});
