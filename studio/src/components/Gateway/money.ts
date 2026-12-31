// Amounts of the LLM gateway are whole micro-euros, before tax. A budget is never
// computed in floating point: what is typed is read digit by digit.

const MICROS = 1_000_000;
/** The most one limit or one top-up can be, in micro-euros (ledger.MaxLimit). */
export const MOST = 1e15;

/**
 * parseEuros reads an amount as typed, or returns null. One dot or comma marks the
 * decimals. A comma before three digits is refused: "1,200" is 1200 to one reader
 * and 1.2 to another.
 */
export function parseEuros(text: string): number | null {
  const m = /^(\d{1,10})(?:([.,])(\d{1,6}))?$/.exec(text.trim().replace(/^€\s*|\s*€$/g, ""));
  if (!m) return null;
  const [, whole = "", mark, decimals = ""] = m;
  if (mark === "," && decimals.length === 3) return null;
  const micros = Number(whole + decimals.padEnd(6, "0"));
  return micros <= MOST ? micros : null;
}

/** eurosText is an amount the way parseEuros reads it, exact: "300", "0.5". */
export function eurosText(micros: number): string {
  const digits = String(micros).padStart(7, "0");
  const decimals = digits.slice(-6).replace(/0+$/, "");
  return digits.slice(0, -6) + (decimals && `.${decimals}`);
}

const CENT = MICROS / 100;
const exact = new Intl.NumberFormat("en-US", { style: "currency", currency: "EUR", maximumFractionDigits: 6 });

/** formatEuros is an amount in full: two decimals, and more only if it has them. */
export const formatEuros = (micros: number): string => exact.format(micros / MICROS);

// To the cent, but for an amount under one cent, which is not nothing.
const rounded = (micros: number, round: (cents: number) => number): string =>
  formatEuros(Math.abs(micros) < CENT ? micros : round(micros / CENT) * CENT);

/** formatLeft is what is left, never more than there is. */
export const formatLeft = (micros: number): string => rounded(micros, Math.floor);

/** formatUsed is what was used, never less than it was. */
export const formatUsed = (micros: number): string => rounded(micros, Math.ceil);
