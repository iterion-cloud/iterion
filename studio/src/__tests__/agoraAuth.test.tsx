// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const listAgoraDevices = vi.fn();
const approveAgoraDevice = vi.fn();
const revokeAgoraDevice = vi.fn();
vi.mock("@/api/agora", () => ({
  listAgoraDevices: () => listAgoraDevices(),
  approveAgoraDevice: (approval: unknown) => approveAgoraDevice(approval),
  revokeAgoraDevice: (id: string) => revokeAgoraDevice(id),
}));
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => ({ user: { email: "ops@example.test" } }) }));

import AgoraAuthPage, { isLoopback } from "@/views/AgoraAuthPage";
import AgoraDevicesPanel from "@/views/account/AgoraDevicesPanel";

const device = {
  id: "0123456789abcdef0123456789abcdef",
  org_id: "o2",
  label: "laptop",
  created_at: "2026-11-01T00:00:00Z",
  issued_at: "2026-11-01T00:00:00Z",
  active: true,
};
const organizations = [
  { id: "o1", name: "First" },
  { id: "o2", name: "Second" },
];

function show(page: React.ReactNode) {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      {page}
    </QueryClientProvider>,
  );
}

const replace = vi.fn();
function open(query: Record<string, string>) {
  Object.defineProperty(window, "location", {
    configurable: true,
    value: { search: "?" + new URLSearchParams(query).toString(), replace },
  });
  show(<AgoraAuthPage />);
}

beforeEach(() => {
  vi.clearAllMocks();
  listAgoraDevices.mockResolvedValue({ devices: [device], organizations });
  approveAgoraDevice.mockResolvedValue({ code: "iagc_once", expires_at: "2026-12-26T10:05:00Z" });
  revokeAgoraDevice.mockResolvedValue(undefined);
});
afterEach(cleanup);

const loopback = "http://127.0.0.1:41234/callback";

describe("approving an Agora device", () => {
  it("waits for the person to pick an organisation, then hands the code to the loopback", async () => {
    open({ code_challenge: "chal", label: "laptop", redirect_uri: loopback, state: "abc" });
    const approve = await screen.findByRole("button", { name: "Approve" });
    expect(approve).toHaveProperty("disabled", true);
    fireEvent.change(screen.getByLabelText("Organisation"), { target: { value: "o2" } });
    fireEvent.click(approve);
    await waitFor(() => expect(replace).toHaveBeenCalled());
    expect(approveAgoraDevice).toHaveBeenCalledWith({ org_id: "o2", code_challenge: "chal", label: "laptop" });
    const u = new URL(replace.mock.calls[0]![0] as string);
    expect(u.origin + u.pathname).toBe(loopback);
    expect(Object.fromEntries(u.searchParams)).toEqual({ code: "iagc_once", state: "abc" });
  });

  it("shows the code, with its warning, when the client has no loopback here", async () => {
    open({ code_challenge: "chal", label: "laptop" });
    fireEvent.change(await screen.findByLabelText("Organisation"), { target: { value: "o1" } });
    fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    expect(await screen.findByText("iagc_once")).toBeTruthy();
    expect(screen.getByText(/Give this code to nobody/)).toBeTruthy();
    expect(replace).not.toHaveBeenCalled();
  });

  it("renews a device in its own organisation, under the label it has", async () => {
    open({ code_challenge: "chal", device: device.id });
    expect(await screen.findByText("laptop")).toBeTruthy();
    expect(screen.queryByLabelText("Device name")).toBeNull();
    expect(screen.queryByRole("option", { name: "First" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Approve" }));
    await waitFor(() =>
      expect(approveAgoraDevice).toHaveBeenCalledWith({ org_id: "o2", code_challenge: "chal", device_id: device.id }),
    );
  });

  it("grants nothing on cancel and says so to the client", async () => {
    open({ code_challenge: "chal", label: "laptop", redirect_uri: loopback, state: "abc" });
    fireEvent.click(await screen.findByRole("button", { name: "Cancel" }));
    const u = new URL(replace.mock.calls[0]![0] as string);
    expect(Object.fromEntries(u.searchParams)).toEqual({ error: "access_denied", state: "abc" });
    expect(approveAgoraDevice).not.toHaveBeenCalled();
  });

  it.each<[string, Record<string, string>]>([
    ["a redirect elsewhere", { code_challenge: "c", redirect_uri: "https://evil.example/cb" }],
    ["an empty redirect", { code_challenge: "c", redirect_uri: "" }],
    ["no challenge", { redirect_uri: loopback }],
    ["the plain method", { code_challenge: "c", code_challenge_method: "plain" }],
  ])("refuses %s", (_, query) => {
    open(query);
    expect(screen.getByText(/Invalid request/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
  });

  it("knows a loopback listener from everything else", () => {
    for (const ok of [loopback, "http://localhost:1/", "http://[::1]:4000/cb"]) expect(isLoopback(ok)).toBe(true);
    for (const bad of [
      "https://127.0.0.1:4000/",
      "http://127.0.0.1/cb",
      "http://127.0.0.1.evil.example:4000/",
      "http://localhost.evil.example:4000/",
      "http://127.0.0.1:4000@evil.example:80/",
      "http://user@127.0.0.1:4000/",
      "http://127.0.0.1:4000/#x",
      "javascript:alert(1)",
      "/studio",
    ]) {
      expect(isLoopback(bad), bad).toBe(false);
    }
  });
});

describe("the owner's devices", () => {
  it("lists a device with its organisation and last use, and revokes it once confirmed", async () => {
    show(<AgoraDevicesPanel />);
    const revoke = await screen.findByRole("button", { name: "Revoke laptop" });
    expect(screen.getByText("Second")).toBeTruthy();
    fireEvent.click(revoke);
    expect(revokeAgoraDevice).not.toHaveBeenCalled();
    listAgoraDevices.mockResolvedValue({ devices: [], organizations });
    fireEvent.click(await screen.findByRole("button", { name: "Revoke" }));
    await waitFor(() => expect(revokeAgoraDevice).toHaveBeenCalledWith(device.id));
    expect(await screen.findByText(/No devices yet/)).toBeTruthy();
  });
});
