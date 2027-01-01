import { useId, useRef, useState } from "react";
import { keepPreviousData, useQuery } from "@tanstack/react-query";

import { Button } from "@/components/ui/Button";
import { FieldLabel } from "@/components/ui/FieldLabel";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";
import { Stat } from "@/components/ui/Stat";
import { Table, TableSkeleton, TBody, Td, Th, THead, Tr } from "@/components/ui/Table";
import { desktop, isDesktop } from "@/lib/desktopBridge";
import { downloadBlob } from "@/lib/download";
import { formatDateTime, formatTokens } from "@/lib/format";
import {
  GATEWAY_QUERY,
  gatewayFailure,
  getGatewayUsage,
  getGatewayUsageFile,
  type GatewayUsage,
  type UsageAsk,
  type UsageScope,
} from "@/api/llmGateway";

import { formatEuros } from "./money";
import { ReadFailure } from "./ReadFailure";
import { cellOf, dayText, daysOf, ordered, WAY, waysOf, type Days, type Period, type Way, type Ways } from "./usageReport";

const count = new Intl.NumberFormat("en-US");

/** FILE_LINES is how many lines the server puts in a file at most. */
const FILE_LINES = 50_000;

/** WIDE is what only a wide screen shows. */
const WIDE = "hidden sm:table-cell";

/** Usage says who used the gateway in some days, and what it cost. Another scope is another report: give it a key. */
export function Usage({ scope }: { scope: UsageScope }) {
  const ways = waysOf(scope);
  const [period, setPeriod] = useState<Period>("month");
  const [chosen, setChosen] = useState<Days>({ from: "", to: "" });
  const [by, setBy] = useState<Way>(ways[0]);
  const [then, setThen] = useState<Way | "">("");
  // The day it is for the budgets, by the report that was asked for last.
  const [today, setToday] = useState<string>();
  const turns = useRef({ asked: 0, read: 0 });
  const days = daysOf(period, today ?? new Date().toISOString().slice(0, 10), chosen);
  const told: Ways = then && then !== by ? [by, then] : [by];
  const ask: UsageAsk = { ...days, by: told.join(",") };
  const missing = period === "days" && (!chosen.from || !chosen.to);
  const backwards = !missing && period === "days" && chosen.to < chosen.from;
  const query = useQuery({
    queryKey: [GATEWAY_QUERY, "usage", scope, ask],
    // The lines read by what they were asked, not by what the form says since.
    queryFn: async () => {
      const turn = ++turns.current.asked;
      const report = await getGatewayUsage(scope, ask);
      if (turn > turns.current.read) {
        turns.current.read = turn;
        setToday(report.today);
      }
      return { report, told };
    },
    enabled: !missing && !backwards,
    placeholderData: keepPreviousData,
  });
  const shown = query.data;
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-end gap-3">
        <Choice label="Period" value={period} onChange={(v) => {
          if (v === "days" && !chosen.from && shown) setChosen({ from: shown.report.from, to: shown.report.to });
          setPeriod(v as Period);
        }}>
          <option value="month">This month</option>
          <option value="last">Last month</option>
          <option value="week">Last 7 days</option>
          <option value="days">Other days…</option>
        </Choice>
        {period === "days" && (
          <>
            <DayField label="From" value={chosen.from} onChange={(from) => setChosen({ ...chosen, from })} />
            <DayField label="To" value={chosen.to} onChange={(to) => setChosen({ ...chosen, to })} />
          </>
        )}
        <Choice label="Group by" value={by} onChange={(v) => setBy(v as Way)}>
          {ways.map((w) => <option key={w} value={w}>{WAY[w]}</option>)}
        </Choice>
        <Choice label="Then by" value={then === by ? "" : then} onChange={(v) => setThen(v as Way | "")}>
          <option value="">Nothing else</option>
          {ways.filter((w) => w !== by).map((w) => <option key={w} value={w}>{WAY[w]}</option>)}
        </Choice>
        <Download
          scope={scope}
          // The days on the screen: this month may have become another one since.
          ask={{ ...ask, from: shown?.report.from, to: shown?.report.to }}
          disabled={!shown || query.isPlaceholderData || shown.report.lines.length === 0}
        />
      </div>
      {backwards && <InlineBanner tone="danger" layout="inline">The last day is before the first one.</InlineBanner>}
      <ReadFailure what="What was used" query={query} />
      {!shown && query.isPending && !missing && <TableSkeleton rows={4} cols={5} />}
      {shown && (
        <div aria-busy={query.isPlaceholderData} className="aria-busy:opacity-50">
          <Report v={shown.report} told={shown.told} scope={scope} />
        </div>
      )}
    </div>
  );
}

