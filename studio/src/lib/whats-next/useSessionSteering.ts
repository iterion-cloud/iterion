// Steering actions for an attached whats-next session: answer the
// pending human gate (the chat reply path) and bare-resume a
// failed_resumable / cancelled run. Both share the same post-resume
// recovery choreography: optimistic status flip, WS redial, and a
// belt-and-braces snapshot refresh shortly after.

import { useCallback, useEffect, useRef, useState } from "react";

// Aliased: the orchestrating hook binds a local `errorMessage` field.
import { errorMessage as toMessage } from "@/lib/errorHints";

import { getRun } from "@/api/runs";
import {
  isForceResumeRequiredError,
  isReplayConsentRequiredError,
} from "@/api/runs/lifecycle";
import type { RunStatus } from "@/api/runs";
import { resumeAccepting } from "@/lib/resumeAccepting";
import { useRunStore, useRunStoreInstance, type RunStoreState } from "@/store/run";

import type { WhatsNextStatus } from "./sessionStatus";

export interface SessionSteering {
  submitHumanAnswer: (
    messageId: string,
    answers: Record<string, unknown>,
  ) => Promise<void>;
  resume: (opts?: ResumeOptions) => Promise<void>;
  // The last resume or answer was refused because nodes that already ran may
  // run again: resume needs the operator's explicit acceptReplay.
  replayConsentRequired: boolean;
}

export interface ResumeOptions {
  acceptReplay?: boolean;
}

// resumableStop is the stop a chat offers to resume from, null when it takes
// messages: a run that ended resumable, or a paused one whose answer was
// refused for the replay it needs.
export function resumableStop(session: {
  runStatus: RunStatus | null;
  replayConsentRequired: boolean;
}): "failed_resumable" | "cancelled" | "paused_waiting_human" | null {
  switch (session.runStatus) {
    case "failed_resumable":
    case "cancelled":
      return session.runStatus;
    case "paused_waiting_human":
      return session.replayConsentRequired ? session.runStatus : null;
    default:
      return null;
  }
}

// stopOf names where the run stands: its status and the question it waits on.
const stopOf = (s: RunStoreState) =>
  `${s.snapshot?.run.status ?? ""}/${s.pendingHumanInput?.interaction_id ?? ""}`;

// A replay refusal belongs to the run and the stop it was given at. answers is
// what the refused request carried: the accepted one sends it again. reason is
// what the operator read, and all their consent covers.
interface ReplayRefusal {
  runId: string;
  stop: string;
  answers: Record<string, unknown>;
  reason: string;
}

// resumeWithEdits resumes against the bot as it is now. A resume from the chat
// means "go on with my edits", so a changed source or artifact contract is
// accepted without asking. A replay of nodes that already ran is not an edit:
// that refusal goes back to the operator. The server names it before any other
// change force would accept.
// accepted is the replay refusal they consented to, in the server's words.
const resumeWithEdits = (runId: string, answers: Record<string, unknown>, accepted?: string) =>
  resumeAccepting(
    runId,
    { answers },
    (e) =>
      isForceResumeRequiredError(e) ||
      (isReplayConsentRequiredError(e) && e.message === accepted),
  );

