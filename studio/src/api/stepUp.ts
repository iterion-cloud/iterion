import { freshReturnURL } from "@/auth/freshProof";
import { readPrompt } from "@/auth/signInAttempt";
import { apiBase, isScopedPane } from "@/lib/scope";
import { ACT_HEADER, asActID, checkActID, newActID } from "./actID";
import {
  askProof, attemptSignal, confirmRetry, reconcileSession, showNotice,
  type AdoptStep, type StepSession,
} from "./actNotices";
import { pauseSockets } from "./socketSession";
import { currentHeldIdentity, signOutInProgress } from "./signOutMachine";

type Envelope = Record<string, unknown>;
type Prompt = NonNullable<ReturnType<typeof readPrompt>>;

export const stepPath = "/me/mfa/step-up/verify";
const endpoint = apiBase().replace(/\/$/, "") + stepPath;

function scopeKey(body: Envelope) {
  const scope = body.scope as { kind?: string; org_id?: string; team_id?: string } | undefined;
  if (!scope) return;
  if (scope.kind === "account" || scope.kind === "platform") return scope.kind;
  if (scope.kind === "org" && typeof scope.org_id === "string" && scope.org_id) return "org:" + scope.org_id;
  if (scope.kind === "team" && typeof scope.team_id === "string" && scope.team_id) {
    return JSON.stringify([scope.org_id, scope.team_id]);
  }
}

export function validRequirements(body: Envelope) {
  const age = body.maximum_age_seconds;
  return !!scopeKey(body) && typeof body.category === "string" && !!body.category &&
    (body.proof_kind === "held" || body.proof_kind === "primary") &&
    typeof age === "number" && Number.isSafeInteger(age) && age >= 0;
}

export function requirements(body: Envelope) {
  const age = body.maximum_age_seconds;
  const scope = body.scope as { kind?: string; org_id?: string; team_id?: string } | undefined;
  const target = scope?.kind === "team" ? "team " + scope.team_id :
    scope?.kind === "org" ? "organization " + scope.org_id : scope?.kind;
  const minimum = body.minimum === "phishing_resistant" ? "phishing resistant" :
    typeof body.minimum === "string" && body.minimum ? body.minimum.toUpperCase() : "no additional minimum";
  const kind = body.proof_kind === "held" ? "an eligible factor" : "a primary credential";
  const freshness = age === 0 ? "No maximum age." : "Maximum age of proof is " + age + " seconds.";
  return "For " + target + ", verify " + kind + " (" + minimum + "). " + freshness;
}

function checkActive(account: string, previous: string, prompt: Prompt, signal: AbortSignal) {
  signal.throwIfAborted();
  const held = currentHeldIdentity();
  if (signOutInProgress() || !account || !previous || account !== held.account || previous !== held.lineage ||
      !(Date.parse(prompt.expires_at) > Date.now())) throw new Error("Verification expired.");
}

// LastCodeCannotContinue is an answer refused because the last recovery
// code cannot complete the challenge (409 mfa_last_code_cannot_continue):
// the code was not spent and the challenge still accepts another method.
export class LastCodeCannotContinue extends Error {
  constructor() {
    super("Your last recovery code cannot complete this verification and was not used. Choose another method.");
  }
}

// This is a new, single-use act. Do not send it through the ordinary
// renewal path or treat a receipt as another delivery of the session.
export async function answerStep(
  id: string, prompt: Prompt, choice: number, code: string, account: string, previous: string, signal: AbortSignal,
  verifyID = newActID(),
): Promise<{ session: StepSession } | { more: Envelope } | { redirect: string }> {
  checkActive(account, previous, prompt, signal);
  const factor = prompt.factors[choice];
  if (!factor || !asActID(id)) throw new Error("Verification unavailable.");
  const link = factor.kind === "link";
  if (link && isScopedPane()) throw new Error("Use Studio in a browser.");
  const response = await fetch(endpoint, {
    method: "POST", credentials: "include", cache: "no-store", redirect: "error", signal,
    headers: {
      "Content-Type": "application/json", [ACT_HEADER]: verifyID,
      "X-Iterion-Expected-Actor": account, "X-Iterion-Expected-Lineage": previous,
    },
    body: JSON.stringify({
      ticket: prompt.ticket, method: factor.kind, factor_id: factor.id,
      ...(link ? { next: freshReturnURL(account, window.location.pathname) } : { code }),
    }),
  });
  const result = await response.json();
  checkActive(account, previous, prompt, signal);
  // A continuation names the original request in the body and the answer
  // in the headers. Neither reference may substitute for the other.
  if (factor.kind === "password" && response.status === 403 && result?.error_code === "step_up_required" &&
      result.act_id === id && checkActID(verifyID, response)) return { more: result };
  if (response.status === 409 && result?.error_code === "mfa_last_code_cannot_continue" && checkActID(verifyID, response)) {
    throw new LastCodeCannotContinue();
  }
  if (response.status !== 200 || !result || result.done || result.replayed || !checkActID(verifyID, response, result)) {
    throw new Error("Verification refused.");
  }
  if (link) {
    const url = new URL(result.authorize_url);
    if (!["https:", "http:"].includes(url.protocol) || url.username || url.password) throw new Error();
    return { redirect: url.href };
  }
  const lineage = result.session_lineage;
  if (result.act_id !== verifyID || result.user?.id !== account ||
      typeof lineage !== "string" || !lineage || lineage === previous) throw new Error("Unexpected session.");
  return { session: { account, previous, lineage, restricted: result.restricted === true } };
}

