import { useState } from "react";
import {
  errorCodeOf,
  revokeAllMySessions,
  SIGNOUT_CLEANUP_FAILED_CODE,
  SIGNOUT_CLEANUP_FAILED_TEXT,
} from "@/api/auth";
import { useAuth } from "@/auth/AuthContext";
import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { useConfirm } from "@/hooks/useConfirm";
import { errorMessage } from "@/lib/errorHints";
import { linkProofRefusal } from "@/lib/linkProofText";

export default function SignOutEverywhereSection({ restricted = false }: { restricted?: boolean }) {
  const { signOut } = useAuth();
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const { confirm, dialog } = useConfirm();

  const submit = async () => {
    const ok = await confirm({
      title: "Sign out everywhere?",
      message: restricted
        ? "End all sessions and revoke personal access tokens, including those used by CLI and CI. The server will refuse this action if it would disconnect a linked identity."
        : "End every signed-in session for this account AND revoke its personal access tokens — the ones your CLI and your CI jobs use will stop working until you issue new ones. Every SSO identity you connected from this page is disconnected too, while the one you signed up or first signed in with stays, so you can still sign in with it.",
      confirmLabel: "Sign out everywhere",
      confirmVariant: "danger",
    });
    if (!ok) return;
    setBusy(true);
    setErr(null);
    try {
      await revokeAllMySessions();
      // The server cleared this window's cookies as well; force the
      // local AuthProvider to flip to anonymous so the UI lands on
      // Login immediately rather than waiting for the next 401.
      await signOut();
    } catch (e) {
      // A cleanup step that failed AFTER the sign-out landed answers 503
      // signout_cleanup_failed: the sessions are gone and this window's
      // cookies are cleared, but something on the account (tokens,
      // connections) may be left half-done. The plain transport text would
      // say nothing the user can act on, so the machine's own answer is
      // rendered: sign in again and repeat the sign-out everywhere.
      if (errorCodeOf(e) === "restricted_session") {
        setErr("Signing out everywhere could remove a linked identity. Sign in again with full access or contact an administrator.");
      } else if (errorCodeOf(e) === SIGNOUT_CLEANUP_FAILED_CODE) {
        setErr(SIGNOUT_CLEANUP_FAILED_TEXT);
      } else {
        setErr(linkProofRefusal(errorCodeOf(e)) ?? errorMessage(e));
      }
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="space-y-3 text-sm bg-surface-1 border border-border-subtle rounded p-4">
      {dialog}
      <div>
        <h3 className="font-medium">Sign out everywhere</h3>
        <p className="text-xs text-fg-subtle mt-0.5">
          {restricted
            ? "This ends all sessions and revokes your personal access tokens if the server can do so without disconnecting an identity."
            : "If you suspect a session is compromised, every signed-in session ends and every personal access token of this account is revoked, your CLI and CI tokens included. Every SSO identity you connected from this page is disconnected as well — the one you signed up or first signed in with stays, so SSO sign-in keeps working. Issue new tokens from the tokens tab afterwards, and reconnect the identities you still want."}
        </p>
      </div>
      {err && (
        <InlineBanner tone="danger" layout="inline">
          {err}
        </InlineBanner>
      )}
      <Button
        variant="danger"
        loading={busy}
        onClick={() => void submit()}
      >
        {busy ? "Working…" : "Sign out everywhere"}
      </Button>
    </section>
  );
}
