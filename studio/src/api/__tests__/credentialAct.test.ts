// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  apiRequest, cancelScheduledRefresh, publishExplicitTeam, recordSessionIdentity, renewSession, request,
  SESSION_RENEWED_AT_KEY, sessionDelivered, setUnauthorizedHandler, signOutOfServer,
} from "../client";
import { changeMyPassword, login, sendAuth } from "../auth";
import { createInvitation, refreshOAuth } from "../byok";
import { runPluginLifecycle } from "../plugins";
import { disableMyToken } from "../pats";
import { present, readRecord, SIGN_OUT_PENDING_KEY, signOutRequested, stopLoop } from "../signOutMachine";
import { ACT_HEADER } from "../actID";
import { announceActLifetime, changingRoot, prepareRequest } from "../credentialAct";
import {
  answerProof, currentActNotice, dismissNotice, leaveActContext, subscribeActNotices, subscribeRestriction,
} from "../actNotices";

const actor = "X-Iterion-Expected-Actor";
const root = "X-Iterion-Expected-Lineage";
const team = "X-Iterion-Team";
const info = { credential_act_ttl_ms: 60_000 };
const me = { user: { id: "alice" }, session_lineage: "first", active_team_id: "one" };

type Sent = { path: string; headers: Headers; body?: BodyInit | null; id: string };
const json = (body: unknown, status = 200, headers?: HeadersInit) => Response.json(body, { status, headers });

function server(handle: (req: Sent) => Response | Promise<Response>): Sent[] {
  const calls: Sent[] = [];
  vi.stubGlobal("fetch", vi.fn(async (path: string, init?: RequestInit) => {
    const headers = new Headers(init?.headers);
    const call = { path, headers, body: init?.body, id: headers.get(ACT_HEADER) ?? "" };
    calls.push(call);
    return handle(call);
  }));
  return calls;
}

const unauthorized = vi.fn();
const restricted = vi.fn();
let unmount: () => void;
let unsubscribe: () => void;
beforeEach(() => {
  localStorage.clear();
  localStorage.setItem(SESSION_RENEWED_AT_KEY, "1");
  recordSessionIdentity({ account: me.user.id, lineage: me.session_lineage });
  publishExplicitTeam("one");
  announceActLifetime(info.credential_act_ttl_ms);
  unmount = subscribeActNotices(() => {});
  unsubscribe = subscribeRestriction(restricted);
  setUnauthorizedHandler(unauthorized);
});

afterEach(() => {
  unmount();
  unsubscribe();
  cancelScheduledRefresh();
  leaveActContext();
  publishExplicitTeam(null);
  setUnauthorizedHandler(null);
  localStorage.clear();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.clearAllMocks();
});

async function answerRetry(approve = true) {
  await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("retry"));
  const notice = currentActNotice();
  if (!notice || notice.kind !== "retry") throw new Error("Missing retry notice");
  dismissNotice(notice, approve);
  return notice;
}

describe("first send and wire classification", () => {
  it("uses a fresh 128-bit reference on every sender and retains application headers", async () => {
    const calls = server(({ path }) => path.endsWith("index")
      ? new Response('{"done":true,"ok":true}\n', { headers: { "Content-Type": "application/x-ndjson" } })
      : json({}));
    await login("a@example.invalid", "example");
    await sendAuth("/me/password", { method: "POST", headers: new Headers({ "X-Extra": "kept" }) });
    await createInvitation("one", { email: "b@example.invalid", role: "member" });
    await disableMyToken("old");
    await runPluginLifecycle("example", "index");
    expect(calls.map((r) => r.id)).toEqual(Array(5).fill(expect.stringMatching(/^[a-f0-9]{32}$/)));
    expect(new Set(calls.map((r) => r.id)).size).toBe(5);
    expect(calls[0]?.headers.has(actor)).toBe(false);
    expect(calls[0]?.headers.has(root)).toBe(false);
    expect(calls[1]?.headers.get("X-Extra")).toBe("kept");
    expect(calls[1]?.headers.get("Content-Type")).toBe("application/json");
    expect(calls[1]?.headers.has(team)).toBe(false);
    for (const { headers } of calls.slice(2)) {
      expect(headers.get(team)).toBe("one");
      expect(headers.get(actor)).toBe("alice");
      expect(headers.get(root)).toBe("first");
    }
  });

  it("never adds act headers to independent authenticators, reads or other origins", async () => {
    const calls = server(() => json({}));
    await request("/me/mfa");
    for (const url of ["/api/config-share/x/config", "/api/webhooks/forge", "/api/v1/mcp/x", "https://example.invalid/api/me/password"]) {
      await apiRequest(url, { method: "PUT" });
    }
    for (const { headers } of calls) {
      expect(headers.has(ACT_HEADER)).toBe(false);
      expect(headers.has(actor)).toBe(false);
      expect(headers.has(root)).toBe(false);
    }
  });

  it("refuses a first send without secure randomness", async () => {
    const calls = server(() => json({}));
    vi.stubGlobal("crypto", undefined);
    await expect(request("/me/password", { method: "POST" })).rejects.toThrow("Secure randomness");
    expect(calls).toHaveLength(0);
  });

  it("preserves explicit uppercase keys and accepts a matching lowercase 204 header", async () => {
    const id = "A".repeat(32);
    const calls = server(() => new Response(null, { status: 204, headers: { act_id: id.toLowerCase() } }));
    await request("/me/tokens/x", { method: "DELETE", headers: { [ACT_HEADER]: id } });
    expect(calls[0]?.id).toBe(id);
  });

  it.each(["body", "act_id", ACT_HEADER])("rejects a conflicting %s before reporting success", async (location) => {
    server(({ id }) => json({ done: true, act_id: location === "body" ? "bad" : id },
      200, { [ACT_HEADER]: id, act_id: id, [location]: "b".repeat(32) }));
    await expect(request("/me/mfa/recovery", { method: "POST" })).rejects.toThrow("did not match");
    expect(currentActNotice()).toBeNull();
  });

  it("accepts a legacy initial result but never treats it as proof of replay support", async () => {
    announceActLifetime(undefined);
    const calls = server(({ path }) => {
      if (path === "/api/auth/login") return json({ user: me.user });
      throw new TypeError("lost");
    });
    await expect(login("a@example.invalid", "old")).resolves.toEqual({ user: me.user });
    await expect(changeMyPassword("old", "new")).rejects.toThrow("Result unknown");
    expect(currentActNotice()).toBeNull();
    expect(calls).toHaveLength(2);
  });

  it("preserves the challenge only in the auth decoder and does not retry the rotation", async () => {
    const challenge = { methods: ["totp"] };
    const calls = server(() => json({ error_code: "mfa_required", challenge }, 403));
    await expect(changeMyPassword("old", "new")).rejects.toMatchObject({
      status: 403, body: { error_code: "mfa_required", challenge },
    });
    expect(calls).toHaveLength(1);
    expect(currentActNotice()).toBeNull();
  });

  it.each(["/auth/mfa/verify", "/me/mfa/totp/finish", "/me/mfa/recovery"])(
    "never refreshes, logs out or resends a refused proof on %s", async (path) => {
      const calls = server(() => json(path.startsWith("/auth") ? {} : { error_code: "mfa_invalid" }, 401));
      await expect(request(path, { method: "POST" })).rejects.toMatchObject({ status: 401 });
      expect(calls).toHaveLength(1);
      expect(unauthorized).not.toHaveBeenCalled();
      expect(currentActNotice()).toBeNull();
    });

  it("keeps a challenged generic API error out of query caches", async () => {
    server(() => json({ error_code: "mfa_required", challenge: { methods: ["totp"] } }, 403));
    await expect(request("/me/password", { method: "POST" })).rejects.toMatchObject({
      status: 403, errorCode: "mfa_required", body: undefined,
    });
  });

  it.each(["/auth/login", "/auth/mfa/verify", "/me/mfa/totp/begin", "/admin/llm/oauth/example/authorize/start"])(
    "offers no exact retry on lost sign-in, link answer, begin or redirect %s", async (path) => {
      const calls = server(() => { throw new TypeError("lost"); });
      await expect(request(path, { method: "POST", body: JSON.stringify({ method: "link" }) })).rejects.toThrow("lost");
      expect(currentActNotice()).toBeNull();
      expect(calls).toHaveLength(1);
    });

  it("requests explicit fresh proof without replaying and preserves the refusal", async () => {
    const refusal = {
      error_code: "step_up_required", required_proof: "Sign in again.", category: "platform", maximum_age_seconds: 300,
    };
    server(() => json(refusal, 403));
    await expect(changeMyPassword("old", "new")).rejects.toMatchObject({ status: 403, body: refusal });
    expect(currentActNotice()).toMatchObject({
      kind: "step-up", title: expect.stringContaining("platform"), detail: expect.stringContaining("300 seconds"),
    });
  });
});

