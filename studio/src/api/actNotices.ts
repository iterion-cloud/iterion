import type { LinkProofNeed } from "./linkProofNeed";

// The notice carries presentation data only. The request and its exact body
// stay on the suspended sender's stack until the user decides or it expires.
type Message = {
  title: string;
  detail: string;
  actID?: string;
};
export type ActNotice = Message & (
  | { kind: "warning" | "step-up" }
  | { kind: "proof"; factors: { id: string; kind: string }[] }
  | { kind: "resume" }
  | { kind: "link-proof"; missing: LinkProofNeed[] }
  | { kind: "retry"; reauthenticate: boolean; retryAt: number }
);

type Listener = () => void;
// "account_restricted": the account level alone refused; the workspace stays.
type RestrictionReason = "mfa_state_unknown" | "account_restricted";
type RestrictionListener = (reason?: RestrictionReason) => void;
const restrictions = new Set<RestrictionListener>();
const listeners = new Set<Listener>();
const pending = new Map<ActNotice, (retry: boolean) => void>();

export function subscribeRestriction(listener: RestrictionListener): () => void {
  restrictions.add(listener);
  return () => { restrictions.delete(listener); };
}

export function reconcileSession(reason?: RestrictionReason): void {
  for (const listener of restrictions) listener(reason);
}

// One epoch per identity/route. Team changes also end outstanding team
// writes, but cannot end recovery of a replaced account root.
let context = new AbortController();
let team = new AbortController();
export function attemptSignal(accountOnly: boolean): AbortSignal {
  return accountOnly ? context.signal : team.signal;
}

export function leaveActContext(teamOnly = false): void {
  team.abort();
  team = new AbortController();
  if (!teamOnly) {
    context.abort();
    context = new AbortController();
    for (const notice of pending.keys()) {
      if (notice.kind === "step-up") dismissNotice(notice);
    }
  }
}

function notify(): void {
  for (const listener of listeners) listener();
}

export function subscribeActNotices(listener: Listener): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
    if (!listeners.size) {
      for (const notice of pending.keys()) dismissNotice(notice);
    }
  };
}

export function hasPendingRetry(): boolean {
  return Array.from(pending.keys()).some((n) => n.kind === "retry");
}

export function currentActNotice(): ActNotice | null {
  return pending.keys().next().value ?? null;
}

export function dismissNotice(notice: ActNotice, retry = false): void {
  const resolve = pending.get(notice);
  if (!resolve) return;
  pending.delete(notice);
  resolve(retry);
  notify();
}

export function showNotice(notice: ActNotice): void {
  if (!listeners.size) return;
  pending.set(notice, () => {});
  notify();
}

export type StepSession = { account: string; previous: string; lineage: string; restricted: boolean };
export type AdoptStep = (reply: StepSession, signal: AbortSignal) => Promise<boolean>;
type ProofNotice = Extract<ActNotice, { kind: "proof" }>;
type AnswerProof = (choice: number, code: string, adopt: AdoptStep, signal: AbortSignal) => Promise<void>;
const answers = new WeakMap<ProofNotice, OmitSignal>();
type OmitSignal = (choice: number, code: string, adopt: AdoptStep) => Promise<void>;

export async function answerProof(notice: ProofNotice, choice: number, code: string, adopt: AdoptStep) {
  if (currentActNotice() === notice) await answers.get(notice)?.(choice, code, adopt);
}

export function askProof(notice: ProofNotice, signal: AbortSignal, remaining: number, answer: AnswerProof) {
  const request = new AbortController();
  const active = AbortSignal.any([signal, request.signal]);
  let sent = false;
  answers.set(notice, async (choice, code, adopt) => {
    if (sent || active.aborted) return;
    sent = true;
    try {
      await answer(choice, code, adopt, active);
      dismissNotice(notice, true);
    } catch {
      dismissNotice(notice);
    }
  });
  return confirmRetry(notice, signal, remaining).finally(() => {
    answers.delete(notice);
    request.abort();
  });
}

export function confirmRetry(
  notice: Extract<ActNotice, { kind: "retry" | "proof" | "resume" }>,
  signal: AbortSignal,
  remaining: number,
): Promise<boolean> {
  if (!listeners.size || signal.aborted || remaining <= 0) return Promise.resolve(false);
  return new Promise((resolve) => {
    const cancel = () => dismissNotice(notice);
    const expiry = setTimeout(cancel, remaining);
    signal.addEventListener("abort", cancel, { once: true });
    pending.set(notice, (retry) => {
      clearTimeout(expiry);
      signal.removeEventListener("abort", cancel);
      resolve(retry && (notice.kind !== "retry" || Date.now() >= notice.retryAt));
    });
    notify();
  });
}
