import { useState } from "react";

import { Button } from "@/components/ui/Button";
import { Drawer } from "@/components/ui/Drawer";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { setMemberLimits } from "@/api/llmGateway";

import { Changed } from "./Changed";
import { AmountFields } from "./LimitFields";
import { amountsOf, limitsText, readAmounts } from "./limits";
import { useGatewayWrite } from "./useGatewayWrite";

/** DefaultQuota says and edits the limits that a new member of a team starts with. */
export function DefaultQuota({ team, rev, limits }: { team: string; rev: number; limits: Record<string, number> }) {
  const [editing, setEditing] = useState(false);
  const said = limitsText(limits);
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 rounded border border-border-subtle bg-surface-0 px-3 py-2">
      <p className="text-xs">
        <span className="text-fg-muted">Default quota of a new member: </span>
        {said ? (
          <span className="font-medium">{said}</span>
        ) : (
          <span className="text-warning-fg">none. One of them alone may spend the whole budget of the team.</span>
        )}
      </p>
      <Button size="sm" aria-label="Edit the default quota" onClick={() => setEditing(true)}>Edit</Button>
      {editing && <QuotaDrawer team={team} rev={rev} limits={limits} onClose={() => setEditing(false)} />}
    </div>
  );
}

function QuotaDrawer({ team, rev, limits, onClose }: { team: string; rev: number; limits: Record<string, number>; onClose: () => void }) {
  // The revision is the one of the team's budget: any decision on it raises it.
  const [opened, setOpened] = useState(rev);
  const [amounts, setAmounts] = useState(() => amountsOf(limits));
  const [invalid, setInvalid] = useState<string | null>(null);
  const { busy, failure, run } = useGatewayWrite();
  const changed = rev !== opened;

  const save = async () => {
    const read = readAmounts(amounts);
    if ("error" in read) {
      setInvalid(read.error);
      return;
    }
    setInvalid(null);
    if (await run(() => setMemberLimits(team, opened, read.limits))) onClose();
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
        {changed && <Changed what="team's budget" onTake={() => { setOpened(rev); setAmounts(amountsOf(limits)); }} />}
        <AmountFields amounts={amounts} onChange={setAmounts} />
        {invalid && <InlineBanner tone="danger" layout="inline">{invalid}</InlineBanner>}
        {failure && !changed && <InlineBanner tone="danger" layout="inline">{failure.text}</InlineBanner>}
      </div>
    </Drawer>
  );
}
