import { useEffect, useState } from "react";
import { getExemption, saveExemption, type Exemption, type PolicyActor } from "@/api/mfaPolicy";
import { useMaybeAuth } from "@/auth/AuthContext";
import { Button } from "@/components/ui/Button";
import { Input } from "@/components/ui/Input";
import { usePolicyEditor, type ReviewChange } from "@/hooks/usePolicyEditor";
import { formatDateTime } from "@/lib/format";

type Target = { userID: string; email: string };
type Props = Target & { actor: PolicyActor };

export default function MfaExemption({ userID, email }: Target) {
  const auth = useMaybeAuth();
  if (!auth?.user?.is_super_admin || auth.user.id === userID || !auth.sessionLineage) return null;
  const actor = { account: auth.user.id, lineage: auth.sessionLineage, team: auth.activeTeamID };
  return <Editor key={JSON.stringify([{ ...actor, lineage: auth.formLineage ?? actor.lineage }, userID])} userID={userID} email={email} actor={actor} />;
}

function Editor(props: Props) {
  const { actor, userID } = props;
  const { view, busy, review, notices } = usePolicyEditor(actor, "exemption:" + userID,
    (signal) => getExemption(userID, actor, signal));
  return (
    <section className="space-y-2 border-y border-border-subtle py-4 text-sm">
      <h3 className="font-medium">Temporary MFA exemption</h3>
      <p className="text-xs text-fg-muted">
        Applies only to enrollment requirements. Super-admin requirements, checks of enrolled factors
        and requests for fresh proof still apply.
      </p>
      {notices}
      {view && <fieldset disabled={busy}><Grant {...props} view={view} review={review} /></fieldset>}
    </section>
  );
}

function Grant({ actor, userID, email, view, review }: Props & { view: Exemption; review: ReviewChange }) {
  const [until, setUntil] = useState("");
  const [reason, setReason] = useState("");
  const expiry = new Date(until);
  const [now, setNow] = useState(Date.now);
  const future = expiry.getTime() > now;
  const active = view.active && !!view.expires_at && Date.parse(view.expires_at) > now;
  useEffect(() => {
    const next = Math.min(future ? Date.parse(until) : Infinity,
      active && view.expires_at ? Date.parse(view.expires_at) : Infinity);
    if (!Number.isFinite(next)) return;
    const timer = window.setTimeout(() => setNow(Date.now()), Math.min(next - Date.now(), 86_400_000));
    return () => window.clearTimeout(timer);
  }, [active, future, until, view.expires_at, now]);
  const action = active ? "Renew exemption" : "Grant exemption";
  const change = (revoke: boolean) => {
    if (!revoke && (!reason.trim() || !(expiry.getTime() > Date.now()))) return;
    const grant = revoke ? null : { reason: reason.trim(), expires_at: expiry.toISOString() };
    void review({
      title: (revoke ? "Revoke exemption" : action) + "?",
      confirmLabel: revoke ? "Revoke now" : action,
      confirmVariant: "danger",
      message: <>
        <p>Account <strong>{email}</strong> ({userID})</p>
        {grant ? <>
          <p>Enrollment requirements can be skipped until {formatDateTime(grant.expires_at)}.</p>
          <p className="break-words">{grant.reason}</p>
        </> : <p>The account may lose access immediately if its enrollment deadline has passed.</p>}
        <p>This action requires fresh platform proof and is recorded in the audit log.</p>
      </>,
    }, (signal) => saveExemption(userID, actor, signal, view.revision, grant));
  };

  return (
    <div className="space-y-3">
      {active && view.expires_at
        ? <p className="break-words">Exempt until {formatDateTime(view.expires_at)} · {view.reason}</p>
        : <p>No active exemption.</p>}
      <div className="grid gap-3 sm:grid-cols-2">
        <label className="text-xs">Expiry (local time)
          <Input type="datetime-local" value={until} onChange={(e) => { setNow(Date.now()); setUntil(e.target.value); }} />
        </label>
        <label className="text-xs">Audit reason
          <Input value={reason} onChange={(e) => setReason(e.target.value)} />
        </label>
      </div>
      {until && !future && <p className="text-xs text-danger">Choose a future expiry.</p>}
      <div className="flex flex-wrap gap-2">
        <Button size="sm" disabled={!future || !reason.trim()} onClick={() => change(false)}>Review exemption</Button>
        {active && <Button size="sm" variant="danger" onClick={() => change(true)}>Revoke exemption</Button>}
      </div>
    </div>
  );
}
