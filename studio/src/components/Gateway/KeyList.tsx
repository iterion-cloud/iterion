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
import { byBudget, byName, type Order } from "./find";
import { FindList } from "./FindList";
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

const ORDERS: Array<Order<GatewayKey>> = [
  { label: "Newest", compare: (a, b) => b.created_at.localeCompare(a.created_at) },
  ...byBudget<GatewayKey>(),
  byName(keyName),
];

/**
 * KeyList shows keys, the newest first, and what can be done with each. The ended ones wait
 * aside: a team that rotates its keys often has more of them than of the others.
 */
export function KeyList({ keys, empty, ...shared }: Shared & { keys: GatewayKey[]; empty?: ReactNode }) {
  const times = new Map<string, number>();
  for (const k of keys) times.set(keyName(k), (times.get(keyName(k)) ?? 0) + 1);
  // What a button or a form is about: two keys may have one name.
  const who = (k: GatewayKey) => ((times.get(keyName(k)) ?? 0) > 1 ? `${keyName(k)} (…${k.last4})` : keyName(k));
  return (
    <FindList
      what="keys"
      rows={keys}
      id={(k) => k.id}
      texts={(k) => [k.name, k.last4, shared.admin?.ownerOf(k)]}
      orders={ORDERS}
      aside={{ is: ended, label: "Show the revoked and expired ones" }}
      empty={empty}
    >
      {(k) => <KeyRow k={k} who={who(k)} {...shared} />}
    </FindList>
  );
}

function KeyRow({ k, who, team, admin, list, confirm, onIssued }: Shared & { k: GatewayKey; who: string }) {
  const [open, setOpen] = useState<"rotate" | "edit" | null>(null);
  const state = KEY_STATE[k.state] ?? { label: k.state, variant: "neutral" as const };
  const name = keyName(k);

  const revoke = async () => {
    const sure = await confirm({
      title: `Revoke ${who}?`,
      message: "Every call that uses this key is refused from now on. This cannot be undone.",
      confirmLabel: "Revoke",
      confirmVariant: "danger",
    });
    if (sure) await list.run(() => revokeGatewayKey(team, k.id));
  };
  const endOverlap = async () => {
    const sure = await confirm({
      title: `Stop the previous secret of ${who}?`,
      message: "What still uses it is refused from now on. The secret of today goes on.",
      confirmLabel: "Stop it",
      confirmVariant: "danger",
    });
    if (sure) await list.run(() => endKeyOverlap(team, k.id, k.rev));
  };

  return (
    <>
      <div className="min-w-0 basis-56 grow space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="min-w-0 text-sm font-medium [overflow-wrap:anywhere]">{name}</span>
          <span className="font-mono text-xs text-fg-muted">…{k.last4}</span>
          {k.state === "active" && (k.budget.state === "paused" || k.budget.state === "closed")
            ? <BudgetBadge budget={k.budget} />
            : <Badge variant={state.variant}>{state.label}</Badge>}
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
              aria-label={`Stop the previous secret of ${who} now`}
              onClick={() => void endOverlap()}
            >
              Stop it now
            </button>
          </p>
        )}
      </div>
      {!ended(k) && <div className="min-w-0 basis-52 grow"><BudgetLine budget={k.budget} /></div>}
      <div className="flex flex-wrap gap-1 sm:w-52 sm:justify-end">
        {admin && (
          <BudgetActions
            who={who}
            budget={k.budget}
            writes={keyBudget(team, k.id)}
            offered={admin.offered}
            list={list}
            over={over(k)}
            more={[
              ...(k.state !== "disabled" ? [{ label: "Rotate the secret…", onSelect: () => setOpen("rotate") }] : []),
              { label: "Edit the name or the end…", onSelect: () => setOpen("edit") },
              { label: "Revoke…", onSelect: () => void revoke(), disabled: list.busy, apart: true },
            ]}
          />
        )}
        {!admin && !ended(k) && (
          <>
            {k.state !== "disabled" && (
              <Button size="sm" aria-label={`Rotate ${who}`} onClick={() => setOpen("rotate")}>Rotate</Button>
            )}
            <Button size="sm" variant="ghost" aria-label={`Revoke ${who}`} disabled={list.busy} onClick={() => void revoke()}>
              Revoke
            </Button>
          </>
        )}
      </div>
      {open === "rotate" && (
        <RotateDialog
          k={k}
          who={who}
          team={team}
          onClose={() => setOpen(null)}
          onIssued={(issued) => { setOpen(null); onIssued(issued); }}
        />
      )}
      {open === "edit" && <EditKeyDrawer k={k} who={who} team={team} onClose={() => setOpen(null)} />}
    </>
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
  who,
  team,
  onClose,
  onIssued,
}: {
  k: GatewayKey;
  who: string;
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
      title={`Rotate ${who}`}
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

function EditKeyDrawer({ k, who, team, onClose }: { k: GatewayKey; who: string; team: string; onClose: () => void }) {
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
      title={`Edit ${who}`}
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
