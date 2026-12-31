// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useState } from "react";

import { ApiError } from "@/api/client";
import ResumeFooter from "@/components/WhatsNext/whatsNextView/ResumeFooter";
import type { RunStatus } from "@/api/runs";
import { runStore, useRunStore } from "@/store/run";

import { resumableStop, useSessionSteering } from "./useSessionSteering";

const { resumeRunMock } = vi.hoisted(() => ({ resumeRunMock: vi.fn() }));
vi.mock("@/api/runs", async (original) => ({
  ...(await original<typeof import("@/api/runs")>()),
  resumeRun: resumeRunMock,
  getRun: vi.fn(() => new Promise(() => {})),
}));

const refusal = (code: string, body: Record<string, unknown> = {}) =>
  new ApiError(400, `API error 400: ${code}`, code, code, body);
const replay = () => refusal("ambiguous_effect", { hint: "resume with --force" });
const accepted = { run_id: "run-1", status: "running" };
// refuseUnforced is a server that refuses the plain request for as long as the run stands there.
const refuseUnforced = () =>
  resumeRunMock.mockImplementation(async (_id: string, req: { force?: boolean }) => {
    if (!req.force) throw replay();
    return accepted;
  });

function Harness({ runId }: { runId: string }) {
  const [error, setErrorMessage] = useState<string | null>(null);
  const { resume, submitHumanAnswer, replayConsentRequired } = useSessionSteering({
    runId,
    setStatus: () => {},
    setBusyMessageId: () => {},
    setErrorMessage,
  });
  const runStatus = useRunStore((s) => s.snapshot?.run.status ?? null);
  const resumable = resumableStop({ runStatus, replayConsentRequired });
  return (
    <>
      {resumable && (
        <ResumeFooter
          runStatus={resumable}
          busy={false}
          replayConsentRequired={replayConsentRequired}
          onResume={(opts) => void resume(opts)}
        />
      )}
      <button
        type="button"
        onClick={() => void submitHumanAnswer("m", { reply: "go" }).catch(() => {})}
      >
        answer
      </button>
      <output>{error}</output>
    </>
  );
}

const click = (name: string) => fireEvent.click(screen.getByRole("button", { name }));
const consent = "Accept replay and resume";

// stopAt moves the run the store shows: its status and the question it waits on.
const stopAt = (status: RunStatus, interaction?: string) =>
  act(() =>
    runStore.setState({
      runId: "run-1",
      snapshot: { run: { id: "run-1", status } } as never,
      pendingHumanInput: interaction ? { interaction_id: interaction, node_id: "chat" } : null,
    }),
  );

beforeEach(() => {
  resumeRunMock.mockReset();
  vi.spyOn(console, "error").mockImplementation(() => {});
  stopAt("cancelled");
});
afterEach(cleanup);

