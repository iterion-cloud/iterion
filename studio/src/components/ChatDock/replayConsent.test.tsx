// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import WhatsNextView from "@/components/WhatsNext/WhatsNextView";
import { ASSISTANT_DOCK_KEY } from "@/lib/chatDock/dockState";
import type { UseWhatsNextSession } from "@/lib/whats-next/useWhatsNextSession";

import { AssistantProvider } from "./AssistantProvider";
import ChatDock from "./ChatDock";

const { session, bot } = vi.hoisted(() => ({
  session: { replayConsentRequired: false, resume: vi.fn(async () => {}) },
  bot: { id: "copilot", label: "Copi", description: "", workflowPath: "bots/copilot/main.bot", launcherVars: [], nodeMap: {} },
}));

vi.mock("@/lib/whats-next/useWhatsNextSession", () => ({
  useWhatsNextSession: () =>
    ({
      status: "active",
      runId: "run-1",
      runStatus: "paused_waiting_human",
      messages: [{ kind: "human-question", id: "q1", nodeId: "chat", prompt: "What next?", status: "pending" }],
      busyMessageId: null,
      errorMessage: null,
      lastVars: null,
      discoveryError: null,
      retryDiscovery: () => {},
      sessionRepo: null,
      launchRepo: null,
      modelPref: { choice: {}, set: false, loading: false, saving: false, available: true, error: null, save: async () => {}, reset: async () => {}, current: () => ({}) },
      launch: async () => {},
      newSession: () => {},
      submitHumanAnswer: async () => {},
      ...session,
    }) as unknown as UseWhatsNextSession,
}));
vi.mock("@/hooks/useChatRegistry", () => ({
  useChatRegistry: () => ({ byId: { copilot: bot, "whats-next": bot }, bots: [bot], dockBots: [bot], resolve: () => bot, resolveDock: () => bot, loading: false, error: null }),
}));
vi.mock("@/components/shared/AgentChatboxInline", () => ({ default: () => <div>composer</div> }));
vi.mock("@/hooks/useActiveRepo", () => ({ useActiveRepo: () => ({ enabled: false, activeRepo: null, overview: true }) }));
vi.mock("@/api/assistantContext", () => ({ resolveAssistantContext: vi.fn(async () => ({ references: [] })) }));
vi.mock("@/lib/chatDock/editorSession", () => ({ captureActiveEditorDocument: vi.fn(async () => null) }));
vi.mock("@/hooks/useAssistantActions", () => ({ useAssistantActions: () => [] }));

beforeEach(() => {
  Element.prototype.scrollIntoView = vi.fn();
  window.localStorage.setItem(ASSISTANT_DOCK_KEY, "floating");
  session.resume.mockClear();
});
afterEach(() => {
  cleanup();
  window.localStorage.clear();
});

it.each([
  ["dock", "/", <ChatDock key="dock" />],
  ["route", "/whats-next", <WhatsNextView key="route" />],
])("offers the replay consent on a paused run only when it is needed (%s)", (_name, path, view) => {
  const show = () =>
    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <Router hook={memoryLocation({ path }).hook}>
          <AssistantProvider>{view}</AssistantProvider>
        </Router>
      </QueryClientProvider>,
    );
  session.replayConsentRequired = false;
  show();
  expect(screen.getByText("composer")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Accept replay and resume" })).toBeNull();
  cleanup();

  session.replayConsentRequired = true;
  show();
  expect(screen.queryByText("composer")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Accept replay and resume" }));
  expect(session.resume).toHaveBeenCalledExactlyOnceWith({ acceptReplay: true });
});
