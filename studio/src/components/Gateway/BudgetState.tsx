import { Badge } from "@/components/ui/Badge";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Meter } from "@/components/ui/Meter";
import { formatDateTime } from "@/lib/format";
import type { GatewayAbove, GatewayBudget, GatewayQuota, GatewayWindow } from "@/api/llmGateway";

import { blockedAbove, limited, onlyFreeAbove, periodName, quotaName, stopText, tightest, type LimitedWindow } from "./budget";
import { monthOf } from "./find";
import { quotasOf, quotasText } from "./limits";
import { formatEuros, formatLeft, formatUsed } from "./money";

// Nearly full at 80 %, and red once nothing is left: a call may need more than what
// is left before that.
const TONES = { warning: 0.8, danger: 1 };

/** Amounts are what a budget did with its money, one beside the other: what calls cost, what those under way hold, what is left. */
function Amounts({ w }: { w: GatewayWindow }) {
  const amounts: Array<[string, string, boolean?]> = [["Spent", formatUsed(w.spent)], ["Reserved", formatUsed(w.held)]];
  if (w.available !== undefined) amounts.push(["Available", formatLeft(Math.max(0, w.available)), w.available <= 0]);
  return (
    <dl className="flex flex-wrap gap-x-6 gap-y-1">
      {amounts.map(([name, amount, none]) => (
        <div key={name} className="min-w-20">
          <dt className="text-xs text-fg-muted">{name}</dt>
          <dd className={`text-sm font-medium tabular-nums ${none ? "text-danger-fg" : ""}`}>{amount}</dd>
        </div>
      ))}
    </dl>
  );
}

const Bar = ({ w }: { w: LimitedWindow }) => (
  <Meter compact size="xs" value={w.spent + w.held} max={w.limit} toneThresholds={TONES} hint={`${periodName(w.period)} budget`} />
);

function WindowBox({ w }: { w: LimitedWindow }) {
  return (
    <div className="space-y-1.5">
      <p className="flex flex-wrap items-baseline justify-between gap-x-2 text-xs text-fg-muted">
        <span className="font-medium text-fg-default">{periodName(w.period)} limit</span>
        <span>{w.limit === 0 ? "No spending allowed" : formatEuros(w.limit)}</span>
      </p>
      {w.limit > 0 && <Bar w={w} />}
      <Amounts w={w} />
      <p className="text-xs text-fg-muted">
        {w.top_up > 0 && `The limit includes ${formatEuros(w.top_up)} of top-up. `}
        {w.resets_at ? `Starts again ${formatDateTime(w.resets_at)}.` : "Never starts again."}
      </p>
    </div>
  );
}

// What a minute counts is over before anybody reads it: only what it admits is said.
function QuotaState({ q }: { q: GatewayQuota }) {
  if (q.most === 0) return <span className="text-danger-fg">none allowed</span>;
  if (q.quota === "calls_minute") return <span className="tabular-nums">{q.most} at most</span>;
  return (
    <>
      <span className={`tabular-nums ${q.made >= q.most ? "text-danger-fg" : ""}`}>{q.made} of {q.most}</span>
      {q.resets_at && `, starts again ${formatDateTime(q.resets_at)}`}
    </>
  );
}

/** BudgetWindows shows every limit of a budget, and what is left under each. */
export function BudgetWindows({ budget }: { budget: GatewayBudget }) {
  const windows = limited(budget);
  const month = monthOf(budget);
  const held = [...windows, ...(month ? [month] : [])].some((w) => w.held > 0);
  return (
    <div className="space-y-2">
      {windows.length > 0 ? (
        <div className="grid gap-x-8 gap-y-4 sm:grid-cols-2">{windows.map((w) => <WindowBox key={w.period} w={w} />)}</div>
      ) : (
        <>
          <p className="text-sm text-fg-muted">No limit of its own.{month ? " This month:" : ""}</p>
          {month && <div className="max-w-md"><Amounts w={month} /></div>}
        </>
      )}
      {budget.quotas.length > 0 && (
        <ul className="flex flex-wrap gap-x-6 gap-y-1 text-xs text-fg-muted" aria-label="Quotas">
          {budget.quotas.map((q) => (
            <li key={q.quota}>
              <span className="font-medium text-fg-default">{quotaName(q.quota)}:</span> <QuotaState q={q} />
            </li>
          ))}
        </ul>
      )}
      {held && <p className="text-xs text-fg-muted">Reserved is the most that the calls under way can cost. What they do not use comes back.</p>}
    </div>
  );
}

/** BudgetLine is a budget in a list: what it spent this month, which compares, and the limit that stops it first. */
export function BudgetLine({ budget }: { budget: GatewayBudget }) {
  const w = tightest(budget);
  const month = monthOf(budget);
  const none = !!w && w.available <= 0;
  const quotas = quotasText(quotasOf(budget));
  return (
    <div className="flex flex-wrap items-start gap-x-3 gap-y-1 text-xs text-fg-muted">
      <p className="w-24 shrink-0">
        <span className="block text-sm font-medium tabular-nums text-fg-default">{formatUsed(month?.spent ?? 0)}</span>
        this month
      </p>
      <div className="min-w-0 basis-36 grow space-y-1">
        {!w && !quotas && <p>No limit of its own</p>}
        {w && (
          <p>
            <span className={none ? "font-medium text-danger-fg" : "text-fg-default"}>
              {w.limit === 0 ? "No spending allowed" : none ? "Nothing left" : `${formatLeft(w.available)} left`}
            </span>
            {w.limit > 0 && ` of ${formatEuros(w.limit)}, ${periodName(w.period).toLowerCase()}`}
          </p>
        )}
        {w && w.limit > 0 && <Bar w={w} />}
        {quotas && <p>At most {quotas}</p>}
        {(w ?? month)?.held ? <p>{formatUsed((w ?? month)?.held ?? 0)} reserved by calls under way</p> : null}
      </div>
    </div>
  );
}

/** BudgetBadge says why a budget lets no call leave, and nothing when it does. */
export function BudgetBadge({ budget }: { budget: GatewayBudget }) {
  if (budget.state === "paused") return <Badge variant="warning">Paused</Badge>;
  if (budget.state === "closed") return <Badge variant="danger" title={stopText(budget)}>Closed</Badge>;
  return null;
}

/** AboveBanner says that no call leaves whatever this page shows. */
export function AboveBanner({ above }: { above: GatewayAbove }) {
  const reasons = blockedAbove(above);
  if (reasons.length === 0) return null;
  return (
    <InlineBanner tone="warning" layout="inline" title={onlyFreeAbove(above) ? "Only free calls go through now" : "No call goes through now"}>
      {reasons.join(" ")}
    </InlineBanner>
  );
}