describe("refusals another sign-in or another person lifts", () => {
  const need = { purpose: "unlink", target: "sso", link_id: "link:1", provider: "sso", by: "ask" };

  it("names the owed sign-ins, never what the server sent malformed", async () => {
    server(() => json({ error_code: "link_proof_required", error: "x", missing: [need, { provider: "sso" }, null] }, 403));
    await expect(request("/me/sso/links/sso/one", { method: "DELETE" })).rejects.toMatchObject({ errorCode: "link_proof_required" });
    expect(currentActNotice()).toMatchObject({ kind: "link-proof", missing: [need] });
  });

  it("asks for no sign-in when none is named", async () => {
    server(() => json({ error_code: "link_proof_required", error: "x" }, 403));
    await expect(request("/me/sso/links/sso/one", { method: "DELETE" })).rejects.toMatchObject({ status: 403 });
    expect(currentActNotice()).toBeNull();
  });

  it("offers no sign-in of one's own for an act only a platform administrator may make", async () => {
    const body = { error_code: "step_up_required", required_actor: "super_admin", required_proof: "Ask.", category: "sign_in_config", maximum_age_seconds: 900 };
    server(() => json(body, 403));
    await expect(request("/orgs/ox/sso/providers/p", { method: "DELETE" })).rejects.toMatchObject({ status: 403, body });
    expect(currentActNotice()).toBeNull();
  });

  it.each(["/orgs/ox/sso/providers/p/trust?as_platform=1", "/admin/sso/providers/sso/trust"])(
    "recovers the lost answer of %s from its receipt", async (path) => {
      let lost = true;
      const calls = server((sent) => {
        if (sent.path === "/api/server/info") return json(info);
        if (sent.path === "/api/auth/me") return json(me);
        if (lost) {
          lost = false;
          throw new TypeError("lost");
        }
        return json({ revision: 2 }, 200, { [ACT_HEADER]: sent.id });
      });
      const answer = request(path, { method: "PUT", body: "{}" });
      await answerRetry();
      await expect(answer).resolves.toEqual({ revision: 2 });
      const sent = calls.filter((call) => call.path === "/api" + path);
      expect(sent).toHaveLength(2);
      expect(sent[1]!.id).toBe(sent[0]!.id);
    });
});

describe("renewal does not authorize a write", () => {
  it.each(["refresh", "live", "stamp"])("checks the real owner on the %s replay branch", async (mode) => {
    if (mode === "live") localStorage.removeItem(SESSION_RENEWED_AT_KEY);
    if (mode === "stamp") localStorage.setItem(SESSION_RENEWED_AT_KEY, String(Date.now() + 1000));
    const calls = server(({ path }) => {
      if (path === "/api/auth/refresh") return json({});
      if (path === "/api/auth/me") return json({ ...me, user: { id: "other" } });
      return json({}, 401);
    });
    await expect(request("/admin/users/u", { method: "PATCH" })).rejects.toThrow("session or team changed");
    expect(calls.filter(({ path }) => path === "/api/admin/users/u")).toHaveLength(1);
    expect(restricted).toHaveBeenCalledOnce();
    expect(unauthorized).not.toHaveBeenCalled();
  });

  it.each([{ restricted: true }, { session_lineage: "new" }, { active_team_id: "elsewhere" }])(
    "refuses changed scope %j even with a successful refresh", async (change) => {
      const calls = server(({ path }) => {
        if (path === "/api/auth/refresh") return json({});
        if (path === "/api/auth/me") return json({ ...me, ...change });
        return json({}, 401);
      });
      await expect(request("/protected", { method: "PATCH" })).rejects.toThrow("session or team changed");
      expect(calls.filter(({ path }) => path === "/api/protected")).toHaveLength(1);
      expect(restricted).toHaveBeenCalledOnce();
    });

  it("stops a replay on restricted refresh before the profile check and any logout", async () => {
    const calls = server(({ path }) => path.endsWith("/refresh") ? json({ restricted: true }) : json({}, 401));
    await expect(request("/protected", { method: "POST" })).rejects.toMatchObject({ errorCode: "restricted_session" });
    expect(calls.map(({ path }) => path)).toEqual(["/api/protected", "/api/auth/refresh"]);
    expect(restricted).toHaveBeenCalledOnce();
    expect(unauthorized).not.toHaveBeenCalled();
  });

  it("reuses exact bytes, scope and reference and refuses a final cookie swap on the server", async () => {
    let count = 0;
    const calls = server(({ path }) => {
      if (path === "/api/auth/refresh") return json({});
      if (path === "/api/auth/me") return json(me);
      return ++count === 1 ? json({}, 401) : json({ error_code: "session_changed" }, 409);
    });
    await expect(request("/protected", { method: "POST", body: "{}" })).rejects.toMatchObject({ errorCode: "session_changed" });
    const writes = calls.filter(({ path }) => path === "/api/protected");
    expect(writes).toHaveLength(2);
    expect(writes[1]?.id).toBe(writes[0]?.id);
    expect(writes[1]?.body).toBe("{}");
    expect(writes[1]?.headers.get(team)).toBe("one");
    expect(writes[1]?.headers.get(actor)).toBe("alice");
    expect(writes[1]?.headers.get(root)).toBe("first");
    expect(restricted).toHaveBeenCalledOnce();
  });

  it("cancels a replay when the team changes while the profile is in flight", async () => {
    const calls = server(({ path }) => {
      if (path === "/api/auth/refresh") return json({});
      if (path === "/api/auth/me") {
        publishExplicitTeam("two");
        return json(me);
      }
      return json({}, 401);
    });
    await expect(request("/protected", { method: "POST" })).rejects.toMatchObject({ name: "AbortError" });
    expect(calls).toHaveLength(3);
  });
});

