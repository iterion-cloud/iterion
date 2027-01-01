import { useState, type ReactNode } from "react";

import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Dialog } from "@/components/ui/Dialog";
import { Drawer } from "@/components/ui/Drawer";
import { FieldLabel } from "@/components/ui/FieldLabel";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";
import type { Confirmer } from "@/hooks/useConfirm";
import { formatDate, formatDateTime } from "@/lib/format";
import {
  editGatewayKey,
  endKeyOverlap,
  keyBudget,
  revokeGatewayKey,
  rotateGatewayKey,
  type GatewayIssued,
  type GatewayKey,
} from "@/api/llmGateway";

import { ended, KEY_STATE, keyName, over } from "./budget";
import { BudgetActions } from "./BudgetActions";
import { BudgetBadge, BudgetLine } from "./BudgetState";
import { Changed } from "./Changed";
import { expiresAt, type Expiry } from "./expiry";
import { ExpiryField } from "./ExpiryField";
import { MOST } from "./keyName";
import { useGatewayWrite, type GatewayWrite } from "./useGatewayWrite";

interface Shared {
  team: string;
  /** An administrator of the team, who also decides on the budget of a key. */
  admin?: { offered: string[]; ownerOf: (k: GatewayKey) => string };
  list: GatewayWrite;
  confirm: Confirmer;
  onIssued: (issued: GatewayIssued) => void;
}

/** KeyList shows keys, the newest first, and what can be done with each. */
export function KeyList({ keys, ...shared }: Shared & { keys: GatewayKey[] }) {
  const newest = [...keys].sort((a, b) => b.created_at.localeCompare(a.created_at) || a.id.localeCompare(b.id));
  return (
    <ul className="divide-y divide-border-subtle">
      {newest.map((k) => <KeyRow key={k.id} k={k} {...shared} />)}
    </ul>
  );
}

function KeyRow({ k, team, admin, list, confirm, onIssued }: Shared & { k: GatewayKey }) {
  const [open, setOpen] = useState<"rotate" | "edit" | null>(null);
  const state = KEY_STATE[k.state] ?? { label: k.state, variant: "neutral" as const };
  const name = keyName(k);

  const revoke = async () => {
    const sure = await confirm({
      title: `Revoke ${name}?`,
      message: "Every call that uses this key is refused from now on. This cannot be undone.",
      confirmLabel: "Revoke",
      confirmVariant: "danger",
    });
    if (sure) await list.run(() => revokeGatewayKey(team, k.id));
  };

  return (
    <li className="flex flex-wrap items-start gap-x-6 gap-y-3 py-3">
      <div className="min-w-0 basis-56 grow space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="min-w-0 text-sm font-medium [overflow-wrap:anywhere]">{name}</span>
          <span className="font-mono text-xs text-fg-muted">…{k.last4}</span>
          <Badge variant={state.variant}>{state.label}</Badge>
          {!ended(k) && <BudgetBadge budget={k.budget} />}
        </div>
        <Facts>
          {admin && admin.ownerOf(k)}
          {`Created ${formatDate(k.created_at)}`}
          {k.expires_at && `${k.state === "expired" ? "Stopped" : "Stops"} ${formatDateTime(k.expires_at)}`}
          {k.budget.models.length > 0 && `Only ${k.budget.models.join(", ")}`}
        </Facts>
        {state.why && <p className="text-xs text-warning-fg">{state.why}</p>}
        {!ended(k) && k.former_secret_until && (
          <p className="text-xs text-warning-fg">
            Its previous secret still works until {formatDateTime(k.former_secret_until)}.{" "}
            <button
              type="button"
              className="underline underline-offset-2 hover:text-fg-default disabled:opacity-60"
              disabled={list.busy}
              aria-label={`Stop the previous secret of ${name} now`}
              onClick={() => void list.run(() => endKeyOverlap(team, k.id, k.rev))}
            >
              Stop it now
            </button>
          </p>
        )}
      </div>
      {!ended(k) && <div className="min-w-0 basis-52 grow"><BudgetLine budget={k.budget} /></div>}
      <div className="flex flex-wrap gap-1">
        {admin && (
          <BudgetActions who={name} budget={k.budget} writes={keyBudget(team, k.id)} offered={admin.offered} list={list} over={over(k)} />
        )}
        {!ended(k) && (
          <>
            {k.state !== "disabled" && (
              <Button size="sm" aria-label={`Rotate ${name}`} onClick={() => setOpen("rotate")}>Rotate</Button>
            )}
            {admin && <Button size="sm" aria-label={`Edit ${name}`} onClick={() => setOpen("edit")}>Edit</Button>}
            <Button size="sm" variant="ghost" aria-label={`Revoke ${name}`} disabled={list.busy} onClick={() => void revoke()}>
              Revoke
            </Button>
          </>
        )}
      </div>
      {open === "rotate" && (
        <RotateDialog
          k={k}
          team={team}
          onClose={() => setOpen(null)}
          onIssued={(issued) => { setOpen(null); onIssued(issued); }}
        />
      )}
      {open === "edit" && <EditKeyDrawer k={k} team={team} onClose={() => setOpen(null)} />}
    </li>
  );
}

