// What a report of the usage is asked, and how its lines read.

import type { GatewayUsageLine, UsageScope } from "@/api/llmGateway";

export type Period = "month" | "last" | "week" | "days";

export interface Days {
  from: string;
  to: string;
}

const DAY = 86_400_000;
const iso = (t: number): string => new Date(t).toISOString().slice(0, 10);

/**
 * daysOf are the days of a period, from the day it is in the time zone of the budgets.
 * This month has none: the server knows which one it is.
 */
export function daysOf(period: Period, today: string, chosen: Days): Partial<Days> {
  const [year = 0, month = 1] = today.split("-").map(Number);
  switch (period) {
    case "month":
      return {};
    case "last":
      return { from: iso(Date.UTC(year, month - 2, 1)), to: iso(Date.UTC(year, month - 1, 0)) };
    case "week":
      return { from: iso(Date.parse(today) - 6 * DAY), to: today };
    case "days":
      return chosen;
  }
}

const text = new Intl.DateTimeFormat("en-US", { dateStyle: "medium", timeZone: "UTC" });

/** dayText is a day of the budgets, whatever the time zone of the browser. */
export const dayText = (day: string): string => (Number.isNaN(Date.parse(day)) ? day : text.format(Date.parse(day)));

/** Way is one thing that tells the lines of a report apart. */
export type Way = "org" | "team" | "member" | "key" | "model" | "provider" | "day";

export const WAY: Record<Way, string> = {
  org: "Organization",
  team: "Team",
  member: "Person",
  key: "Key",
  model: "Model",
  provider: "Provider",
  day: "Day",
};

/** Ways are one or more. */
export type Ways = [Way, ...Way[]];

/** waysOf are those that make sense in a scope, the most useful first. */
export function waysOf(scope: UsageScope): Ways {
  switch (scope.level) {
    case "platform":
      return ["org", "team", "member", "key", "model", "provider", "day"];
    case "org":
      return ["team", "member", "key", "model", "day"];
    case "team":
      return ["member", "key", "model", "day"];
    case "mine":
      return ["key", "model", "day"];
  }
}

const org = (l: GatewayUsageLine): string => l.org_name || l.org_id || "";
const team = (l: GatewayUsageLine): string => l.team_name || l.team_id || "";
const person = (l: GatewayUsageLine): string => l.user_name || l.user_id || "";

const UNNAMED = "—";

/** cellOf names what a line is about, and where it belongs when the page around does not say it. */
export function cellOf(way: Way, l: GatewayUsageLine, scope: UsageScope): { name: string; of?: string } {
  const above = scope.level === "platform" || scope.level === "org";
  switch (way) {
    case "org":
      return { name: org(l) };
    case "team":
      return { name: team(l), of: scope.level === "platform" ? org(l) : undefined };
    case "member":
      return { name: person(l) || "Keys of the team and its bots", of: above ? team(l) : undefined };
    case "key": {
      const owner = person(l) || (l.bot ? `Bot ${l.bot}` : "The team");
      const parts = [scope.level === "mine" ? "" : owner, above ? team(l) : ""].filter(Boolean);
      return { name: l.key_name || (l.key_last4 ? `…${l.key_last4}` : l.key_id || UNNAMED), of: parts.join(", ") || undefined };
    }
    case "model":
      return { name: l.model || UNNAMED };
    case "provider":
      return { name: l.provider || UNNAMED };
    case "day":
      return { name: dayText(l.day ?? "") };
  }
}

/** ordered puts the days in their order, the last one first. Anything else stays the dearest first. */
export const ordered = (by: Way, lines: GatewayUsageLine[]): GatewayUsageLine[] =>
  by === "day" ? [...lines].sort((a, b) => (b.day ?? "").localeCompare(a.day ?? "")) : lines;
