// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";
import { ApiError, currentFormGeneration, request } from "@/api/client";
import { listAdminUsers, updateAdminUser } from "@/api/admin";
import { useServerInfoStore } from "@/store/serverInfo";
import type { ServerInfo } from "@/api/types";
import { setupMatchMedia } from "@/__tests__/a11y/axeHelpers";
import UsersAdminPage from "./UsersAdminPage";

setupMatchMedia();
const auth = {
  user: { id: "operator", is_super_admin: true },
  sessionLineage: "root",
  mfaRecordsArmed: true as boolean | undefined,
};

vi.mock("@/auth/AuthContext", () => ({ useAuth: () => auth }));
vi.mock("@/api/client", async original => ({
  ...await original<typeof import("@/api/client")>(), request: vi.fn(), currentFormGeneration: vi.fn(),
}));
vi.mock("@/api/admin", async original => ({
  ...await original<typeof import("@/api/admin")>(), listAdminUsers: vi.fn(), updateAdminUser: vi.fn(),
}));

beforeEach(() => {
  vi.resetAllMocks();
  Object.assign(auth, { mfaRecordsArmed: true, sessionLineage: "root" });
  useServerInfoStore.setState({ info: { mode: "cloud", auth_required: true } as ServerInfo });
  vi.mocked(currentFormGeneration).mockReturnValue(3);
  vi.mocked(listAdminUsers).mockResolvedValue({
    offset: 0, limit: 50,
    users: [{
      id: "target", status: "disabled", email: "someone@example.test", created_at: "2026-09-17T09:00:00Z",
      is_super_admin: false,
    }],
  });
});
afterEach(cleanup);

async function resetDialog() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  const loc = memoryLocation({ path: "/studio/admin/users" });
  const root = () => (
    <QueryClientProvider client={qc}>
      <Router base="/studio/admin" hook={loc.hook}>
        <UsersAdminPage />
      </Router>
    </QueryClientProvider>
  );
  const view = render(root());
  fireEvent.click(await screen.findByRole("button", { name: "Reset password" }));
  return { refresh: () => view.rerender(root()), qc };
}

function submit() {
  fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Confirm" }));
}

