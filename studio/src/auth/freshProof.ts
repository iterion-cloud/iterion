import { newActID } from "@/api/actID";
import { isScopedPane, scopePrefix, STUDIO_BASE } from "@/lib/scope";
import { isLocalPath } from "./returnTo";

const KEY = "iterion.fresh-proof";
export const proofReturn = "/auth/reauth-return";

// The restricted screen and its step-up dialog must keep the original
// invitation, CLI or Agora request in this tab, including across provider redirects.
export function needsSeparateSignIn(): boolean {
  return !isScopedPane() && /^\/(?:invitations\/accept|cli-auth|agora-auth)\/?$/.test(window.location.pathname);
}

export function openSignInTab() {
  window.open("/login?reauth=1", "_blank", "noopener,noreferrer");
}

// Preserve only a review screen. Never store an invitation, form, CLI
// authorization, query string or arbitrary URL supplied by another page.
function reviewScreen(path: string): string {
  const fallback = STUDIO_BASE + "/account?tab=security";
  if (!isLocalPath(path)) return fallback;
  const { pathname } = new URL(path, window.location.origin);
  if (pathname === "/studio/admin/settings/mfa-policy") return pathname;
  if (/^\/studio\/orgs\/[a-zA-Z0-9_-]+$/.test(pathname)) return pathname + "?tab=governance";
  if (/^\/studio\/teams\/[a-zA-Z0-9_-]+$/.test(pathname)) return pathname + "?tab=mfa-policy";
  return /^\/studio\/admin(?:\/[a-z-]+)?$/.test(pathname) ? pathname : fallback;
}

export function freshReturnURL(user: string, returnTo: string): string {
  try {
    const id = newActID();
    const target = reviewScreen(returnTo.replace(/^~/, ""));
    sessionStorage.setItem(KEY, JSON.stringify({ id, user, target, expires: Date.now() + 10 * 60_000 }));
    return proofReturn + "?id=" + id;
  } catch {
    return proofReturn;
  }
}

export function freshLoginURL(user: string, returnTo: string): string {
  return "/login?" + new URLSearchParams({ reauth: "1", next: freshReturnURL(user, returnTo) });
}

export function reauthenticate(user: string, returnTo: string) {
  if (isScopedPane()) {
    const connId = scopePrefix().replace(/^\/x\//, "");
    window.parent?.postMessage({ source: "iterion-pane", type: "auth-expired", connId }, "*");
    return;
  }
  window.location.assign(freshLoginURL(user, returnTo));
}

function proofTarget(user: string | undefined, search: string, consume: boolean): string | null {
  try {
    const raw = sessionStorage.getItem(KEY);
    if (consume) sessionStorage.removeItem(KEY);
    const record = JSON.parse(raw ?? "null");
    if (user && record?.user === user && record.expires > Date.now() &&
        typeof record.id === "string" && record.id === new URLSearchParams(search).get("id") &&
        typeof record.target === "string" && record.target === reviewScreen(record.target)) return record.target;
  } catch {
    // A disabled or corrupt tab store cannot vouch for a return.
  }
  return null;
}

export function consumeProofReturn(user: string | undefined, search: string): string | null {
  return proofTarget(user, search, true);
}

export function matchesProofReturn(user: string, next: unknown): boolean {
  if (typeof next !== "string" || !isLocalPath(next)) return false;
  const url = new URL(next, window.location.origin);
  return url.pathname === proofReturn && !!proofTarget(user, url.search, false);
}
