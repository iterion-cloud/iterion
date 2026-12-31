import ChangeReviewDialog from "./ChangeReviewDialog";
import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { useAuth } from "@/auth/AuthContext";
import { Button, Spinner } from "@/components/ui";
import {
  deleteBotPoolAttachment,
  getBotPoolAttachment,
  putBotPoolAttachment,
  type PoolAttachment,
} from "@/api/pools";
import type { WorkspaceEditSnapshot } from "@/api/botWorkspace";
import { errorMessage } from "@/lib/errorHints";
import {
  ChangeList,
  poolComparison,
  RetainedDrafts,
  PoolFields,
  useDraftUnload,
} from "./EditDialog";
import type { BotWorkspaceContext } from "./context";

const drafts = new RetainedDrafts<{
  base: PoolAttachment;
  pool: WorkspaceEditSnapshot["pool"];
}>();

// A bot-in-team attachment is shared by all its contexts, never a fake
// repository binding. Its existing writer owns consent, rights, CAS and audit.
export default function BotPoolEditor({
  context,
  canManage,
}: {
  context: BotWorkspaceContext;
  canManage: boolean;
}) {
  const { user } = useAuth();
  const [open, setOpen] = useState(false);
  const query = useQuery({
    queryKey: ["workspace-bot-pool", user?.id, context.team, context.bot],
    queryFn: () => getBotPoolAttachment(context.team, context.bot),
  });
  return (
    <div className="space-y-3">
      <p className="text-sm">
        Bot-wide shared pool:{" "}
        {query.isPending
          ? <Spinner label="Loading bot funding" />
          : query.error
            ? "Unavailable"
            : query.data?.attached
              ? `${query.data.pool_id} (${query.data.enabled ? "enabled" : "disabled"})`
              : "Inherited"}
      </p>
      <p className="text-xs text-fg-muted">
        This attachment applies to this bot across the team. A schedule can
        override it. It is not a prediction of one schedule’s funding.
      </p>
      {canManage && query.data && !query.error && (
        <Button variant="secondary" size="sm" onClick={() => setOpen(true)}>
          Edit bot funding
        </Button>
      )}
      {open && query.data && (
        <BotPoolDialog
          key={JSON.stringify([user?.id, context.team, context.bot])}
          draftKey={JSON.stringify([user?.id, context.team, context.bot])}
          context={context}
          initial={query.data}
          onClose={() => setOpen(false)}
          onSaved={() => query.refetch()}
        />
      )}
    </div>
  );
}
function BotPoolDialog({
  draftKey,
  context,
  initial,
  onClose,
  onSaved,
}: {
  draftKey: string;
  context: BotWorkspaceContext;
  initial: PoolAttachment;
  onClose: () => void;
  onSaved: () => Promise<unknown>;
}) {
  const [base] = useState(() => drafts.get(draftKey)?.base ?? initial);
  const before: WorkspaceEditSnapshot["pool"] = base.attached
    ? {
        pool_id: base.pool_id,
        enabled: base.enabled,
        strategy: base.strategy as Record<string, unknown>,
      }
    : null;
  const [pool, setPool] = useState(() =>
    drafts.has(draftKey) ? drafts.get(draftKey)!.pool : before,
  );
  const [review, setReview] = useState(false);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [receipt, setReceipt] = useState("");
  const dirty = JSON.stringify(pool) !== JSON.stringify(before);
  useDraftUnload(dirty && !receipt);
  const save = async () => {
    const submittedDraft = drafts.get(draftKey);
    setBusy(true);
    setErr("");
    try {
      if (pool === null) {
        if (!base.updated_at)
          throw new Error(
            "Missing revision; refresh before removing this attachment.",
          );
        await deleteBotPoolAttachment(
          context.team,
          context.bot,
          base.updated_at,
        );
      } else {
        if (base.attached && !base.updated_at)
          throw new Error(
            "Missing revision; refresh before editing this attachment.",
          );
        await putBotPoolAttachment(context.team, context.bot, {
          pool_id: pool.pool_id ?? "",
          enabled: pool.enabled !== false,
          ...base.strategy,
          max_runs_per_day: base.limits.max_runs_per_day,
          max_usd_per_day: base.limits.max_usd_per_day,
          ...(base.attached
            ? { expected_updated_at: base.updated_at }
            : { expected_absent: true }),
        });
      }
      if (drafts.get(draftKey) === submittedDraft) drafts.delete(draftKey);
      setReceipt(
        "Bot funding attachment saved. Future launches resolve it with their own source settings.",
      );
      await onSaved();
    } catch (e) {
      setErr(errorMessage(e));
      setReview(false);
    } finally {
      setBusy(false);
    }
  };
  return (
    <ChangeReviewDialog
      title="Edit bot funding"
      scope={
        <>
          Applies to {context.bot} throughout this team, including any
          repository contexts. Schedule-specific attachments can take
          precedence.
        </>
      }
      busy={busy}
      dirty={dirty}
      reviewing={review}
      canReview={pool === null || !!pool.pool_id?.trim()}
      error={err}
      receipt={receipt}
      onClose={onClose}
      onDiscard={() => drafts.delete(draftKey)}
      onReview={() => setReview(true)}
      onBack={() => setReview(false)}
      onApply={() => void save()}
    >
      {review ? (
        <>
          <ChangeList
            before={poolComparison(before)}
            after={poolComparison(pool)}
          />
          <p className="text-sm text-fg-muted">
            Declaration preview only. Apply checks the pool’s consent and the
            saved revision. No run is launched; existing limits and strategy are
            preserved.
          </p>
        </>
      ) : (
        <fieldset disabled={busy}>
          <PoolFields
            pool={pool}
            onChange={(value) => {
              const normalized =
                value === null
                  ? null
                  : {
                      ...value,
                      strategy: base.strategy as Record<string, unknown>,
                    };
              setPool(normalized);
              drafts.set(draftKey, { base, pool: normalized });
            }}
          />
        </fieldset>
      )}
    </ChangeReviewDialog>
  );
}
