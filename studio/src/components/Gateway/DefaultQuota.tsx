import { useState } from "react";

import { Button } from "@/components/ui/Button";
import { Drawer } from "@/components/ui/Drawer";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { setMemberLimits } from "@/api/llmGateway";

import { Changed } from "./Changed";
import { AmountFields, QuotaFields } from "./LimitFields";
import { amountsOf, countsOf, limitsText, quotasText, readAmounts, readCounts } from "./limits";
import { useGatewayWrite } from "./useGatewayWrite";

interface Props {
  team: string;
  rev: number;
  limits: Record<string, number>;
  quotas: Record<string, number>;
}

/** DefaultQuota says and edits the limits and the quotas that a new member of a team starts with. */
export function DefaultQuota({ team, rev, limits, quotas }: Props) {
  const [editing, setEditing] = useState(false);
  const spending = limitsText(limits);
  const calls = quotasText(quotas);
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 rounded border border-border-subtle bg-surface-0 px-3 py-2">
      <p className="text-xs">
        <span className="text-fg-muted">Default quota of a new member: </span>
        {spending ? (
          <span className="font-medium">{[spending, calls].filter(Boolean).join(", ")}</span>
        ) : (
          <span className="text-warning-fg">
            {calls ? `${calls}, and no limit in euros` : "none"}. One of them alone may spend the whole budget of the team.
          </span>
        )}
      </p>
      <Button size="sm" aria-label="Edit the default quota" onClick={() => setEditing(true)}>Edit</Button>
      {editing && <QuotaDrawer team={team} rev={rev} limits={limits} quotas={quotas} onClose={() => setEditing(false)} />}
    </div>
  );
}

function QuotaDrawer({ team, rev, limits, quotas, onClose }: Props & { onClose: () => void }) {
  // The revision is the one of the team's budget: any decision on it raises it.
  const [opened, setOpened] = useState(rev);
  const [amounts, setAmounts] = useState(() => amountsOf(limits));
  const [counts, setCounts] = useState(() => countsOf(quotas));
  const [invalid, setInvalid] = useState<string | null>(null);
  const { busy, failure, run } = useGatewayWrite();
  const changed = rev !== opened;

  const save = async () => {
    const read = readAmounts(amounts);
    if ("error" in read) {
      setInvalid(read.error);
      return;
    }
    const counted = readCounts(counts);
    if ("error" in counted) {
      setInvalid(counted.error);
      return;
    }
    setInvalid(null);
    if (await run(() => setMemberLimits(team, opened, read.limits, counted.quotas))) onClose();
  };

  return (
    <Drawer
      open
      onOpenChange={(v) => { if (!v) onClose(); }}
      title="Default quota of a new member"
      description="A member starts with it when they get their first key. Those who have a budget keep theirs."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          <Button variant="primary" loading={busy} disabled={changed} onClick={() => void save()}>Save the default quota</Button>
        </>
      }
    >
      <div className="space-y-4">
        {changed && <Changed what="team's budget" onTake={() => { setOpened(rev); setAmounts(amountsOf(limits)); setCounts(countsOf(quotas)); }} />}
        <AmountFields amounts={amounts} onChange={setAmounts} />
        <QuotaFields counts={counts} onChange={setCounts} />
        {invalid && <InlineBanner tone="danger" layout="inline">{invalid}</InlineBanner>}
        {failure && !changed && <InlineBanner tone="danger" layout="inline">{failure.text}</InlineBanner>}
      </div>
    </Drawer>
  );
}
