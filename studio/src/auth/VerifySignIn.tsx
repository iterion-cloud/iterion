import { useEffect, useRef, useState } from "react";
import { useLocation } from "wouter";
import { ApiError, sendAuth, type AuthSession } from "@/api/auth";
import { sendEmailOTP } from "@/api/emailOTP";
import { answerStep, LastCodeCannotContinue, requirements, validRequirements } from "@/api/stepUp";
import { reconcileSession } from "@/api/actNotices";
import { signOutInProgress } from "@/api/client";
import { Button } from "@/components/ui/Button";
import MFAProofForm from "@/components/shared/MFAProofForm";
import { useAuth } from "./AuthContext";
import {
  continueChallenge, currentSignIn, endSignIn, failSignIn, safeDestination, type SignInAttempt,
} from "./signInAttempt";
import { consumeProofReturn, matchesProofReturn } from "./freshProof";

export function ProofReturn() {
  const { user } = useAuth();
  const [, navigate] = useLocation();
  const consumed = useRef(false);
  useEffect(() => {
    if (consumed.current) return;
    consumed.current = true;
    const target = consumeProofReturn(user?.id, window.location.search);
    if (target) navigate(target, { replace: true });
  }, [user, navigate]);
  return (
    <main className="mx-auto max-w-md p-8">
      <h1 className="text-headline">Check your account</h1>
      <p className="my-4">We could not confirm the original account and return page. Review the action again after signing in.</p>
      <Button onClick={() => navigate("/login?reauth=1", { replace: true })}>Sign in again</Button>
    </main>
  );
}

type Reply = AuthSession | { authorize_url: string } | { done: true };

export default function VerifySignIn({ attempt }: { attempt: SignInAttempt }) {
  const [, navigate] = useLocation();
  const { completeSignIn, credentialSignedOut, user, sessionLineage, adoptStepUp } = useAuth();
  const [message, setMessage] = useState("");
  const { prompt, changed, next, abort } = attempt;
  // The first emailed code extends the challenge to the code's lifetime.
  const [deadline, setDeadline] = useState(() => prompt ? Date.parse(prompt.expires_at) : 0);

  useEffect(() => {
    if (!prompt) return;
    const timer = setTimeout(() => {
      if (currentSignIn() === attempt) failSignIn("Verification expired. Restart sign-in.");
    }, Math.max(0, deadline - Date.now()));
    const leave = () => {
      if (currentSignIn() === attempt) endSignIn();
    };
    window.addEventListener("popstate", leave);
    return () => {
      window.removeEventListener("popstate", leave);
      clearTimeout(timer);
    };
  }, [attempt, prompt, deadline]);

  const cancel = () => {
    endSignIn();
    navigate("/login?reauth=1", { replace: true });
    reconcileSession();
  };

  const answer = async (choice: number, code: string) => {
    const factor = prompt?.factors[choice];
    if (!prompt || !factor || currentSignIn() !== attempt) return;
    if (signOutInProgress() || deadline <= Date.now()) {
      failSignIn("Verification is no longer available. Restart sign-in.");
      return;
    }
    setMessage("");
    const link = factor.kind === "link";
    try {
      if (attempt.step) {
        const id = attempt.step.act_id;
        if (!validRequirements(attempt.step) || typeof id !== "string" || !user?.id || !sessionLineage ||
            !matchesProofReturn(user.id, next)) throw new Error();
        const reply = await answerStep(id, prompt, choice, code, user.id, sessionLineage, abort.signal);
        if (!("session" in reply) || currentSignIn() !== attempt ||
            !await adoptStepUp(reply.session, abort.signal) || currentSignIn() !== attempt) throw new Error();
        // Browser navigation discarded the original form. Return to its
        // review screen without sending anything on the user's behalf.
        navigate(safeDestination(next), { replace: true });
        endSignIn();
        return;
      }
      const result = await sendAuth<Reply>("/auth/mfa/verify", {
        method: "POST",
        signal: abort.signal,
        body: JSON.stringify({
          ticket: prompt.ticket, method: factor.kind, factor_id: factor.id,
          ...(link ? { next: safeDestination(next) } : { code }),
        }),
      });
      if (currentSignIn() !== attempt || signOutInProgress()) {
        reconcileSession();
        return;
      }
      if ("done" in result) {
        credentialSignedOut("The earlier verification completed. Sign in again to start a new session.");
        failSignIn("Only a receipt was returned. Start a new sign-in.");
        return;
      }
      if (link && "authorize_url" in result) {
        const url = new URL(result.authorize_url);
        if (!["https:", "http:"].includes(url.protocol) || url.username || url.password) throw new Error();
        window.location.assign(url.href);
        return;
      }
      if (link || !("user" in result) || !result.user?.id) throw new Error();
      const destination = safeDestination(typeof next === "function" ? next(result) : next);
      await completeSignIn(result, changed ? "delivery" : "sign-in");
      if (currentSignIn() !== attempt) return;
      navigate(destination, { replace: true });
      endSignIn();
    } catch (error) {
      if (currentSignIn() !== attempt) return;
      if (attempt.step) {
        if (error instanceof LastCodeCannotContinue) {
          setMessage(error.message);
          return;
        }
        reconcileSession();
        failSignIn("Verification not confirmed. Review the action again.");
        return;
      }
      if (continueChallenge(error, next, changed)) return;
      if (error instanceof ApiError && error.status === 401) {
        setMessage("Invalid or expired proof. Try a new code or restart sign-in.");
      } else if (error instanceof ApiError && error.status === 409 && error.body?.error_code === "mfa_last_code_cannot_continue") {
        setMessage("Your last recovery code cannot complete this sign-in and was not used. Choose another method.");
      } else {
        failSignIn("We could not confirm the sign-in. Please start again.");
      }
    }
  };

  // Only a sign-in challenge can offer the mailbox here: a category
  // step-up never accepts an emailed code.
  const sendCode = async (choice: number) => {
    if (!prompt || prompt.factors[choice]?.kind !== "email_otp" || currentSignIn() !== attempt) throw new Error();
    const outcome = await sendEmailOTP(prompt.ticket, abort.signal);
    if (currentSignIn() !== attempt) throw new Error();
    if (outcome.kind === "sent") setDeadline((current) => Math.max(current, outcome.expiresAt));
    if (outcome.kind === "gone") failSignIn("Verification is no longer available. Restart sign-in.");
    return outcome;
  };

  return (
    <main className="min-h-screen flex items-center justify-center bg-surface-0 text-fg-default p-4">
      <section className="w-full max-w-md rounded-lg border border-border-subtle bg-surface-1 p-6">
        <h1 className="text-headline font-semibold mb-4">{attempt.step ? "Fresh proof required for " + attempt.step.category : "Verify your sign-in"}</h1>
        {attempt.step && <p className="mb-4">{requirements(attempt.step)}</p>}
        {changed && <p className="mb-4">Your new password is in effect. Finish verification to sign in.</p>}
        {message && <p className="mb-3" role="alert">{message}</p>}
        {prompt ? (
          <MFAProofForm factors={prompt.factors} onAnswer={answer} onCancel={cancel}
            onSendCode={attempt.step ? undefined : sendCode} />
        ) : (
          <>
            <p role="alert" className="mb-3">{attempt.error}</p>
            <Button onClick={cancel}>Restart sign-in</Button>
          </>
        )}
      </section>
    </main>
  );
}
