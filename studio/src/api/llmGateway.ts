// REST client of the LLM gateway's administration (ADR-196). Mirrors
// pkg/server/llm_gateway_routes.go: amounts are whole micro-euros before tax, and an
// edit carries the revision its author read.

import { ApiError } from "./client";
import type { components } from "./schema";
import { apiDelete, apiGet, apiGetText, apiPatch, apiPost, apiPut } from "./typed";
import { errorMessage } from "@/lib/errorHints";

type Schemas = components["schemas"];
export type GatewayBudget = Schemas["GatewayBudgetView"];
export type GatewayWindow = Schemas["GatewayWindowView"];
export type GatewayQuota = Schemas["GatewayQuotaView"];
export type GatewayAbove = Schemas["GatewayAbove"];
export type GatewayKey = Schemas["GatewayKeyView"];
export type GatewayKeys = Schemas["GatewayKeysView"];
export type GatewayIssued = Schemas["GatewayIssuedView"];
export type GatewayMember = Schemas["GatewayMemberLine"];
export type GatewayTeam = Schemas["GatewayTeamView"];
export type GatewayMine = Schemas["GatewayMyView"];
export type GatewayMyTeam = Schemas["GatewayMyTeamView"];
export type GatewayCallable = Schemas["GatewayCallable"];
export type NewGatewayKey = Schemas["GatewayCreateKeyRequest"];
export type GatewayUsage = Schemas["GatewayUsageView"];
export type GatewayUsageLine = Schemas["GatewayUsageLine"];

// Every query of the gateway starts with this key: one write changes what several
// of them show.
export const GATEWAY_QUERY = "llm-gateway";

export const getMyGateway = (page?: { team_id: string; after: string }): Promise<GatewayMine> =>
  apiGet("/api/me/gateway", { query: page });

export const getTeamGateway = (team: string): Promise<GatewayTeam> =>
  apiGet("/api/teams/{id}/gateway", { params: { id: team } });

export const listGatewayKeys = (team: string, after?: string): Promise<GatewayKeys> =>
  apiGet("/api/teams/{id}/gateway/keys", { params: { id: team }, query: { after } });

/** UsageScope is whose usage a report is about: "mine" is what the caller used in a team. */
export type UsageScope = { level: "platform" } | { level: "org" | "team" | "mine"; id: string };

/** UsageAsk says which days, this month without them, and what tells the lines apart, separated by commas. */
export interface UsageAsk {
  from?: string;
  to?: string;
  by: string;
}

export function getGatewayUsage(scope: UsageScope, query: UsageAsk & { format?: "csv" }, get = apiGet): Promise<GatewayUsage> {
  switch (scope.level) {
    case "platform":
      return get("/api/gateway/usage", { query });
    case "org":
      return get("/api/orgs/{id}/gateway/usage", { params: { id: scope.id }, query });
    case "team":
      return get("/api/teams/{id}/gateway/usage", { params: { id: scope.id }, query });
    case "mine":
      return get("/api/me/gateway/usage", { query: { ...query, team_id: scope.id } });
  }
}

/** getGatewayUsageFile is the same report, whole, for a spreadsheet: the schema types its JSON alone. */
export const getGatewayUsageFile = (scope: UsageScope, ask: UsageAsk): Promise<string> =>
  getGatewayUsage(scope, { ...ask, format: "csv" }, apiGetText as unknown as typeof apiGet) as Promise<unknown> as Promise<string>;

// The three gestures every budget takes.
export interface BudgetWrites {
  limits: (body: Schemas["GatewayLimitsRequest"]) => Promise<GatewayBudget>;
  pause: (body: Schemas["GatewayPauseRequest"]) => Promise<GatewayBudget>;
  topUp: (body: Schemas["GatewayTopUpRequest"]) => Promise<GatewayBudget>;
}

export function memberBudget(team: string, user: string): BudgetWrites {
  const params = { id: team, user_id: user };
  return {
    limits: (body) => apiPut("/api/teams/{id}/gateway/members/{user_id}/limits", { params, body }),
    pause: (body) => apiPut("/api/teams/{id}/gateway/members/{user_id}/pause", { params, body }),
    topUp: (body) => apiPut("/api/teams/{id}/gateway/members/{user_id}/top-up", { params, body }),
  };
}

export function keyBudget(team: string, key: string): BudgetWrites {
  const params = { id: team, key_id: key };
  return {
    limits: (body) => apiPut("/api/teams/{id}/gateway/keys/{key_id}/limits", { params, body }),
    pause: (body) => apiPut("/api/teams/{id}/gateway/keys/{key_id}/pause", { params, body }),
    topUp: (body) => apiPut("/api/teams/{id}/gateway/keys/{key_id}/top-up", { params, body }),
  };
}