export function useSessionSteering(opts: {
  runId: string | null;
  setStatus: (status: WhatsNextStatus) => void;
  setBusyMessageId: (id: string | null) => void;
  setErrorMessage: (msg: string | null) => void;
}): SessionSteering {
  const { runId, setStatus, setBusyMessageId, setErrorMessage } = opts;

  // The store this session lives in — the assistant's isolated one
  // when mounted under AssistantProvider, the module default
  // otherwise. Imperative reads MUST go through it: reaching for the
  // module-default `runStore` façade here would split the session's
  // state (reads via the provider, writes to another store).
  const store = useRunStoreInstance();
  const setRunStatus = useRunStore((s) => s.setRunStatus);
  const requestWsReconnect = useRunStore((s) => s.requestWsReconnect);
  const applySnapshot = useRunStore((s) => s.applySnapshot);

  const [replayRefusal, setReplayRefusal] = useState<ReplayRefusal | null>(null);
  // A run that moved on may stop at the same place again for another reason:
  // the refusal goes with the first move.
  const stop = useRunStore(stopOf);
  const [seenStop, setSeenStop] = useState(stop);
  if (seenStop !== stop) {
    setSeenStop(stop);
    setReplayRefusal(null);
  }
  const replayConsentRequired =
    replayRefusal !== null && replayRefusal.runId === runId && replayRefusal.stop === stop;

  // Belt-and-braces snapshot refresh scheduled after a resume. Held in
  // a ref so we can cancel a pending timer when the hook unmounts or
  // when a new submit supersedes the previous one — without this, a
  // fast WhatsNext-to-WhatsNext navigation would let an old timer
  // apply a stale snapshot to a different bot's session.
  const refreshTimerRef = useRef<number | null>(null);
  useEffect(() => {
    return () => {
      if (refreshTimerRef.current !== null) {
        window.clearTimeout(refreshTimerRef.current);
        refreshTimerRef.current = null;
      }
    };
  }, []);

  // Refresh the snapshot ~600ms after a resume so a short-lived run
  // that finishes before the WS redial still surfaces a final state.
  // We capture the target runId so a late-firing timer can't apply a
  // snapshot for a stale session (e.g. after WhatsNext-to-WhatsNext
  // navigation within 600ms), and we cancel any previous pending timer
  // so only the most recent submit's refresh wins.
  const scheduleSnapshotRefresh = useCallback(
    (targetRunId: string) => {
      if (refreshTimerRef.current !== null) {
        window.clearTimeout(refreshTimerRef.current);
      }
      refreshTimerRef.current = window.setTimeout(() => {
        refreshTimerRef.current = null;
        if (store.getState().runId !== targetRunId) return;
        getRun(targetRunId)
          .then(applySnapshot)
          .catch((e) => {
            // The WS will recover the state, but surface the failure
            // in devtools so silent 401/5xx don't go unnoticed.
            console.warn("whats-next snapshot refresh failed", e);
          });
      }, 600);
    },
    [applySnapshot],
  );

  const submitHumanAnswer = useCallback(
    async (messageId: string, answers: Record<string, unknown>) => {
      if (!runId) {
        console.warn("[whats-next] submitHumanAnswer: no runId, aborting");
        return;
      }
      setErrorMessage(null);
      setReplayRefusal(null);
      setBusyMessageId(messageId);
      setStatus("submitting");
      const askedAt = stopOf(store.getState());
      try {
        await resumeWithEdits(runId, answers);
        setRunStatus("running");
        // Re-dial the WS so the resumed engine's events reach us even
        // if the connection silently dropped across the pause window.
        // Belt-and-braces: subscribers survive a pause since 45bba653e,
        // so this only covers disconnect/reconnect races. Same trick
        // the generic HumanPromptForm uses.
        requestWsReconnect();
        scheduleSnapshotRefresh(runId);
        setStatus("active");
      } catch (e) {
        if (typeof console !== "undefined") {
          console.error("[whats-next] submitHumanAnswer error", e);
        }
        if (isReplayConsentRequiredError(e)) {
          setReplayRefusal({ runId, stop: askedAt, answers, reason: e.message });
        }
        setErrorMessage(toMessage(e));
        setStatus("active");
        // Rethrow so an awaiting composer keeps the operator's typed
        // reply (AgentChatboxInline only clears the draft when onSend
        // resolves).
        throw e;
      } finally {
        setBusyMessageId(null);
      }
    },
    // Setters are stable useState setters — same dep list the pre-split
    // hook used, plus the extracted refresh scheduler.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [runId, setRunStatus, requestWsReconnect, scheduleSnapshotRefresh],
  );

  // Bare-resume entry point: re-enter the run from its checkpoint
  // without supplying new human answers. Used for failed_resumable
  // (transient backend errors, missing tools, schema mismatches the
  // operator fixed in source) and for cancelled runs the operator
  // wants to bring back. The submit path lives on submitHumanAnswer
  // because most resumes carry user input — this one is the rarer
  // "I fixed the code, please retry" flow. An accepted replay keeps its
  // refusal until the server takes it: a request lost on the way is offered
  // again with the answer it carried.
  const resume = useCallback(async (opts?: ResumeOptions) => {
    if (!runId) return;
    const accepted = opts?.acceptReplay ? replayRefusal : null;
    setErrorMessage(null);
    if (!accepted) setReplayRefusal(null);
    setStatus("submitting");
    const askedAt = stopOf(store.getState());
    const answers = accepted?.answers ?? {};
    try {
      await resumeWithEdits(runId, answers, accepted?.reason);
      setReplayRefusal(null);
      setRunStatus("running");
      requestWsReconnect();
      scheduleSnapshotRefresh(runId);
      setStatus("active");
    } catch (e) {
      if (isReplayConsentRequiredError(e)) {
        setReplayRefusal({ runId, stop: askedAt, answers, reason: e.message });
      }
      setErrorMessage(toMessage(e));
      setStatus("ended");
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [runId, replayRefusal, setRunStatus, requestWsReconnect, scheduleSnapshotRefresh]);

  return {
    submitHumanAnswer,
    resume,
    replayConsentRequired,
  };
}
