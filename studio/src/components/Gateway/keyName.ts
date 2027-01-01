// The names of the keys follow one convention, so that a list of them, or an
// invoice, reads by itself: team/person/tool for somebody's, services/bot/team or
// services/service/team for the others. It is only suggested: who uses a key is a
// field of its own, and no right depends on the name.

/** part makes one segment of a name: lower case, without accents, spaces or slashes. */
export const part = (s: string): string =>
  s
    .normalize("NFD")
    .replace(/\p{M}/gu, "")
    .toLowerCase()
    .replace(/[^a-z0-9.]+/g, "-")
    .replace(/^[-.]+|[-.]+$/g, "");

/** personPart is how the convention writes somebody: what their address has before the @. */
export const personPart = (p: { email?: string; name?: string }): string =>
  part((p.email ?? "").replace(/@.*$/, "").replace(/\+.*$/, "") || (p.name ?? ""));

export type KeyUser = { person: { email?: string; name?: string } } | { bot: string } | { service: string };

/** MOST is how long a name may be. */
export const MOST = 100;

/** suggestedName is the name a key would have, empty until all of its parts are known, or when they do not fit. */
export function suggestedName(team: string, user: KeyUser, tool: string): string {
  const parts =
    "person" in user
      ? [part(team), personPart(user.person), part(tool)]
      : ["services", part("bot" in user ? user.bot : user.service), part(team)];
  const name = parts.join("/");
  return parts.every(Boolean) && name.length <= MOST ? name : "";
}
