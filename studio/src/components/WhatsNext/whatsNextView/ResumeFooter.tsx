import { Button } from "@/components/ui/Button";
import type { ResumeOptions } from "@/lib/whats-next/useSessionSteering";

// ResumeFooter is the bottom-of-chat call-to-action when the run is
// in failed_resumable or cancelled state. It takes priority over the
// always-on composer so the operator's next action is obvious:
// re-enter the run from its last checkpoint. After a resume or an answer
// refused for the work it may replay, the same button carries the operator's
// consent to it — the one case a paused run reaches it (resumableStop).
export default function ResumeFooter({
  runStatus,
  busy,
  replayConsentRequired = false,
  onResume,
}: {
  runStatus: "failed_resumable" | "cancelled" | "paused_waiting_human";
  busy: boolean;
  replayConsentRequired?: boolean;
  onResume: (opts?: ResumeOptions) => void;
}) {
  const explainer = replayConsentRequired
    ? `Steps that already ran may run again. Check what they changed before you accept.${
        runStatus === "paused_waiting_human" ? " Your answer is sent with it." : ""
      }`
    : runStatus === "failed_resumable"
      ? "A step failed. The run kept its checkpoint — Resume retries from that point."
      : "Run was cancelled. Resume picks up from the last checkpoint.";
  return (
    <div className="border-t border-border-default bg-surface-1">
      <div className="mx-auto max-w-3xl px-4 py-3 flex items-center gap-3">
        <div className="flex-1 text-body text-fg-muted">{explainer}</div>
        <Button
          variant="primary"
          size="sm"
          disabled={busy}
          onClick={() =>
            onResume(replayConsentRequired ? { acceptReplay: true } : undefined)
          }
        >
          {busy ? "…" : replayConsentRequired ? "Accept replay and resume" : "Resume"}
        </Button>
      </div>
    </div>
  );
}
