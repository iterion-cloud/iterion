// @vitest-environment jsdom
import { act, cleanup, render, renderHook, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { reconcileSession } from "@/api/actNotices";
import { AuthProvider, useAuth } from "../AuthContext";
import { cancelScheduledRefresh } from "@/api/client";

const identity = {
  user: { id: "account", is_super_admin: true, recovery_pending: true },
  orgs: [{ org_id: "org", teams: [{ team_id: "team" }] }],
  active_team_id: "team", active_role: "admin", session_lineage: "first",
};

function Observer() {
  const auth = useAuth();
  return <div>{auth.status !== "authenticated" ? auth.status :
    [auth.sessionLineage, auth.mfaRestricted, auth.mfaRecordsArmed, auth.activeTeamID, auth.orgs.length, auth.activeRole].join("/") +
      (auth.accountRestricted ? "/account" : "")}</div>;
}

afterEach(() => {
  cancelScheduledRefresh();
  cleanup();
  localStorage.clear();
  vi.unstubAllGlobals();
});

it("freezes a privileged tree synchronously, drops previous generations and restores no team on restriction", async () => {
  const cache = new QueryClient();
  let complete!: (r: Response) => void;
  const late = new Promise<Response>(resolve => { complete = resolve; });
  let calls = 0;
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    if (url.endsWith("/server/info")) return Response.json({ auth_required: true });
    if (!url.endsWith("/auth/me")) throw Error("unrelated fetch");
    if (++calls === 1) return Response.json({ ...identity, mfa_records_armed: false });
    if (calls === 2) return late;
    return Response.json({ ...identity, orgs: [], session_lineage: "second", restricted: true, mfa_records_armed: true });
  }));
  render(<QueryClientProvider client={cache}><AuthProvider><Observer /></AuthProvider></QueryClientProvider>);
  await screen.findByText("first/false/false/team/1/admin");
  cache.setQueryData(["workspace"], "private");
  act(() => reconcileSession());
  expect(screen.getByText("loading")).toBeTruthy();
  act(() => reconcileSession());
  await screen.findByText("second/true/true//0/");
  await act(async () => { complete(Response.json(identity)); });
  expect(screen.getByText("second/true/true//0/")).toBeTruthy();
  expect(cache.getQueryData(["workspace"])).toBeUndefined();
});

it.each(["login", "register"])("reconciles an interrupted successful %s before returning to the workspace", async route => {
  const cache = new QueryClient();
  let requests = 0;
  let profiles = 0;
  vi.stubGlobal("fetch", async (url: string) => {
    if (url.endsWith("/server/info")) return Response.json({ auth_required: true });
    if (url.endsWith("/auth/me")) {
      profiles++;
      return Response.json({ mfa_records_armed: false, ...(requests
        ? { ...identity, orgs: [], user: { id: "another" }, session_lineage: "next", restricted: true }
        : identity) });
    }
    if (!url.endsWith("/auth/" + route)) throw Error("unrelated fetch");
    requests++;
    return new Response("{", { status: 200, headers: { "Content-Type": "application/json" } });
  });
  const { result } = renderHook(useAuth, {
    wrapper: ({ children }) => (
      <QueryClientProvider client={cache}>
        <AuthProvider>{children}<Observer /></AuthProvider>
      </QueryClientProvider>
    ),
  });
  await screen.findByText("first/false/false/team/1/admin");
  cache.setQueryData(["workspace"], "prior");
  await act(async () => {
    const request = route === "login"
      ? result.current.signIn("member@example.test", "synthetic")
      : result.current.signUp({ email: "member@example.test", password: "synthetic", name: "Member" });
    await request.catch(() => undefined);
  });
  expect(requests).toBe(1);
  expect(profiles).toBe(2);
  expect(!!screen.queryByText("next/true/false//0/")).toBe(true);
  expect(cache.getQueryData(["workspace"])).toBeUndefined();
});

it("keeps the workspace a session stands in, and learns once that its account waits", async () => {
  let reads = 0;
  vi.stubGlobal("fetch", async (url: string) => {
    if (url.endsWith("/server/info")) return Response.json({ auth_required: true });
    if (!url.endsWith("/auth/me")) throw Error("unrelated fetch");
    return Response.json({ ...identity, mfa_records_armed: true, account_restricted: ++reads > 1 });
  });
  const seen: string[] = [];
  function Seen() {
    const { status } = useAuth();
    seen.push(status);
    return null;
  }
  const cache = new QueryClient();
  render(<QueryClientProvider client={cache}><AuthProvider><Observer /><Seen /></AuthProvider></QueryClientProvider>);
  await screen.findByText("first/false/true/team/1/admin");
  cache.setQueryData(["workspace"], "open");
  seen.length = 0;
  act(() => reconcileSession("account_restricted"));
  await screen.findByText("first/false/true/team/1/admin/account");
  await act(async () => { reconcileSession("account_restricted"); });
  expect(reads).toBe(2);
  expect(new Set(seen)).toEqual(new Set(["authenticated"]));
  expect(cache.getQueryData(["workspace"])).toBe("open");
});

it("offers a restricted session the teams it can leave for, and opens one", async () => {
  const other = { ...identity, active_team_id: "other", active_org_id: "org" };
  let team = "";
  vi.stubGlobal("fetch", async (url: string) => {
    if (url.endsWith("/server/info")) return Response.json({ auth_required: true });
    if (url.endsWith("/auth/me/team/other")) {
      team = "other";
      return Response.json({ user: identity.user, active_org_id: "org", active_team_id: "other", active_role: "member" });
    }
    if (!url.endsWith("/auth/me")) throw Error("unrelated fetch " + url);
    return Response.json(team ? { ...other, account_restricted: true }
      : { user: identity.user, session_lineage: "first", restricted: true, account_restricted: true, orgs: [{ org_id: "org", teams: [{ team_id: "other" }] }] });
  });
  const { result } = renderHook(useAuth, {
    wrapper: ({ children }) => <QueryClientProvider client={new QueryClient()}><AuthProvider>{children}<Observer /></AuthProvider></QueryClientProvider>,
  });
  await screen.findByText("first/true///1//account");
  await act(async () => { await result.current.selectTeam("other"); });
  await screen.findByText("first/false//other/1/admin/account");
});
