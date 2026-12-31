import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { beginSSOLink, listProviders } from "@/api/auth";
import { disableMyToken, purgeMyToken, revokeMyToken } from "@/api/pats";
import { useAuth } from "@/auth/AuthContext";
import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { useConfirm } from "@/hooks/useConfirm";
import { isScopedPane } from "@/lib/scope";

// RestrictedAccountTools is what a session the account level restricts may
// still do on the account beside enrolling: prove again a removed identity,
// and end access by its ID, since it reads no inventory.
export default function RestrictedAccountTools() {
  const { user, sessionLineage } = useAuth();
  return (
    <div className="space-y-4" key={JSON.stringify([user?.id, sessionLineage])}>
      {!isScopedPane() && <RestoreIdentity />}
      <EndAccess />
    </div>
  );
}

function RestoreIdentity() {
  const { user } = useAuth();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);
  const providers = useQuery({
    queryKey: ["recoverable-providers", user?.id],
    queryFn: () => listProviders({ email: user?.email }),
    enabled: open,
    retry: false,
    gcTime: 0,
  });

  async function restore(provider: string) {
    setFailed(false);
    setBusy(true);
    try {
      await beginSSOLink(provider);
    } catch {
      setBusy(false);
      setFailed(true);
    }
  }

  return (
    <details className="space-y-3 rounded border border-border-subtle bg-surface-1 p-4 text-sm" onToggle={event => setOpen(event.currentTarget.open)}>
      <summary className="cursor-pointer font-medium">Restore a disconnected sign-in identity</summary>
      <p>Only eligible identities previously connected to your account can be restored. Your provider will ask you to prove ownership.</p>
      {(providers.isError || failed) && <InlineBanner tone="warning" layout="inline">Could not restore this identity. Contact an administrator if you need help.</InlineBanner>}
      <div className="flex flex-wrap gap-2">
        {providers.data?.providers.map(provider => (
          <Button key={provider.name} disabled={busy} onClick={() => void restore(provider.name)}>Restore {provider.display}</Button>
        ))}
        {providers.data?.providers.length === 0 && <p>No providers available.</p>}
      </div>
    </details>
  );
}

const removals = {
  Disable: disableMyToken,
  Revoke: revokeMyToken,
  "Purge revoked": purgeMyToken,
};

function EndAccess() {
  const [id, setID] = useState("");
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState<string>();
  const { confirm, dialog } = useConfirm();
  // Only accept the UUID assigned by mintPATRow. Never send a pasted
  // credential as a path segment.
  const valid = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i.test(id);

  async function end(action: keyof typeof removals) {
    if (!valid || busy || !await confirm({
      title: action + " personal access token?",
      message: <>This affects access granted by <code className="break-all">{id}</code> and may interrupt automated work.</>,
      confirmVariant: "danger",
      confirmLabel: action,
    })) return;
    setBusy(true);
    setNotice(undefined);
    try {
      const result = await removals[action](id);
      if ("invitations_error" in result && result.invitations_error) {
        setNotice("Some invitations could not be revoked. Repeat the action to complete the cleanup.");
        return;
      }
      setID("");
      setNotice("durable" in result && result.durable === false
        ? "Removal applied locally. Check it again after failover."
        : "Access removal request completed.");
    } catch {
      setNotice("Could not confirm access removal. Check the ID and the selected action.");
    } finally {
      setBusy(false);
    }
  }

  return (
    <details className="space-y-3 rounded border border-border-subtle bg-surface-1 p-4 text-sm">
      {dialog}
      <summary className="cursor-pointer font-medium">Remove access by token ID</summary>
      <label className="block" htmlFor="access-id">Personal access token ID (UUID)</label>
      <p id="access-hint" className="text-xs text-fg-muted">Enter the ID only. Never paste the credential itself.</p>
      <Input id="access-id" aria-describedby="access-hint" autoComplete="off" disabled={busy} value={id} onChange={event => setID(event.target.value.trim())} />
      <div className="flex flex-wrap gap-2">
        {(Object.keys(removals) as (keyof typeof removals)[]).map(action => (
          <Button key={action} disabled={busy || !valid} onClick={() => void end(action)}>{action}</Button>
        ))}
      </div>
      {notice && <p role="status">{notice}</p>}
    </details>
  );
}
