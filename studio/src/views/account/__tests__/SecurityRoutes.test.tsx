// @vitest-environment jsdom
import { Suspense } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { Router } from "wouter";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { listFactors } from "@/api/mfa";
import { useServerInfoStore } from "@/store/serverInfo";
import type { ServerInfo } from "@/api/types";
import { setupMatchMedia } from "@/__tests__/a11y/axeHelpers";
import SettingsPage from "../SettingsPage";
import RestrictedShell from "@/views/RestrictedShell";
import ConfigEditorShell from "@/views/ConfigEditorShell";
import { ApiError, changeMyPassword } from "@/api/auth";

const continuation = vi.fn(() => true);

setupMatchMedia();
vi.mock("@/auth/AuthContext", async original => ({
  ...await original<typeof import("@/auth/AuthContext")>(),
  useAuth: () => ({
    user: { id: "u", email: "u@example.test", recovery_pending: true }, orgs: [],
    activeTeamID: null, activeTeam: null, activeRole: "config_curator", continuePasswordChange: continuation,
  }),
}));
vi.mock("@/api/auth", async original => ({
  ...await original<typeof import("@/api/auth")>(),
  changeMyPassword: vi.fn(), listProviders: vi.fn(async () => ({ providers: [] })), listSSOLinks: vi.fn(async () => ({ links: [] })),
}));
vi.mock("@/api/mfa", () => ({ listFactors: vi.fn(async () => []) }));
vi.mock("@/components/shared/MaintenanceBanner", () => ({ default: () => null }));
vi.mock("@/views/Marketplace", () => ({ default: () => null }));
vi.mock("@/views/account/ApiKeys", () => ({ default: () => <div>Default panel</div> }));
vi.mock("@/views/account/OAuthConnections", () => ({ default: () => null }));
vi.mock("@/views/account/SharedQuota", () => ({ default: () => null }));
vi.mock("@/views/account/TokensPanel", () => ({ default: () => null }));
vi.mock("@/views/account/NotificationsPanel", () => ({ default: () => null }));

beforeEach(() => {
  vi.clearAllMocks();
  useServerInfoStore.setState({ info: { mode: "cloud", auth_required: true } as ServerInfo });
});

afterEach(cleanup);

function mount(Component: () => React.JSX.Element, path: string) {
  window.history.replaceState({}, "", path);
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })}>
      <Router base="/studio">
        <Suspense fallback={null}><Component /></Suspense>
      </Router>
    </QueryClientProvider>
  );
}

it("lands on Security directly, returns to Profile and reports recovery there", async () => {
  mount(SettingsPage, "/studio/account?tab=security");
  expect(await screen.findByText("No second factor enrolled.")).toBeTruthy();
  expect(screen.getByText("Recovery pending")).toBeTruthy();
  fireEvent.mouseDown(screen.getByRole("tab", { name: "Profile" }));
  expect(screen.getByRole("heading", { name: "Change password" })).toBeTruthy();
  expect(screen.getByText("Recovery pending")).toBeTruthy();
  expect(window.location.search).toBe("");
  fireEvent.mouseDown(screen.getByRole("tab", { name: "Security" }));
  expect(window.location.search).toBe("?tab=security");
});

it("hands a password continuation to the common proof form and clears all inputs", async () => {
  const challenge = new ApiError("", 403, { error_code: "mfa_required" });
  vi.mocked(changeMyPassword).mockRejectedValue(challenge);
  mount(SettingsPage, "/studio/account?tab=profile");
  const fields = ["Current password", "New password", "Confirm new password"].map(label =>
    screen.getByLabelText<HTMLInputElement>(label));
  for (const field of fields) fireEvent.change(field, { target: { value: "noncredential-example" } });
  fireEvent.click(screen.getByRole("button", { name: "Change password" }));
  await waitFor(() => expect(continuation).toHaveBeenCalledWith(challenge, "~/studio/account?tab=profile"));
  expect(fields.every(field => field.value === "")).toBe(true);
});

it("keeps local unauthenticated mode unchanged", () => {
  useServerInfoStore.setState({ info: { mode: "local", auth_required: false } as ServerInfo });
  mount(SettingsPage, "/studio/account?tab=security");
  expect(screen.getByText("Default panel")).toBeTruthy();
  expect(screen.queryByRole("tab", { name: "Security" })).toBeNull();
  expect(listFactors).not.toHaveBeenCalled();
});

it("ignores unsupported account tab parameters", () => {
  mount(SettingsPage, "/studio/account?tab=unknown");
  expect(screen.getByText("Default panel")).toBeTruthy();
  expect(listFactors).not.toHaveBeenCalled();
});

for (const [Shell, label] of [
  [RestrictedShell, "Security"], [ConfigEditorShell, "Security"],
] as const) {
  it(`offers account security to ${Shell.name} without entering the workspace`, async () => {
    mount(Shell, "/studio/");
    fireEvent.click(await screen.findByRole("button", { name: label }));
    expect(window.location.pathname + window.location.search).toBe("/studio/account?tab=security");
  });
}