describe("admin account reset", () => {
  it.each([
    [true, /Protection was active/],
    [false, /Protection was inactive/],
    [undefined, /did not report/],
  ] as const)("warns about the full possible consequences even with last known state %s", async (armed, observation) => {
    auth.mfaRecordsArmed = armed;
    await resetDialog();
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.getByText("someone@example.test")).toBeTruthy();
    expect(dialog.getByText(/revokes all active sessions/)).toBeTruthy();
    expect(dialog.getByText(/disabled account stays disabled/)).toBeTruthy();
    expect(dialog.getByText(/removes all authenticators and recovery codes and disables personal access tokens/)).toBeTruthy();
    expect(dialog.getByText(/must change it/)).toBeTruthy();
    expect(dialog.getByText(observation)).toBeTruthy();
    fireEvent.click(dialog.getByRole("button", { name: "Cancel" }));
    expect(request).not.toHaveBeenCalled();
    expect(updateAdminUser).not.toHaveBeenCalled();
  });

  it("shows a first delivery once, outside live regions, and invalidates the target detail", async () => {
    vi.mocked(request).mockResolvedValue({ temp_password: "temporary-example" });
    const { refresh, qc } = await resetDialog();
    const invalidate = vi.spyOn(qc, "invalidateQueries");
    submit();
    const result = await screen.findByRole("dialog", { name: "Temporary password for someone@example.test" });
    expect(request).toHaveBeenCalledExactlyOnceWith("/admin/users/target/reset-password", { method: "POST" });
    expect(updateAdminUser).not.toHaveBeenCalled();
    expect(invalidate).toHaveBeenCalledWith({ queryKey: ["admin-user", "target"] });
    const temporary = within(result).queryByText("temporary-example");
    expect(!!temporary).toBe(true);
    expect(!!temporary?.closest("[aria-live], [role=status], [role=alert]")).toBe(false);
    fireEvent.click(within(result).getByRole("button", { name: "Dismiss" }));
    refresh();
    expect(!!screen.queryByText("temporary-example")).toBe(false);
  });

  it("refuses an incomplete reset receipt without showing any temporary password", async () => {
    vi.mocked(request).mockResolvedValue({ done: false, act_id: "reset", temp_password: "invalid-delivery" });
    await resetDialog();
    submit();
    expect(await screen.findByText(/Could not confirm the reset/)).toBeTruthy();
    expect(!!screen.queryByText("invalid-delivery")).toBe(false);
    expect(!!screen.queryByText(/can no longer be shown/)).toBe(false);
  });

  it("prioritizes the receipt and never displays one-time content on replay", async () => {
    vi.mocked(request).mockResolvedValue({ done: true, act_id: "reset", temp_password: "must-not-appear" });
    await resetDialog();
    submit();
    expect(await screen.findByText(/can no longer be shown/)).toBeTruthy();
    expect(!!screen.queryByText("must-not-appear")).toBe(false);
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(request).toHaveBeenCalledOnce();
  });

  it.each(["lineage", "pagehide", "generation"])("suppresses late reset results after %s", async event => {
    let finish!: (value: unknown) => void;
    vi.mocked(request).mockReturnValue(new Promise(resolve => { finish = resolve; }));
    const { refresh } = await resetDialog();
    submit();
    if (event === "pagehide") fireEvent(window, new Event("pagehide"));
    if (event === "lineage") auth.sessionLineage = "other";
    if (event === "generation") vi.mocked(currentFormGeneration).mockReturnValue(4);
    refresh();
    await act(async () => finish({ temp_password: "late-example" }));
    expect(!!screen.queryByText("late-example")).toBe(false);
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("keeps status edits separate from a reset", async () => {
    await resetDialog();
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    fireEvent.click(screen.getByRole("button", { name: "Force password change" }));
    submit();
    await waitFor(() => expect(updateAdminUser).toHaveBeenCalledWith("target", { status: "pending_password_change" }));
    expect(request).not.toHaveBeenCalled();
  });
});

it.each([true, false])("keeps managed actions hidden after a 409 (refresh succeeds: %s)", async (success) => {
  vi.mocked(request).mockRejectedValueOnce(new ApiError(409, "Conflict", "password_managed"));
  const { qc } = await resetDialog();
  if (success) {
    vi.mocked(listAdminUsers).mockResolvedValueOnce({ offset: 0, limit: 50, users: [{
      id: "target", status: "disabled", email: "someone@example.test", created_at: "2026-09-17T09:00:00Z",
      is_super_admin: false, password_managed: true,
    }] });
  } else {
    vi.mocked(listAdminUsers).mockRejectedValueOnce(new ApiError(500, "Internal Server Error"));
  }
  submit();
  await screen.findByText(/password managed by the deployment/i);
  expect(screen.queryByText(/could not confirm the reset/i)).toBeNull();
  await waitFor(() => expect(listAdminUsers).toHaveBeenCalledTimes(2));
  await waitFor(() => expect(qc.getQueryState(["admin-users", 0, ""])?.status).toBe(success ? "success" : "error"));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Reset password" })).toBeNull());
  expect(screen.queryByRole("button", { name: "Force password change" })).toBeNull();
  expect(screen.getByRole("button", { name: "Re-enable" })).toBeTruthy();
  await act(async () => {
    await qc.invalidateQueries({ queryKey: ["admin-users"] });
  });
  await screen.findByRole("button", { name: "Reset password" });
  expect(screen.getByRole("button", { name: "Force password change" })).toBeTruthy();
  expect(screen.queryByText(/password managed by the deployment/i)).toBeNull();
});

it("updates a filtered candidate list but preserves other users and pagination", async () => {
  vi.mocked(request).mockRejectedValueOnce(new ApiError(409, "Conflict", "password_managed"));
  const { qc } = await resetDialog();
  const key = ["admin-users", "org-candidates", "example"];
  const target = { id: "target", email: "someone@example.test" };
  const other = { id: "other", email: "other@example.test", password_managed: false };
  const page = { users: [other, target], offset: 0, limit: 20, query: "example" };
  qc.setQueryDefaults(key, { gcTime: Infinity });
  qc.setQueryData(key, page);
  vi.mocked(listAdminUsers).mockRejectedValueOnce(new ApiError(500, "Internal Server Error"));
  submit();
  await screen.findByText(/password managed by the deployment/i);
  expect(qc.getQueryData(key)).toEqual({
    ...page, users: [other, { ...target, password_managed: true }],
  });
  qc.clear();
});
