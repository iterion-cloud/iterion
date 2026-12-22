// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";

import { CreateWebhookDialog } from "../webhooks/CreateWebhookDialog";

// The wizard's groups of controls are named groups, and each control keeps
// its own name. A <label> wrapping the provider radios — each inside a
// <label> of its own — nested labels: the group had no name, and the first
// radio took the caption into its own.
//
// Mutations: render the provider group as a <Field> label again → red on the
// radiogroup and on "GitLab"; the bot scope likewise → red on its group.
describe("CreateWebhookDialog — its groups of controls are named", () => {
  afterEach(cleanup);

  it("the providers are a radiogroup named Provider, each radio named by its provider alone", () => {
    render(<CreateWebhookDialog teamID="t1" bots={[]} onClose={vi.fn()} onCreated={vi.fn()} />);
    const group = screen.getByRole("radiogroup", { name: "Provider" });
    const names = within(group)
      .getAllByRole("radio")
      .map((r) => r.getAttribute("value"));
    expect(names).toEqual(["gitlab", "github", "forgejo", "generic"]);
    for (const label of ["GitLab", "GitHub", "Forgejo / Gitea", "Generic (JSON)"]) {
      expect(within(group).getByRole("radio", { name: label })).toBeTruthy();
    }
  });

  it("the bot scope is a group named Bot scope, its checkbox named by its own text", () => {
    render(<CreateWebhookDialog teamID="t1" bots={[]} onClose={vi.fn()} onCreated={vi.fn()} />);
    fireEvent.change(screen.getByPlaceholderText("GitLab — review bots"), {
      target: { value: "GitLab — review bots" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    const group = screen.getByRole("group", { name: "Bot scope" });
    expect(
      within(group).getByRole("checkbox", {
        name: "Allow any bot (wildcard — broad surface, audited as such)",
      }),
    ).toBeTruthy();
  });
});
