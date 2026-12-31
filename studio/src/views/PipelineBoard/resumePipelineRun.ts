import {
  isForceResumeRequiredError,
  isReplayConsentRequiredError,
} from "@/api/runs/lifecycle";
import { errorMessage } from "@/lib/errorHints";
import { resumeAccepting } from "@/lib/resumeAccepting";

// What a forced resume accepts: the current workflow source, or a replay of
// steps that already ran. detail is the server's own reason.
export type ForceReason = "workflow_changed" | "replay";

// Operator-paused runs normally resume against the source they started with.
// If that source has changed, make the potentially surprising force-resume an
// explicit second step instead of leaving the board at an opaque HTTP 400. So
// is a replay of steps that already ran: the reason is named in either case, and
// asked again when the run refuses for another one by the time it is accepted.
export async function resumePipelineRun(
  runId: string,
  confirmForce: (reason: ForceReason, detail: string) => Promise<boolean>,
): Promise<void> {
  for (let accepted: string | undefined; ; ) {
    try {
      await resumeAccepting(runId, {}, (e) => errorMessage(e) === accepted);
      return;
    } catch (error) {
      const replay = isReplayConsentRequiredError(error);
      if (!replay && !isForceResumeRequiredError(error)) throw error;
      const detail = replay ? (error.detail ?? error.message) : "";
      if (!(await confirmForce(replay ? "replay" : "workflow_changed", detail))) return;
      accepted = errorMessage(error);
    }
  }
}
