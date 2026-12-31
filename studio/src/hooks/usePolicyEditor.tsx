import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";

import { ApiError, currentRequestTeamGeneration, currentFormGeneration } from "@/api/client";
import type { PolicyActor } from "@/api/mfaPolicy";
import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Spinner } from "@/components/ui/Spinner";
import { someoneElse } from "@/lib/providerTrustText";
import { useConfirm, type ConfirmOptions } from "./useConfirm";

function explain(error: unknown, write: boolean) {
  if (error instanceof ApiError) {
    const other = someoneElse(error);
    if (other) return other;
    switch (error.errorCode) {
      case "mfa_state_unknown": return "MFA status is unavailable. Try again when the server can check your sign-in requirements.";
      case "step_up_required": return "This request was not repeated. Reload the latest values and review the change again.";
      case "session_changed": return "Your session changed. Reload this page before continuing.";
      case "mfa_policy_not_met": return "This change would leave an account without a required sign-in option. Keep a usable primary and a method that meets the super-admin minimum.";
      case "mfa_policy_invalid": return "Change refused. Check inherited limits, allowed methods and expiry. Preserve a usable sign-in path for every super-admin.";
      case "email_otp_not_armed": return "Emailed codes cannot be allowed yet. The server allows them once the migration step mfa-idp-trust-armed is armed.";
      case "idp_trust_not_armed": return "This server does not accept this change yet. An operator first applies the migration step mfa-idp-trust-armed.";
      case "provider_rebound": return "The identity provider changed, or was never trusted. Save its second factor settings first.";
      case "reopen_refused_provider": return "Sign-ins through Google and GitHub never stand for the second factor.";
      case "flag_needs_https": return "Every address of the identity provider must be https.";
      case "mfa_policy_conflict": return "Another change landed. Reload the latest values, review and submit again.";
      case "credential_change_busy": return "Another change is in progress. Reload when it finishes.";
      case "restricted_session": return "This action needs full access. Check your sign-in method first.";
      case "credential_not_durable":
      case "idempotency_key_mismatch": return "The outcome is uncertain. Check the current values before starting a new change.";
    }
    if (error.status === 403) return "You do not have permission to manage MFA here.";
    if (error.status === 404) return "These MFA settings are unavailable here.";
    if (error.status === 409) return "Another change may have landed. Reload the latest values, review and submit again.";
    if (error.status === 400 || error.status === 422) return "Change refused. Check the allowed values, expiry and sign-in options for affected accounts.";
  }
  return write
    ? "Could not confirm the change. Reload to check the current values before submitting again."
    : "Could not read the current MFA settings. Try again.";
}

export type ReviewChange = (options: ConfirmOptions, submit: (signal: AbortSignal) => Promise<void>) => Promise<void>;

// Each mount belongs to one target, actor, lineage and team. Keep the
// revision frozen throughout review. Neither focus nor reconnect rebases
// the draft. A conflict or uncertain outcome requires a deliberate reload.
export function usePolicyEditor<T>(actor: PolicyActor, target: string, load: (signal: AbortSignal) => Promise<T>) {
  const client = useQueryClient();
  const query = useQuery({
    queryKey: ["mfa-editor", actor, target], queryFn: ({ signal }) => load(signal),
    retry: false, gcTime: 0, staleTime: Infinity,
  });
  const { confirm, dismiss, dialog } = useConfirm();
  const active = useRef<AbortController | null>(null);
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState(false);
  const [failure, setFailure] = useState<{ message: string; reload: boolean }>();

  useEffect(() => {
    const cancel = () => {
      active.current?.abort();
      dismiss();
    };
    window.addEventListener("pagehide", cancel);
    return () => {
      window.removeEventListener("pagehide", cancel);
      cancel();
    };
  }, [dismiss]);

  const review: ReviewChange = async (options, submit) => {
    if (active.current || failure?.reload || query.isFetching) return;
    const generation = currentFormGeneration();
    const team = currentRequestTeamGeneration();
    const controller = new AbortController();
    const { signal } = controller;
    active.current = controller;
    setBusy(true);
    setSaved(false);
    setFailure(undefined);
    try {
      if (!await confirm(options) || signal.aborted) return;
      if (generation !== currentFormGeneration() || team !== currentRequestTeamGeneration()) {
        throw new ApiError(409, "Session changed.", "session_changed");
      }
      await submit(signal);
      if (signal.aborted || generation !== currentFormGeneration() || team !== currentRequestTeamGeneration()) return;
      setSaved(true);
      void client.invalidateQueries({ queryKey: ["my-mfa-policy"] });
      await query.refetch();
    } catch (error) {
      if (signal.aborted) return;
      const invalid = error instanceof ApiError && (error.status === 400 || error.status === 422) &&
        error.errorCode !== "idempotency_key_mismatch";
      setFailure({ message: explain(error, true), reload: !invalid });
    } finally {
      active.current = null;
      setBusy(false);
    }
  };

  const reload = () => {
    setFailure(undefined);
    setSaved(false);
    void query.refetch();
  };
  const notices = <>
    {dialog}
    {query.isFetching ? <Spinner /> : query.isError || failure ? (
      <InlineBanner layout="inline" tone="danger" action={query.isError || failure?.reload
        ? <Button size="sm" onClick={reload}>Reload latest</Button> : undefined}>
        {query.isError ? explain(query.error, false) : failure?.message}
      </InlineBanner>
    ) : saved && <InlineBanner layout="inline" tone="success">Change confirmed. Showing the latest values.</InlineBanner>}
  </>;
  return {
    review, notices, busy,
    view: query.isError || query.isFetching || failure?.reload ? undefined : query.data,
  };
}
