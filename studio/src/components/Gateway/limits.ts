import type { GatewayBudget } from "@/api/llmGateway";

import { PERIODS, periodName, QUOTAS, quotaName, type Period, type Quota } from "./budget";
import { eurosText, formatEuros, parseEuros } from "./money";

/** Amounts are the limits as typed. */
export type Amounts = Record<Period, string>;

/** Counts are the quotas as typed. */
export type Counts = Record<Quota, string>;

export const NO_COUNTS: Counts = { calls_minute: "", searches_day: "" };

/** LimitsDraft is what a form holds: the amounts and the quotas as typed, and the models. */
export interface LimitsDraft {
  amounts: Amounts;
  counts: Counts;
  /** every model, or only those of the list. */
  only: boolean;
  models: string[];
}

export const NO_LIMITS: LimitsDraft = { amounts: { day: "", week: "", month: "", total: "" }, counts: NO_COUNTS, only: false, models: [] };

export function amountsOf(limits: Record<string, number>): Amounts {
  const amounts = { ...NO_LIMITS.amounts };
  for (const p of PERIODS) {
    const limit = limits[p];
    if (limit !== undefined) amounts[p] = eurosText(limit);
  }
  return amounts;
}

export function countsOf(quotas: Record<string, number>): Counts {
  const counts = { ...NO_COUNTS };
  for (const q of QUOTAS) {
    const most = quotas[q];
    if (most !== undefined) counts[q] = String(most);
  }
  return counts;
}

/** quotasOf are the quotas of a budget, by name. */
export const quotasOf = (b: GatewayBudget): Record<string, number> => Object.fromEntries(b.quotas.map((q) => [q.quota, q.most]));

export function draftOf(b: GatewayBudget): LimitsDraft {
  return { amounts: amountsOf(b.limits), counts: countsOf(quotasOf(b)), only: b.models.length > 0, models: b.models };
}

/** limitsText is limits in a sentence, empty when there is none. */
export const limitsText = (limits: Record<string, number>): string =>
  PERIODS.flatMap((p) => {
    const limit = limits[p];
    return limit === undefined ? [] : [`${formatEuros(limit)} ${p === "total" ? "in total" : `per ${p}`}`];
  }).join(", ");

/** quotasText is quotas in a sentence, empty when there is none. */
export const quotasText = (quotas: Record<string, number>): string =>
  QUOTAS.flatMap((q) => {
    const most = quotas[q];
    return most === undefined ? [] : [`${most} ${q === "calls_minute" ? "calls per minute" : "web searches per day"}`];
  }).join(", ");

/** boundsText is the limits and the quotas of a budget in one sentence, empty when there is none. */
export const boundsText = (b: GatewayBudget): string => [limitsText(b.limits), quotasText(quotasOf(b))].filter(Boolean).join(", ");

/** MAX_COUNT is the highest quota the server takes. */
const MAX_COUNT = 1_000_000_000;

/** parseCount reads a number of calls, null when the server would not take it. */
export const parseCount = (text: string): number | null =>
  /^\d+$/.test(text.trim()) && Number(text.trim()) <= MAX_COUNT ? Number(text.trim()) : null;

/** readCounts is what the server takes, or why it would not. */
export function readCounts(counts: Counts): { quotas: Record<string, number> } | { error: string } {
  const quotas: Record<string, number> = {};
  for (const q of QUOTAS) {
    if (counts[q].trim() === "") continue;
    const most = parseCount(counts[q]);
    if (most === null) return { error: `${quotaName(q)}: write a whole number such as 30.` };
    quotas[q] = most;
  }
  return { quotas };
}

/** readAmounts is what the server takes, or why it would not. */
export function readAmounts(amounts: Amounts): { limits: Record<string, number> } | { error: string } {
  const limits: Record<string, number> = {};
  for (const p of PERIODS) {
    if (amounts[p].trim() === "") continue;
    const micros = parseEuros(amounts[p]);
    if (micros === null) return { error: `${periodName(p)}: write an amount in euros such as 1200 or 12.50.` };
    limits[p] = micros;
  }
  return { limits };
}

/**
 * readLimits is what the server takes, or why it would not. An empty list of models
 * allows them all there, so a choice of none is refused here.
 */
export function readLimits(
  d: LimitsDraft,
): { limits: Record<string, number>; quotas: Record<string, number>; models: string[] } | { error: string } {
  const read = readAmounts(d.amounts);
  if ("error" in read) return read;
  const counted = readCounts(d.counts);
  if ("error" in counted) return counted;
  if (d.only && d.models.length === 0) return { error: "Choose one model at least, or allow them all." };
  return { ...read, ...counted, models: d.only ? d.models : [] };
}
