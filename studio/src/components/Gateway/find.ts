// How a list of people, teams or keys is searched and put in order.

import type { GatewayBudget } from "@/api/llmGateway";

import { limited } from "./budget";

/** One way to order the rows of a list, by its name in the page. */
export interface Order<T> {
  label: string;
  compare: (a: T, b: T) => number;
}

// As typed on any keyboard: "hélène" finds Helene, and the other way round.
const plain = (text: string): string => text.normalize("NFD").replace(/\p{M}/gu, "").toLowerCase();

/** matches reports whether every word that is searched is in one of the texts of a row. */
export function matches(search: string, texts: Array<string | undefined>): boolean {
  const all = plain(texts.filter(Boolean).join("\n"));
  return plain(search).split(/\s+/).every((word) => all.includes(word));
}

const collator = new Intl.Collator(undefined, { sensitivity: "base", numeric: true });

export const byName = <T>(name: (row: T) => string): Order<T> =>
  ({ label: "Name", compare: (a, b) => collator.compare(name(a), name(b)) });

export const monthOf = (b: GatewayBudget) => b.windows.find((w) => w.period === "month");

/** fullness is how much of its nearest limit a budget has used or holds: 1 when nothing is left, -1 without a limit. */
export const fullness = (b: GatewayBudget): number =>
  Math.max(-1, ...limited(b).map((w) => (w.limit > 0 ? (w.spent + w.held) / w.limit : 1)));

/** byBudget are the orders of the rows that have a budget: who spends, and who is about to be stopped. */
export const byBudget = <T extends { budget: GatewayBudget }>(): Order<T>[] => [
  { label: "Spent this month", compare: (a, b) => (monthOf(b.budget)?.spent ?? 0) - (monthOf(a.budget)?.spent ?? 0) },
  { label: "Nearest to a limit", compare: (a, b) => fullness(b.budget) - fullness(a.budget) },
];
