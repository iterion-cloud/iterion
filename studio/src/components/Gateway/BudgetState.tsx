import { Badge } from "@/components/ui/Badge";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Meter } from "@/components/ui/Meter";
import { formatDateTime } from "@/lib/format";
import type { GatewayAbove, GatewayBudget } from "@/api/llmGateway";

import { blockedAbove, limited, onlyFreeAbove, periodName, stopText, tightest, type LimitedWindow } from "./budget";
import { formatEuros, formatLeft, formatUsed } from "./money";

// Nearly full at 80 %, and red once nothing is left: a call may need more than what
// is left before that.
const TONES = { warning: 0.8, danger: 1 };

function left(w: LimitedWindow): string {
  if (w.limit === 0) return "No spending allowed.";
  if (w.available <= 0) return "Nothing left.";
  return `${formatLeft(w.available)} left.`;
}

function WindowLine({ w }: { w: LimitedWindow }) {
  return (
    <div className="space-y-1">
      {w.limit === 0 ? (
        <div className="text-caption uppercase tracking-wide text-fg-subtle">{periodName(w.period)}</div>
      ) : (
        <Meter
          label={periodName(w.period)}
          value={w.spent + w.held}
          max={w.limit}
          formatValue={formatUsed}
          formatMax={formatEuros}
          toneThresholds={TONES}
        />
      )}
      <p className="text-xs text-fg-muted">
        <span className={w.available <= 0 ? "font-medium text-danger-fg" : "font-medium text-fg-default"}>{left(w)}</span>
        {w.held > 0 && ` ${formatUsed(w.held)} is held by calls under way.`}
        {w.top_up > 0 && ` The limit includes ${formatEuros(w.top_up)} of top-up.`}
        {w.resets_at ? ` Starts again ${formatDateTime(w.resets_at)}.` : " Never starts again."}
      </p>
    </div>
  );
}

/** BudgetWindows shows every limit of a budget, and what is left under each. */
export function BudgetWindows({ budget }: { budget: GatewayBudget }) {
  const windows = limited(budget);
  if (windows.length === 0) {
    const month = budget.windows.find((w) => w.period === "month");
    return (
      <p className="text-sm text-fg-muted">
        No limit of its own.{month ? ` ${formatUsed(month.spent)} spent this month.` : ""}
      </p>
    );
  }
  return (
    <div className="grid gap-4 sm:grid-cols-2">
      {windows.map((w) => <WindowLine key={w.period} w={w} />)}
    </div>
  );
}

/** BudgetLine is a budget in one line of a list: the limit that stops it first. */
export function BudgetLine({ budget }: { budget: GatewayBudget }) {
  const w = tightest(budget);
  const month = budget.windows.find((x) => x.period === "month");
  if (!w) return <p className="text-xs text-fg-muted">No limit of its own · {formatUsed(month?.spent ?? 0)} this month</p>;
  return (
    <div className="space-y-1">
      <p className="text-xs text-fg-muted">
        <span className={w.available <= 0 ? "font-medium text-danger-fg" : "text-fg-default"}>{left(w)}</span>{" "}
        {periodName(w.period)} limit: {formatEuros(w.limit)}
      </p>
      {w.limit > 0 && (
        <Meter
          compact
          size="xs"
          value={w.spent + w.held}
          max={w.limit}
          toneThresholds={TONES}
          hint={`${periodName(w.period)} budget`}
        />
      )}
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
