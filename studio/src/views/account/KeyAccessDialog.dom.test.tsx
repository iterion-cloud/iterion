// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ApiKeyAccess, ApiKeyView } from "@/api/byok";
vi.mock("@/api/byok", () => ({ getApiKeyAccess: vi.fn(), putApiKeyAccess: vi.fn(), updateApiKey: vi.fn() }));
import { getApiKeyAccess, putApiKeyAccess, updateApiKey } from "@/api/byok";
import { KeyAccessDialog, KeyEditDialog } from "./KeyAccessDialog";
const key: ApiKeyView = { id: "key-one", name: "Team key", provider: "anthropic", is_default: false, created_at: "", bots: [], repos: [] };
const state: ApiKeyAccess = {
  id: key.id, version: 3, access: { owner_id: "alice", grants: [] }, members: [{ id: "alice", name: "Alice" }, { id: "bob", name: "Bob" }],
  defaults: { definitions: [
    { action: "key.use", roles: ["member"], owner: true, grantable: true },
    { action: "key.update", roles: [], owner: true, grantable: true },
    { action: "key.share", roles: [], owner: true, grantable: false },
  ] },
};
beforeEach(() => { vi.clearAllMocks(); vi.mocked(getApiKeyAccess).mockResolvedValue(structuredClone(state)); });
afterEach(cleanup);
it("preserves the reviewed access version on conflict and never silently retries", async () => {
  const close = vi.fn();
  vi.mocked(putApiKeyAccess).mockRejectedValue(new Error("key access changed; reload before saving"));
  render(<KeyAccessDialog apiKey={key} teamID="team" onClose={close} onSaved={vi.fn()} />);
  await screen.findByLabelText("Owner");
  fireEvent.click(screen.getByRole("button", { name: "Add share" }));
  fireEvent.click(screen.getByRole("checkbox", { name: "Edit and rotate for share 1" }));
  fireEvent.click(screen.getByRole("button", { name: "Save access" }));
  await screen.findByRole("alert");
  expect(putApiKeyAccess).toHaveBeenCalledTimes(1);
  expect(vi.mocked(putApiKeyAccess).mock.calls[0]?.[2]).toMatchObject({ id: key.id, version: 3, access: { owner_id: "alice", grants: [{ role: "member", actions: ["key.use", "key.update"] }] } });
  expect(getApiKeyAccess).toHaveBeenCalledTimes(1);
  expect(close).not.toHaveBeenCalled();
  expect(screen.queryByRole("checkbox", { name: /key.share/ })).toBeNull();
});
it("renames without reading, echoing, or overwriting the credential value", async () => {
  vi.mocked(updateApiKey).mockResolvedValue(key);
  render(<KeyEditDialog apiKey={key} scope={{ team_id: "team" }} onClose={vi.fn()} onSaved={vi.fn()} />);
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Renamed" } });
  expect((screen.getByLabelText("Replacement credential") as HTMLInputElement).value).toBe("");
  fireEvent.click(screen.getByRole("button", { name: "Save key" }));
  await waitFor(() => expect(updateApiKey).toHaveBeenCalledTimes(1));
  expect(vi.mocked(updateApiKey).mock.calls[0]?.[2]).toMatchObject({ name: "Renamed" });
  expect(vi.mocked(updateApiKey).mock.calls[0]?.[2]).not.toHaveProperty("secret");
  expect(vi.mocked(updateApiKey).mock.calls[0]?.[2]).not.toHaveProperty("bots");
  expect(vi.mocked(updateApiKey).mock.calls[0]?.[2]).not.toHaveProperty("repos");
});
