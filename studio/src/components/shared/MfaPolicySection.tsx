import { useState } from "react";
import { useQuery } from "@tanstack/react-query";

import {
  getInventory, getPolicy, savePolicy, scopeName,
  type PolicyActor, type PolicyLevel, type PolicyView,
} from "@/api/mfaPolicy";
import { useMaybeAuth } from "@/auth/AuthContext";
import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { usePolicyEditor, type ReviewChange } from "@/hooks/usePolicyEditor";
import { formatDateTime } from "@/lib/format";
import { describeChanges } from "./mfaPolicyValues";
import { MfaPolicyFields } from "./MfaPolicyFields";

type Props = { actor: PolicyActor; level: PolicyLevel };

export default function MfaPolicySection({ level }: { level: PolicyLevel }) {
  const auth = useMaybeAuth();
  if (!auth?.user || !auth.sessionLineage) return null;
  const actor = { account: auth.user.id, lineage: auth.sessionLineage, team: auth.activeTeamID };
  return <Editor key={JSON.stringify([{ ...actor, lineage: auth.formLineage ?? actor.lineage }, level])} actor={actor} level={level} />;
}

function Editor({ actor, level }: Props) {
  const { view, busy, review, notices } = usePolicyEditor(actor, scopeName(level),
    (signal) => getPolicy(level, actor, signal));
  return (
    <section aria-label="MFA policy"
      className="space-y-3 rounded-lg border border-border-subtle bg-surface-1 p-4 text-sm">
      <h3 className="font-medium">MFA policy <span className="ml-2 text-xs text-fg-muted">{scopeName(level)}</span></h3>
      {view && <>
        <p className="text-xs text-fg-muted">
          Revision {view.revision} · {view.armed ? "Enforcement active" : "Enforcement pending"}.{" "}
          {level.scope === "platform"
            ? "Organizations and teams inherit these settings."
            : "Local rules can tighten inherited settings. Clear a local value to inherit again."}{" "}
          Enrolled factors can still be challenged during grace and before enforcement.
        </p>
        <Warnings view={view} />
        {level.scope === "platform" && <Inventory actor={actor} />}
        <fieldset disabled={busy} className="min-w-0">
          <Draft actor={actor} level={level} view={view} review={review} />
        </fieldset>
      </>}
      {notices}
    </section>
  );
}

function Inventory({ actor }: { actor: PolicyActor }) {
  const inventory = useQuery({
    queryKey: ["mfa-inventory", actor], queryFn: ({ signal }) => getInventory(actor, signal),
    retry: false, gcTime: 0,
  });
  return (
    <details className="rounded border border-border-subtle p-2 text-xs">
      <summary className="cursor-pointer">Enrolled factors by method, algorithm and class</summary>
      {inventory.isError ? <p>Inventory unavailable. Check enrolled factors before withdrawing an option.</p>
        : inventory.isPending ? <p>Loading inventory…</p>
        : inventory.data.factors?.length ? (
          <ul className="mt-2 space-y-1">
            {inventory.data.factors.map(({ method, algorithm, class: kind, count }) => (
              <li key={[method, algorithm, kind].join(":")}>{method} · {algorithm} · {kind} · {count}</li>
            ))}
          </ul>
        ) : <p>No enrolled factors.</p>}
    </details>
  );
}

function warningText(code: string) {
  switch (code) {
    case "policy_relaxed": return "This revision reduced a restriction. Check effective settings for dependent scopes.";
    case "offline_recovery_required": return "The required super-admin proof is unavailable. Use offline recovery to reopen a class or lower the requirement.";
    case "provider_classes_reopened": return "The platform accepts a weaker signing key from some identity providers. They are listed below.";
    default: return code;
  }
}

function Warnings({ view }: { view: PolicyView }) {
  if (!view.warnings?.length && !view.holds?.length) return null;
  return (
    <InlineBanner layout="inline" tone="warning">
      {view.warnings?.map((warning) => <p key={warning}>{warningText(warning)}</p>)}
      {view.holds?.map((hold) => <p key={hold.scope + hold.until + hold.fields.join()}>
        Eligible existing credentials for {hold.fields.join(", ")} at {hold.scope} can count until {formatDateTime(hold.until)}.
      </p>)}
    </InlineBanner>
  );
}

function Draft({ actor, level, view, review }: Props & { view: PolicyView; review: ReviewChange }) {
  const [draft, update] = useState(view.policy);
  const changes = describeChanges(view, draft);
  const emergency = changes.some(({ key }) => key === "broken");
  const mixed = emergency && changes.length > 1;
  const save = () => {
    if (mixed || !changes.length) return;
    void review({
      title: emergency ? "Confirm emergency class change" : "Review MFA policy",
      confirmLabel: emergency ? "Apply class change now" : "Acknowledge and save",
      confirmVariant: "danger",
      message: <>
        <p>Local changes to <strong>{view.scope}</strong> at revision {view.revision}</p>
        <ul className="max-h-56 space-y-2 overflow-auto break-words">
          {changes.map(({ key, from, to, current }) => (
            <li key={key}>
              <strong>{key}</strong>
              <p>{from} → {to}</p>
              {current && <p>Currently effective · {current}</p>}
            </li>
          ))}
        </ul>
        <Warnings view={view} />
        {emergency
          ? <p>Broken classes stop counting immediately. Reopening a class can restore trust in affected credentials.</p>
          : <p>Removing a restriction can lower protection. Narrowing options can block enrollment
            and cause loss of access after any hold. Some changes require fresh proof.</p>}
        <p>The server checks all affected scopes on save. Review the resulting effective values and dates afterwards.</p>
      </>,
    }, (signal) => savePolicy(level, actor, signal, view.revision, draft));
  };
  return (
    <form className="space-y-2" onSubmit={(e) => { e.preventDefault(); save(); }}>
      <MfaPolicyFields view={view} level={level} draft={draft} update={update} />
      {mixed && <InlineBanner layout="inline" tone="warning">Save emergency class changes separately.</InlineBanner>}
      <div className="flex flex-wrap gap-2 border-t border-border-subtle pt-3">
        <Button size="sm" type="submit" variant="primary" disabled={!changes.length || mixed}>Review changes</Button>
        <Button size="sm" type="button" disabled={!changes.length} onClick={() => update(view.policy)}>Discard edits</Button>
      </div>
    </form>
  );
}