// Keep the ticket, answer and original write out of notices and caches.
// The original caller owns the frozen request across the two decisions.
export async function requestStepUp(
  refused: Envelope, id: string, account: string, previous: string, signal: AbortSignal,
): Promise<StepSession | undefined> {
  let question = refused;
  let note = "";
  for (;;) {
    const prompt = readPrompt(question.challenge);
    if (!prompt || question.act_id !== id || !validRequirements(question) ||
        question.category !== refused.category || scopeKey(question) !== scopeKey(refused)) {
      showNotice({ kind: "step-up", title: "Verification unavailable",
        detail: "The challenge expired or needs a different verification method. Review the action after signing in." });
      return;
    }
    if (isScopedPane()) prompt.factors = prompt.factors.filter(f => f.kind !== "link");
    if (!prompt.factors.length) {
      showNotice({ kind: "warning", title: "Verify in a browser", detail: "Open Studio in a browser to verify your linked identity." });
      return;
    }
    const delivered: { answer?: Awaited<ReturnType<typeof answerStep>>; adopt?: AdoptStep; unspent?: LastCodeCannotContinue } = {};
    let verification: string | undefined;
    let resumeSockets: (() => void) | undefined;
    const ok = await askProof({
      kind: "proof", actID: id, title: "Fresh proof required for " + question.category,
      detail: (note ? note + " " : "") + requirements(question), factors: prompt.factors,
    }, signal, Date.parse(prompt.expires_at) - Date.now(), async (choice, code, adopt, active) => {
      resumeSockets = pauseSockets();
      verification = newActID();
      try {
        delivered.answer = await answerStep(id, prompt, choice, code, account, previous, active, verification);
      } catch (error) {
        if (error instanceof LastCodeCannotContinue) delivered.unspent = error;
        throw error;
      }
      delivered.adopt = adopt;
    });
    try {
      // The refused code was not spent and the session did not change: the
      // same challenge is asked again, with another method to choose.
      if (delivered.unspent) {
        note = delivered.unspent.message;
        continue;
      }
      if (!ok || !delivered.answer || !delivered.adopt) {
        if (resumeSockets) throw new Error();
        return;
      }
      checkActive(account, previous, prompt, signal);
      const reply = delivered.answer;
      if ("more" in reply) {
        if (question !== refused) throw new Error();
        question = reply.more;
        continue;
      }
      if ("redirect" in reply) {
        window.location.assign(reply.redirect);
        return;
      }
      if (!await delivered.adopt(reply.session, signal)) throw new Error();
      return reply.session;
    } catch {
      // Cookies can arrive before an interrupted body. Suppress every
      // continuation and identify the current owner without renewing.
      const held = currentHeldIdentity();
      if (signOutInProgress() || held.account !== account || held.lineage !== previous) return;
      if (resumeSockets) reconcileSession();
      showNotice({ kind: "warning", actID: verification, title: "Verification not confirmed",
        detail: "The request was not repeated. A code may have been used. Check your account and start again." });
      return;
    } finally {
      resumeSockets?.();
    }
  }
}

export async function confirmResumption(
  session: StepSession, id: string, detail: string, remaining: number, signal?: AbortSignal | null,
) {
  const context = attemptSignal(false);
  const active = signal ? AbortSignal.any([signal, context]) : context;
  const accepted = await confirmRetry({
    kind: "resume", title: "Verified. Submit this request?", actID: id,
    detail: detail + " The original request has not been repeated. Your permissions will be checked again.",
  }, active, remaining);
  const held = currentHeldIdentity();
  return accepted && !active.aborted && !signOutInProgress() &&
    held.account === session.account && held.lineage === session.lineage;
}
