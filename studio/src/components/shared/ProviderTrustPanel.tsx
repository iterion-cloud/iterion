import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";

import { getProviderTrust, putProviderTrust, type ProviderTrust, type ProviderTrustInput } from "@/api/providerTrust";
import { useMaybeAuth } from "@/auth/AuthContext";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { FieldLabel } from "@/components/ui/FieldLabel";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Select } from "@/components/ui/Select";
import { Spinner } from "@/components/ui/Spinner";
import { Textarea } from "@/components/ui/Textarea";
import { useConfirm } from "@/hooks/useConfirm";
import { useProviderAct } from "@/hooks/useProviderAct";
import { formatDateTime } from "@/lib/format";
import { families, familyHint, formatCombinations, parseCombinations, providerActError, reportedMethods, trustWarning } from "@/lib/providerTrustText";
import ProviderKeyClasses from "./ProviderKeyClasses";

const states: Record<string, { label: string; tone: "success" | "warning" | "neutral" }> = {
  on: { label: "Trusted", tone: "success" },
  void_pending: { label: "Suspended", tone: "warning" },
  off: { label: "Not trusted", tone: "neutral" },
};

// Whether an identity provider's sign-ins stand for the second factor. path
// is its trust route: an organization's provider, or the deployment's own.
export default function ProviderTrustPanel({ path, name }: { path: string; name: string }) {
  const trust = useQuery({ queryKey: ["provider-trust", path], queryFn: ({ signal }) => getProviderTrust(path, signal), retry: false });
  return (
    <section aria-label={"Second factor of " + name} className="space-y-3 rounded border border-border-subtle bg-surface-1 p-3 text-sm">
      {trust.isPending ? <Spinner /> : trust.isError ? (
        <InlineBanner layout="inline" tone="danger" action={<Button size="sm" onClick={() => void trust.refetch()}>Try again</Button>}>
          Could not read this provider's second factor settings.
        </InlineBanner>
      ) : <Trust path={path} name={name} trust={trust.data} />}
    </section>
  );
}

type Outcome = { tone: "success" | "danger"; text: string };

// The outcome outlives the form, which starts again from every revision.
function Trust({ path, name, trust }: { path: string; name: string; trust: ProviderTrust }) {
  const [outcome, setOutcome] = useState<Outcome>();
  const superAdmin = useMaybeAuth()?.user?.is_super_admin;
  const state = states[trust.state] ?? states.off!;
  return <>
    <div className="flex flex-wrap items-center gap-2">
      <h4 className="font-medium">Second factor</h4>
      <Badge variant={state.tone}>{state.label}</Badge>
    </div>
    {trust.refused ? (
      <p className="text-fg-muted">Sign-ins through this provider never stand for the second factor. Its users add an authenticator to their account here.</p>
    ) : <>
      <p className="text-fg-muted">
        When trusted, a sign-in through {name} counts as two factors if {name} reports one of the accepted methods. It also protects the accounts linked to it.
      </p>
      {trust.state === "void_pending" && <InlineBanner layout="inline" tone="warning">
        The provider changed since it was trusted. No sign-in counts until you save these settings again. The accounts it protects stay protected.
      </InlineBanner>}
      {!!trust.warnings.length && <InlineBanner layout="inline" tone="warning">
        {trust.warnings.map((code) => <p key={code}>{trustWarning(code, trust)}</p>)}
      </InlineBanner>}
      {trust.amr_seen && <p className="text-xs text-fg-muted">{reportedMethods(trust.amr_seen)} First seen {formatDateTime(trust.amr_seen.at)}.</p>}
      <Settings key={trust.revision} path={path} name={name} trust={trust} report={setOutcome} />
      {outcome && <InlineBanner layout="inline" tone={outcome.tone}>{outcome.text}</InlineBanner>}
      {superAdmin && trust.issuer && <ProviderKeyClasses trust={trust} />}
    </>}
  </>;
}

function Settings({ path, name, trust, report }: {
  path: string; name: string; trust: ProviderTrust; report: (outcome?: Outcome) => void;
}) {
  const client = useQueryClient();
  const { confirm, dialog } = useConfirm();
  const act = useProviderAct(confirm);
  const [trusted, setTrusted] = useState(trust.idp_satisfies_mfa);
  const [family, setFamily] = useState(trust.issuer_family);
  const [methods, setMethods] = useState(formatCombinations(trust.required_amr));
  const [busy, setBusy] = useState(false);
  const id = "trust-" + trust.key.replace(/[^a-zA-Z0-9]/g, "-");
  // Only a provider with no declared type shows what its issuer gives.
  const detected = trust.issuer_family ? "" : trust.effective_family;
  const kind = family || detected;
  // A server that reads the step unarmed still takes a trust away.
  const locked = !trust.armed && !trust.idp_satisfies_mfa;
  const combinations = parseCombinations(methods);

  async function save(event: React.FormEvent) {
    event.preventDefault();
    if (trust.idp_satisfies_mfa && !trusted && !await confirm({
      title: `Stop trusting ${name}'s second factor?`,
      message: `Sign-ins through ${name} count as one factor again. Members it alone protects are left with their password: ask them to add an authenticator first.`,
      confirmLabel: "Stop trusting it",
      confirmVariant: "danger",
    })) return;
    const input: ProviderTrustInput = {
      idp_satisfies_mfa: trusted, required_amr: combinations, issuer_family: family, if_revision: trust.revision,
    };
    setBusy(true);
    report(undefined);
    try {
      const saved = await act((asPlatform) => putProviderTrust(path, input, asPlatform));
      if (!saved) return;
      client.setQueryData(["provider-trust", path], saved);
      report({ tone: "success", text: "Saved." });
    } catch (error) {
      report({ tone: "danger", text: providerActError(error) });
      // Whatever the answer said, the form is judged against what stands now.
      void client.invalidateQueries({ queryKey: ["provider-trust", path] });
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="space-y-3" onSubmit={(event) => void save(event)}>
      {dialog}
      {locked && <InlineBanner layout="inline" tone="info">
        This server does not accept this change yet. An operator first applies the migration step mfa-idp-trust-armed.
      </InlineBanner>}
      <fieldset disabled={busy || locked} className="min-w-0 space-y-3">
        <Checkbox label={`Trust ${name}'s second factor`} checked={trusted} onChange={(e) => setTrusted(e.target.checked)} />
        <div>
          <FieldLabel htmlFor={id + "-family"}>Provider type</FieldLabel>
          <Select id={id + "-family"} value={family} onChange={(e) => setFamily(e.target.value)}>
            <option value="">Automatic{detected && ` (${families[detected] ?? detected})`}</option>
            {Object.entries(families).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
          </Select>
        </div>
        <div>
          <FieldLabel htmlFor={id + "-methods"}>Accepted methods, one combination per line</FieldLabel>
          <Textarea id={id + "-methods"} rows={3} spellCheck={false} placeholder="pwd hwk" aria-describedby={id + "-hint"}
            value={methods} onChange={(e) => setMethods(e.target.value)} />
          <p id={id + "-hint"} className="text-xs text-fg-muted">
            {kind && `For this provider type: ${familyHint(kind)} `}
            {trusted && !combinations.length && "With no combination, no sign-in counts."}
          </p>
        </div>
        <Button size="sm" type="submit" variant="primary" loading={busy}>Save second factor settings</Button>
      </fieldset>
    </form>
  );
}
