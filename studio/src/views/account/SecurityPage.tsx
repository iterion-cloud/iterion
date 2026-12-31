import { useEffect, useState } from "react";
import { useLocation } from "wouter";
import { useAuth } from "@/auth/AuthContext";
import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { errorMessage } from "@/lib/errorHints";
import { linkProofRefusal } from "@/lib/linkProofText";
import { consumeQueryParams } from "@/lib/queryFlash";
import { STUDIO_BASE, studioRoute } from "@/lib/scope";
import { LegalLinks } from "@/views/Legal/LegalLinks";
import SecurityPanel from "./SecurityPanel";
import SignOutEverywhereSection from "./SignOutEverywhereSection";
import RecognisedDevices from "./RecognisedDevices";
import RestrictedAccountTools from "./RestrictedAccountTools";

// Mounted outside the normal account tabs. A limited role may still have
// full access to its own account. A restricted session cannot list factors,
// connected identities, or personal access tokens, even for an administrator.
export default function SecurityPage({ restricted = false }: { restricted?: boolean }) {
  const { user, signOut, mfaRestricted, accountRestricted } = useAuth();
  const [path, navigate] = useLocation();
  const [callback] = useState<{ tone: "success" | "danger"; text: string } | undefined>(() => {
    if (path !== "/account" && path !== STUDIO_BASE + "/account") return;
    const params = new URLSearchParams(window.location.search);
    if (params.get("sso_linked")) return { tone: "success", text: "Sign-in identity restored." };
    const error = params.get("sso_link_error");
    if (error) return { tone: "danger", text: linkProofRefusal(error) ?? "Could not restore this sign-in identity." };
  });
  useEffect(() => {
    if (callback) consumeQueryParams(["sso_linked", "sso_link_error"]);
  }, [callback]);
  const limited = restricted || mfaRestricted;
  const accountClosed = limited || accountRestricted;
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
          <InlineBanner layout="inline" tone={callback.tone}>{callback.text}</InlineBanner>
        )}
        <SecurityPanel restricted={limited} />
        {limited && <OpenTeams />}
        {accountClosed && <RestrictedAccountTools />}
        <SignOutEverywhereSection restricted={accountClosed} />
        {!accountClosed && <RecognisedDevices />}
        <LegalLinks />
      </div>
    </main>
  );
}

// OpenTeams offers the teams a session restricted where it signed in can still
// work in. The server lists no other.
function OpenTeams() {
  const { orgs, selectOrg, selectTeam } = useAuth();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  if (!orgs.length) return null;

  async function open(move: Promise<void>) {
    setBusy(true);
    setError(undefined);
    try {
      await move;
    } catch (e) {
      setError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="space-y-3 rounded border border-border-subtle bg-surface-1 p-4 text-sm">
      <h2 className="font-medium">Work in another team</h2>
      <p>These teams accept the way you signed in.</p>
      {error && <InlineBanner tone="danger" layout="inline">{error}</InlineBanner>}
      <div className="flex flex-wrap gap-2">
        {orgs.map(org => org.teams.length
          ? org.teams.map(team => (
            <Button key={team.team_id} disabled={busy} onClick={() => void open(selectTeam(team.team_id))}>
              Open {org.personal ? team.team_name : `${org.org_name} / ${team.team_name}`}
            </Button>
          ))
          : <Button key={org.org_id} disabled={busy} onClick={() => void open(selectOrg(org.org_id))}>Open {org.org_name}</Button>)}
      </div>
    </section>
  );
}
