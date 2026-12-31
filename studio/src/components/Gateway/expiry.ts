/** Expiry is never (""), a number of days from now, or a day written yyyy-mm-dd. */
export type Expiry = string;

const DAY = 24 * 60 * 60 * 1000;
export const isDay = (e: Expiry): boolean => /^\d{4}-\d{2}-\d{2}$/.test(e);

/** expiresAt is the instant of an expiry: a day is over at its end, here. Null is a day nobody wrote. */
export function expiresAt(e: Expiry, now: number = Date.now()): string | undefined | null {
  if (e === "") return undefined;
  if (/^\d+$/.test(e)) return new Date(now + Number(e) * DAY).toISOString();
  if (!isDay(e)) return null;
  const end = new Date(`${e}T23:59:59`);
  return Number.isNaN(end.getTime()) ? null : end.toISOString();
}
