import { useContext, useEffect, useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { QRCodeSVG } from "@rc-component/qrcode";
import { KeyRound, ShieldCheck, Smartphone } from "lucide-react";

import { errorCodeOf } from "@/api/auth";
import { ApiError, currentFormGeneration } from "@/api/client";
import {
  beginTOTP, finishTOTP, listFactors, regenerateRecovery, removeFactor,
  type Enrollment, type FactorResult, type FactorView,
} from "@/api/mfa";
import { useAuth } from "@/auth/AuthContext";
import { useMyPolicy } from "@/hooks/useMyPolicy";
import { PolicyGuidance } from "@/components/shared/MfaGuidance";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { CopyButton } from "@/components/ui/CopyButton";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { useConfirm } from "@/hooks/useConfirm";
import { currentHeldIdentity } from "@/api/signOutMachine";
import { studioRoute } from "@/lib/scope";
import { needsSeparateSignIn, openSignInTab } from "@/auth/freshProof";
import { linkProofRefusal } from "@/lib/linkProofText";
import { FactorDelivery, type FactorChange } from "./factorDeliveryContext";

type Notice = { tone: "success" | "warning" | "danger"; text: string };
type Action = "begin" | FactorChange;

function expired(enrollment: Enrollment): boolean {
  return !(Date.parse(enrollment.expires_at) > Date.now());
}

function describeFailure(error: unknown): string {
  const code = error instanceof ApiError ? error.errorCode : errorCodeOf(error);
  const owed = linkProofRefusal(code);
  if (owed) return owed;
  switch (code) {
    case "mfa_policy_not_met": return "This method or connection cannot meet your policy. Check the enrollment requirements or contact an administrator.";
    case "mfa_state_unknown": return "MFA status is unavailable. Try again when the server can check your sign-in requirements.";
    case "mfa_invalid": return "This code is invalid or expired. Try another code or start setup again.";
    case "mfa_ambiguous_code": return "Wait for the next code in your authenticator and enter it here.";
    case "mfa_not_armed": return "This server has not enabled setup or recovery code generation yet. Try again later.";
    case "step_up_required": return "This request was not repeated. Review the action before trying again.";
    case "restricted_session": return "This action needs full access. Check your sign-in method or contact an administrator.";
    case "credential_change_busy": return "Another change is in progress. Try again when it finishes.";
    case "credential_limit_reached": return "This account already holds as many authenticators and connected SSO identities as it may. Remove one before adding another.";
    case "idempotency_key_mismatch": return "The server could not match this action to the original request. Check the account before trying again.";
    case "credential_not_durable": return "The outcome is unknown. A new request would start a separate change.";
    default:
      if (error instanceof ApiError && error.status === 429) return "Too many attempts. Wait and try again.";
      // A transport error may contain request details. Keep it out of the DOM.
      return "Could not confirm the change. Check your sign-in method or contact an administrator.";
  }
}

function factorLabel(factor: FactorView): string {
  if (factor.method === "recovery") return "Recovery codes";
  // Differentiate multiple authenticator apps with their stable factor ID.
  return (factor.method === "totp" ? "Authenticator" : "Unsupported method") + " · " + factor.id;
}

export default function SecurityPanel({ restricted = false }: { restricted?: boolean }) {
  const { user, sessionLineage, formLineage, mfaRestricted, accountRestricted } = useAuth();
  const limited = restricted || mfaRestricted || accountRestricted;
  // Never reuse a pending enrollment or confirmation on another identity.
  const owner = JSON.stringify([user?.id, formLineage ?? sessionLineage, limited]);
  return <FactorManager key={owner} owner={owner} restricted={limited} />;
}

function FactorManager({ restricted, owner }: { restricted: boolean; owner: string }) {
  const { user, mfaRecordsArmed, reauthenticate, sessionLineage } = useAuth();
  const policy = useMyPolicy();
  const deliver = useContext(FactorDelivery);
  const { confirm, dialog, dismiss } = useConfirm();
  const [notice, setNotice] = useState<Notice>();
  // Setup keys belong to the lineage that began enrolment.
  const [setup, setPending] = useState<(Enrollment & { lineage?: string })>();
  const pending = setup?.lineage === sessionLineage ? setup : undefined;
  const [busy, setBusy] = useState<Action>();
  const active = useRef<AbortController | null>(null);
  const startButton = useRef<HTMLButtonElement>(null);
  const factors = useQuery({
    queryKey: ["account-factors", owner],
    queryFn: ({ signal }) => listFactors(signal),
    enabled: !restricted && !!user,
    gcTime: 0,
    retry: false,
  });

  useEffect(() => {
    const cancel = () => {
      active.current?.abort();
      active.current = null;
      dismiss();
    };
    const leave = () => {
      cancel();
      setPending(undefined);
      setBusy(undefined);
    };
    window.addEventListener("pagehide", leave);
    return () => {
      window.removeEventListener("pagehide", leave);
      cancel();
    };
  }, [dismiss]);

  useEffect(() => {
    if (!pending) return;
    const timeout = window.setTimeout(() => {
      setPending(undefined);
      setNotice({ tone: "warning", text: "Setup expired. Start again with a new setup key." });
    }, Math.max(0, Date.parse(pending.expires_at) - Date.now()));
    return () => window.clearTimeout(timeout);
  }, [pending]);

  async function run(action: Action, request: (signal: AbortSignal) => Promise<Enrollment | FactorResult>) {
    if (active.current || !deliver || !user) return;
    const controller = new AbortController();
    const generation = currentFormGeneration();
    active.current = controller;
    setBusy(action);
    setNotice(undefined);
    try {
      const result = await request(controller.signal);
      if (controller.signal.aborted || generation !== currentFormGeneration()) return;
      if ("uri" in result) {
        if (expired(result) || !manualSetup(result.uri)) {
          setNotice({ tone: "danger", text: "This setup key is unavailable or expired. Start setup again." });
          return;
        }
        setPending({ ...result, lineage: currentHeldIdentity().lineage ?? sessionLineage });
        return;
      }
      setPending(undefined);
      if (action === "begin") return;
      await deliver(result, action);
      if (!result.replayed) {
        setNotice({ tone: "success", text: action === "remove" ? "Sign-in method removed."
          : action === "finish" ? "Authenticator added." : "Recovery codes replaced." });
      }
      // A replacement mounts a new owner view, possibly restricted.
      // Only a surviving, unchanged session can refresh this inventory.
      if (!restricted && !controller.signal.aborted && generation === currentFormGeneration()) {
        await factors.refetch();
      }
    } catch (error) {
      if (!controller.signal.aborted && generation === currentFormGeneration()) {
        setNotice({ tone: "danger", text: describeFailure(error) });
      }
    } finally {
      if (controller === active.current) {
        active.current = null;
        setBusy(undefined);
      }
    }
  }

  async function remove(factor: FactorView) {
    if (!await confirm({
      title: factor.method === "recovery" ? "Remove all recovery codes?" : "Remove authenticator?",
      message: <>Remove <strong className="break-all">{factorLabel(factor)}</strong> from your account?
        This method will stop working. Removing the last method can sign out other sessions and replace this one.</>,
      confirmVariant: "danger",
      confirmLabel: "Remove",
    })) return;
    await run("remove", signal => removeFactor(factor.id, signal));
  }

  async function regenerate() {
    if (!await confirm({
      title: "Regenerate recovery codes?",
      message: "Every unused code in the current set will stop working. Save the new set when it appears.",
      confirmVariant: "danger",
      confirmLabel: "Regenerate",
    })) return;
    await run("regenerate", regenerateRecovery);
  }

  const rows = factors.data;
  const hasRecovery = rows?.some(factor => factor.method === "recovery");
  const unavailable = factors.error instanceof ApiError && factors.error.status === 404;
  return (
    <section className="space-y-4 text-sm">
      {dialog}
      <div>
        <h2 className="flex items-center gap-2 text-lg font-semibold"><ShieldCheck aria-hidden size={20} /> Security</h2>
        <p className="mt-1 text-fg-muted">Use an authenticator app for a second sign-in step. Keep recovery codes somewhere safe in case you lose access.</p>
      </div>
      <PolicyGuidance query={policy} security />
      {user?.recovery_pending && (
        <InlineBanner layout="inline" tone="warning" title="Recovery pending">
          A sign-in method still relies on email recovery. Sign in with a trusted authenticator or contact an administrator.
        </InlineBanner>
      )}
      {mfaRecordsArmed !== true && (
        <InlineBanner layout="inline" tone="info">
          {mfaRecordsArmed === false
            ? "Setup and recovery code generation were not active at the last check."
            : "This server has not reported whether setup and recovery code generation are available."}
          {" "}The server checks availability when you submit.
        </InlineBanner>
      )}
      {notice && <InlineBanner layout="inline" tone={notice.tone}>{notice.text}</InlineBanner>}
      {pending ? (
        <Setup
          key={pending.id}
          enrollment={pending}
          busy={!!busy}
          onCancel={() => {
            setPending(undefined);
            setNotice(undefined);
            requestAnimationFrame(() => startButton.current?.focus());
          }}
          onVerify={code => {
            if (expired(pending)) {
              setPending(undefined);
              setNotice({ tone: "warning", text: "Setup expired. Start again with a new setup key." });
              return;
            }
            void run("finish", signal => finishTOTP({ id: pending.id, ticket: pending.ticket, code }, signal));
          }}
        />
      ) : (
        <>
          {!restricted && (
            factors.isError ? (
              <InlineBanner
                layout="inline"
                tone="danger"
                title={unavailable ? "Account security is unavailable on this server" : "Could not load sign-in methods"}
                action={<Button variant="secondary" disabled={factors.isFetching} onClick={() => void factors.refetch()}>Retry</Button>}
              />
            ) : !rows ? <p role="status">Loading sign-in methods…</p> : rows.length === 0 ? (
              <p>No second factor enrolled.</p>
            ) : (
              <ul className="divide-y divide-border-subtle rounded border border-border-subtle bg-surface-1">
                {rows.map(factor => (
                  <li key={factor.id} className="flex flex-wrap items-center justify-between gap-3 p-3">
                    <div className="min-w-0 flex-1 space-y-1">
                      <div className="flex items-start gap-2 font-medium">
                        {factor.method === "recovery" ? <KeyRound aria-hidden size={16} /> : <Smartphone aria-hidden size={16} />}
                        <span className="break-all">{factorLabel(factor)}</span>
                      </div>
                      <p className="text-xs text-fg-muted">{factor.algorithm}</p>
                      {factor.unusable ? (
                        <p className="text-warning-fg"><Badge variant="warning">Unusable</Badge> Use another method to replace this one. If none works, ask an administrator to reset your account.</p>
                      ) : factor.method === "recovery" && factor.regeneration_recommended && (
                        <p className="text-warning-fg">These codes still work but use an earlier key. Regenerate them to allow that key to be retired.</p>
                      )}
                    </div>
                    {(factor.method === "totp" || factor.method === "recovery") && (
                      <Button variant="secondary" size="sm" disabled={!!busy} aria-label={"Remove " + factorLabel(factor)} onClick={() => void remove(factor)}>Remove</Button>
                    )}
                  </li>
                ))}
              </ul>
            )
          )}
          <div className="flex flex-wrap items-center gap-2">
            {policy.data?.allowed_totp?.length !== 0 && (restricted || (!factors.isError && !!rows)) && (
              <Button variant="primary" ref={startButton} disabled={!!busy} loading={busy === "begin"} onClick={() => void run("begin", beginTOTP)}>Add authenticator</Button>
            )}
            {!restricted && !factors.isError && !!rows?.length && (
              <Button variant="secondary" disabled={!!busy} loading={busy === "regenerate"} onClick={() => void regenerate()}>
                {hasRecovery ? "Regenerate recovery codes" : "Generate recovery codes"}
              </Button>
            )}
            {(restricted || notice?.tone === "warning") && (
              restricted && needsSeparateSignIn()
                ? <ResumeLink disabled={!!busy} />
                : <Button variant="secondary" disabled={!!busy} onClick={() => reauthenticate(studioRoute("/account?tab=security"))}>Sign in again</Button>
            )}
          </div>
        </>
      )}
    </section>
  );
}

// Keep the incoming link in this tab, including across provider redirects
// in the other tab. Never copy a CLI callback or invitation to storage.
function ResumeLink({ disabled }: { disabled: boolean }) {
  const { resumeRestricted } = useAuth();
  const [checking, setChecking] = useState(false);
  const [failed, setFailed] = useState(false);
  const active = useRef<AbortController | null>(null);
  useEffect(() => () => active.current?.abort(), []);

  const check = async () => {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller;
    setChecking(true);
    setFailed(false);
    try {
      setFailed(!await resumeRestricted(controller.signal));
    } finally {
      setChecking(false);
      active.current = null;
    }
  };

  return (
    <div className="space-y-2">
      <p>Use a new tab to sign in, then return here to continue.</p>
      <div className="flex flex-wrap gap-2">
        <Button variant="secondary" disabled={disabled || checking} onClick={openSignInTab}>Sign in again</Button>
        <Button disabled={disabled} loading={checking} onClick={() => void check()}>Check sign-in</Button>
      </div>
      {failed && <p role="alert">Could not confirm full access. Sign in with the original account and check again.</p>}
    </div>
  );
}

function manualSetup(uri: string) {
  try {
    const url = new URL(uri);
    const key = url.searchParams.get("secret");
    if (url.protocol !== "otpauth:" || url.host !== "totp" || !key || !/^[A-Z2-7]+$/.test(key)) return null;
    return { key, algorithm: url.searchParams.get("algorithm"), period: url.searchParams.get("period"), digits: url.searchParams.get("digits") };
  } catch {
    return null;
  }
}

function Setup({ enrollment, busy, onCancel, onVerify }: {
  enrollment: Enrollment;
  busy: boolean;
  onCancel: () => void;
  onVerify: (code: string) => void;
}) {
  const [code, setCode] = useState("");
  const input = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (!busy) input.current?.focus();
  }, [busy]);
  const setup = manualSetup(enrollment.uri);
  if (!setup) return null;
  return (
    <form
      className="space-y-4 rounded border border-border-subtle bg-surface-1 p-4"
      onSubmit={event => {
        event.preventDefault();
        if (busy || !code.trim()) return;
        setCode("");
        onVerify(code.trim());
      }}
    >
      <h3 className="font-semibold">Set up an authenticator</h3>
      {enrollment.transport_warning && <InlineBanner tone="warning" layout="inline">{enrollment.transport_warning}</InlineBanner>}
      <p>Scan the QR code in your authenticator app. Keep this key private. Setup expires at {new Date(enrollment.expires_at).toLocaleTimeString()}.</p>
      <QRCodeSVG value={enrollment.uri} size={220} marginSize={4} aria-label="Authenticator setup QR code" className="h-auto max-w-full" />
      <details>
        <summary className="cursor-pointer">Enter a setup key manually</summary>
        <div className="mt-2 space-y-2 rounded bg-surface-0 p-3">
          <code className="block break-all">{setup.key}</code>
          <CopyButton value={setup.key} label="Copy setup key" />
          <p>Iterion · {setup.algorithm} · {setup.digits} digits · every {setup.period} seconds</p>
        </div>
      </details>
      <div className="max-w-xs space-y-1">
        <label htmlFor="totp-confirmation" className="block font-medium">Authenticator code</label>
        <Input id="totp-confirmation" size="md" type="text" inputMode="numeric" pattern="[0-9]{6}" autoComplete="one-time-code" required ref={input} value={code} disabled={busy} onChange={event => setCode(event.target.value)} />
      </div>
      <div className="flex flex-wrap gap-2">
        <Button type="submit" variant="primary" disabled={!code.trim()} loading={busy}>Verify and add</Button>
        <Button variant="secondary" disabled={busy} onClick={onCancel}>Cancel</Button>
      </div>
    </form>
  );
}
