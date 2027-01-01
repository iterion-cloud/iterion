import { useId, useState } from "react";

import { Button } from "@/components/ui/Button";
import { Drawer } from "@/components/ui/Drawer";
import { FieldLabel } from "@/components/ui/FieldLabel";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";
import { formatDateTime } from "@/lib/format";
import type { BudgetWrites, GatewayBudget } from "@/api/llmGateway";

import { hasStop, limited, periodName, type LimitedWindow } from "./budget";
import { Changed } from "./Changed";
import { LimitFields } from "./LimitFields";
import { draftOf, limitsText, readLimits } from "./limits";
import { eurosText, formatEuros, formatLeft, parseEuros } from "./money";
import { RowMenu, type RowAction } from "./RowMenu";
import { useGatewayWrite, type GatewayWrite } from "./useGatewayWrite";

interface Props {
  /** Whose budget it is, for the titles and the names of the buttons. */
  who: string;
  budget: GatewayBudget;
  writes: BudgetWrites;
  /** The models the organization is offered. */
  offered: string[];
  /** The list's own writes: a pause has no form to say that it failed. */
  list: GatewayWrite;
  /** The budget is what opens the gateway, to a team or an organization: until then there is only that to do. */
  opens?: boolean;
  /** Why the budget cannot be changed any more. An open form stays, and says it. */
  over?: string;
  /** What else can be done with the row, in a menu. The top-up joins them there. */
  more?: RowAction[];
}

/**
 * BudgetActions are the three gestures of every budget. A pause is one click: it is
 * what stops the spending, and one click undoes it.
 */
export function BudgetActions({ who, budget, writes, offered, list, opens = false, over, more }: Props) {
  const [open, setOpen] = useState<"limits" | "top-up" | null>(null);
  const paused = hasStop(budget, "paused");
  const opening = opens && budget.state === "unopened";
  const tops = limited(budget).length > 0;
  return (
    <>
      {!over && (
        <Button size="sm" aria-label={opening ? `Give a budget to ${who}` : `Limits of ${who}`} onClick={() => setOpen("limits")}>
          {opening ? "Give a budget" : "Limits"}
        </Button>
      )}
      {!over && !more && tops && (
        <Button size="sm" aria-label={`Top up ${who}`} onClick={() => setOpen("top-up")}>
          Top up
        </Button>
      )}
      {!over && !opening && (
        <Button
          size="sm"
          aria-label={`${paused ? "Resume" : "Pause"} ${who}`}
          disabled={list.busy}
          onClick={() => void list.run(() => writes.pause({ paused: !paused, rev: budget.rev }))}
        >
          {paused ? "Resume" : "Pause"}
        </Button>
      )}
      {!over && more && (
        <RowMenu who={who} actions={[...(tops ? [{ label: "Top up…", onSelect: () => setOpen("top-up") }] : []), ...more]} />
      )}
      {open === "limits" && (
        <LimitsDrawer who={who} budget={budget} writes={writes} offered={offered} over={over} onClose={() => setOpen(null)} />
      )}
      {open === "top-up" && <TopUpDrawer who={who} budget={budget} writes={writes} over={over} onClose={() => setOpen(null)} />}
    </>
  );
}

function LimitsDrawer({ who, budget, writes, offered, over, onClose }: Omit<Props, "list"> & { onClose: () => void }) {
  const [opened, setOpened] = useState(budget);
  const [draft, setDraft] = useState(() => draftOf(budget));
  const [invalid, setInvalid] = useState<string | null>(null);
  const { busy, failure, run } = useGatewayWrite();
  // The edit carries the revision its author read. Once another one is on the
  // screen, they have to take it before they can save over it.
  const changed = budget.rev !== opened.rev;
  const now = draftOf(budget);

  const save = async () => {
    const read = readLimits(draft);
    if ("error" in read) {
      setInvalid(read.error);
      return;
    }
    setInvalid(null);
    if (await run(() => writes.limits({ rev: opened.rev, ...read }))) onClose();
  };

  return (
    <Drawer
      open
      onOpenChange={(v) => { if (!v) onClose(); }}
      title={`Limits of ${who}`}
      description="The budgets above this one still apply."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          <Button variant="primary" loading={busy} disabled={!!over || changed} onClick={() => void save()}>Save limits</Button>
        </>
      }
    >
      <div className="space-y-4">
        {over && <Changed what="budget" over={over} onTake={() => {}} />}
        {!over && changed && (
          <InlineBanner
            tone="warning"
            layout="inline"
            title="This budget changed while you were editing"
            action={
              <div className="flex gap-1">
                <Button size="sm" onClick={() => { setOpened(budget); setDraft(now); }}>Use the new values</Button>
                <Button size="sm" onClick={() => setOpened(budget)}>Keep mine</Button>
              </div>
            }
          >
            Now: {limitsText(budget.limits) || "no limit"}; {budget.models.length > 0 ? budget.models.join(", ") : "every model"}.
          </InlineBanner>
        )}
        <LimitFields draft={draft} onChange={setDraft} offered={offered} />
        {invalid && <InlineBanner tone="danger" layout="inline">{invalid}</InlineBanner>}
        {failure && !over && !changed && <InlineBanner tone="danger" layout="inline">{failure.text}</InlineBanner>}
      </div>
    </Drawer>
  );
}