describe("recovery of an exact act", () => {
  it.each(["/me/mfa/totp/finish", "/me/mfa/factors/x", "/me/password"])(
    "keeps %s alive for a manual same-owner recovery after a lost cookie", async (path) => {
      let signedIn = false;
      const committed = new Set<string>();
      const calls = server(({ path: target, id }) => {
        if (target === "/api/server/info") return json(info);
        if (target === "/api/auth/me") return signedIn ? json({ ...me, session_lineage: "second" }) : json({}, 401);
        if (!committed.has(id)) {
          committed.add(id);
          throw new TypeError("answer lost before cookie delivery");
        }
        return json({ done: true, replayed: true, act_id: id });
      });
      const sending = path === "/me/password" ? changeMyPassword("old", "new") :
        request(path, { method: path.includes("/factors/") ? "DELETE" : "POST", body: "{}" });
      const result = path === "/me/password"
        ? expect(sending).rejects.toMatchObject({ status: 409, body: { error_code: "password_changed_sign_in" } })
        : expect(sending).resolves.toMatchObject({ done: true, replayed: true });
      const notice = await answerRetry();
      expect(notice.reauthenticate).toBe(true);
      publishExplicitTeam("two");
      await vi.waitFor(() => expect(currentActNotice()?.title).toContain("Sign in"));
      expect(calls.filter((r) => r.path === "/api" + path)).toHaveLength(1);
      signedIn = true;
      await answerRetry();
      await result;
      const writes = calls.filter((r) => r.path === "/api" + path);
      expect(writes).toHaveLength(2);
      expect(committed.size).toBe(1);
      expect(writes[1]?.body).toBe(writes[0]?.body);
      expect(writes[1]?.headers.get(root)).toBe("second");
      expect(writes[1]?.headers.get(actor)).toBe("alice");
      expect(writes[1]?.headers.has(team)).toBe(false);
      expect(unauthorized).not.toHaveBeenCalled();
    });

  it("a background 401 cannot sign out a root under recovery", async () => {
    const calls = server(({ path }) => {
      if (path === "/api/me/password") throw new TypeError("lost");
      return json({}, 401);
    });
    const sending = expect(changeMyPassword("old", "new")).rejects.toThrow("Result unknown");
    await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("retry"));
    await expect(request("/poll")).rejects.toMatchObject({ status: 401 });
    expect(unauthorized).not.toHaveBeenCalled();
    expect(calls.map((r) => r.path)).toEqual(["/api/me/password", "/api/poll"]);
    await answerRetry(false);
    await sending;
    await expect(request("/poll")).rejects.toMatchObject({ status: 401 });
    expect(unauthorized).toHaveBeenCalledOnce();
  });

  it("will not remove a factor under a newly restricted session", async () => {
    const calls = server(({ path }) => {
      if (path === "/api/server/info") return json(info);
      if (path === "/api/auth/me") return json({ ...me, restricted: true });
      throw new TypeError("lost");
    });
    const sending = expect(request("/me/mfa/factors/x", { method: "DELETE" })).rejects.toThrow("session or team changed");
    await answerRetry();
    await sending;
    expect(calls.filter(({ path }) => path.endsWith("/factors/x"))).toHaveLength(1);
    expect(restricted).toHaveBeenCalledOnce();
  });

  it("never presents the saved proof as another account's", async () => {
    const calls = server(({ path }) => {
      if (path === "/api/server/info") return json(info);
      if (path === "/api/auth/me") return json({ ...me, user: { id: "other" } });
      throw new TypeError("lost");
    });
    const sending = expect(changeMyPassword("old", "new")).rejects.toThrow("session or team changed");
    await answerRetry();
    await sending;
    expect(calls.filter(({ path }) => path === "/api/me/password")).toHaveLength(1);
    expect(restricted).toHaveBeenCalledOnce();
  });

  it.each(["credential_change_busy", "password_hashing_busy", "credential_not_durable", "rate_limit"])(
    "requires a click and stops after idempotency mismatch following %s", async (code) => {
      let count = 0;
      const calls = server(({ path, id }) => {
        if (path === "/api/server/info") return json(info);
        if (path === "/api/auth/me") return json(me);
        if (++count === 1) return json({ error_code: code, act_id: id }, code === "rate_limit" ? 429 : 503);
        return json({ error_code: "idempotency_key_mismatch" }, 422);
      });
      const result = expect(request("/admin/users/u/reset-password", { method: "POST" })).rejects.toMatchObject({ status: 422 });
      const notice = await answerRetry();
      await result;
      expect(notice.actID).toBe(calls[0]?.id);
      expect(calls[calls.length - 1]?.id).toBe(calls[0]?.id);
      expect(count).toBe(2);
      expect(currentActNotice()).toBeNull();
    });

  it("a second attempt missing its echo cannot prove a replay", async () => {
    let count = 0;
    server(({ path }) => {
      if (path === "/api/server/info") return json(info);
      if (path === "/api/auth/me") return json(me);
      if (!count++) throw new TypeError("lost");
      return json({ user: me.user });
    });
    const sending = expect(changeMyPassword("old", "new")).rejects.toThrow("Unconfirmed receipt");
    await answerRetry();
    await sending;
    expect(count).toBe(2);
  });

  it("does not bypass Retry-After on early approval", async () => {
    let delayed = false;
    const calls = server(({ path }) => {
      if (path === "/api/server/info") return json(info);
      if (delayed) return json({}, 422);
      delayed = true;
      return json({}, 429, { "Retry-After": "30" });
    });
    const result = expect(login("a@example.invalid", "test")).rejects.toMatchObject({ status: 429 });
    const notice = await answerRetry();
    await result;
    expect(notice.retryAt).toBeGreaterThan(Date.now());
    expect(calls).toHaveLength(1);
  });

  it.each(["navigation", "abort", "account", "abandon"])("drops the suspended request on %s", async (stop) => {
    const calls = server(() => { throw new TypeError("lost"); });
    const controller = new AbortController();
    const result = expect(request("/me/mfa/totp/finish", { method: "POST", body: "proof", signal: controller.signal }))
      .rejects.toThrow("Result unknown");
    await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("retry"));
    expect(JSON.stringify(currentActNotice())).not.toContain("proof");
    if (stop === "navigation") leaveActContext();
    if (stop === "abort") controller.abort();
    if (stop === "account") recordSessionIdentity({ account: "other" });
    if (stop === "abandon") await answerRetry(false);
    await result;
    expect(currentActNotice()).toBeNull();
    expect(calls).toHaveLength(1);
  });

  it.each(["shorter", "wall", "monotonic", "rollback"])("enforces receipt lifetime on %s", async (mode) => {
    let delta = 0;
    const start = Date.now();
    vi.spyOn(Date, "now").mockImplementation(() => start + (mode === "monotonic" ? 0 : delta));
    vi.spyOn(performance, "now").mockImplementation(() => mode === "monotonic" ? delta : 0);
    let submitted = false;
    const calls = server(({ path }) => {
      if (path === "/api/server/info") return json({ credential_act_ttl_ms: mode === "shorter" ? 100 : 600_000 });
      if (path === "/api/auth/me") return json(me);
      if (submitted) return json({ error: "Unexpected second submission" }, 422);
      submitted = true;
      throw new TypeError("lost");
    });
    const result = expect(changeMyPassword("one", "two")).rejects.toThrow("expired");
    await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("retry"));
    delta = mode === "shorter" ? 120 : mode === "rollback" ? -1 : 61_000;
    const notice = currentActNotice();
    if (!notice) throw new Error("Missing notice");
    dismissNotice(notice, true);
    await result;
    expect(calls.filter(({ path }) => path.endsWith("/password"))).toHaveLength(1);
  });
});

