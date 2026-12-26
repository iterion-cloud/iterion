// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";

vi.mock("@/api/webhooks", async () => {
  const actual =
    await vi.importActual<typeof import("@/api/webhooks")>("@/api/webhooks");
  return { ...actual, createWebhook: vi.fn() };
});

import { createWebhook } from "@/api/webhooks";

import { CreateWebhookDialog } from "../webhooks/CreateWebhookDialog";

const createMock = vi.mocked(createWebhook);

// The events the wizard seeds are the server's own dispatch table: a
// provider whose handler dispatches an event must seed it, or the webhook
// the studio creates filters it forever. Forgejo dispatches `issues`: the
// zero-touch opening and every label change of an issue arrive under that
// header value (docs/webhooks.md, the label memory).
//
// Mutations: forgejo seeded without "issues" → red on the allowlist.
describe("CreateWebhookDialog — the events it seeds per provider", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    createMock.mockResolvedValue({
      config: { id: "w-1", name: "Forgejo — review bots", provider: "forgejo" },
      token: "iwh_once",
    } as never);
  });
  afterEach(cleanup);

  it("a Forgejo webhook is created admitting the issues event", async () => {
    render(
      <CreateWebhookDialog teamID="t1" bots={[]} onClose={vi.fn()} onCreated={vi.fn()} />,
    );
    fireEvent.change(screen.getByPlaceholderText("GitLab — review bots"), {
      target: { value: "Forgejo — review bots" },
    });
    fireEvent.click(screen.getByRole("radio", { name: "Forgejo / Gitea" }));
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    fireEvent.click(screen.getByRole("checkbox", { name: /Allow any bot/ }));
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    fireEvent.click(screen.getByRole("button", { name: "Create webhook" }));
    await waitFor(() => expect(createMock).toHaveBeenCalledTimes(1));
    expect(createMock).toHaveBeenCalledWith(
      "t1",
      expect.objectContaining({
        provider: "forgejo",
        event_allowlist: ["pull_request", "issue_comment", "issues"],
      }),
    );
  });
});
