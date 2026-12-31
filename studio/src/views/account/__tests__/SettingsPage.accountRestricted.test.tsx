// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Router } from "wouter";

import { setupMatchMedia } from "@/__tests__/a11y/axeHelpers";
import { useServerInfoStore } from "@/store/serverInfo";
import type { ServerInfo } from "@/api/types";
import SettingsPage from "../SettingsPage";

setupMatchMedia();
const auth = { user: { id: "u", email: "u@example.test", status: "active" }, sessionLineage: "root", accountRestricted: true, mfaRecordsArmed: true };
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => auth }));
vi.mock("@/api/mfa", () => ({ listFactors: vi.fn(async () => []) }));
vi.mock("@/views/account/ApiKeys", () => ({ default: () => <p>API keys panel</p> }));
vi.mock("@/views/account/GatewayPanel", () => ({ default: () => <p>Gateway panel</p> }));
vi.mock("@/views/account/OAuthConnections", () => ({ default: () => <p>OAuth panel</p> }));
vi.mock("@/views/account/SharedQuota", () => ({ default: () => <p>Quota panel</p> }));
vi.mock("@/views/account/TokensPanel", () => ({ default: () => <p>Tokens panel</p> }));
vi.mock("@/views/account/NotificationsPanel", () => ({ default: () => <p>Notifications panel</p> }));

beforeEach(() => {
  auth.accountRestricted = true;
  window.history.replaceState({}, "", "/studio/account");
  useServerInfoStore.setState({ info: { mode: "cloud", auth_required: true, web_push_enabled: true, llm_gateway_enabled: true } as ServerInfo });
});
afterEach(cleanup);

function mount() {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })}>
      <Router base="/studio"><SettingsPage /></Router>
    </QueryClientProvider>,
  );
}
const choose = (name: string) => fireEvent.mouseDown(screen.getByRole("tab", { name }));
const asked = () => screen.queryByText(/Changing your account needs a second factor/) !== null;

it("keeps the team's tabs and asks for an authenticator on the account's own", () => {
  mount();
  expect(screen.getByText("API keys panel")).toBeTruthy();
  expect(asked()).toBe(false);
  choose("Notifications");
  expect(screen.getByText("Notifications panel")).toBeTruthy();
  expect(asked()).toBe(false);
  for (const [tab, panel] of [["OAuth subscriptions", "OAuth panel"], ["Share my quota", "Quota panel"], ["Access tokens", "Tokens panel"], ["LLM gateway", "Gateway panel"]] as const) {
    choose(tab);
    expect(asked()).toBe(true);
    expect(screen.queryByText(panel)).toBeNull();
  }
  choose("Profile");
  expect(asked()).toBe(true);
  expect(screen.getByText("Email: u@example.test")).toBeTruthy();
  expect(screen.queryByText("Change password")).toBeNull();
  expect(screen.queryByText("SSO connections")).toBeNull();
  expect(screen.getByRole("button", { name: "Sign out everywhere" })).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Open Security" }));
  expect(window.location.search).toBe("?tab=security");
  expect(screen.getByRole("button", { name: "Add authenticator" })).toBeTruthy();
  expect(screen.getByText("Remove access by token ID")).toBeTruthy();
});

it("opens every tab once the account stands", () => {
  auth.accountRestricted = false;
  mount();
  choose("OAuth subscriptions");
  expect(screen.getByText("OAuth panel")).toBeTruthy();
  choose("Access tokens");
  expect(screen.getByText("Tokens panel")).toBeTruthy();
  choose("LLM gateway");
  expect(screen.getByText("Gateway panel")).toBeTruthy();
  expect(asked()).toBe(false);
});
