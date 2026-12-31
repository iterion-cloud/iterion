import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { useLocation, useSearch } from "wouter";
import { currentHeldIdentity } from "@/api/signOutMachine";
import { currentSessionGeneration } from "@/api/client";
import type { FactorResult } from "@/api/mfa";
import { useAuth } from "@/auth/AuthContext";
import { Button } from "@/components/ui/Button";
import { CopyButton } from "@/components/ui/CopyButton";
import { Dialog } from "@/components/ui/Dialog";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { FactorDelivery, PasswordUpdated, type FactorChange } from "./factorDeliveryContext";

type Delivery = {
  owner: string;
  generation: number;
  previousRoot?: string;
  replaced: boolean;
  receipt?: FactorChange;
  passwordUpdated?: boolean;
  codes?: string[];
  legacy?: boolean;
  warning?: string;
};

export function FactorDeliveryProvider({ children }: { children: ReactNode }) {
  const { user, status, treeStale, sessionLineage, completeSignIn, reloadIdentity } = useAuth();
  const [delivery, setDelivery] = useState<Delivery | null>(null);
  const attempt = useRef(0);
  const [path] = useLocation();
  const search = useSearch();
  // A root replacement may unmount the account form. Its owner survives,
  // but a navigation while the identity read is pending ends the attempt.
  useEffect(() => () => { attempt.current++; }, [path, search]);
  const clear = useCallback(() => {
    attempt.current++;
    setDelivery(null);
  }, []);

  useEffect(() => {
    window.addEventListener("pagehide", clear);
    return () => {
      window.removeEventListener("pagehide", clear);
      clear();
    };
  }, [clear]);

  const deliver = useCallback(async (result: FactorResult, change: FactorChange) => {
    if (!user) return;
    const owner = user.id;
    const id = ++attempt.current;
    // The presence of restricted, including false, means new cookies.
    // sessionDelivered advances the generation before the identity read.
    const replaced = !result.replayed && result.restricted !== undefined;
    const previousRoot = currentHeldIdentity().lineage ?? sessionLineage;
    const reading = replaced ? completeSignIn(undefined, "delivery") : null;
    const generation = currentSessionGeneration();
    await (reading ?? reloadIdentity());
    if (attempt.current !== id || generation !== currentSessionGeneration()) return;
    if (result.replayed) {
      // A receipt can outlive the restricted shell after a fresh sign-in.
      // Keep only the action name. A receipt can never contain a delivery.
      setDelivery({ owner, generation, replaced: false, receipt: change });
    } else if (result.codes?.length || result.legacy) {
      setDelivery({
        owner,
        generation,
        previousRoot,
        replaced,
        codes: result.codes,
        legacy: result.legacy,
        warning: result.transport_warning,
      });
    }
  }, [user, completeSignIn, reloadIdentity, sessionLineage]);

  const passwordUpdated = useCallback((generation: number) => {
    if (!user || generation !== currentSessionGeneration()) return;
    setDelivery({ owner: user.id, generation, previousRoot: sessionLineage, replaced: true, passwordUpdated: true });
  }, [sessionLineage, user]);

  // A different actor, failed identity read or late response must never
  // reveal one-time material. Forget it even if the same user returns.
  const allowed = !!delivery && status === "authenticated" && user?.id === delivery.owner &&
    currentSessionGeneration() === delivery.generation &&
    (delivery.receipt !== undefined || (!treeStale && (delivery.replaced
      ? !delivery.previousRoot || (!!sessionLineage && sessionLineage !== delivery.previousRoot)
      : sessionLineage === delivery.previousRoot)));
  if (delivery && !allowed) setDelivery(null);

  return (
    <FactorDelivery.Provider value={deliver}>
      <PasswordUpdated.Provider value={passwordUpdated}>{children}</PasswordUpdated.Provider>
      {allowed && <AccountNotice delivery={delivery} dismiss={clear} />}
    </FactorDelivery.Provider>
  );
}

function AccountNotice({ delivery, dismiss }: { delivery: Delivery; dismiss: () => void }) {
  const [path] = useLocation();
  const search = useSearch();
  const { sessionLineage } = useAuth();
  const [initial] = useState({ path, search, sessionLineage });
  const departed = path !== initial.path || search !== initial.search || sessionLineage !== initial.sessionLineage;
  const [discard, setDiscard] = useState(false);
  useEffect(() => {
    if (departed) dismiss();
  }, [departed, dismiss]);

  if (departed) return null;
  if (delivery.passwordUpdated) {
    return (
      <InlineBanner
        tone="success"
        layout="inline"
        className="fixed bottom-4 left-1/2 z-50 w-max max-w-full -translate-x-1/2 shadow-md"
        dismissable
        onDismiss={dismiss}
      >
        Password updated.
      </InlineBanner>
    );
  }
  if (delivery.receipt) {
    return (
      <Dialog
        open
        title="Change confirmed"
        onOpenChange={open => { if (!open) dismiss(); }}
        footer={<Button onClick={dismiss}>Dismiss</Button>}
      >
        <p className="text-sm">{delivery.receipt === "remove"
          ? "Removal confirmed. Sign in again if the session changed."
          : "The recovery codes cannot be shown again. Sign in with an enrolled authenticator and generate a new set."}</p>
      </Dialog>
    );
  }
  const hasCodes = !!delivery.codes?.length;
  return (
    <Dialog
      open
      hideClose
      title={hasCodes ? "Save your recovery codes" : "Authenticator added"}
      onOpenChange={open => {
        if (!open) {
          if (hasCodes) setDiscard(true);
          else dismiss();
        }
      }}
      footer={discard ? (
        <>
          <Button variant="secondary" onClick={() => setDiscard(false)}>Keep viewing</Button>
          <Button variant="danger" onClick={dismiss}>Discard codes</Button>
        </>
      ) : (
        <Button variant="primary" onClick={dismiss}>{hasCodes ? "I saved my codes" : "Done"}</Button>
      )}
    >
      <div className="space-y-4 text-sm">
        {delivery.legacy && (
          <InlineBanner tone="warning" layout="inline" title="Legacy authenticator">
            Your app used SHA-1 instead of SHA-512. Use an app that supports SHA-512 to replace it.
          </InlineBanner>
        )}
        {delivery.warning && <InlineBanner tone="warning" layout="inline">{delivery.warning}</InlineBanner>}
        {hasCodes && (
          <>
            <p>Save these codes in a safe place outside this device. Each works once. You can only see them now.</p>
            <ul className="grid gap-2 rounded border border-border-subtle bg-surface-0 p-3 font-mono sm:grid-cols-2">
              {delivery.codes?.map((code, index) => <li className="break-all" key={index}>{code}</li>)}
            </ul>
            <CopyButton value={delivery.codes?.join("\n") ?? ""} label="Copy recovery codes" />
            {discard && <InlineBanner tone="warning" layout="inline">Leaving now hides these codes permanently.</InlineBanner>}
          </>
        )}
      </div>
    </Dialog>
  );
}
