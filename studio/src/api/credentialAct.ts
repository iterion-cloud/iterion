import { apiBase } from "@/lib/scope";
import { assertRunReachable } from "@/lib/lostRuns";
import { ACT_HEADER, asActID, checkActID, newActID, removalWarning } from "./actID";
import { attemptSignal, confirmRetry, leaveActContext, reconcileSession, showNotice } from "./actNotices";
import { confirmResumption, requestStepUp, requirements, stepPath, validRequirements } from "./stepUp";
import { isLinkProofNeed } from "./linkProofNeed";
import { currentHeldIdentity, signOutInProgress } from "./signOutMachine";
import { ACCOUNT_RESTRICTED } from "@/lib/accountRestriction";
import { LINK_PROOF_REQUIRED } from "@/lib/linkProofText";

const BASE = apiBase().replace(/\/$/, "");
const ACTOR = "X-Iterion-Expected-Actor";
const ROOT = "X-Iterion-Expected-Lineage";
const TEAM = "X-Iterion-Team";
const DAY = 24 * 60 * 60 * 1000;

type Envelope = Record<string, unknown>;
type Answer = { res: Response; renew: boolean };
export type PreparedRequest = (afterRenewal?: boolean) => Promise<Answer>;

// A verified step keeps the form and retires every earlier network reply.
let proofGeneration = 0;
export function invalidatePreviousProof() {
  proofGeneration++;
}

let explicitTeam: string | null = null;
export function requestTeam(): string | null {
  return explicitTeam;
}

export function adoptTeam(id: string | null): boolean {
  if (explicitTeam === id) return false;
  leaveActContext(true);
  explicitTeam = id;
  return true;
}

function lifetime(ms: unknown): number {
  return typeof ms === "number" && Number.isSafeInteger(ms) && ms > 0 ? Math.min(ms, DAY) : 0;
}

// A lost cookie delivery can leave the old root revoked while the user
// signs in in another tab to recover a receipt. A background 401 during
// that interval must neither rotate the replacement nor sign it out.
const rootChanges = new Set<object>();
export function changingRoot(): boolean {
  return rootChanges.size > 0;
}

function guardRoot(send: PreparedRequest, signal: AbortSignal): PreparedRequest {
  return (renewed) => {
    const marker = {};
    const release = () => {
      rootChanges.delete(marker);
      signal.removeEventListener("abort", release);
    };
    rootChanges.add(marker);
    signal.addEventListener("abort", release, { once: true });
    return send(renewed).finally(release);
  };
}

// A server without this contract may predate act receipts entirely. It
// can answer the original write, but a lost answer cannot be recovered.
let announced = 0;
const liveWindows = new Set<(limit: number) => void>();
export function announceActLifetime(ms: unknown, shortenOnly = false): void {
  announced = shortenOnly ? Math.min(announced, lifetime(ms)) : lifetime(ms);
  for (const shorten of liveWindows) shorten(announced);
}

function receiptWindow(signal: AbortSignal, limit?: number) {
  const started = Date.now();
  const monotonic = performance.now();
  let shortest = Math.min(announced, limit ?? announced);
  const expiry = new AbortController();
  const checks = AbortSignal.any([signal, expiry.signal]);
  let timer: ReturnType<typeof setTimeout> | undefined;
  function remaining() {
    const wall = Date.now() - started;
    const elapsed = performance.now() - monotonic;
    if (wall < 0 || elapsed < 0) return 0;
    return shortest - Math.max(wall, elapsed);
  }
  // Bound the decision and both reads (including their bodies). Do not
  // abort an actual submission at the receipt deadline: it may still commit.
  function arm() {
    clearTimeout(timer);
    const left = remaining();
    if (left <= 0) expiry.abort();
    else timer = setTimeout(() => expiry.abort(), left);
    return left;
  }
  function shorten(limit: number) {
    if (limit >= shortest) return;
    shortest = limit;
    if (timer !== undefined) arm();
  }
  function watch() {
    shorten(announced);
    liveWindows.add(shorten);
  }
  function stop() {
    liveWindows.delete(shorten);
    clearTimeout(timer);
    timer = undefined;
  }
  return { arm, shorten, watch, stop, checks, remaining, expired: () => expiry.signal.aborted || remaining() <= 0 };
}