export const setMemberKeys = (team: string, rev: number, on: boolean): Promise<GatewayBudget> =>
  apiPut("/api/teams/{id}/gateway/member-keys", { params: { id: team }, body: { rev, member_keys: on } });

export const setMemberLimits = (
  team: string,
  rev: number,
  limits: Record<string, number>,
  quotas: Record<string, number>,
): Promise<GatewayBudget> =>
  apiPut("/api/teams/{id}/gateway/member-limits", { params: { id: team }, body: { rev, member_limits: limits, member_quotas: quotas } });

export const reopenMember = (team: string, user: string, rev: number): Promise<GatewayBudget> =>
  apiPost("/api/teams/{id}/gateway/members/{user_id}/reopen", { params: { id: team, user_id: user }, body: { rev } });

export const createGatewayKey = (team: string, body: NewGatewayKey): Promise<GatewayIssued> =>
  apiPost("/api/teams/{id}/gateway/keys", { params: { id: team }, body });

export const rotateGatewayKey = (team: string, key: string, rev: number, overlapSeconds: number): Promise<GatewayIssued> =>
  apiPost("/api/teams/{id}/gateway/keys/{key_id}/rotate", {
    params: { id: team, key_id: key },
    body: { rev, overlap_seconds: overlapSeconds },
  });

export const endKeyOverlap = (team: string, key: string, rev: number): Promise<GatewayKey> =>
  apiPost("/api/teams/{id}/gateway/keys/{key_id}/end-overlap", { params: { id: team, key_id: key }, body: { rev } });

export const editGatewayKey = (team: string, key: string, body: Schemas["GatewayEditKeyRequest"]): Promise<GatewayKey> =>
  apiPatch("/api/teams/{id}/gateway/keys/{key_id}", { params: { id: team, key_id: key }, body });

export const revokeGatewayKey = (team: string, key: string): Promise<GatewayKey> =>
  apiDelete("/api/teams/{id}/gateway/keys/{key_id}", { params: { id: team, key_id: key } });

// drawRequest names one creation: sent again after a lost answer, it never issues
// a second key.
export function drawRequest(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
}

// The creations nobody is known to have been answered, by what was asked and who
// asked it. They outlive their form: the same key asked for again after a lost
// answer, from a form opened anew, is not a second one. Another key, or another
// person's, is. A page loaded again forgets them, and lists the key instead.
const unanswered = new Map<string, string>();

/** creationOf is the request that creates what is asked: the same until it is spent. */
export function creationOf(asked: string): string {
  const request = unanswered.get(asked) ?? drawRequest();
  unanswered.set(asked, request);
  return request;
}

/** spendCreation is for a creation the server is known to have made. */
export const spendCreation = (asked: string): void => void unanswered.delete(asked);

export interface GatewayFailure {
  text: string;
  code?: string;
}

const SAID: Record<string, string> = {
  gateway_conflict: "Somebody changed this since you read it. What you see now is up to date: check it, then try again.",
  gateway_window_over: "That period is over. What you see now is the current one: check it, then try again.",
  gateway_not_active: "The organization, the team or the member is not active in iterion.",
  gateway_not_open: "The LLM gateway is not open to this team: its organization has to give it a budget first.",
  gateway_member_closed: "This member's access was closed when they left the team. Open it again first.",
  gateway_member_keys_off: "This team does not let its members create keys. Ask one of its administrators.",
  gateway_key_exists: "Your first attempt did create the key, and its secret cannot be shown again. Find the key in the list, then rotate it to get another secret, or revoke it.",
  gateway_key_revoked: "This key is revoked.",
  gateway_key_disabled: "This key is disabled since its team changed organization. Create another key.",
  gateway_admin_required: "Only an administrator of the LLM gateway at this level can do this.",
  gateway_not_configured: "This iterion has no LLM gateway.",
  gateway_done_unread: "It was done, and the gateway does not answer any more. Reload the page to see the result.",
  not_found: "It no longer exists. Reload the page.",
};

// gatewayFailure says what a failed write means for its author. Without an answer
// that refuses it, the write may have been made, and it never says that it was not.
// An answer of success that nobody could read is one of those.
export function gatewayFailure(e: unknown, tried: "write" | "read" = "write"): GatewayFailure {
  const code = e instanceof ApiError ? e.errorCode : undefined;
  if (code && SAID[code]) return { text: SAID[code], code };
  if (e instanceof ApiError && e.status >= 400 && e.status < 500) {
    return { text: (e.detail ?? e.message).replace(/^gateway administration: (ledger: |catalog: )?/, ""), code };
  }
  if (e instanceof ApiError || e instanceof TypeError) {
    return {
      text: tried === "read" ? "The gateway did not answer." : "The gateway did not answer, and what you asked may have been done. Check what you see before you try again.",
      code,
    };
  }
  return { text: errorMessage(e), code };
}