describe("removals and phase-only results", () => {
  it.each(["logout", "refresh", "revoke-all"])("warns about primary-only %s while applying it", async (operation) => {
    const calls = server(({ id }) => json({ applied: true, durable: false, act_id: id }, operation === "refresh" ? 401 : 200));
    if (operation === "logout") {
      signOutRequested();
      await expect(present()).resolves.toBe("confirmed");
      expect(readRecord()).toBeNull();
    } else if (operation === "refresh") {
      await expect(renewSession(Date.now())).resolves.toEqual({ kind: "rejected" });
    } else {
      await request("/me/sessions/revoke-all", { method: "POST" });
    }
    expect(currentActNotice()).toMatchObject({ kind: "warning", actID: calls[0]?.id, detail: expect.stringContaining("failover") });
  });

  it("upgrades old logout marks and keeps the reference across an unconfirmed presentation", async () => {
    localStorage.setItem(SIGN_OUT_PENDING_KEY, JSON.stringify({ at: Date.now(), lineage: "first" }));
    let count = 0;
    const calls = server(({ id }) => new Response(null, {
      status: 204, headers: { [ACT_HEADER]: ++count === 1 ? "invalid" : id },
    }));
    await expect(present()).resolves.toBe("unconfirmed");
    expect(readRecord()?.act_id).toBe(calls[0]?.id);
    await expect(present()).resolves.toBe("confirmed");
    expect(calls[1]?.id).toBe(calls[0]?.id);
    expect(calls[1]?.headers.has(actor)).toBe(false);
  });

  it.each([202, 503])("never presents OAuth HTTP %i as a completed rotation", async (status) => {
    const calls = server(({ id }) => json(status === 202
      ? { request_accepted: true, replayed: true, act_id: id }
      : { error_code: "renewal_unknown", act_id: id }, status));
    await expect(refreshOAuth("codex", { platform: true })).rejects.toThrow("Rotation is unconfirmed");
    expect(currentActNotice()?.title).toBe(status === 202 ? "Request accepted" : "Renewal outcome unknown");
    expect(calls).toHaveLength(1);
  });

  it.each([
    ["authorized", "Authorized"], ["attempted", "attempted"], ["cancelled", "cancelled"],
    ["complete", "complete"], ["uncertain", "uncertain"], ["published_cleanup_pending", "Cleanup"],
  ])("reports dispatch phase %s without inventing a delivery or repeating it", async (phase, message) => {
    const calls = server(({ id }) => json({ dispatch: phase, act_id: id }, phase === "complete" ? 200 : 409));
    await expect(request("/admin/dlq/27/replay", { method: "POST" })).rejects.toThrow(message);
    expect(calls).toHaveLength(1);
    expect(currentActNotice()?.kind).toBe("warning");
  });

  it.each([["DELETE", "/admin/dlq/27"], ["POST", "/webhooks/deliveries/x/retry"], ["POST", "/admin/price-feeds/sync"]])(
    "does not redispatch %s %s on loss", async (method, path) => {
      const calls = server(() => { throw new TypeError("lost"); });
      await expect(request(path, { method })).rejects.toThrow("Do not repeat");
      expect(calls).toHaveLength(1);
      expect(currentActNotice()?.kind).toBe("warning");
    });
});

