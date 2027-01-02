import { useId } from "react";

import { Checkbox } from "@/components/ui/Checkbox";
import { FieldLabel } from "@/components/ui/FieldLabel";
import { Input } from "@/components/ui/Input";
import { RadioGroup } from "@/components/ui/RadioGroup";

import { PERIODS, periodName, QUOTAS, quotaName } from "./budget";
import { parseCount, type Amounts, type Counts, type LimitsDraft } from "./limits";
import { parseEuros } from "./money";

/** AmountFields edits the four limits of a budget. */
export function AmountFields({ amounts, onChange }: { amounts: Amounts; onChange: (a: Amounts) => void }) {
  const id = useId();
  return (
    <fieldset>
      <legend className="mb-2 text-xs text-fg-muted">
        Limits in euros, before tax. Empty means no limit of its own; 0 blocks every call that is not free.
      </legend>
      <div className="grid grid-cols-2 gap-3">
        {PERIODS.map((p) => (
          <div key={p}>
            <FieldLabel htmlFor={`${id}-${p}`}>{periodName(p)} (€)</FieldLabel>
            <Input
              id={`${id}-${p}`}
              size="md"
              inputMode="decimal"
              autoComplete="off"
              placeholder="No limit"
              value={amounts[p]}
              error={amounts[p].trim() !== "" && parseEuros(amounts[p]) === null}
              onChange={(e) => onChange({ ...amounts, [p]: e.target.value })}
            />
          </div>
        ))}
      </div>
    </fieldset>
  );
}

/** QuotaFields edits the numbers of calls that a budget bounds. */
export function QuotaFields({ counts, onChange }: { counts: Counts; onChange: (c: Counts) => void }) {
  const id = useId();
  return (
    <fieldset>
      <legend className="mb-2 text-xs text-fg-muted">
        Numbers of calls, whatever they cost. Empty means no quota of its own; 0 allows none.
      </legend>
      <div className="grid grid-cols-2 gap-3">
        {QUOTAS.map((q) => (
          <div key={q}>
            <FieldLabel htmlFor={`${id}-${q}`}>{quotaName(q)}</FieldLabel>
            <Input
              id={`${id}-${q}`}
              size="md"
              inputMode="numeric"
              autoComplete="off"
              placeholder="No quota"
              value={counts[q]}
              error={counts[q].trim() !== "" && parseCount(counts[q]) === null}
              onChange={(e) => onChange({ ...counts, [q]: e.target.value })}
            />
          </div>
        ))}
      </div>
    </fieldset>
  );
}

/** LimitFields edits the limits and the quotas of a budget, and the models it may call. */
export function LimitFields({
  draft,
  onChange,
  offered,
}: {
  draft: LimitsDraft;
  onChange: (d: LimitsDraft) => void;
  offered: string[];
}) {
  const id = useId();
  // One that is chosen stays in the list when it is not offered any more.
  const models = [...new Set([...offered, ...draft.models])].sort();
  return (
    <div className="space-y-4">
      <AmountFields amounts={draft.amounts} onChange={(amounts) => onChange({ ...draft, amounts })} />
      <QuotaFields counts={draft.counts} onChange={(counts) => onChange({ ...draft, counts })} />
      <div className="space-y-2">
        <RadioGroup
          name={`${id}-models`}
          label="Models it may call"
          value={draft.only ? "only" : "all"}
          onChange={(v) => onChange({ ...draft, only: v === "only" })}
          options={[
            { value: "all", label: "Every model of the organization, those to come included" },
            { value: "only", label: "Only these", disabled: models.length === 0 },
          ]}
        />
        {draft.only && (
          <div className="flex flex-col gap-1 pl-6">
            {models.map((m) => (
              <Checkbox
                key={m}
                label={<span className="font-mono">{m}{offered.includes(m) ? "" : " (not offered now)"}</span>}
                checked={draft.models.includes(m)}
                onChange={(e) =>
                  onChange({ ...draft, models: e.target.checked ? [...draft.models, m] : draft.models.filter((x) => x !== m) })}
              />
            ))}
          </div>
        )}
      </div>
    </div>
  );
}
