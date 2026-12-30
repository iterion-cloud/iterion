import { useState } from "react";

import { getPolicy, savePolicy, type PolicyActor, type PolicyView } from "@/api/mfaPolicy";
import type { ProviderTrust } from "@/api/providerTrust";
import { useMaybeAuth } from "@/auth/AuthContext";
import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { usePolicyEditor, type ReviewChange } from "@/hooks/usePolicyEditor";

// The signature classes the platform policy can reopen for one provider.
const keyClasses = {
  legacy: "RSA keys below 3072 bits (RS256 at most providers)",
  classical_256: "P-256 keys (ES256)",
  eddsa: "Ed25519 keys (EdDSA)",
};

// Which weaker signing keys the platform accepts from this provider. The
// platform policy holds them, bound to the provider's issuer and epoch: an
// entry for a former configuration counts for nothing and goes at the next
// save.
export default function ProviderKeyClasses({ trust }: { trust: ProviderTrust }) {
  const auth = useMaybeAuth();
  const [open, setOpen] = useState(false);
  if (!auth?.user || !auth.sessionLineage) return null;
  const actor = { account: auth.user.id, lineage: auth.sessionLineage, team: auth.activeTeamID };
  return (
    <details className="border-t border-border-subtle pt-2" onToggle={(event) => setOpen(event.currentTarget.open)}>
      <summary className="cursor-pointer text-xs font-medium">Signing keys accepted from this provider</summary>
      {open && <Editor key={JSON.stringify([actor.account, auth.formLineage ?? actor.lineage, trust.epoch])} actor={actor} trust={trust} />}
    </details>
  );
}

function Editor({ actor, trust }: { actor: PolicyActor; trust: ProviderTrust }) {
  const { view, busy, review, notices } = usePolicyEditor(actor, "provider:" + trust.key,
    (signal) => getPolicy({ scope: "platform" }, actor, signal));
  return (
    <div className="space-y-2 pt-2 text-xs">
      <p className="text-fg-muted">
        A sign-in only counts when its token is signed with an accepted key: RSA from 3072 bits, P-384, P-521 or ML-DSA.
        Prefer a stronger key at the provider. Accept a weaker one only if it has none.
      </p>
      {view && <fieldset disabled={busy} className="min-w-0"><Classes key={view.revision} actor={actor} trust={trust} view={view} review={review} /></fieldset>}
      {notices}
    </div>
  );
}

function Classes({ actor, trust, view, review }: { actor: PolicyActor; trust: ProviderTrust; view: PolicyView; review: ReviewChange }) {
  const entries = view.policy.provider_classes ?? [];
  const current = entries.find(({ key, issuer, epoch }) => key === trust.key && issuer === trust.issuer && epoch === trust.epoch)?.classes ?? [];
  const [classes, setClasses] = useState(current);
  const changed = classes.length !== current.length || classes.some((value) => !current.includes(value));

  const save = () => review({
    title: "Change the accepted signing keys?",
    message: classes.length
      ? "A weaker key is easier to forge: whoever forges it signs in as any member of this provider, second factor included."
      : "Sign-ins signed with a weaker key stop counting as a second factor at once.",
    confirmLabel: "Save",
    confirmVariant: "danger",
  }, (signal) => {
    const others = entries.filter(({ key }) => key !== trust.key);
    const next = classes.length ? [...others, { key: trust.key, issuer: trust.issuer, epoch: trust.epoch, classes }] : others;
    return savePolicy({ scope: "platform" }, actor, signal, view.revision, { ...view.policy, provider_classes: next.length ? next : undefined });
  });

  return (
    <div className="space-y-2">
      {Object.entries(keyClasses).map(([value, label]) => (
        <Checkbox key={value} className="flex" label={label} checked={classes.includes(value)}
          onChange={(e) => setClasses(e.target.checked ? [...classes, value] : classes.filter((item) => item !== value))} />
      ))}
      <Button size="sm" disabled={!changed} onClick={() => void save()}>Save accepted keys</Button>
    </div>
  );
}