describe("interrupted confirmations", () => {
  it.each(["password", "totp"])("never offers a receipt after a lost %s answer", async method => {
    const calls = server(() => { throw new TypeError("lost"); });
    const sending = sendAuth("/auth/mfa/verify", { method: "POST", body: JSON.stringify({ method }) }).catch(() => undefined);
    await new Promise(resolve => setTimeout(resolve, 0));
    const notice = currentActNotice();
    if (notice) dismissNotice(notice);
    await sending;
    expect(notice?.kind).not.toBe("retry");
    expect(calls).toHaveLength(1);
  });

  it.each(["info", "profile", "malformed"])("keeps the original request when %s is temporarily unavailable", async mode => {
    let unavailable = true;
    let writes = 0;
    const calls = server(({ path, id }) => {
      if (path === "/api/server/info") {
        if (unavailable && mode === "info") throw new TypeError("offline");
        return unavailable && mode === "malformed" ? new Response("offline") : json(info);
      }
      if (path === "/api/auth/me") return unavailable ? json({}, 503) : json(me);
      if (++writes === 1) throw new TypeError("no response");
      return json({ done: true, act_id: id });
    });
    const result = changeMyPassword("old", "new").catch(e => e?.body?.error_code);
    const first = await answerRetry();
    await vi.waitFor(() => expect(currentActNotice()?.title).toBe("Could not check the request"));
    expect(writes).toBe(1);
    expect(restricted).not.toHaveBeenCalled();
    unavailable = false;
    await answerRetry();
    expect(await result).toBe("password_changed_sign_in");
    expect(calls.filter(c => c.path === "/api/me/password").map(c => c.id)).toEqual([first.actID, first.actID]);
  });

  it("keeps the original reference when the owner abandons an unavailable check", async () => {
    const calls = server(({ path }) => {
      if (path === "/api/server/info") return json(info);
      if (path === "/api/auth/me") return json({}, 503);
      throw new TypeError("no response");
    });
    const result = changeMyPassword("old", "new").catch(error => error.message);
    const first = await answerRetry();
    await vi.waitFor(() => expect(currentActNotice()?.title).toBe("Could not check the request"));
    const last = await answerRetry(false);
    expect(last.actID).toBe(first.actID);
    expect(await result).toBe("Result unknown. Check the operation with the operator. Reference " + first.actID);
    expect(calls.filter(c => c.path === "/api/me/password").map(c => c.id)).toEqual([first.actID]);
    expect(changingRoot()).toBe(false);
  });

  it.each([502, 504])("treats a gateway %i as uncertain without repeating a dispatch", async status => {
    const calls = server(() => new Response(null, { status }));
    await expect(request("/admin/dlq/27", { method: "DELETE" })).rejects.toThrow("Result unknown");
    expect(currentActNotice()).toMatchObject({ kind: "warning", actID: calls[0]?.id });
    expect(calls).toHaveLength(1);
  });
});

describe("independent tabs and replicas", () => {
  it.each([200, 401, 403])("a slow logout %i cannot acknowledge a later obligation", async status => {
    let finish!: () => void;
    server(({ id }) => new Response(new ReadableStream({
      start(controller) {
        finish = () => {
          controller.enqueue(new TextEncoder().encode(JSON.stringify({ act_id: id, applied: true, durable: false })));
          controller.close();
        };
      },
    }), { status }));
    signOutRequested();
    const first = readRecord()?.act_id;
    const slow = present();
    await new Promise(resolve => setTimeout(resolve, 0));
    recordSessionIdentity({ account: me.user.id, lineage: "new" });
    signOutRequested();
    const current = readRecord();
    expect(current?.act_id).not.toBe(first);
    finish();
    expect(await slow).toBe("unconfirmed");
    expect(readRecord()).toEqual(current);
  });

  it("remembers a shorter lifetime observed during a write", async () => {
    let delta = 0;
    const start = Date.now();
    vi.spyOn(Date, "now").mockImplementation(() => start + delta);
    const calls = server(({ path }) => {
      if (path === "/api/server/info") return json(info);
      if (path === "/api/auth/me") return json(me);
      if (delta) return json({}, 422);
      announceActLifetime(100);
      announceActLifetime(60000);
      delta = 500;
      throw new TypeError("lost");
    });
    const sending = changeMyPassword("one", "two").catch(e => e?.message);
    await new Promise(resolve => setTimeout(resolve, 0));
    const n = currentActNotice();
    if (n) dismissNotice(n, true);
    expect(await sending).toContain("expired");
    expect(calls).toHaveLength(1);
  });

  it("reconciles platform forge registration after a lost response", async () => {
    const calls = server(() => { throw new TypeError("lost"); });
    const result = request("/admin/forge/oauth-apps", { method: "POST", body: "{}" }).catch(() => undefined);
    await new Promise(resolve => setTimeout(resolve, 0));
    const n = currentActNotice();
    if (n) dismissNotice(n);
    await result;
    expect(n).toMatchObject({ kind: "retry", actID: calls[0]?.id });
  });

  it("retains a restricted revoke-all refusal across profile reconciliation", async () => {
    server(() => json({ error_code: "restricted_session" }, 403));
    await expect(sendAuth("/me/sessions/revoke-all", { method: "POST" })).rejects.toMatchObject({ status: 403 });
    expect(restricted).toHaveBeenCalledOnce();
    expect(currentActNotice()?.detail).toContain("linked identity");
  });

  it.each([
    ["POST", "/me/password", "account_restricted", true],
    ["DELETE", "/me/sso/links/p/s", "account_restricted", true],
    ["GET", "/me/sso/p/link/start", "account_restricted", true],
    ["GET", "/me/oauth", "account_restricted", false],
  ])("keeps the workspace over an account-level refusal of %s %s", async (method, path, reason, told) => {
    server(() => json({ error_code: "restricted_session", scope: "account" }, 403));
    await expect(request(path, { method })).rejects.toMatchObject({ status: 403 });
    expect(restricted.mock.calls).toEqual([[reason]]);
    expect(currentActNotice()?.title).toBe(told ? "Add an authenticator first" : undefined);
  });

  it("leaves the workspace over a refusal of the team", async () => {
    server(() => json({ error_code: "restricted_session" }, 403));
    await expect(request("/teams/one/members", { method: "GET" })).rejects.toMatchObject({ status: 403 });
    expect(restricted.mock.calls).toEqual([[undefined]]);
    expect(currentActNotice()).toBeNull();
  });
});

