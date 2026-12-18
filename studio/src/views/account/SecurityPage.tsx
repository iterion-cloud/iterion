import { useEffect, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { useLocation } from "wouter";
import { listProviders } from "@/api/auth";
import { request } from "@/api/client";
import { disableMyToken, purgeMyToken, revokeMyToken } from "@/api/pats";
import { useAuth } from "@/auth/AuthContext";
import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { useConfirm } from "@/hooks/useConfirm";
import { consumeQueryParams } from "@/lib/queryFlash";
import { isScopedPane, STUDIO_BASE, studioRoute } from "@/lib/scope";
import { LegalLinks } from "@/views/Legal/LegalLinks";
import SecurityPanel from "./SecurityPanel";
import SignOutEverywhereSection from "./SignOutEverywhereSection";

// Mounted outside the normal account tabs. A limited role may still have
// full access to its own account. A restricted session cannot list factors,
// connected identities, or personal access tokens, even for an administrator.
export default function SecurityPage({ restricted = false }: { restricted?: boolean }) {
  const { user, signOut, mfaRestricted, sessionLineage } = useAuth();
  const [path, navigate] = useLocation();
  const [callback] = useState<"success" | "danger" | undefined>(() => {
    if (path !== "/account" && path !== STUDIO_BASE + "/account") return;
    const params = new URLSearchParams(window.location.search);
    if (params.get("sso_linked")) return "success";
    if (params.get("sso_link_error")) return "danger";
  });
  useEffect(() => {
    if (callback) consumeQueryParams(["sso_linked", "sso_link_error"]);
  }, [callback]);
  const limited = restricted || mfaRestricted;
  return (
    <main className="h-screen overflow-auto bg-surface-0 text-fg-default">
      <div className="mx-auto max-w-2xl space-y-6 p-4 sm:p-8">
        <header className="flex flex-wrap items-center justify-between gap-3">
          <div className="min-w-0">
            <h1 className="text-xl font-semibold">{limited ? "Restricted session" : "Account security"}</h1>
            {user?.name && <p className="break-all text-sm">{user.name}</p>}
            <p className="break-all text-sm text-fg-muted">{user?.email}</p>
          </div>
          <div className="flex gap-2">
            {!limited && <Button onClick={() => navigate(studioRoute("/"))}>Back</Button>}
            <Button onClick={() => void signOut()}>Sign out</Button>
          </div>
        </header>
        {limited && (
          <InlineBanner tone="warning" layout="inline">
            Access to your workspace is paused. Add an authenticator if eligible, or sign in again with an existing proof.
            If you cannot complete either step, ask an administrator to reset your account.
          </InlineBanner>
        )}
        {callback && (
          <InlineBanner layout="inline" tone={callback}>
            {callback === "success" ? "Sign-in identity restored." : "Could not restore this sign-in identity."}
          </InlineBanner>
        )}
        <SecurityPanel restricted={limited} />
        {limited && (
          <div className="space-y-4" key={JSON.stringify([user?.id, sessionLineage])}>
            {!isScopedPane() && <RestoreIdentity />}
            <EndAccess />
          </div>
        )}
        <SignOutEverywhereSection restricted={limited} />
        <LegalLinks />
      </div>
    </main>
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
      // Only the server knows whether a previously removed link is eligible.
      // Request the address first so refusal stays on this page.
      const res = await request<{ authorize_url: string }>(
        "/me/sso/" + encodeURIComponent(provider) + "/link/start?format=json",
      );
      const target = new URL(res.authorize_url);
      if (target.protocol !== "https:" && target.protocol !== "http:") throw new Error();
      window.location.assign(target.href);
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
