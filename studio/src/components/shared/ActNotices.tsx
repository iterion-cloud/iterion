import { useEffect, useState, useSyncExternalStore } from "react";
import { useLocation, useSearch } from "wouter";
import {
  currentActNotice,
  dismissNotice,
  hasPendingRetry,
  leaveActContext,
  showNotice,
  subscribeActNotices,
} from "@/api/actNotices";
import { useAuth } from "@/auth/AuthContext";
import { needsSeparateSignIn, openSignInTab } from "@/auth/freshProof";
import { Button } from "@/components/ui/Button";
import { Dialog } from "@/components/ui/Dialog";
import { scopePrefix, studioBase } from "@/lib/scope";

const LOST = "iterion.auth.interruptedWrite:" + studioBase();

function pageLeft() {
  // A single bit in this tab. The actor, request, key and evidence never
  // cross a reload. Private browsing may disable storage altogether.
  try {
    if (hasPendingRetry()) sessionStorage.setItem(LOST, "1");
  } catch { /* No persistent storage. */ }
  leaveActContext();
}

function checkInterrupted() {
  try {
    if (!sessionStorage.getItem(LOST)) return;
    sessionStorage.removeItem(LOST);
    showNotice({
      kind: "warning", title: "An earlier change may have completed",
      detail: "Leaving the page discarded the exact request. It cannot be retried safely. Check its status with the operator.",
    });
  } catch { /* No persistent storage. */ }
}

function returnPath() {
  const base = studioBase();
  const path = window.location.pathname;
  if (!path.startsWith(base + "/")) return base;
  // No invitation, sign-in or reset query strings in return destinations.
  if (path === base + "/account") return path + "?tab=security";
  return path;
}

function RetryButton({ retryAt, onClick }: { retryAt: number; onClick: () => void }) {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    if (retryAt <= now) return;
    const timer = setTimeout(() => setNow(Date.now()), Math.min(1000, retryAt - now));
    return () => clearTimeout(timer);
  }, [retryAt, now]);
  const wait = Math.ceil((retryAt - now) / 1000);
  return (
    <Button variant="primary" disabled={wait > 0} onClick={onClick}>
      {wait > 0 ? "Retry in " + wait + "s" : "Retry same request"}
    </Button>
  );
}

// Mounted alongside the shells so a removal warning survives signing out.
// A confirmation dialog remains actionable over an existing account modal.
export default function ActNotices() {
  const notice = useSyncExternalStore(subscribeActNotices, currentActNotice);
  const { reauthenticate, mfaRestricted } = useAuth();
  const [path] = useLocation();
  const search = useSearch();
  useEffect(() => () => leaveActContext(), [path, search]);
  useEffect(() => {
    checkInterrupted();
    window.addEventListener("pagehide", pageLeft);
    window.addEventListener("pageshow", checkInterrupted);
    return () => {
      window.removeEventListener("pagehide", pageLeft);
      window.removeEventListener("pageshow", checkInterrupted);
    };
  }, []);
  if (!notice) return null;
  const close = () => dismissNotice(notice);
  const stepUp = () => {
    close();
    if (mfaRestricted && needsSeparateSignIn()) openSignInTab();
    else void reauthenticate(returnPath());
  };
  return (
    <Dialog
      stack="confirm"
      open
      onOpenChange={(open) => { if (!open) close(); }}
      title={notice.title}
      description={notice.detail}
      footer={
        <>
          <Button onClick={close}>{notice.kind === "retry" ? "Abandon" : "Close"}</Button>
          {notice.kind === "retry" && (
            <RetryButton key={notice.actID} retryAt={notice.retryAt} onClick={() => dismissNotice(notice, true)} />
          )}
          {notice.kind === "step-up" && <Button variant="primary" onClick={stepUp}>Sign in again</Button>}
        </>
      }
      hideClose
    >
      {notice.kind === "retry" && notice.reauthenticate && (
        <p className="mb-3 text-sm">
          If your previous session ended,{" "}
          <a className="underline" href={scopePrefix() + "/login?reauth=1"} target="_blank" rel="noopener noreferrer">
            Sign in again in a new tab
          </a>{" "}
          with the same account. Return here to retry this request.
        </p>
      )}
      {notice.actID && <p className="break-all text-xs">Reference <code>{notice.actID}</code></p>}
    </Dialog>
  );
}