describe("unavailable session services", () => {
  it("keeps the logout owed if randomness is unavailable", async () => {
    const calls = server(() => json({}));
    vi.stubGlobal("crypto", undefined);
    try {
      expect(await signOutOfServer()).toBe("unconfirmed");
      expect(readRecord()).toMatchObject({ state: "owed", lineage: me.session_lineage });
      expect(currentActNotice()?.detail).toContain("randomness");
      expect(calls).toHaveLength(0);
    } finally {
      stopLoop();
    }
  });

  it("treats renewal without randomness as unavailable", async () => {
    const calls = server(() => json({}));
    vi.stubGlobal("crypto", undefined);
    expect(await renewSession(Date.now())).toMatchObject({ kind: "unavailable" });
    expect(calls).toHaveLength(0);
  });

  it.each(["headers", "body", "shortened"])("ends stalled %s checks at the original deadline", async phase => {
    vi.useFakeTimers();
    announceActLifetime(1000);
    let read: AbortSignal | undefined;
    vi.stubGlobal("fetch", async (path: string, init: RequestInit) => {
      if (path.endsWith("/password")) throw new TypeError("lost");
      read = init.signal ?? undefined;
      if (phase === "headers") return new Promise((_, reject) => {
        read?.addEventListener("abort", () => reject(new Error("cancelled")));
      });
      return new Response(new ReadableStream({
        start(controller) { read?.addEventListener("abort", () => controller.error(new Error("cancelled"))); },
      }));
    });
    let outcome = "";
    const result = changeMyPassword("one", "two").catch(error => { outcome = error.message; });
    try {
      await vi.advanceTimersByTimeAsync(10);
      const n = currentActNotice();
      if (!n) throw new Error("Missing retry notice");
      expect(n.kind).toBe("retry");
      dismissNotice(n, true);
      await vi.advanceTimersByTimeAsync(10);
      expect(read?.aborted).toBe(false);
      if (phase === "shortened") announceActLifetime(50);
      await vi.advanceTimersByTimeAsync(phase === "shortened" ? 60 : 1000);
      expect(read?.aborted).toBe(true);
      expect(changingRoot()).toBe(false);
      expect(outcome).toContain("expired");
      expect(outcome).toContain(n?.actID);
    } finally {
      leaveActContext();
      await result;
    }
  });
});

it.each(["renew", "logout"])("handles interrupted %s response bodies", async operation => {
  server(({ id }) => new Response(new ReadableStream({
    start(controller) { controller.error(new TypeError("disconnected")); },
  }), { status: 200, headers: { [ACT_HEADER]: id, "Content-Type": "application/json" } }));
  if (operation === "renew") {
    expect((await renewSession(Date.now())).kind).not.toBe("renewed");
    expect(restricted).toHaveBeenCalledOnce();
  } else {
    expect(await signOutOfServer()).toBe("confirmed");
    expect(readRecord()).toBeNull();
    expect(currentActNotice()?.detail).toContain("failover");
  }
});

it.each(["cut", "intact"])("distinguishes a %s enrollment refusal before replay", async kind => {
  let writes = 0;
  const calls = server(({ path }) => {
    if (path === "/api/auth/me") return json(me);
    if (path === "/api/auth/refresh") return json({});
    if (++writes > 1) return json({ error_code: "mfa_invalid" }, 401);
    if (kind === "intact") return json({ error: "authentication required" }, 401);
    return new Response(new ReadableStream({
      start(controller) { controller.error(new TypeError("disconnected")); },
    }), { status: 401, headers: { "Content-Type": "application/json" } });
  });
  const result = request("/me/mfa/totp/finish", { method: "POST", body: "{}" }).catch(() => undefined);
  await result;
  expect(writes).toBe(kind === "cut" ? 1 : 2);
  expect(calls.filter(call => call.path.endsWith("/refresh"))).toHaveLength(kind === "cut" ? 0 : 1);
  expect(unauthorized).not.toHaveBeenCalled();
  if (kind === "cut") expect(currentActNotice()?.detail).toContain("fresh code");
});

it.each([200, 403, 409, 503])("keeps a password receipt after interrupted HTTP %i", async status => {
  const calls = server(() => new Response(new ReadableStream({
    start(controller) { controller.error(new TypeError("disconnected")); },
  }), { status, headers: { "Content-Type": "application/json" } }));
  const result = sendAuth("/auth/password/reset/confirm", { method: "POST", body: "{}" }).catch(() => undefined);
  await new Promise(resolve => setTimeout(resolve, 20));
  const prompt = currentActNotice();
  if (prompt) dismissNotice(prompt);
  await result;
  expect(prompt).toMatchObject({ kind: "retry", actID: calls[0]?.id });
  expect(calls).toHaveLength(1);
});

it.each(["cut", "restricted"])("discards a prior %s renewal after another session lands", async kind => {
  let complete!: (answer: Response) => void;
  const delayed = new Promise<Response>(resolve => { complete = resolve; });
  server(({ path }) => {
    if (path.endsWith("/refresh")) return delayed;
    throw new TypeError("disconnected");
  });
  const pending = renewSession(Date.now());
  await vi.waitFor(() => expect(fetch).toHaveBeenCalledOnce());
  sessionDelivered();
  recordSessionIdentity({ account: me.user.id, lineage: "new" });
  const next = request("/me/mfa/recovery", { method: "POST" }).catch(() => undefined);
  try {
    await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("retry"));
    complete(kind === "restricted" ? json({ restricted: true }) : new Response("{", { headers: { "Content-Type": "application/json" } }));
    await pending;
    await new Promise(resolve => setTimeout(resolve, 10));
    expect(restricted).not.toHaveBeenCalled();
    expect(currentActNotice()?.kind).toBe("retry");
  } finally {
    leaveActContext();
    await next;
  }
});

it("never repeats a password change refused with an interrupted 422", async () => {
  const calls = server(() => new Response("{", { status: 422, headers: { "Content-Type": "application/json" } }));
  const result = sendAuth("/auth/password/reset/confirm", { method: "POST", body: "{}" }).catch(() => undefined);
  await new Promise(resolve => setTimeout(resolve, 20));
  const prompt = currentActNotice();
  if (prompt) dismissNotice(prompt);
  await result;
  expect(prompt).toBeNull();
  expect(calls).toHaveLength(1);
});

describe("MFA policy receipts", () => {
  it("reconciles an unavailable decision without replay, identity recursion or takeover of sign-in", async () => {
    const calls = server(() => json({ error_code: "mfa_state_unknown" }, 503));
    await expect(request("/me/mfa/policy")).rejects.toMatchObject({ status: 503 });
    expect(restricted).toHaveBeenCalledOnce();
    await expect(request("/auth/me")).rejects.toMatchObject({ status: 503 });
    await expect(login("person@example.test", "example")).rejects.toThrow("MFA status is unavailable");
    expect(restricted).toHaveBeenCalledOnce();
    expect(calls).toHaveLength(3);
    expect(currentActNotice()).toBeNull();
  });

  it.each([
    ["POST", "/me/gateway-provision-tokens"],
    ["PUT", "/admin/mfa/policy"],
    ["PUT", "/orgs/o/mfa/policy"],
    ["PUT", "/teams/t/mfa/policy"],
    ["PUT", "/admin/users/u/mfa/exemption"],
    ["DELETE", "/admin/users/u/mfa/exemption?revision=7"],
  ])("recovers %s %s only after approval and the original actor check", async (method, path) => {
    let writes = 0;
    const calls = server((req) => {
      if (req.path.endsWith("/server/info")) return json(info);
      if (req.path.endsWith("/auth/me")) return json(me);
      if (++writes === 1) throw new TypeError("lost");
      return json({ done: true, replayed: true, act_id: req.id });
    });
    const body = method === "POST" ? JSON.stringify({ name: "bot", team_id: "one" }) :
      method === "PUT" ? JSON.stringify({ revision: 7 }) : undefined;
    const sending = request(path, { method, body });
    const notice = await answerRetry();
    await expect(sending).resolves.toMatchObject({ done: true, replayed: true });
    expect(calls.map((r) => r.path)).toEqual(["/api" + path, "/api/server/info", "/api/auth/me", "/api" + path]);
    expect(calls[3]?.body).toBe(calls[0]?.body);
    for (const index of [0, 3]) {
      expect(calls[index]?.id).toBe(notice.actID);
      expect(calls[index]?.headers.get(actor)).toBe("alice");
      expect(calls[index]?.headers.get(root)).toBe("first");
    }
  });

  it("does not recover a policy write after a lineage change", async () => {
    const calls = server(({ path }) => {
      if (path.endsWith("/server/info")) return json(info);
      if (path.endsWith("/auth/me")) return json({ ...me, session_lineage: "new" });
      throw new TypeError("lost");
    });
    const sending = request("/admin/mfa/policy", { method: "PUT", body: "{}" });
    const result = expect(sending).rejects.toThrow("not repeated");
    await answerRetry();
    await result;
    expect(calls.filter(({ id }) => !!id)).toHaveLength(1);
  });
});

