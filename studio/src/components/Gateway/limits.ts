import type { GatewayBudget } from "@/api/llmGateway";

import { PERIODS, periodName, type Period } from "./budget";
import { eurosText, parseEuros } from "./money";

/** LimitsDraft is what a form holds: the amounts as typed, and the models. */
export interface LimitsDraft {
  amounts: Record<Period, string>;
  /** every model, or only those of the list. */
  only: boolean;
  models: string[];
}

export const NO_LIMITS: LimitsDraft = { amounts: { day: "", week: "", month: "", total: "" }, only: false, models: [] };

export function draftOf(b: GatewayBudget): LimitsDraft {
  const amounts = { ...NO_LIMITS.amounts };
  for (const p of PERIODS) {
    const limit = b.limits[p];
    if (limit !== undefined) amounts[p] = eurosText(limit);
  }
  return { amounts, only: b.models.length > 0, models: b.models };
}

/**
 * readLimits is what the server takes, or why it would not. An empty list of models
 * allows them all there, so a choice of none is refused here.
 */
export function readLimits(d: LimitsDraft): { limits: Record<string, number>; models: string[] } | { error: string } {
  const limits: Record<string, number> = {};
  for (const p of PERIODS) {
    if (d.amounts[p].trim() === "") continue;
    const micros = parseEuros(d.amounts[p]);
    if (micros === null) return { error: `${periodName(p)}: write an amount in euros such as 1200 or 12.50.` };
    limits[p] = micros;
  }
  if (d.only && d.models.length === 0) return { error: "Choose one model at least, or allow them all." };
  return { limits, models: d.only ? d.models : [] };
}
