import { useState, type ReactNode } from "react";
import { Button, Dialog, InlineBanner } from "@/components/ui";

/** One interaction flow; each scope retains its own authoritative command. */
export default function ChangeReviewDialog({
  title,
  scope,
  busy,
  dirty,
  reviewing,
  canReview,
  canApply = true,
  error,
  receipt,
  onClose,
  onDiscard,
  onReview,
  onBack,
  onApply,
  children,
}: {
  title: string;
  scope: ReactNode;
  busy: boolean;
  dirty: boolean;
  reviewing: boolean;
  canReview: boolean;
  canApply?: boolean;
  error: string | null;
  receipt: string | null;
  onClose: () => void;
  onDiscard: () => void;
  onReview: () => void;
  onBack: () => void;
  onApply: () => void;
  children: ReactNode;
}) {
  const [confirmClose, setConfirmClose] = useState(false);
  const close = () => {
    if (busy) return;
    if (dirty && !receipt) setConfirmClose(true);
    else onClose();
  };
  return (
    <Dialog
      open
      title={title}
      description="Edit → review → apply"
      widthClass="max-w-2xl"
      onOpenChange={(open) => {
        if (!open) close();
      }}
      footer={
        receipt ? (
          <Button onClick={onClose}>Done</Button>
        ) : (
          <>
            <Button variant="secondary" disabled={busy} onClick={close}>
              Close
            </Button>
            {reviewing ? (
              <>
                <Button variant="secondary" disabled={busy} onClick={onBack}>
                  Back to edit
                </Button>
                <Button disabled={busy || !canApply} onClick={onApply}>
                  {busy ? "Applying…" : "Apply changes"}
                </Button>
              </>
            ) : (
              <Button
                disabled={busy || !dirty || !canReview}
                onClick={onReview}
              >
                {busy ? "Checking…" : "Review changes"}
              </Button>
            )}
          </>
        )
      }
    >
      <div className="space-y-4">
        <p className="text-sm">{scope}</p>
        {error && (
          <InlineBanner tone="warning" title="Change not confirmed">
            {error} Your draft is retained. On a revision conflict, discard it,
            refresh the observation and review again.
          </InlineBanner>
        )}
        {confirmClose && (
          <InlineBanner tone="warning" title="Keep this draft?">
            <p>
              Closing keeps it in memory for this exact context. Reloading the
              page loses unsaved work.
            </p>
            <div className="mt-2 flex flex-wrap gap-2">
              <Button variant="secondary" disabled={busy} onClick={onClose}>
                Keep draft and close
              </Button>
              <Button
                variant="secondary"
                disabled={busy}
                onClick={() => {
                  onDiscard();
                  onClose();
                }}
              >
                Discard draft
              </Button>
              <Button variant="ghost" onClick={() => setConfirmClose(false)}>
                Continue editing
              </Button>
            </div>
          </InlineBanner>
        )}
        {receipt ? (
          <InlineBanner tone="info">
            <span>{receipt}</span>
          </InlineBanner>
        ) : (
          children
        )}
      </div>
    </Dialog>
  );
}