// The registered write surfaces from request_body.go and middleware.go.
// Independent authenticators (config-share, inbound webhooks, run MCP)
// and external URLs must not inherit cookie-session preconditions.
function routeOf(url: string): string | undefined {
  if (!url.startsWith(BASE + "/")) return;
  const path = url.slice(BASE.length).split(/[?#]/, 1)[0] ?? "";
  if (/^\/(?:config-share|v1\/(?:mcp|forge)|legal)(?:\/|$)/.test(path)) return;
  if (path.startsWith("/webhooks/") && !/^\/webhooks\/deliveries\/[^/]+\/retry$/.test(path)) return;
  return path;
}

function changesRoot(key: string) {
  return key === "POST /me/password" || key === "POST /me/mfa/totp/finish" ||
    /^DELETE \/me\/mfa\/factors\/[^/]+$/.test(key);
}

function dispatchKind(key: string): "exchange" | "dispatch" | "human" | undefined {
  // D7 is decided by the server's actual authority branch. These paths
  // can receive a dispatch receipt instead of a run or forge result.
  if (key === "POST /runs" || key === "POST /v1/triggers/emit" ||
      /^POST \/runs\/[^/]+\/resume$/.test(key) ||
      /^POST \/v1\/pipeline-board\/tasks\/[^/]+\/launch$/.test(key) ||
      /^POST \/teams\/[^/]+\/config-editor\/shares\/[^/]+\/editorial$/.test(key) ||
      /^POST \/teams\/[^/]+\/forge\/(?:repos|connections\/[^/]+\/avatar)$/.test(key)) return "human";
  if (/^POST \/(?:admin\/llm|me|(?:orgs|teams)\/[^/]+)\/oauth\/[^/]+\/refresh$/.test(key)) return "exchange";
  if (/^POST \/admin\/dlq\/\d+\/replay$|^DELETE \/admin\/dlq\/\d+$|^POST \/webhooks\/deliveries\/[^/]+\/retry$/.test(key) ||
      key === "POST /admin/price-feeds/sync") return "dispatch";
}

function policyWrite(key: string) {
  return /^PUT \/(?:admin|(?:orgs|teams)\/[^/]+)\/mfa\/policy$/.test(key) ||
    /^(?:PUT|DELETE) \/admin\/users\/[^/]+\/mfa\/exemption$/.test(key);
}

// A correlation header alone promises no idempotency. Only routes backed
// by an act transaction are eligible after loss. In particular no login,
// enrollment start, provider redirect, plugin lifecycle or external dispatch.
function hasReceipt(key: string, url: string): boolean {
  return changesRoot(key) || policyWrite(key) || key === "POST /me/gateway-provision-tokens" ||
    /^POST \/auth\/(?:mfa\/verify|password\/(?:change|reset\/confirm)|email\/confirm|invitations\/accept)$/.test(key) ||
    /^POST \/me\/(?:mfa\/recovery|sessions\/revoke-all|tokens(?:\/[^/]+\/(?:regenerate|enable|disable))?)$/.test(key) ||
    /^DELETE \/me\/(?:sso\/links\/[^/]+\/[^/]+|tokens\/[^/]+)$/.test(key) ||
    /^PATCH \/admin\/users\/[^/]+$|^POST \/admin\/users\/[^/]+\/(?:reset-password|sessions\/revoke-all)$/.test(key) ||
    key === "POST /admin/forge/oauth-apps" || key === "POST /teams" || /^POST \/orgs\/[^/]+\/teams$/.test(key) ||
    /^(?:PATCH|DELETE) \/teams\/[^/]+$|^PATCH \/orgs\/[^/]+$/.test(key) ||
    /^POST \/orgs\/[^/]+\/sso\/domains\/[^/]+\/verify$/.test(key) ||
    /^PUT \/(?:admin|orgs\/[^/]+)\/sso\/providers\/[^/]+\/trust$/.test(key) ||
    /^(?:POST|PUT|PATCH|DELETE) \/(?:teams|orgs)\/[^/]+\/(?:members|invitations|sso\/(?:domains|providers))(?:\/[^/]+)?$/.test(key) ||
    /^(?:POST|PATCH|DELETE) \/admin\/orgs(?:\/[^/]+(?:\/(?:restore|status))?)?$/.test(key) ||
    /^(?:POST|PATCH|DELETE) \/admin\/llm\/(?:api-keys(?:\/[^/]+)?|oauth\/[^/]+(?:\/credentials)?)$/.test(key) ||
    /^PUT \/admin\/settings\/(?:bot-roles|bot-vars|budget-floor|maintenance|platform-credentials|sandbox|usage-caps)$/.test(key) ||
    /^PUT \/admin\/(?:runner-pools|teams\/[^/]+\/(?:caps-override|llm-fallback|runner-pool))$/.test(key) ||
    /^POST \/admin\/llm\/pools(?:\/sync)?$|^(?:PUT|DELETE) \/admin\/llm\/pool-attachment$/.test(key) ||
    /^POST \/v1\/plugins\/(?:install|[^/]+\/(?:enable|disable))$/.test(key) ||
    /^DELETE \/v1\/plugins\/[^/]+$|^PUT \/v1\/plugins\/[^/]+\/config$/.test(key) ||
    (/^(?:(?:PUT|DELETE) \/memory\/doc|POST \/memory\/import)$/.test(key) &&
      new URLSearchParams(url.split("?")[1]).get("visibility") === "global");
}

function retryAt(r?: Response): number {
  const after = r?.headers.get("Retry-After");
  if (!after) return Date.now();
  return /^\d+$/.test(after) ? Date.now() + Number(after) * 1000 : Date.parse(after) || Date.now();
}

async function inspect(r: Response): Promise<Envelope | undefined> {
  if (r.status === 204 || r.headers?.get("content-type")?.includes("ndjson")) return;
  try {
    const body: unknown = await r.clone().json();
    if (body && typeof body === "object") return body as Envelope;
  } catch {
    // The original response remains available to the route's decoder.
  }
}

function handleRefusal(r: Response, body: Envelope | undefined, key: string, workspace: boolean) {
  const code = body?.error_code;
  if (r.status === 503 && code === "mfa_state_unknown" && workspace &&
      currentHeldIdentity().account && !signOutInProgress()) {
    reconcileSession(code);
  } else if ((r.status === 403 && code === "restricted_session") || (r.status === 409 && code === "session_changed")) {
    const account = code === "restricted_session" && body?.scope === "account";
    if (code === "restricted_session" && key === "POST /me/sessions/revoke-all") {
      showNotice({ kind: "warning", title: "Unable to sign out everywhere",
        detail: "Signing out everywhere could remove a linked identity. Sign in with full access or contact an administrator." });
    } else if (account && (!key.startsWith("GET ") || key.endsWith("/link/start"))) {
      showNotice({ kind: "warning", title: "Add an authenticator first", detail: ACCOUNT_RESTRICTED });
    }
    reconcileSession(account ? "account_restricted" : undefined);
  } else if (r.status === 403 && code === "link_proof_required" && body) {
    const missing = Array.isArray(body.missing) ? body.missing.filter(isLinkProofNeed) : [];
    if (missing.length) showNotice({ kind: "link-proof", title: "Confirm it is you", detail: LINK_PROOF_REQUIRED, missing });
  } else if (r.status === 403 && code === "step_up_required" && body && body.required_actor !== "super_admin") {
    const category = typeof body.category === "string" ? " for " + body.category : "";
    const proof = typeof body.required_proof === "string" ? body.required_proof : "Sign in again to continue.";
    const age = typeof body.maximum_age_seconds === "number" ? " Maximum age: " + body.maximum_age_seconds + " seconds." : "";
    const guidance = validRequirements(body) ? requirements(body) + " " + proof : proof + age;
    showNotice({ kind: "step-up", title: "Fresh proof required" + category, detail: guidance + " Repeat the action after signing in." });
  }
}

const phases: Record<string, string> = {
  authorized: "Authorized. Dispatch has not been confirmed.",
  attempted: "Dispatch attempted. Delivery has not been confirmed.",
  cancelled: "Dispatch cancelled.",
  complete: "Dispatch complete. The original result is unavailable.",
  uncertain: "Delivery is uncertain. Contact the operator for reconciliation.",
  published_cleanup_pending: "Published. Cleanup is pending. Do not publish again.",
};

function report(id: string, title: string, detail: string): never {
  showNotice({ kind: "warning", actID: id, title, detail });
  throw new Error(title + ". " + detail + " Reference " + id);
}

// Receipts cannot pass for OAuthConnection, a run ID, a one-time credential
// or a fresh object. Only a decoder with an explicit receipt branch gets one.
function classify(key: string, id: string, r: Response, body: Envelope | undefined, correlated: boolean) {
  const operation = dispatchKind(key);
  if (operation === "exchange" && (r.status === 202 || body?.error_code === "renewal_unknown")) {
    const accepted = correlated && body?.request_accepted === true && body.replayed === true;
    report(id, accepted ? "Request accepted" : "Renewal outcome unknown",
      "Rotation is unconfirmed. Check the connection and reconnect if necessary. Do not repeat this exchange.");
  }
  if ((operation === "dispatch" || operation === "human") && body && "dispatch" in body) {
    const phase = body.dispatch;
    if (correlated && typeof phase === "string" && Object.prototype.hasOwnProperty.call(phases, phase) &&
        r.status === (phase === "complete" ? 200 : 409)) {
      report(id, "Dispatch status", phases[phase] + " Refresh the list to check its current state.");
    }
    report(id, "Dispatch status unknown", "Check with the operator before taking further action.");
  }
  if (!r.ok || !body) return;
  if (body.applied === true && body.durable === false) removalWarning(id);
  if (!correlated && (changesRoot(key) || policyWrite(key) || operation || key.startsWith("POST /auth/") || key.startsWith("POST /admin/users/") || key.startsWith("POST /me/")) && (body.done === true || body.replayed === true)) {
    report(id, "Unconfirmed receipt", "The server did not confirm the reference of this operation.");
  }
  if (body.done !== true && body.replayed !== true) return;
  if (changesRoot(key) || policyWrite(key) || key === "POST /me/mfa/recovery" ||
      key === "POST /me/gateway-provision-tokens" ||
      /^POST \/auth\/(?:mfa\/verify|password\/(?:change|reset\/confirm))$/.test(key) ||
      /^POST \/admin\/users\/[^/]+\/(?:reset-password|sessions\/revoke-all)$/.test(key) ||
      /^POST \/me\/tokens(?:\/[^/]+\/(?:regenerate|enable))?$/.test(key)) return;
  if (!("act_id" in body)) return;
  const detail = "Refresh the view to see current data. Any one-time value can only be replaced.";
  if (/^PATCH \/admin\/users\/[^/]+$/.test(key)) {
    showNotice({ kind: "warning", actID: id, title: "Account update confirmed", detail });
    return;
  }
  report(id, "Operation confirmed", detail);
}

// A temporary read failure says nothing about a commit or its actor.
// Keep the original deadline and require a new click before each check.
class CheckUnavailable extends Error {}

async function checkedRead(path: string, signal: AbortSignal, headers?: HeadersInit): Promise<Response> {
  const response = await fetch(BASE + path, { credentials: "include", cache: "no-store", signal, headers })
    .catch(() => undefined);
  signal.throwIfAborted();
  if (response?.status === 503 && (await inspect(response))?.error_code === "mfa_state_unknown" &&
      !signal.aborted && !signOutInProgress() && currentHeldIdentity().account) {
    reconcileSession("mfa_state_unknown");
  }
  if (!response || response.status >= 500 || response.status === 429) throw new CheckUnavailable("Status unavailable.");
  return response;
}

async function checkedBody(response: Response, signal: AbortSignal) {
  const data = await response.json().catch(() => undefined);
  signal.throwIfAborted();
  if (!data || typeof data !== "object") throw new CheckUnavailable("Status unavailable.");
  return data;
}

function proofMethod(body: BodyInit | null | undefined): string | undefined {
  if (typeof body !== "string") return;
  try {
    return JSON.parse(body)?.method;
  } catch {
    return;
  }
}

// A 200 liveness probe or a renewal timestamp cannot identify the cookie
// owner. Read the actual profile without rotating anything. The headers
// below also let the server refuse a swap *after* this check.
async function verifyOwner(headers: Headers, signal: AbortSignal, recovering?: string, allowRestricted = false): Promise<boolean> {
  const account = headers.get(ACTOR);
  const root = headers.get(ROOT);
  const team = headers.get(TEAM);
  if (!account || !root || signOutInProgress()) {
    reconcileSession();
    throw new Error("Cannot verify the original session.");
  }
  const res = await checkedRead("/auth/me", signal, team ? { [TEAM]: team } : undefined);
  if (recovering && res.status === 401) return false;
  const profile = res.ok ? await checkedBody(res, signal) : null;
  signal.throwIfAborted();
  if (profile?.user?.id !== account || typeof profile.session_lineage !== "string" || !profile.session_lineage ||
      (recovering !== "POST /me/mfa/totp/finish" && (profile.restricted ?? false) !== allowRestricted) ||
      (!recovering && (profile.session_lineage !== root || (team && profile.active_team_id !== team))) ||
      signOutInProgress()) {
    reconcileSession();
    throw new Error("The session or team changed. The operation was not repeated.");
  }
  if (recovering) headers.set(ROOT, profile.session_lineage);
  return true;
}

export function prepareRequest(url: string, init: RequestInit): PreparedRequest {
  return prepare(url, init);
}

function prepare(url: string, init: RequestInit, resumed?: { remaining: number }): PreparedRequest {
  const generation = proofGeneration;
  const checkGeneration = () => {
    if (generation !== proofGeneration) throw new Error("The session was replaced. Review the current state.");
  };
  const path = routeOf(url);
  const method = init.method?.toUpperCase() ?? "GET";
  const isPublic = !!path && path.startsWith("/auth/") && path !== "/auth/me" &&
    !path.startsWith("/auth/me/") && path !== "/auth/invitations/accept";
  // GET /auth/me handles its own errors. Private context switches
  // and invitation acceptance must close the workspace on a typed 503.
  const workspace = !isPublic && !(method === "GET" && path === "/auth/me");
  const write = /^(POST|PUT|PATCH|DELETE)$/.test(method) ||
    (method === "GET" && !!path && /^\/me\/sso\/[^/]+\/link\/start$/.test(path));
  const context = attemptSignal(false);
  if (!path || !write) {
    return async () => {
      if (workspace) checkGeneration();
      assertRunReachable(url);
      const res = await fetch(url, init);
      if (workspace) checkGeneration();
      if (path && !context.aborted && (res.status === 403 || res.status === 409 || res.status === 503)) {
        const body = await inspect(res);
        if (workspace) checkGeneration();
        if (!context.aborted && !init.signal?.aborted) handleRefusal(res, body, method + " " + path, workspace);
      }
      return { res, renew: !!path && !isPublic };
    };
  }

  const key = method + " " + path;
  const accountOnly = changesRoot(key);
  const headers = new Headers(init.headers);
  const explicitID = headers.get(ACT_HEADER);
  const id = explicitID === null ? newActID() : asActID(explicitID);
  if (!id) throw new Error("Invalid operation reference.");
  if (!explicitID) headers.set(ACT_HEADER, id);
  // Caller-provided values cannot pin a different actor or turn a public
  // request into an authenticated one.
  headers.delete(ACTOR);
  headers.delete(ROOT);
  if (!isPublic) {
    const held = currentHeldIdentity();
    if (held.account) headers.set(ACTOR, held.account);
    if (held.lineage) headers.set(ROOT, held.lineage);
    if (explicitTeam && !accountOnly && !headers.has(TEAM)) headers.set(TEAM, explicitTeam);
  }
  const scope = attemptSignal(accountOnly);
  const caller = init.signal;
  const signal = caller ? AbortSignal.any([scope, caller]) : scope;
  const window = receiptWindow(signal, resumed?.remaining);
  const expired = () => new Error("The receipt has expired. Check the operation with the operator. Reference " + id);
  const dispatch = dispatchKind(key);
  const canRenew = !dispatch || dispatch === "human";
  const repeatable = init.body == null || typeof init.body === "string" || init.body instanceof Blob;
  // A link answer starts a provider navigation. It has no replay receipt.
  const verifying = key === "POST /auth/mfa/verify";
  const methodOfProof = verifying ? proofMethod(init.body) : undefined;
  const linkAnswer = methodOfProof === "link";
  const retryable = repeatable && !dispatch && !linkAnswer && (isPublic || (headers.has(ACTOR) && headers.has(ROOT)));
  // Only the final recovery code can commit a receipt on this route.
  const recoverable = retryable && (!verifying || methodOfProof === "recovery") && hasReceipt(key, url);
  const frozen = { ...init, method, signal: recoverable ? signal : caller };
  const verifyAndResume = async (body: Envelope, actor: string, root: string): Promise<Answer | undefined> => {
    const marker = {};
    rootChanges.add(marker);
    try {
      const session = await requestStepUp(body, id, actor, root, AbortSignal.any([signal, context]));
      if (!session) return;
      // A code or handoff minted on the retired lineage is no longer
      // usable. The corresponding flow must start anew.
      if (!repeatable || path.endsWith("/authorize/complete") || path === "/me/mfa/totp/finish" || window.expired()) {
        report(id, "Verification complete", "Start this operation again. The earlier request cannot be reused.");
      }
      if (!await confirmResumption(session, id, requirements(body), window.remaining(), caller)) return;
      const active = caller ? AbortSignal.any([attemptSignal(false), caller]) : attemptSignal(false);
      const fresh = new Headers(headers);
      fresh.set(ROOT, session.lineage);
      await verifyOwner(fresh, active, undefined, session.restricted);
      active.throwIfAborted();
      if (window.expired()) throw expired();
      const held = currentHeldIdentity();
      if (held.account !== actor || held.lineage !== session.lineage) return;
      return prepare(url, { ...frozen, headers, signal: caller }, { remaining: window.remaining() })();
    } finally {
      rootChanges.delete(marker);
    }
  };

  const submit: PreparedRequest = async (afterRenewal = false) => {
    if (afterRenewal) {
      signal.throwIfAborted();
      if (!repeatable || isPublic || !canRenew) throw new Error("This request cannot be repeated.");
      await verifyOwner(headers, signal);
      signal.throwIfAborted();
    }
    let retry = false;
    for (;;) {
      if (retry) {
        signal.throwIfAborted();
        try {
          if (window.expired()) throw expired();
          const info = await checkedRead("/server/info", window.checks);
          if (info.ok) {
            announceActLifetime((await checkedBody(info, window.checks)).credential_act_ttl_ms, true);
          } else {
            window.shorten(0);
          }
          if (window.expired()) throw expired();
          if (!isPublic && !await verifyOwner(headers, window.checks, accountOnly ? key : undefined)) {
            if (await confirmRetry({
              kind: "retry", actID: id, reauthenticate: true, retryAt: Date.now(),
              title: "Sign in to recover this result", detail: "The old session is no longer accepted.",
            }, window.checks, window.arm())) continue;
            throw new Error("The operation was not repeated. The result remains unknown. Reference " + id);
          }
          signal.throwIfAborted();
          if (window.expired()) throw expired();
        } catch (error) {
          if (window.expired()) throw expired();
          if (!(error instanceof CheckUnavailable)) throw error;
          if (await confirmRetry({
            kind: "retry", actID: id, reauthenticate: false, retryAt: Date.now(),
            title: "Could not check the request", detail: "Nothing was repeated. Retry when the server is available.",
          }, window.checks, window.arm())) continue;
          if (window.expired()) throw expired();
          error.message = "Result unknown. Check the operation with the operator. Reference " + id;
          throw error;
        }
      }
      // Scope can be lost while renewal or a replay check is pending.
      // Refuse at the last synchronous point before every dispatch.
      if (workspace) checkGeneration();
      assertRunReachable(url);
      let res: Response | undefined;
      try {
        res = await fetch(url, { ...frozen, headers: new Headers(headers) });
      } catch (error) {
        if (signal.aborted || (!recoverable && !dispatch)) throw error;
        if (dispatch) report(id, "Result unknown", "Check the current status with the operator. Do not repeat this request.");
      }
      const stream = res?.ok && /^POST \/v1\/plugins\/[^/]+\/lifecycle\//.test(key);
      const body = res && !stream ? await inspect(res) : undefined;
      if (workspace) checkGeneration();
      const correlated = res ? checkActID(id, res, body) : false;
      const code = body?.error_code;
      // A refused enrollment proof and an expired access credential
      // both use 401. Only a readable refusal can distinguish the two.
      if (key === "POST /me/mfa/totp/finish" && res?.status === 401 && !body) {
        report(id, "Could not read the verification result", "The code was not repeated. Enter a fresh code or restart setup.");
      }
      const stale = retry && accountOnly && res?.status === 401 && code !== "mfa_invalid";
      if (res) {
        if (res.status === 403 && code === "step_up_required" && body?.challenge) {
          // A receipt check may follow a committed act. Never substitute
          // an elevated grant or a different actor for the original one.
          if (retry) report(id, "Result unknown", "Check the original operation before continuing.");
          const actor = headers.get(ACTOR);
          const root = headers.get(ROOT);
          if (!signal.aborted && workspace && !resumed && correlated && actor && root && path !== stepPath) {
            const answer = await verifyAndResume(body, actor, root);
            if (answer) return answer;
          }
          // No caller (including the auth decoder) receives a ticket.
          return { res: Response.json({ error_code: code, error: "Request not repeated. Review the action again." }, { status: 403 }), renew: false };
        }
        if (!signal.aborted) handleRefusal(res, body, key, workspace);
        if (retry && res.ok && !correlated) report(id, "Unconfirmed receipt", "Check the operation with the operator.");
        classify(key, id, res, body, correlated);
      }
      const busy = code === "credential_change_busy" || code === "password_hashing_busy" || res?.status === 429;
      // Even a 403 or 409 can follow a committed password write. A
      // truncated envelope cannot tell us whether the user got a receipt.
      const unreadable = res && !body && res.status !== 204 &&
        (res.ok || (res.status !== 401 && res.headers?.get("content-type")?.includes("json")));
      const lost = !res || res.status === 502 || res.status === 504 || unreadable || code === "credential_not_durable" || stale;
      if (dispatch && lost) report(id, "Result unknown", "Confirm the current state with the operator. Do not repeat this request.");
      // A refused login can be retried after throttling. Its lost answer,
      // in contrast, must never start another login.
      if (!signal.aborted && res?.status !== 422 && ((recoverable && lost) || (retryable && busy)) && code !== "idempotency_key_mismatch") {
        retry = await confirmRetry({
          kind: "retry", actID: id, reauthenticate: accountOnly && lost, retryAt: retryAt(res),
          title: busy ? "Request delayed" : "Result unknown",
          detail: busy ? "Wait before retrying the same request." :
            verifying ? "This code may have been used. Only the final recovery code can return a receipt. Otherwise restart sign-in." :
            "The server may have committed this change. An exact retry can recover a receipt. Do not reload or change the request.",
        }, window.checks, window.arm());
        if (retry) continue;
        if (window.expired() && !res && announced > 0) throw expired();
      }
      if (!res || (recoverable && lost && res.ok)) throw new Error("Result unknown. Check the operation with the operator. Reference " + id);
      return { res, renew: !resumed && !isPublic && canRenew && !retry && !stale && !signal.aborted && code !== "mfa_invalid" };
    }
  };
  const send: PreparedRequest = (renewed) => {
    window.watch();
    return submit(renewed).finally(window.stop);
  };
  return accountOnly && recoverable ? guardRoot(send, signal) : send;
}