describe("step-up on an authenticated action", () => {
  const target = "/api/me/tokens";
  const verify = "/api/me/mfa/step-up/verify";
  const successor = { ...me, session_lineage: "successor" };
  function refusal(id: string, method = "password", lifetime = 60_000) {
    return {
      act_id: id, error_code: "step_up_required", category: "credentials", minimum: "aal2",
      scope: { kind: "team", team_id: "one" }, proof_kind: "held", maximum_age_seconds: 900,
      challenge: {
        ticket: "private proof", methods: [method], factors: [{ kind: method, id: method }],
        expires_at: new Date(Date.now() + lifetime).toISOString(),
      },
    };
  }
  async function prompt() {
    await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("proof"));
    const notice = currentActNotice();
    if (notice?.kind !== "proof") throw new Error();
    expect(notice.detail).toContain("team one");
    expect(notice.detail).toContain("AAL2");
    expect(JSON.stringify(notice)).not.toContain("private");
    return notice;
  }
  const adopt = async () => {
    sessionDelivered(true);
    recordSessionIdentity({ account: me.user.id, lineage: successor.session_lineage });
    return true;
  };

  it.each(["submit", "decline", "navigation", "wrong profile", "different lineage", "caller cancelled"])(
    "asks again only after proof and binds an exact replay for %s", async outcome => {
      const controller = new AbortController();
      let act = "";
      let proofs = 0;
      const calls = server(({ id, path }) => {
        if (path === verify) return ++proofs === 1
          ? json(refusal(act, "totp"), 403, { [ACT_HEADER]: id }) : json({ ...successor, act_id: id });
        if (path.endsWith("/auth/me")) return json(outcome === "wrong profile" ? { ...successor, user: { id: "other" } } :
          outcome === "different lineage" ? me : successor);
        if (!act) {
          act = id;
          return json(refusal(id), 403);
        }
        return json({ act_id: id });
      });
      const result = request("/me/tokens", { method: "POST", signal: controller.signal, body: "private body" })
        .then(() => true, () => false);
      const first = await prompt();
      await answerProof(first, 0, "private password", adopt);
      const second = await prompt();
      expect(second.factors[0]?.kind).toBe("totp");
      await answerProof(second, 0, "private code", adopt);
      await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("resume"));
      const notice = currentActNotice();
      if (notice?.kind !== "resume") throw new Error("Missing confirmation");
      expect(calls.filter(s => s.path === target)).toHaveLength(1);
      expect(JSON.stringify([notice, history.state, localStorage, sessionStorage])).not.toContain("private");
      if (outcome === "navigation") leaveActContext();
      if (outcome === "caller cancelled") controller.abort();
      dismissNotice(notice, outcome !== "decline");
      expect(await result).toBe(outcome === "submit");
      const writes = calls.filter(s => s.path === target);
      expect(writes.length).toBe(outcome === "submit" ? 2 : 1);
      if (outcome === "submit") {
        expect(writes[1]?.headers.get(root)).toBe("successor");
        expect(writes[1]?.headers.get(actor)).toBe("alice");
        expect(writes[1]?.id === writes[0]?.id && writes[1]?.body === writes[0]?.body).toBe(true);
      }
      expect(calls.filter(s => s.path === verify).every(s => s.headers.get(root) === "first" && s.id !== act)).toBe(true);
    });

  it.each(["cancel", "different actor", "logout", "stale session", "lost reply", "unmatched act", "receipt", "replayed",
    "wrong continuation", "wrong header", "truncated", "durability unknown", "late"])(
    "cannot accept %s, duplicate a proof or expose a ticket", async outcome => {
      let release!: () => void;
      const paused = new Promise<void>(resolve => { release = resolve; });
      const calls = server(async ({ id, path }) => {
        if (path !== verify) return json(refusal(id), 403);
        await paused;
        if (outcome === "lost reply") throw new TypeError();
        if (outcome === "late") vi.spyOn(Date, "now").mockReturnValue(Date.now() + 120_000);
        if (outcome === "wrong header") return json({ ...successor, act_id: id }, 200, { [ACT_HEADER]: "other" });
        if (outcome === "truncated") return new Response("{", { status: 200 });
        if (outcome === "durability unknown") return json({ error_code: "credential_not_durable" }, 503);
        if (outcome === "receipt") return json({ ...successor, done: true, act_id: id });
        if (outcome === "replayed") return json({ ...successor, replayed: true, act_id: id });
        if (outcome === "wrong continuation") return json(refusal("other"), 403, { [ACT_HEADER]: id });
        return json({
          ...successor, act_id: outcome === "unmatched act" ? "other" : id,
          user: outcome === "different actor" ? { id: "other" } : me.user,
          session_lineage: outcome === "stale session" ? me.session_lineage : successor.session_lineage,
        });
      });
      const delivered = vi.fn(adopt);
      const result = sendAuth("/me/tokens", { method: "POST", body: "{}" }).catch(err => err);
      const notice = await prompt();
      const pending = answerProof(notice, 0, "private code", delivered);
      const duplicate = answerProof(notice, 0, "private code", delivered);
      if (outcome === "cancel") dismissNotice(notice);
      if (outcome === "logout") leaveActContext();
      release();
      await Promise.all([pending, duplicate]);
      await vi.waitFor(() => expect(changingRoot() && !currentActNotice()).toBe(false));
      expect(currentActNotice()?.kind).not.toBe("resume");
      if (["lost reply", "truncated", "durability unknown"].includes(outcome)) {
        expect(currentActNotice()).toMatchObject({ kind: "warning", actID: calls[1]?.id });
      }
      const error = await result;
      expect(error).toMatchObject({ status: 403 });
      expect(error).not.toHaveProperty("body.challenge");
      expect(delivered).not.toHaveBeenCalled();
      expect(calls.map(s => s.path)).toEqual([target, verify]);
      expect(changingRoot()).toBe(false);
    });

  it("asks again with another method when the last recovery code cannot continue", async () => {
    let act = "";
    let proofs = 0;
    const calls = server(({ id, path }) => {
      if (path === verify) return ++proofs === 1
        ? json({ act_id: id, error_code: "mfa_last_code_cannot_continue", error: "Your last recovery code cannot complete this sign-in" }, 409, { [ACT_HEADER]: id })
        : json({ ...successor, act_id: id });
      if (path.endsWith("/auth/me")) return json(successor);
      if (!act) {
        act = id;
        const body = refusal(id, "recovery");
        body.challenge.methods = ["recovery", "totp"];
        body.challenge.factors = [{ kind: "recovery", id: "recovery" }, { kind: "totp", id: "totp" }];
        return json(body, 403);
      }
      return json({ act_id: id });
    });
    const result = request("/me/tokens", { method: "POST", body: "private body" }).then(() => true, () => false);
    await answerProof(await prompt(), 0, "private last code", adopt);
    const again = await prompt();
    expect(again.detail).toContain("Your last recovery code cannot complete this verification and was not used. Choose another method.");
    expect(again.factors.map(f => f.kind)).toEqual(["recovery", "totp"]);
    await answerProof(again, 1, "private code", adopt);
    await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("resume"));
    const notice = currentActNotice();
    if (notice?.kind !== "resume") throw new Error("Missing confirmation");
    dismissNotice(notice, true);
    expect(await result).toBe(true);
    expect(calls.filter(s => s.path === verify)).toHaveLength(2);
  });

  it.each(["expired", "invalid age", "unsupported", "missing scope"])("does not offer an %s challenge", async variant => {
    const calls = server(({ id }) => {
      const body = refusal(id, variant === "unsupported" ? "unknown" : "totp", variant === "expired" ? -100 : 60_000);
      if (variant === "invalid age") body.maximum_age_seconds = -1;
      if (variant === "missing scope") body.scope.team_id = "";
      return json(body, 403);
    });
    const sending = request("/me/tokens", { method: "POST" }).catch(e => e);
    await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("step-up"));
    expect(await sending).toMatchObject({ status: 403 });
    expect(calls).toHaveLength(1);
  });

  it.each(["/me/mfa/totp/finish", "/admin/llm/oauth/example/authorize/complete"])(
    "starts over on a root-bound handoff for %s", async path => {
      const calls = server(({ id, path }) => path === verify ? json({ ...successor, act_id: id }) : json(refusal(id), 403));
      const sending = request(path, { method: "POST", body: "{}" }).catch(e => e);
      await answerProof(await prompt(), 0, "private code", adopt);
      await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("warning"));
      expect(await sending).toMatchObject({ message: expect.stringContaining("Start this operation again") });
      expect(calls.map(s => s.path)).toEqual(["/api" + path, verify]);
    });

  it("retires prepared requests and late responses when a new proof arrives", async () => {
    let release!: () => void;
    const paused = new Promise<void>(resolve => { release = resolve; });
    const calls = server(async () => { await paused; return json(me); });
    const old = prepareRequest(target, { method: "POST" });
    const pending = prepareRequest(target, {})();
    await adopt();
    release();
    await expect(pending).rejects.toThrow("session was replaced");
    await expect(old()).rejects.toThrow("session was replaced");
    expect(calls).toHaveLength(1);
  });

  it("does not resume a request after the act lifetime expires", async () => {
    const calls = server(({ path, id }) => path === verify ? json({ ...successor, act_id: id }) : json(refusal(id), 403));
    const sending = request("/me/tokens", { method: "POST" }).catch(e => e);
    const notice = await prompt();
    announceActLifetime(0, true);
    await answerProof(notice, 0, "private code", adopt);
    await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("warning"));
    expect(await sending).toMatchObject({ message: expect.stringContaining("Start this operation again") });
    expect(calls.map(s => s.path)).toEqual([target, verify]);
  });

  it("does not turn a receipt check into a new authorized write", async () => {
    let count = 0;
    const calls = server(({ path, id }) => {
      if (path.endsWith("/auth/me")) return json(me);
      if (path.endsWith("/server/info")) return json(info);
      if (++count === 1) throw new TypeError();
      return json(refusal(id), 403);
    });
    const sending = request("/me/tokens", { method: "POST" }).catch(e => e);
    await answerRetry();
    await vi.waitFor(() => expect(currentActNotice()?.kind).toBe("warning"));
    expect(await sending).toMatchObject({ message: expect.stringContaining("Result unknown") });
    expect(currentActNotice()?.kind).toBe("warning");
    expect(calls.filter(s => s.path === verify)).toHaveLength(0);
  });
});

