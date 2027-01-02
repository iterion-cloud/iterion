import { errorMessage } from "@/lib/errorHints";
import { useContext, useEffect, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Input } from "@/components/ui/Input";
import { Spinner } from "@/components/ui/Spinner";
import { Tabs } from "@/components/ui/Tabs";
import { useConfirm } from "@/hooks/useConfirm";
import { useLocation, useSearch } from "wouter";
import { studioRoute } from "@/lib/scope";
import { currentSessionGeneration } from "@/api/client";
import { PasswordUpdated } from "./factorDeliveryContext";
import RestrictedAccountTools from "./RestrictedAccountTools";
import SecurityPanel from "./SecurityPanel";
import SignOutEverywhereSection from "./SignOutEverywhereSection";
import AgoraDevicesPanel from "./AgoraDevicesPanel";
import ApiKeysPanel from "./ApiKeys";
import ChangeEmailSection from "./ChangeEmailSection";
import GatewayPanel from "./GatewayPanel";
import NotificationsPanel from "./NotificationsPanel";
import OAuthConnections from "./OAuthConnections";
import SharedQuota from "./SharedQuota";
import TokensPanel from "./TokensPanel";
import {
  ApiError,
  changeMyPassword,
  errorCodeOf,
  listProviders,
  listSSOLinks,
  passwordChangedSignIn,
  beginSSOLink,
  unlinkSSO,
  type ProvidersResponse,
  type SSOLink,
} from "@/api/auth";
import { ACCOUNT_RESTRICTED } from "@/lib/accountRestriction";
import { linkProofRefusal } from "@/lib/linkProofText";
import { consumeQueryParams } from "@/lib/queryFlash";
import { useAuth } from "@/auth/AuthContext";
import { useServerInfoStore } from "@/store/serverInfo";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";

type Tab = "api-keys" | "gateway" | "oauth" | "shared-quota" | "tokens" | "notifications" | "security" | "profile";

// The tabs judged on the account itself: they act on it, or, as the LLM
// gateway's, read across every team of the person. API keys and notifications
// belong to the team the session works in.
const accountTabs = new Set<Tab>(["gateway", "oauth", "shared-quota", "tokens", "profile"]);

function NeedsAuthenticator({ onOpen }: { onOpen: () => void }) {
  return (
    <InlineBanner
      tone="warning"
      layout="inline"
      className="mb-6"
      action={<Button size="sm" variant="secondary" onClick={onOpen}>Open Security</Button>}
    >
      {ACCOUNT_RESTRICTED}
    </InlineBanner>
  );
}

