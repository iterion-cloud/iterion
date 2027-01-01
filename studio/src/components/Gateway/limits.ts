import type { GatewayBudget } from "@/api/llmGateway";

import { PERIODS, periodName, type Period } from "./budget";
import { eurosText, formatEuros, parseEuros } from "./money";

/** Amounts are the limits as typed. */
export type Amounts = Record<Period, string>;

/** LimitsDraft is what a form holds: the amounts as typed, and the models. */
export interface LimitsDraft {
  amounts: Amounts;
  /** every model, or only those of the list. */
  only: boolean;
  models: string[];
}

export const NO_LIMITS: LimitsDraft = { amounts: { day: "", week: "", month: "", total: "" }, only: false, models: [] };

export function amountsOf(limits: Record<string, number>): Amounts {
  const amounts = { ...NO_LIMITS.amounts };
  for (const p of PERIODS) {
    const limit = limits[p];
    if (limit !== undefined) amounts[p] = eurosText(limit);
  }
  return amounts;
}

export function draftOf(b: GatewayBudget): LimitsDraft {
  return { amounts: amountsOf(b.limits), only: b.models.length > 0, models: b.models };
}

/** limitsText is limits in a sentence, empty when there is none. */
export const limitsText = (limits: Record<string, number>): string =>
  PERIODS.flatMap((p) => {
    const limit = limits[p];
    return limit === undefined ? [] : [`${formatEuros(limit)} ${p === "total" ? "in total" : `per ${p}`}`];
  }).join(", ");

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
export function readLimits(d: LimitsDraft): { limits: Record<string, number>; models: string[] } | { error: string } {
  const read = readAmounts(d.amounts);
  if ("error" in read) return read;
  if (d.only && d.models.length === 0) return { error: "Choose one model at least, or allow them all." };
  return { ...read, models: d.only ? d.models : [] };
}
