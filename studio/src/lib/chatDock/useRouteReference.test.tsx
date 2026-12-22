// @vitest-environment jsdom
// Route context reports only what is visible. Conversation-scoped opt-out and
// anchoring live in AssistantProvider so one tab cannot silence another.
import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import { useRouteReference } from "./useRouteReference";

afterEach(cleanup);

function Consumer() {
  const state = useRouteReference();
  return <span data-testid="reference">{state.reference?.ref ?? "none"}</span>;
}

function renderAt(path: string, base = "") {
  const { hook, navigate } = memoryLocation({ path: base + path });
  render(
    <Router hook={hook} base={base}>
      <Consumer />
    </Router>,
  );
  return (next: string) => navigate(base + next);
}

describe("useRouteReference", () => {
  it("tracks the visible route", () => {
    const navigate = renderAt("/board");
    expect(screen.getByTestId("reference").textContent).toBe("view/board");
    act(() => navigate("/runs/019f1234abcd"));
    expect(screen.getByTestId("reference").textContent).toBe(
      "run/019f1234abcd",
    );
  });

  it("reports no page pointer on the assistant's own route", () => {
    renderAt("/whats-next");
    expect(screen.getByTestId("reference").textContent).toBe("none");
  });

  it("never points at another run by decoding a pipeline card id twice", () => {
    const navigate = renderAt("/pipelines/cards/run/foo%252Dbar", "/x/pane/studio");
    expect(screen.getByTestId("reference").textContent).toBe("view/pipelines");
    act(() => navigate("/pipelines/cards/run/foo%2Dbar"));
    expect(screen.getByTestId("reference").textContent).toBe("run/foo-bar");
    act(() => navigate("/pipelines/cards/issue/native%253Aabc"));
    expect(screen.getByTestId("reference").textContent).toBe("view/pipelines");
    act(() => navigate("/pipelines/cards/issue/native%3Aabc"));
    expect(screen.getByTestId("reference").textContent).toBe("card/native:abc");
    act(() => navigate("/%70ipelines/cards/run/foo-bar/"));
    expect(screen.getByTestId("reference").textContent).toBe("run/foo-bar");
  });
});
