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
    [auth.sessionLineage, auth.mfaRestricted, auth.mfaRecordsArmed, auth.activeTeamID, auth.orgs.length, auth.activeRole].join("/")}</div>;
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
    return Response.json({ ...identity, session_lineage: "second", restricted: true, mfa_records_armed: true });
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
        ? { ...identity, user: { id: "another" }, session_lineage: "next", restricted: true }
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
