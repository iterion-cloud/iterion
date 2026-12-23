import type { components } from "@/api/schema";
import type { AuthSession } from "@/api/auth";
import { defaultReturnTo, isLocalPath } from "./returnTo";

type Prompt = components["schemas"]["Prompt"];
type Destination = string | ((session: AuthSession) => string);
export interface SignInAttempt {
  version: number;
  prompt: Prompt | null;
  next: Destination;
  changed: boolean;
  abort: AbortController;
  error?: string;
  step?: Record<string, unknown>;
}

const supported = new Set(["totp", "password", "link", "recovery", "email_otp"]);

function nonempty(value: unknown): value is string {
  return typeof value === "string" && value.trim().length > 0;
}

export function readPrompt(raw: unknown): Prompt | null {
  const p = raw as Partial<Prompt> | null;
  if (!nonempty(p?.ticket) || !nonempty(p.expires_at) || !(Date.parse(p.expires_at) > Date.now()) ||
      !Array.isArray(p.methods) || !p.methods.every(nonempty) || !Array.isArray(p.factors)) return null;
  const methods = p.methods;
  const factors = [];
  for (const f of p.factors) {
    if (!nonempty(f?.id) || !nonempty(f.kind) || !methods.includes(f.kind)) return null;
    if (supported.has(f.kind)) factors.push({ id: f.id, kind: f.kind });
  }
  return factors.length ? { ticket: p.ticket, expires_at: p.expires_at, factors, methods } : null;
}

let version = 0;
let attempt: SignInAttempt | null = null;
const listeners = new Set<() => void>();

export function subscribeSignIn(listener: () => void) {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

export function currentSignIn() {
  return attempt;
}

function replace(next: SignInAttempt | null) {
  attempt?.abort.abort();
  attempt = next;
  for (const listener of listeners) listener();
}

export function endSignIn() {
  if (attempt) replace(null);
}

export function failSignIn(message: string) {
  if (attempt) replace({ ...attempt, prompt: null, error: message, abort: new AbortController() });
}

function start(raw: unknown, next: Destination, changed: boolean, step?: Record<string, unknown>) {
  const prompt = readPrompt(raw);
  replace({ version: ++version, prompt, next, changed, step, abort: new AbortController(),
    error: prompt ? undefined : "This challenge expired or needs a different verification method. Restart sign-in or ask your administrator for help." });
}

// Only the MFA branch owns the prompt. Never transfer an entire error,
// session or form to the next screen.
export function continueChallenge(error: unknown, next: Destination, changed = false): boolean {
  const reply = error as { status?: number; body?: { error_code?: unknown; challenge?: unknown } } | null;
  if (reply?.status !== 403 || reply.body?.error_code !== "mfa_required") return false;
  start(reply.body.challenge, next, changed);
  return true;
}

export function safeDestination(value: unknown): string {
  if (typeof value !== "string" || !isLocalPath(value)) return defaultReturnTo();
  const url = new URL(value, window.location.origin);
  return isLocalPath(url.pathname) && url.pathname !== "/login" ? value : defaultReturnTo();
}

export function consumeStudioChallenge() {
  const node = document.getElementById("iterion-sign-in");
  if (!node) return;
  node.remove();
  history.replaceState(null, "", "/login?reauth=1");
  try {
    const payload = JSON.parse(node.textContent ?? "");
    if (payload && "step_up" in payload && !payload.step_up?.act_id) throw new Error();
    start(payload.challenge, safeDestination(payload.next), false, payload.step_up);
  } catch {
    start(null, defaultReturnTo(), false);
  }
}

// A forced rotation receives the rejected primary through this one-use
// handoff within the same document. Reload falls back to manual entry.
let pending: { email: string; password: string } | undefined;
let timer: ReturnType<typeof setTimeout> | undefined;

export function takeTemporaryPassword() {
  const value = pending;
  pending = undefined;
  clearTimeout(timer);
  return value;
}

export function handOffTemporaryPassword(email: string, password: string) {
  takeTemporaryPassword();
  pending = { email, password };
  timer = setTimeout(takeTemporaryPassword, 30_000);
}

export function forgetSignIn() {
  takeTemporaryPassword();
  endSignIn();
}