describe("human dispatch receipts", () => {
  it.each([
    "/runs", "/runs/run/resume", "/v1/triggers/emit", "/v1/pipeline-board/tasks/task/launch",
    "/teams/one/config-editor/shares/share/editorial", "/teams/one/forge/repos", "/teams/one/forge/connections/forge/avatar",
  ])("rejects a receipt as the original result, never repeats a lost reply on %s", async path => {
    const calls = server(({ id }) => {
      if (calls.length === 1) return json({ act_id: id, dispatch: "complete" });
      throw new TypeError("disconnected");
    });
    await expect(request(path, { method: "POST" })).rejects.toThrow("original result is unavailable");
    await expect(request(path, { method: "POST" })).rejects.toThrow("Do not repeat");
    expect(calls).toHaveLength(2);
  });
});

describe("manual renewal across credential owners", () => {
  it.each(["me", "teams/one", "orgs/org", "admin/llm"])("does not repeat an ambiguous exchange for %s", async owner => {
    const calls = server(({ id }) => json({ request_accepted: true, replayed: true, act_id: id }, 202));
    await expect(request("/" + owner + "/oauth/provider/refresh?rank=1", { method: "POST" }))
      .rejects.toThrow("Rotation is unconfirmed");
    expect(currentActNotice()?.title).toBe("Request accepted");
    expect(calls).toHaveLength(1);
  });
});
