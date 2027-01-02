// What a budget of the LLM gateway means, in words. A call leaves only if every
// budget it counts on lets it: the platform's, the organization's, the team's, the
// member's and the key's.

import type { GatewayAbove, GatewayBudget, GatewayKey, GatewayMember, GatewayWindow } from "@/api/llmGateway";

export const PERIODS = ["day", "week", "month", "total"] as const;
export type Period = (typeof PERIODS)[number];

export const PERIOD_NAME: Record<Period, string> = { day: "Daily", week: "Weekly", month: "Monthly", total: "Total" };

export const periodName = (p: string): string => PERIOD_NAME[p as Period] ?? p;

/** QUOTAS are the numbers of calls that a budget can bound. */
export const QUOTAS = ["calls_minute", "searches_day"] as const;
export type Quota = (typeof QUOTAS)[number];

const QUOTA_NAME: Record<Quota, string> = { calls_minute: "Calls per minute", searches_day: "Web searches per day" };

export const quotaName = (q: string): string => QUOTA_NAME[q as Quota] ?? q;

export type LimitedWindow = GatewayWindow & { limit: number; available: number };

/** limited are the windows that have a limit, shortest first. */
export const limited = (b: GatewayBudget): LimitedWindow[] =>
  b.windows.filter((w): w is LimitedWindow => w.limit !== undefined && w.available !== undefined);

/** tightest is the window that stops the calls first. */
export const tightest = (b: GatewayBudget): LimitedWindow | undefined =>
  limited(b).reduce<LimitedWindow | undefined>((least, w) => (least && least.available <= w.available ? least : w), undefined);

const STOPS: Record<string, string> = {
  paused: "paused",
  removed: "closed when they left the team",
  account: "closed with their account",
  inactive: "closed because the team or the organization is not active",
  ending: "closing",
};

/** stopText says why a budget is closed. A stop this studio does not know is named. */
export const stopText = (b: GatewayBudget): string =>
  (b.stops ?? []).map((s) => STOPS[s.stop] ?? s.stop).join(", ");

/** reopening says what opens again a member's closed budget. iterion lifts by itself what it put, and nothing else. */
export function reopening(b: GatewayBudget): string {
  const byHand = hasStop(b, "removed") || hasStop(b, "paused");
  const byItself = (b.stops ?? []).some((s) => s.stop !== "removed" && s.stop !== "paused");
  const active = "once your account, the team and the organization are active";
  if (!byHand) return `It opens again by itself ${active}.`;
  return `An administrator of the team opens it again${byItself ? `, ${active}` : ""}.`;
}

export const hasStop = (b: GatewayBudget, stop: string): boolean => (b.stops ?? []).some((s) => s.stop === stop);

const HOW: Record<string, string> = {
  paused: "is paused",
  closed: "is closed",
  unopened: "has no budget yet",
  exhausted: "has nothing left to spend for now",
  blocked: "admits no call",
};

/** onlyFreeAbove reports whether calls that cost nothing still pass the budgets above. */
export const onlyFreeAbove = (above: GatewayAbove): boolean =>
  [above.platform, above.org, above.team].every((s) => s === undefined || s === "open" || s === "exhausted");

/** blockedAbove says which budgets above this one refuse the calls, every one or those that cost. */
export function blockedAbove(above: GatewayAbove): string[] {
  const levels: Array<[string, string | undefined]> = [
    ["The whole gateway", above.platform],
    ["The organization", above.org],
    ["The team", above.team],
  ];
  return levels.flatMap(([who, state]) =>
    state === undefined || state === "open" ? [] : [`${who} ${HOW[state] ?? `is ${state}`}.`]);
}

const OVER: Record<string, string> = {
  revoked: "This key is revoked. Nothing can be changed any more.",
  expired: "This key has expired. Nothing can be changed any more.",
};

/** over says why a key never works again, undefined for the others. */
export const over = (k: GatewayKey): string | undefined => OVER[k.state];

/** ended tells the keys that never work again. */
export const ended = (k: GatewayKey): boolean => over(k) !== undefined;

export const KEY_STATE: Record<string, { label: string; variant: "success" | "warning" | "danger" | "neutral"; why?: string }> = {
  active: { label: "Active", variant: "success" },
  disabled: { label: "Disabled", variant: "warning", why: "Its team changed organization. Create another key." },
  revoked: { label: "Revoked", variant: "danger" },
  expired: { label: "Expired", variant: "neutral" },
};

export const personName = (m: GatewayMember): string => m.name || m.email || m.user_id;

export const keyName = (k: GatewayKey): string => k.name || `…${k.last4}`;
