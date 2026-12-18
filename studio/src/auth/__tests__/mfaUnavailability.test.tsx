// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

import { cancelScheduledRefresh, request, SESSION_RENEWED_AT_KEY } from "@/api/client";
import { leaveActContext } from "@/api/actNotices";
import { acceptInvitationLoggedIn } from "@/api/auth";
import { AuthProvider, useAuth } from "@/auth/AuthContext";
import MfaGuidance from "@/components/shared/MfaGuidance";

afterEach(() => {
  cancelScheduledRefresh();
  vi.useRealTimers();
  localStorage.removeItem(SESSION_RENEWED_AT_KEY);
  cleanup();
  vi.unstubAllGlobals();
});

function Probe({ guidance }: { guidance: boolean }) {
  const auth = useAuth();
  return <>
    <output>{[auth.status, auth.user?.id, auth.orgs.length, auth.treeStale, auth.mfaStateUnknown].join("|")}</output>
    <button onClick={() => void auth.reloadIdentity()}>Reload</button>
    <button onClick={() => void auth.selectTeam("t").catch(() => undefined)}>Team</button>
    <button onClick={() => void auth.selectOrg("o").catch(() => undefined)}>Org</button>
    <button onClick={() => void acceptInvitationLoggedIn("fixture").catch(() => undefined)}>Invite</button>
    <button onClick={() => void request("/me/mfa/policy").catch(() => undefined)}>Renew</button>
    <button onClick={() => void request("/teams/t/mfa/policy", { method: "PUT", body: "{}" }).catch(() => undefined)}>Save</button>
    {guidance && auth.status === "authenticated" && <MfaGuidance />}
  </>;
}

const me = "/api/auth/me";
const policy = "/api/me/mfa/policy";
const paused = "identity_unavailable||0|false|true";

function mount(unavailable: string, activeTeam = "t") {
  const calls: string[] = [];
  let refuseOnce = true;
  vi.stubGlobal("fetch", async (path: string) => {
    if (path === "/api/server/info") return Response.json({ auth_required: true, mode: "cloud" });
    calls.push(path);
    if (path === "/api/teams/t/mfa/policy") return Response.json({}, { status: 401 });
    if (path === policy && (unavailable === "/api/auth/refresh" || unavailable === me)) {
      return Response.json({}, { status: 401 });
    }
    // A single unknown decision is enough to close this session's UI. Let
    // every subsequent read succeed so a recursive reconciliation is finite.
    if (path === unavailable && calls.length > 1 && refuseOnce) {
      refuseOnce = false;
      return Response.json({ error_code: "mfa_state_unknown" }, { status: 503 });
    }
    if (path === "/api/auth/refresh") return Response.json({ restricted: false });
    const user = { id: "alice", email: "alice@example.test", status: "active", is_super_admin: false };
    if (path === me) return Response.json({
      user, session_lineage: "one", active_team_id: activeTeam, active_role: "admin",
      orgs: [{ org_id: "o", org_role: "admin", teams: [{ team_id: "t", role: "admin" }] }],
    });
    if (path === policy) return Response.json({ user_id: user.id, lineage: "one", armed: true });
    if (path === me + "/team/t" || path === me + "/org/o") return Response.json({ user, active_team_id: "t", active_role: "admin" });
    throw new Error("Unexpected request");
  });
  render(<QueryClientProvider client={new QueryClient()}>
    <AuthProvider><Probe guidance={unavailable === policy} /></AuthProvider>
  </QueryClientProvider>);
  return calls;
}