describe("useSessionSteering", () => {
  it("never forces a replay the operator has not accepted", async () => {
    refuseUnforced();
    render(<Harness runId="run-1" />);

    click("Resume");
    await screen.findByRole("button", { name: "Accept replay and resume" });
    expect(resumeRunMock).toHaveBeenCalledExactlyOnceWith("run-1", { answers: {} });
    expect(screen.getByText(/already ran may run again/)).toBeTruthy();

    click(consent);
    await waitFor(() => expect(screen.queryByRole("button", { name: consent })).toBeNull());
    expect(resumeRunMock.mock.calls.slice(1)).toEqual([
      ["run-1", { answers: {} }],
      ["run-1", { answers: {}, force: true }],
    ]);
  });

  it("keeps a refusal to the run it was given for", async () => {
    resumeRunMock.mockRejectedValueOnce(replay());
    const view = render(<Harness runId="run-1" />);
    click("Resume");
    await screen.findByRole("button", { name: "Accept replay and resume" });

    view.rerender(<Harness runId="run-2" />);
    expect(screen.getByRole("button", { name: "Resume" })).toBeTruthy();
  });

  it("offers no consent for a replay force would not pass", async () => {
    resumeRunMock.mockRejectedValueOnce(refusal("ambiguous_effect"));
    render(<Harness runId="run-1" />);
    click("Resume");
    await waitFor(() => expect(screen.getByRole("status").textContent).not.toBe(""));
    expect(screen.getByRole("button", { name: "Resume" })).toBeTruthy();
  });

  it("takes the operator's edits without asking, for a resume and for an answer", async () => {
    render(<Harness runId="run-1" />);
    for (const [button, answers] of [
      ["Resume", {}],
      ["answer", { reply: "go" }],
    ] as const) {
      resumeRunMock.mockReset();
      resumeRunMock
        .mockRejectedValueOnce(refusal("workflow_source_changed"))
        .mockResolvedValueOnce(accepted);
      click(button);
      await waitFor(() => expect(resumeRunMock).toHaveBeenCalledTimes(2));
      expect(resumeRunMock).toHaveBeenNthCalledWith(1, "run-1", { answers });
      expect(resumeRunMock).toHaveBeenNthCalledWith(2, "run-1", { answers, force: true });
    }
  });

  it("hands an answer's replay refusal back instead of forcing it", async () => {
    resumeRunMock.mockRejectedValue(replay());
    render(<Harness runId="run-1" />);
    click("answer");
    await waitFor(() => expect(screen.getByRole("status").textContent).not.toBe(""));
    expect(resumeRunMock).toHaveBeenCalledExactlyOnceWith("run-1", { answers: { reply: "go" } });
  });

  it("sends the refused answer again once its replay is accepted", async () => {
    stopAt("paused_waiting_human", "q1");
    refuseUnforced();
    render(<Harness runId="run-1" />);
    expect(screen.queryByRole("button", { name: /resume/i })).toBeNull();

    click("answer");
    await screen.findByRole("button", { name: consent });
    expect(screen.getByText(/Your answer is sent with it/)).toBeTruthy();

    // The first accepted request is lost: the consent and the answer are not.
    resumeRunMock.mockRejectedValueOnce(replay()).mockRejectedValueOnce(new Error("network"));
    click(consent);
    await waitFor(() => expect(screen.getByRole("status").textContent).toContain("network"));
    click(consent);
    await waitFor(() => expect(screen.queryByRole("button", { name: consent })).toBeNull());
    const plain = ["run-1", { answers: { reply: "go" } }];
    const forced = ["run-1", { answers: { reply: "go" }, force: true }];
    expect(resumeRunMock.mock.calls).toEqual([plain, plain, forced, plain, forced]);
  });

  it("forces nothing but the replay the operator read", async () => {
    const cutAt = (node: string) =>
      new ApiError(400, node, "ambiguous_effect", node, { hint: "resume with --force" });
    resumeRunMock.mockRejectedValueOnce(cutAt("in node b"));
    render(<Harness runId="run-1" />);
    click("Resume");
    await screen.findByRole("button", { name: consent });

    // Resumed and cancelled again elsewhere: this page has not heard of it.
    resumeRunMock.mockRejectedValue(cutAt("in node e"));
    click(consent);
    await waitFor(() => expect(screen.getByRole("status").textContent).toContain("in node e"));
    expect(resumeRunMock.mock.calls.some(([, req]) => req.force)).toBe(false);
    expect(screen.getByRole("button", { name: consent })).toBeTruthy();
  });

  it("asks again once the run it refused has moved on", async () => {
    resumeRunMock.mockRejectedValueOnce(replay());
    render(<Harness runId="run-1" />);
    click("Resume");
    await screen.findByRole("button", { name: consent });

    stopAt("running");
    stopAt("cancelled");
    expect(screen.getByRole("button", { name: "Resume" })).toBeTruthy();
  });

  it("never sends an answer to the question that replaced its own", async () => {
    stopAt("paused_waiting_human", "q1");
    resumeRunMock.mockRejectedValueOnce(replay());
    render(<Harness runId="run-1" />);
    click("answer");
    await screen.findByRole("button", { name: consent });

    stopAt("paused_waiting_human", "q2");
    expect(screen.queryByRole("button", { name: consent })).toBeNull();
  });

  it("drops a refusal that lands after the run moved on", async () => {
    stopAt("paused_waiting_human", "q1");
    let refuse = (_: unknown) => {};
    resumeRunMock.mockImplementationOnce(() => new Promise((_, reject) => (refuse = reject)));
    render(<Harness runId="run-1" />);
    click("answer");

    stopAt("paused_waiting_human", "q2");
    await act(async () => refuse(replay()));
    await waitFor(() => expect(screen.getByRole("status").textContent).not.toBe(""));
    expect(screen.queryByRole("button", { name: consent })).toBeNull();
  });
});