export default function SettingsPage() {
  const { user, accountRestricted } = useAuth();
  const serverInfo = useServerInfoStore((s) => s.info);
  const [, navigate] = useLocation();
  const search = useSearch();
  const query = new URLSearchParams(search);
  // Keep the Profile tab selected after the SSO callback strips its query.
  const [selection, setSelection] = useState<Tab>(() =>
    query.has("sso_linked") || query.has("sso_link_error") ? "profile" : "api-keys");
  const securityAvailable = serverInfo?.auth_required === true;
  const gatewayServed = serverInfo?.llm_gateway_enabled === true;
  const tab = query.has("sso_linked") || query.has("sso_link_error") || query.get("tab") === "profile"
    ? "profile" : query.get("tab") === "security" && securityAvailable ? "security"
    : query.get("tab") === "gateway" && gatewayServed ? "gateway" : selection;
  const chooseTab = (next: Tab) => {
    setSelection(next);
    const linked = next === "security" || next === "gateway";
    if (linked || query.has("tab")) {
      navigate(linked ? `/account?tab=${next}` : "/account", { replace: true });
    }
  };

  // "Account" matches the /account route and the account-chip menu entry
  // ("Account settings") — plain "Settings" collided with the app-settings
  // dialog vocabulary.
  useHeaderSlot({
    left: <span className="text-sm font-semibold">Account</span>,
  });

  const showAuthTabs = serverInfo?.auth_required !== false;

  const tabs: Array<{ id: Tab; label: string }> = [
    { id: "api-keys", label: "API keys (BYOK)" },
    { id: "oauth", label: "OAuth subscriptions" },
  ];
  // Lending a subscription starts by connecting one, so this tab sits
  // next to the connections and only where an auth stack exists.
  if (showAuthTabs) tabs.push({ id: "shared-quota", label: "Share my quota" });
  if (showAuthTabs) tabs.push({ id: "tokens", label: "Access tokens" });
  if (gatewayServed) tabs.push({ id: "gateway", label: "LLM gateway" });
  if (serverInfo?.web_push_enabled) tabs.push({ id: "notifications", label: "Notifications" });
  if (securityAvailable) tabs.push({ id: "security", label: "Security" });
  tabs.push({ id: "profile", label: "Profile" });

  return (
    <div className="h-full overflow-auto">
      <div className="max-w-5xl mx-auto p-3 sm:p-6 grid grid-cols-1 sm:grid-cols-[200px_1fr] gap-4 sm:gap-6">
        <Tabs
          variant="pill"
          value={tab}
          onValueChange={chooseTab}
          items={tabs.map((t) => ({ value: t.id, label: t.label }))}
          listClassName="flex sm:flex-col gap-1 flex-wrap"
          triggerClassName="sm:w-full sm:text-left"
        />

        <div className="bg-surface-0">
          {tab === "api-keys" && <ApiKeysPanel />}
          {accountRestricted && accountTabs.has(tab) && <NeedsAuthenticator onOpen={() => chooseTab("security")} />}
          {tab === "oauth" && !accountRestricted && <OAuthConnections />}
          {tab === "shared-quota" && showAuthTabs && !accountRestricted && <SharedQuota />}
          {tab === "tokens" && showAuthTabs && !accountRestricted && (
            <div className="space-y-6">
              <TokensPanel />
              {serverInfo?.agora_enabled && <AgoraDevicesPanel />}
            </div>
          )}
          {tab === "gateway" && gatewayServed && !accountRestricted && <GatewayPanel />}
          {tab === "notifications" && serverInfo?.web_push_enabled && <NotificationsPanel />}
          {tab === "security" && securityAvailable && (
            <div className="space-y-6">
              <SecurityPanel />
              {accountRestricted && <RestrictedAccountTools />}
            </div>
          )}
          {tab === "profile" && (
            <div className="space-y-6">
              <section className="space-y-3 text-sm">
                <h2 className="text-lg font-semibold">Profile</h2>
                <div>Email: {user?.email}</div>
                {user?.name && <div>Name: {user.name}</div>}
                {user && user.status !== "active" && (
                  <div>
                    Status:{" "}
                    <Badge
                      size="sm"
                      variant={user.status === "disabled" ? "danger" : "warning"}
                    >
                      {user.status === "disabled"
                        ? "Disabled"
                        : user.status === "pending_password_change"
                          ? "Password change required"
                          : user.status}
                    </Badge>
                  </div>
                )}
                {user?.recovery_pending && (
                  <InlineBanner layout="inline" tone="warning" title="Recovery pending">
                    A sign-in method still relies on email recovery. Sign in with a trusted authenticator or contact an administrator.
                  </InlineBanner>
                )}
                {user?.is_super_admin && (
                  <div className="text-warning-fg">You are a platform super-admin.</div>
                )}
              </section>
              {showAuthTabs && !accountRestricted && (
                <ChangeEmailSection
                  currentEmail={user?.email}
                  emailEnabled={serverInfo?.email_enabled !== false}
                />
              )}
              {showAuthTabs && !accountRestricted && <ConnectedSSOSection userEmail={user?.email} />}
              {showAuthTabs && !accountRestricted && (user?.password_managed ? (
                <section className="space-y-2 text-sm bg-surface-1 border border-border-subtle rounded p-4">
                  <h3 className="font-medium">Password managed by the deployment</h3>
                  <p>Ask the operator to rotate the password in the deployment configuration and restart the servers. Email resets are unavailable for this account.</p>
                </section>
              ) : <ChangePasswordSection />)}
              {showAuthTabs && <SignOutEverywhereSection restricted={accountRestricted} />}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}

// ConnectedSSOSection lists the SSO identities linked to the account and lets
// the user connect a new one (the exit from the login "an account already
// exists — link from settings" 409) or disconnect an existing one.
function ConnectedSSOSection({ userEmail }: { userEmail?: string }) {
  const queryClient = useQueryClient();
  const linksQuery = useQuery({
    queryKey: ["sso-links"],
    queryFn: async () => (await listSSOLinks()).links,
  });
  // null = still loading (drives the spinner below), like the old state.
  const links = linksQuery.data ?? null;
  // Connectable providers depend only on the email domain (an org's Keycloak
  // shows up without its slug), so the link-list invalidation never touches
  // them. Discovery failure just leaves the connect buttons out — they're
  // decoration here, not a required surface (pre-existing swallow).
  const connectableQuery = useQuery({
    queryKey: ["sso-providers", userEmail ?? ""],
    queryFn: () =>
      listProviders(userEmail ? { email: userEmail } : undefined)
        .then((p) => p.providers)
        .catch((): ProvidersResponse["providers"] => []),
  });
  const connectable = connectableQuery.data ?? [];
  // Unlink failures land here; the link-list fetch error shares the banner.
  const [mutErr, setMutErr] = useState<string | null>(null);
  const err =
    mutErr ?? (linksQuery.error ? errorMessage(linksQuery.error) : null);
  const [notice, setNotice] = useState<{
    tone: "success" | "danger";
    text: string;
  } | null>(() => {
    const params = new URLSearchParams(window.location.search);
    const linked = params.get("sso_linked");
    const error = params.get("sso_link_error");
    if (linked) return { tone: "success", text: `Connected ${linked}.` };
    if (!error) return null;
    return {
      tone: "danger",
      text: error === "already_linked"
        ? "That SSO identity is already connected to a different account."
        : error === "credential_limit"
          ? "This account already holds as many authenticators and connected SSO identities as it may. Remove one before connecting another."
          : linkProofRefusal(error) ?? "Couldn't connect that SSO identity. Please try again.",
    };
  });
  const { confirm, dialog } = useConfirm();

  useEffect(() => {
    consumeQueryParams(["sso_linked", "sso_link_error"]);
  }, []);

  const linkedProviders = new Set((links ?? []).map((l) => l.provider));

  const disconnect = async (l: SSOLink) => {
    const ok = await confirm({
      title: "Disconnect SSO?",
      message: `Remove the ${l.provider} connection (${l.email ?? l.provider_user_id})? You can reconnect it later.`,
      confirmLabel: "Disconnect",
      confirmVariant: "danger",
    });
    if (!ok) return;
    try {
      await unlinkSSO(l.provider, l.provider_user_id);
      setNotice({ tone: "success", text: `Disconnected ${l.provider}.` });
      // providers are domain-derived; only the link list changed
      void queryClient.invalidateQueries({ queryKey: ["sso-links"] });
    } catch (e) {
      setMutErr(linkProofRefusal(errorCodeOf(e)) ?? errorMessage(e));
    }
  };

  return (
    <section className="space-y-3 text-sm bg-surface-1 border border-border-subtle rounded p-4">
      {dialog}
      <div>
        <h3 className="font-medium">SSO connections</h3>
        <p className="text-xs text-fg-subtle mt-0.5">
          Sign in faster by connecting a single sign-on identity to this account.
        </p>
      </div>

      {notice && (
        <InlineBanner tone={notice.tone} layout="inline">
          {notice.text}
        </InlineBanner>
      )}
      {err && (
        <InlineBanner tone="danger" layout="inline">
          {err}
        </InlineBanner>
      )}

      {links === null ? (
        <div className="text-xs text-fg-muted">
          <Spinner size="sm" label="Loading identities" />
        </div>
      ) : links.length === 0 ? (
        <div className="text-xs text-fg-muted">No SSO identities connected yet.</div>
      ) : (
        <ul className="divide-y divide-border-subtle">
          {links.map((l) => (
            <li
              key={`${l.provider}:${l.provider_user_id}`}
              className="flex items-center justify-between py-2 gap-3"
            >
              <div className="min-w-0">
                <div className="font-medium">{l.provider}</div>
                {l.email && (
                  <div className="text-xs text-fg-muted truncate">{l.email}</div>
                )}
                {typeof l.session_linked === "boolean" && (
                  <Badge
                    variant={l.session_linked ? "warning" : "neutral"}
                    size="sm"
                    className="mt-1"
                  >
                    {l.session_linked
                      ? "Removed when you sign out everywhere"
                      : "Kept when you sign out everywhere"}
                  </Badge>
                )}
              </div>
              <Button
                variant="secondary"
                size="sm"
                onClick={() => void disconnect(l)}
              >
                Disconnect
              </Button>
            </li>
          ))}
        </ul>
      )}

      {connectable.filter((p) => !linkedProviders.has(p.name)).length > 0 && (
        <div className="space-y-2 pt-1">
          <div className="text-xs text-fg-subtle">Connect another</div>
          <div className="flex flex-wrap gap-2">
            {connectable
              .filter((p) => !linkedProviders.has(p.name))
              .map((p) => (
                <Button
                  key={p.name}
                  variant="secondary"
                  size="sm"
                  onClick={() => {
                    void beginSSOLink(p.name).catch(() => setMutErr("Could not start the connection. Review the action again."));
                  }}
                >
                  Connect {p.display}
                </Button>
              ))}
          </div>
        </div>
      )}
    </section>
  );
}

function ChangePasswordSection() {
  const { completeSignIn, credentialSignedOut, continuePasswordChange } = useAuth();
  const [current, setCurrent] = useState("");
  const [next, setNext] = useState("");
  const [confirm, setConfirm] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const passwordUpdated = useContext(PasswordUpdated);
  const [, navigate] = useLocation();

  const submit = async (ev: React.FormEvent) => {
    ev.preventDefault();
    setErr(null);
    if (next.length < 8) {
      setErr("New password must be at least 8 characters.");
      return;
    }
    if (next !== confirm) {
      setErr("The two new-password fields don't match.");
      return;
    }
    setBusy(true);
    try {
      const answer = await changeMyPassword(current, next);
      // The change revoked every session of the account, this window's
      // included, and answered a NEW one whose cookies it set. It is a
      // delivered session like a sign-in's, so it goes through the same
      // bookkeeping and identity re-read: the client leaves the replaced
      // session behind and learns the lineage a sign-out from here names.
      // The kind is "delivery", not "sign-in": the change is not the user
      // choosing a sign-in over a pending sign-out, so an OWED record stays
      // OWED — resolved GONE (its cookie is gone), never ABANDONED.
      // Delivery remounts the role shell. Preserve only the destination,
      // and pin the acknowledgement above that shell for this generation.
      navigate(studioRoute("/account?tab=profile"), { replace: true });
      const reading = completeSignIn(answer, "delivery");
      const generation = currentSessionGeneration();
      await reading;
      passwordUpdated?.(generation);
      setCurrent("");
      setNext("");
      setConfirm("");
    } catch (e) {
      if (continuePasswordChange(e, studioRoute("/account?tab=profile"))) {
        setCurrent("");
        setNext("");
        setConfirm("");
        return;
      }
      // The password was committed, but this browser is signed out.
      // Surface the server's guidance instead of replaying the old password.
      const changed = passwordChangedSignIn(e);
      if (changed) {
        credentialSignedOut(changed);
        return;
      }
      const msg = e instanceof ApiError ? e.message : errorMessage(e);
      setErr(msg);
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="space-y-3 text-sm bg-surface-1 border border-border-subtle rounded p-4">
      <div>
        <h3 className="font-medium">Change password</h3>
        <p className="text-xs text-fg-subtle mt-0.5">
          Other sessions will be revoked. This window continues with a fresh cookie.
        </p>
      </div>
      <form onSubmit={submit} className="space-y-2 max-w-md">
        <div>
          <label htmlFor="settings-current-password" className="sr-only">
            Current password
          </label>
          <Input
            size="md"
            type="password"
            id="settings-current-password"
            placeholder="Current password"
            value={current}
            onChange={(e) => setCurrent(e.target.value)}
            autoComplete="current-password"
            required
          />
        </div>
        <div>
          <label htmlFor="settings-new-password" className="sr-only">
            New password
          </label>
          <Input
            size="md"
            type="password"
            id="settings-new-password"
            placeholder="New password (≥ 8 characters)"
            value={next}
            onChange={(e) => setNext(e.target.value)}
            autoComplete="new-password"
            minLength={8}
            required
          />
        </div>
        <div>
          <label htmlFor="settings-confirm-password" className="sr-only">
            Confirm new password
          </label>
          <Input
            size="md"
            type="password"
            id="settings-confirm-password"
            placeholder="Confirm new password"
            value={confirm}
            onChange={(e) => setConfirm(e.target.value)}
            autoComplete="new-password"
            minLength={8}
            required
          />
        </div>
        {err && (
          <InlineBanner tone="danger" layout="inline">
            {err}
          </InlineBanner>
        )}
        <Button variant="primary" type="submit" loading={busy}>
          {busy ? "Working…" : "Change password"}
        </Button>
      </form>
    </section>
  );
}