function TopUpDrawer({ who, budget, writes, over, onClose }: Omit<Props, "list" | "offered"> & { onClose: () => void }) {
  const id = useId();
  const windows = limited(budget);
  const [period, setPeriod] = useState(() => windows[0]?.period ?? "");
  const w = windows.find((x) => x.period === period) ?? windows[0];
  // Untouched, the field shows the top-up there is: the amount replaces it.
  const [typed, setTyped] = useState<string | null>(null);
  const { busy, failure, run } = useGatewayWrite();
  const [opened, setOpened] = useState(budget.rev);
  const changed = budget.rev !== opened || !!over;
  const text = typed ?? (w && w.top_up > 0 ? eurosText(w.top_up) : "");
  const amount = text.trim() === "" ? null : parseEuros(text);

  const save = async () => {
    if (!w || amount === null) return;
    const body = { rev: opened, period: w.period, window: w.window, amount };
    if (await run(() => writes.topUp(body))) onClose();
  };

  return (
    <Drawer
      open
      onOpenChange={(v) => { if (!v) onClose(); }}
      title={`Top up ${who}`}
      description="Extra for the current period only. The limit itself does not change, and the budgets above this one still apply."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          <Button variant="primary" loading={busy} disabled={changed || !w || amount === null} onClick={() => void save()}>
            Set the top-up
          </Button>
        </>
      }
    >
      {!w ? (
        <p className="text-sm text-fg-muted">This budget has no limit any more: there is nothing to top up.</p>
      ) : (
        <div className="space-y-4">
          {changed && <Changed what="budget" over={over} onTake={() => { setOpened(budget.rev); setTyped(null); }} />}
          <div>
            <FieldLabel htmlFor={`${id}-period`}>Period</FieldLabel>
            <Select
              id={`${id}-period`}
              size="md"
              value={w.period}
              onChange={(e) => { setPeriod(e.target.value); setTyped(null); }}
            >
              {windows.map((x) => <option key={x.period} value={x.period}>{periodName(x.period)}</option>)}
            </Select>
          </div>
          <div>
            <FieldLabel htmlFor={`${id}-amount`}>Extra for this period, in total (€)</FieldLabel>
            <Input
              id={`${id}-amount`}
              size="md"
              inputMode="decimal"
              autoComplete="off"
              value={text}
              error={text.trim() !== "" && amount === null}
              aria-describedby={`${id}-preview`}
              onChange={(e) => setTyped(e.target.value)}
            />
          </div>
          <p id={`${id}-preview`} className="text-xs text-fg-muted">
            {preview(w, amount)}
          </p>
          {failure && !changed && <InlineBanner tone="danger" layout="inline">{failure.text}</InlineBanner>}
        </div>
      )}
    </Drawer>
  );
}

function preview(w: LimitedWindow, amount: number | null): string {
  const before = w.top_up;
  const base = w.limit - before;
  const until = w.resets_at ? `until ${formatDateTime(w.resets_at)}` : "for good, since this budget never starts again";
  if (amount === null) return `Write an amount in euros such as 10 or 12.50. The limit is ${formatEuros(base)}.`;
  const replaces = before > 0 ? ` It replaces the ${formatEuros(before)} there is.` : "";
  const then = Math.max(0, base + amount - w.spent - w.held);
  return `${formatEuros(base)} + ${formatEuros(amount)} = ${formatEuros(base + amount)} ${until}.${replaces} Available then: ${formatLeft(then)}.`;
}
