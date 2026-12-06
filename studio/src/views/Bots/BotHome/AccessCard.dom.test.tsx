// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ApiError } from "@/api/client";
import type { BotAccess } from "@/api/botSources";
vi.mock("@/api/botSources", () => ({ getBotAccess: vi.fn(), putBotAccess: vi.fn() }));
import { getBotAccess, putBotAccess } from "@/api/botSources";
import { AccessCard } from "./AccessCard";

const state: BotAccess = {
  id: "object-one", version: 7, access: { owner_id: "alice", grants: [] },
  members: [{ id: "alice", name: "Alice" }, { id: "bob", name: "Bob" }],
  defaults: { definitions: [
    { action: "bot.source.read", roles: [], owner: true, grantable: true },
    { action: "bot.update", roles: [], owner: true, grantable: true },
    { action: "bot.share", roles: [], owner: true, grantable: false },
  ] },
};
beforeEach(() => { vi.clearAllMocks(); vi.mocked(getBotAccess).mockResolvedValue(structuredClone(state)); });
afterEach(cleanup);

it("keeps the read version on conflict and never retries a grant automatically", async () => {
  vi.mocked(putBotAccess).mockRejectedValue(new ApiError(409, "bot changed; reload its access before saving"));
  render(<AccessCard teamID="team" slug="bot" />);
  await screen.findByText("Propriété et partage du bot");
  fireEvent.click(screen.getByRole("button", { name: "Ajouter un partage" }));
  fireEvent.click(screen.getByRole("checkbox", { name: "Modifier le bot" }));
  fireEvent.click(screen.getByRole("button", { name: "Enregistrer les droits" }));
  await waitFor(() => expect(putBotAccess).toHaveBeenCalledTimes(1));
  expect(vi.mocked(putBotAccess).mock.calls[0]?.[2]).toMatchObject({
    id: "object-one", version: 7,
    access: { owner_id: "alice", grants: [{ role: "member", actions: ["bot.source.read", "bot.update"] }] },
  });
  await screen.findByRole("alert");
  expect(getBotAccess).toHaveBeenCalledTimes(1);
  expect(screen.queryByRole("checkbox", { name: "bot.share" })).toBeNull();
});

it("does not offer sharing when the server refuses ownership authority", async () => {
  vi.mocked(getBotAccess).mockRejectedValue(new ApiError(403, "forbidden"));
  render(<AccessCard teamID="team" slug="bot" />);
  await waitFor(() => expect(getBotAccess).toHaveBeenCalledTimes(1));
  expect(screen.queryByRole("button", { name: "Ajouter un partage" })).toBeNull();
  expect(putBotAccess).not.toHaveBeenCalled();
});
