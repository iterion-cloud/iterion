// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { ApiError } from "@/api/client";
import { deleteOrgSSOProvider, updateOrgSSOProvider, type OrgSSOProvider } from "@/api/orgSso";
import { KeycloakSection } from "./KeycloakSection";

const user = vi.hoisted(() => ({ id: "u", is_super_admin: false }));
vi.mock("@/auth/AuthContext", () => ({ useMaybeAuth: () => ({ user }) }));
vi.mock("@/api/orgSso", async (original) => ({
  ...await original<typeof import("@/api/orgSso")>(), updateOrgSSOProvider: vi.fn(), deleteOrgSSOProvider: vi.fn(),
}));

afterEach(() => {
  cleanup();
  vi.resetAllMocks();
  user.is_super_admin = false;
});

it("keeps saved login details out of both OIDC client forms", () => {
  render(
    <KeycloakSection
      teamID="t1"
      canManage
      rows={[{
        id: "p1",
        tenant_id: "t1",
        kind: "oidc",
        enabled: true,
        created_at: "2026-10-01T10:00:00Z",
        updated_at: "2026-10-01T10:00:00Z",
      }]}
      onChange={vi.fn()}
      onError={vi.fn()}
    />,
  );
  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  const hints = (label: string) =>
    screen.getAllByLabelText(label).map((field) => field.getAttribute("autocomplete"));
  expect(hints("Client ID")).toEqual(["off", "off"]);
  expect(hints("Client secret")).toEqual(["new-password", "new-password"]);
});

const row: OrgSSOProvider = {
  id: "p1", tenant_id: "t1", kind: "oidc", enabled: true, display_name: "Corp", issuer_url: "https://idp.example", client_id: "app",
  created_at: "2026-10-01T10:00:00Z", updated_at: "2026-10-01T10:00:00Z",
};

function section(over: Partial<OrgSSOProvider> = {}) {
  const onChange = vi.fn();
  const onError = vi.fn();
  render(<KeycloakSection teamID="ox" canManage rows={[{ ...row, ...over }]} onChange={onChange} onError={onError} />);
  return { onChange, onError };
}
const press = (name: string) => fireEvent.click(screen.getByRole("button", { name }));
const answer = async (name: string) =>
  fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name }));

it("says what a disabled provider leaves standing before it is disabled", async () => {
  vi.mocked(updateOrgSSOProvider).mockResolvedValue(row);
  const { onChange } = section();
  press("Disable");
  expect(within(await screen.findByRole("dialog")).getByText(/that trust stays.*cannot add one meanwhile/)).toBeTruthy();
  await answer("Cancel");
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(updateOrgSSOProvider).not.toHaveBeenCalled();
  expect(onChange).not.toHaveBeenCalled();
  press("Disable");
  await answer("Disable");
  await waitFor(() => expect(onChange).toHaveBeenCalledOnce());
  expect(updateOrgSSOProvider).toHaveBeenCalledWith("ox", "p1", expect.objectContaining({ enabled: false }), false);
});

it("enables a provider without a question", async () => {
  vi.mocked(updateOrgSSOProvider).mockResolvedValue(row);
  const { onChange } = section({ enabled: false });
  press("Enable");
  await waitFor(() => expect(onChange).toHaveBeenCalledOnce());
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("warns that pointing a provider elsewhere ends its trust", async () => {
  vi.mocked(updateOrgSSOProvider).mockResolvedValue(row);
  section();
  press("Edit");
  fireEvent.change(screen.getAllByLabelText("Display name")[0]!, { target: { value: "Renamed" } });
  press("Save");
  await waitFor(() => expect(updateOrgSSOProvider).toHaveBeenCalledOnce());
  press("Edit");
  fireEvent.change(screen.getAllByLabelText("Client ID")[0]!, { target: { value: "other" } });
  press("Save");
  expect(within(await screen.findByRole("dialog")).getByText(/second factor settings are cleared/)).toBeTruthy();
  expect(updateOrgSSOProvider).toHaveBeenCalledOnce();
  await answer("Save");
  await waitFor(() => expect(updateOrgSSOProvider).toHaveBeenCalledTimes(2));
});

it.each([false, true])("deletes under the platform's authority only for its administrator (%s)", async (superAdmin) => {
  user.is_super_admin = superAdmin;
  vi.mocked(deleteOrgSSOProvider).mockRejectedValueOnce(
    new ApiError(403, "server words", "step_up_required", "", { required_actor: "super_admin", reason: "leaves_unprotected" })).mockResolvedValue(undefined);
  const { onChange, onError } = section();
  press("Delete");
  await answer("Delete");
  if (!superAdmin) {
    await waitFor(() => expect(onError).toHaveBeenCalledWith(expect.stringContaining("A platform administrator must make this change")));
    expect(deleteOrgSSOProvider).toHaveBeenCalledOnce();
    return;
  }
  await answer("Act as platform administrator");
  await waitFor(() => expect(onChange).toHaveBeenCalledOnce());
  expect(vi.mocked(deleteOrgSSOProvider).mock.calls).toEqual([["ox", "p1", false], ["ox", "p1", true]]);
});