it.each([
  ["Reload", me, [me, me]],
  ["Invite", "/api/auth/invitations/accept", [me, "/api/auth/invitations/accept"]],
  ["Renew", "/api/auth/refresh", [me, policy, "/api/auth/refresh"]],
  ["Renew", me, [me, policy, me]],
  ["Save", me, [me, "/api/teams/t/mfa/policy", "/api/auth/refresh", me]],
  ["Team", me, [me, me + "/team/t", me]],
  ["Org", me, [me, me + "/org/o", me]],
  ["Team", me + "/team/t", [me, me + "/team/t"]],
  ["Org", me + "/org/o", [me, me + "/org/o"]],
] as const)("pauses immediately on a typed 503 during %s at %s", async (button, endpoint, expected) => {
  // An old renewal stamp lets the request proceed directly to the
  // refresh, without a separate liveness probe of the same cookie.
  if (endpoint === "/api/auth/refresh" || button === "Save") localStorage.setItem(SESSION_RENEWED_AT_KEY, "1");
  const calls = mount(endpoint);
  await screen.findByText(/^authenticated\|alice\|1\|false/);
  fireEvent.click(screen.getByText(button));
  await screen.findByText(paused);
  expect(calls, button).toEqual(expected);
});

it.each(["", "t"])("does not loop between pods at different stages of recovery for active team '%s'", async (team) => {
  const calls = mount(policy, team);
  await screen.findByText(paused);
  expect(calls).toEqual([me, policy]);
});

it.each([
  ["probe", "alice", "one"],
  ["refresh", "alice", "one"],
  ["probe", "bob", "one"],
  ["refresh", "bob", "one"],
  ["recovery", "bob", "two"],
  ["probe", "bob", "two"],
  ["refresh", "bob", "two"],
  ["probe", "alice", "two"],
  ["refresh", "alice", "two"],
] as const)("applies a late %s outage only to the same session after navigation to %s in lineage %s", async (via, account, lineage) => {
  let resume!: (answer: Response) => void;
  let sent!: () => void;
  const waiting = new Promise<void>((resolve) => { sent = resolve; });
  const reply = new Promise<Response>((resolve) => { resume = resolve; });
  let calls = 0;
  let hold = false;
  let current = { id: "alice", root: "one" };
  vi.stubGlobal("fetch", async (path: string) => {
    if (path === "/api/server/info") return Response.json({ auth_required: true, mode: "cloud" });
    calls++;
    if (path === policy || (hold && via === "recovery" && path === me)) return Response.json({}, { status: 401 });
    if (hold && path === (via === "probe" ? me : "/api/auth/refresh")) {
      hold = false;
      sent();
      return reply;
    }
    if (path !== me) throw new Error("Unexpected request");
    return Response.json({
      user: { id: current.id, email: current.id + "@example.test", status: "active", is_super_admin: false },
      session_lineage: current.root, active_team_id: "t", active_role: "admin", orgs: [],
    });
  });
  let auth!: ReturnType<typeof useAuth>;
  function Status() {
    auth = useAuth();
    return <output>{auth.status}</output>;
  }
  render(<AuthProvider><Status /></AuthProvider>);
  await screen.findByText("authenticated");
  if (via !== "probe") localStorage.setItem(SESSION_RENEWED_AT_KEY, "1");
  hold = true;
  const pending = via === "recovery" ? auth.retryConnection() : request("/me/mfa/policy").catch(() => undefined);
  await waiting;
  // ActNotices drops pending writes on navigation, even within a session.
  leaveActContext();
  current = { id: account, root: lineage };
  await act(async () => {
    if (via === "recovery") await auth.retryConnection();
    else await auth.reloadIdentity();
  });
  expect(auth.user?.id).toBe(account);
  const sentBeforeReply = calls;
  vi.useFakeTimers();
  await act(async () => {
    resume(Response.json({ error_code: "mfa_state_unknown" }, { status: 503 }));
    await pending;
  });
  if (lineage === "one" && account === "alice") {
    expect(auth.status).toBe("identity_unavailable");
    expect(auth.mfaStateUnknown).toBe(true);
    return;
  }
  expect(auth.status).toBe("authenticated");
  expect(auth.user?.id).toBe(account);
  await act(async () => { await vi.advanceTimersByTimeAsync(2500); });
  expect(calls).toBe(sentBeforeReply);
});