function Facts({ children }: { children: ReactNode[] }) {
  return <p className="break-words text-xs text-fg-muted">{children.filter(Boolean).join(" · ")}</p>;
}

const OVERLAPS = [
  { seconds: 24 * 3600, label: "For 24 hours" },
  { seconds: 7 * 24 * 3600, label: "For 7 days" },
  { seconds: 3600, label: "For an hour" },
  { seconds: 0, label: "Not at all: it may have leaked" },
];

function RotateDialog({
  k,
  team,
  onClose,
  onIssued,
}: {
  k: GatewayKey;
  team: string;
  onClose: () => void;
  onIssued: (issued: GatewayIssued) => void;
}) {
  const [overlap, setOverlap] = useState(OVERLAPS[0]?.seconds ?? 0);
  // Somebody else's rotation gave a secret that this one would replace.
  const [opened, setOpened] = useState(k.rev);
  // No secret of a disabled key opens a call either.
  const refused = over(k) ?? KEY_STATE[k.state]?.why;
  const changed = k.rev !== opened || !!refused;
  const { busy, failure, run } = useGatewayWrite();
  const rotate = async () => {
    const issued = await run(() => rotateGatewayKey(team, k.id, opened, overlap));
    if (issued) onIssued(issued);
  };
  return (
    <Dialog
      open
      onOpenChange={(v) => { if (!v) onClose(); }}
      title={`Rotate ${keyName(k)}`}
      description="The key gets a new secret, shown once. Its budget and its history stay."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          <Button variant="primary" loading={busy} disabled={changed} onClick={() => void rotate()}>Get a new secret</Button>
        </>
      }
    >
      <div className="space-y-3">
        {changed && <Changed what="key" over={refused} onTake={() => setOpened(k.rev)} />}
        <FieldLabel htmlFor={`overlap-${k.id}`}>The secret of today still works</FieldLabel>
        <Select id={`overlap-${k.id}`} size="md" value={String(overlap)} onChange={(e) => setOverlap(Number(e.target.value))}>
          {OVERLAPS.map((o) => <option key={o.seconds} value={o.seconds}>{o.label}</option>)}
        </Select>
        {k.former_secret_until && (
          <p className="text-xs text-fg-muted">
            The secret before it, which works until {formatDateTime(k.former_secret_until)}, stops now.
          </p>
        )}
        {failure && !changed && <InlineBanner tone="danger" layout="inline">{failure.text}</InlineBanner>}
      </div>
    </Dialog>
  );
}

function EditKeyDrawer({ k, team, onClose }: { k: GatewayKey; team: string; onClose: () => void }) {
  const [opened, setOpened] = useState(k);
  const [name, setName] = useState(k.name ?? "");
  // Null keeps the instant there is, which may be in the middle of a day.
  const [expiry, setExpiry] = useState<Expiry | null>(null);
  const [invalid, setInvalid] = useState<string | null>(null);
  const { busy, failure, run } = useGatewayWrite();
  const id = `edit-${k.id}`;
  // As for a budget: the edit carries the revision its author read.
  const changed = k.rev !== opened.rev || ended(k);

  const save = async () => {
    const expires = expiry === null ? opened.expires_at : expiresAt(expiry);
    setInvalid(!name.trim() ? "Give the key a name, to find it again." : expires === null ? "Choose the last day the key works." : null);
    if (!name.trim() || expires === null) return;
    if (await run(() => editGatewayKey(team, k.id, { rev: opened.rev, name: name.trim(), expires_at: expires }))) onClose();
  };

  return (
    <Drawer
      open
      onOpenChange={(v) => { if (!v) onClose(); }}
      title={`Edit ${keyName(opened)}`}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          <Button variant="primary" loading={busy} disabled={changed} onClick={() => void save()}>Save</Button>
        </>
      }
    >
      <div className="space-y-4">
        {changed && <Changed what="key" over={over(k)} onTake={() => { setOpened(k); setName(k.name ?? ""); setExpiry(null); }} />}
        <div>
          <FieldLabel htmlFor={id}>Name</FieldLabel>
          <Input id={id} size="md" maxLength={MOST} autoComplete="off" value={name} onChange={(e) => setName(e.target.value)} />
        </div>
        {expiry === null ? (
          <div className="flex flex-wrap items-center gap-2 text-sm">
            <span>{opened.expires_at ? `Stops working ${formatDateTime(opened.expires_at)}.` : "Never stops working by itself."}</span>
            <Button size="sm" onClick={() => setExpiry("")}>Change</Button>
          </div>
        ) : (
          <ExpiryField value={expiry} onChange={setExpiry} />
        )}
        {invalid && <InlineBanner tone="danger" layout="inline">{invalid}</InlineBanner>}
        {failure && !changed && <InlineBanner tone="danger" layout="inline">{failure.text}</InlineBanner>}
      </div>
    </Drawer>
  );
}