function Choice({ label, value, onChange, children }: { label: string; value: string; onChange: (v: string) => void; children: React.ReactNode }) {
  const id = useId();
  return (
    <div className="w-full space-y-1 sm:w-auto">
      <FieldLabel htmlFor={id}>{label}</FieldLabel>
      <Select id={id} size="md" value={value} onChange={(e) => onChange(e.target.value)}>{children}</Select>
    </div>
  );
}

function DayField({ label, value, onChange }: { label: string; value: string; onChange: (v: string) => void }) {
  const id = useId();
  return (
    <div className="w-full min-w-0 space-y-1 sm:w-40">
      <FieldLabel htmlFor={id}>{label}</FieldLabel>
      <Input id={id} size="md" type="date" className="min-w-0 max-w-full" value={value} onChange={(e) => onChange(e.target.value)} />
    </div>
  );
}

function Download({ scope, ask, disabled }: { scope: UsageScope; ask: UsageAsk; disabled: boolean }) {
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState("");
  const save = async () => {
    setBusy(true);
    setFailure("");
    try {
      const file = await getGatewayUsageFile(scope, ask);
      const name = `llm-gateway-usage-${ask.from}-${ask.to}.csv`;
      if (isDesktop()) await desktop.saveTextFile(name, file);
      else downloadBlob(new Blob([file], { type: "text/csv;charset=utf-8" }), name);
    } catch (e) {
      setFailure(gatewayFailure(e, "read").text);
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      <Button loading={busy} disabled={disabled} onClick={() => void save()}>Download CSV</Button>
      {failure && <InlineBanner tone="danger" layout="inline" dismissable onDismiss={() => setFailure("")}>{failure}</InlineBanner>}
    </>
  );
}

function Report({ v, told, scope }: { v: GatewayUsage; told: Ways; scope: UsageScope }) {
  const { total } = v;
  const cached = total.input_tokens > 0 ? Math.round((100 * total.cached_tokens) / total.input_tokens) : 0;
  const days = v.from === v.to ? dayText(v.from) : `${dayText(v.from)} to ${dayText(v.to)}`;
  if (!v.counted_at) {
    return <p className="py-3 text-sm text-fg-muted">Nothing was counted yet. The gateway counts what was used every five minutes.</p>;
  }
  return (
    <div className="space-y-4">
      <div className="space-y-2">
        <p className="text-sm font-medium">{days}</p>
        <div className="flex flex-wrap gap-x-8 gap-y-3">
          <Stat align="stack" size="lg" label="Spent" value={formatEuros(total.amount)} ariaLabel={`Spent ${formatEuros(total.amount)}`} />
          <Stat align="stack" size="lg" label="Calls" value={count.format(total.calls)} />
          <Stat align="stack" size="lg" label={`Input tokens${cached > 0 ? `, ${cached}% cached` : ""}`} value={formatTokens(total.input_tokens)} hint={count.format(total.input_tokens)} />
          <Stat align="stack" size="lg" label="Output tokens" value={formatTokens(total.output_tokens)} hint={count.format(total.output_tokens)} />
        </div>
        <p className="text-xs text-fg-muted">
          Before tax, as the budgets counted it. Counted {formatDateTime(v.counted_at)}: the calls that ended since are not here yet.
        </p>
        <Notes v={v} />
      </div>
      {v.lines.length === 0 ? (
        <p className="py-3 text-sm text-fg-muted">Nobody used the gateway in these days.</p>
      ) : (
        <Table caption={`What was used, by ${told.map((w) => WAY[w].toLowerCase()).join(" and ")}`}>
          <THead>
            {told.map((w, i) => <Th key={w} className={i > 0 ? WIDE : ""}>{WAY[w]}</Th>)}
            <Th align="right" className={WIDE}>Spent</Th>
            <Th align="right" className={WIDE}>Calls</Th>
            <Th align="right" className={WIDE}>Input tokens</Th>
            <Th align="right" className={WIDE}>Output tokens</Th>
          </THead>
          <TBody>
            {ordered(told[0], v.lines).map((l) => (
              <Tr key={[l.day, l.org_id, l.team_id, l.user_id, l.key_id, l.model, l.provider].join("|")}>
                {told.map((w, i) => {
                  const { name, of } = cellOf(w, l, scope);
                  const second = i === 0 && told[1] ? cellOf(told[1], l, scope) : undefined;
                  return (
                    <Td key={w} className={`align-top [overflow-wrap:anywhere] sm:[overflow-wrap:break-word] ${i > 0 ? WIDE : ""}`}>
                      {name}
                      {of && <span className="block text-xs text-fg-muted">{of}</span>}
                      {/* A phone has room for this column alone: it says the others. */}
                      {i === 0 && (
                        <span className="block sm:hidden">
                          {second && <span className="block">{second.name}</span>}
                          {second?.of && <span className="block text-xs text-fg-muted">{second.of}</span>}
                          <span className="block font-medium">{formatEuros(l.amount)}</span>
                          <span className="block text-xs text-fg-muted">
                            {calls(l.calls)}, {formatTokens(l.input_tokens)} tokens in, {formatTokens(l.output_tokens)} out
                          </span>
                        </span>
                      )}
                    </Td>
                  );
                })}
                <Td align="right" className={`whitespace-nowrap align-top font-medium ${WIDE}`}>
                  {formatEuros(l.amount)}
                  {l.estimated_amount > 0 && <span className="block text-xs font-normal text-fg-muted">{formatEuros(l.estimated_amount)} estimated</span>}
                </Td>
                <Td align="right" className={`align-top ${WIDE}`}>
                  {count.format(l.calls)}
                  {l.failed_calls > 0 && <span className="block text-xs text-fg-muted">{count.format(l.failed_calls)} failed</span>}
                </Td>
                <Td align="right" className={`align-top ${WIDE}`}><span title={count.format(l.input_tokens)}>{formatTokens(l.input_tokens)}</span></Td>
                <Td align="right" className={`align-top ${WIDE}`}><span title={count.format(l.output_tokens)}>{formatTokens(l.output_tokens)}</span></Td>
              </Tr>
            ))}
          </TBody>
        </Table>
      )}
      {v.more > 0 && (
        <p className="text-xs text-fg-muted">
          {count.format(v.more)} more lines, which cost less, are in the total alone.{" "}
          {v.lines.length + v.more <= FILE_LINES ? "The CSV file has them." : "They are too many for a CSV file: ask for fewer days, or group by fewer things."}
        </p>
      )}
    </div>
  );
}

/** calls says how many there were. */
const calls = (n: number): string => (n === 1 ? "1 call" : `${count.format(n)} calls`);

/** Notes explain what makes the total differ from the bill of the provider. */
function Notes({ v }: { v: GatewayUsage }) {
  const { total, certifications = [] } = v;
  const notes: string[] = [];
  if (total.estimated_calls > 0) {
    notes.push(`${formatEuros(total.estimated_amount)} is estimated: nobody said what ${calls(total.estimated_calls)} used, so the budgets counted the most possible.`);
  }
  if (total.corrected !== 0) {
    notes.push(`The provider said too late for the budgets that some calls cost ${formatEuros(Math.abs(total.corrected))} ${total.corrected < 0 ? "less" : "more"}.`);
  }
  if (certifications.length > 0) {
    const cost = certifications.reduce((sum, c) => sum + c.amount, 0);
    const unended = certifications.some((c) => !c.ended) ? " One of them did not end: it may have cost more." : "";
    notes.push(`Certifying ${[...new Set(certifications.map((c) => c.model))].join(", ")} cost about ${formatEuros(cost)} more, which no budget counts.${unended}`);
  }
  if (notes.length === 0) return null;
  return (
    <ul className="list-disc space-y-1 pl-4 text-xs text-fg-muted">
      {notes.map((n) => <li key={n}>{n}</li>)}
    </ul>
  );
}
