// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";

import CloudConnectModal from "@/views/ProjectSwitcher/CloudConnectModal";
import CloudReloginModal from "./CloudReloginModal";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function bindings() {
  const challenge = {
    id: "local",
    factors: [{ id: "one", kind: "totp" }, { id: "two", kind: "recovery" }],
  };
  const request = vi.fn().mockResolvedValue({ challenge });
  const app = {
    ListCloudProviders: vi.fn().mockResolvedValue({ providers: [{ name: "test" }] }),
    ListConnections: vi.fn().mockResolvedValue([{ id: "conn", cloud_email: "u@example.test" }]),
    ConnectCloud: request,
    ConnectCloudSSO: request,
    LoginCloud: request,
    VerifyCloudMFA: vi.fn().mockResolvedValue({ user: { id: "one" } }),
    CancelCloudMFA: vi.fn().mockResolvedValue(undefined),
  };
  vi.stubGlobal("go", { main: { App: app } });
  return app;
}

function fill(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
}

it.each(["connect", "relogin"])("identifies the saved login fields for %s", async (flow) => {
  bindings();
  if (flow === "connect") {
    render(<CloudConnectModal open onClose={vi.fn()} onConnected={vi.fn()} />);
  } else {
    render(<CloudReloginModal connId="conn" onClose={vi.fn()} />);
    await screen.findByDisplayValue("u@example.test");
  }
  expect(screen.getByLabelText("Email").getAttribute("autocomplete")).toBe("username");
  expect(screen.getByLabelText("Password").getAttribute("autocomplete")).toBe("current-password");
});

it("waits for recovery verification after a password challenge", async () => {
  const app = bindings();
  const onConnected = vi.fn();
  render(<CloudConnectModal open onClose={vi.fn()} onConnected={onConnected} />);
  fill("Cloud URL", "https://example.test");
  fill("Email", "u@example.test");
  fill("Password", "example");
  fireEvent.click(screen.getByRole("button", { name: "Connect" }));
  await screen.findByLabelText("Authenticator code");
  expect(onConnected).not.toHaveBeenCalled();
  expect(screen.queryByLabelText("Password")).toBeNull();
  fireEvent.change(screen.getByRole("combobox"), { target: { value: "1" } });
  fill("One-time recovery code", "example-code");
  fireEvent.click(screen.getByRole("button", { name: "Verify" }));
  await waitFor(() => expect(onConnected).toHaveBeenCalledOnce());
  expect(app.VerifyCloudMFA).toHaveBeenCalledWith("local", 1, "example-code");
  expect(app.CancelCloudMFA).not.toHaveBeenCalled();
});

it("cancels the native SSO challenge without connecting", async () => {
  const app = bindings();
  const onConnected = vi.fn();
  const onClose = vi.fn();
  render(<CloudConnectModal open onClose={onClose} onConnected={onConnected} />);
  fill("Cloud URL", "https://example.test");
  fireEvent.click(await screen.findByRole("button", { name: "Continue with test" }));
  await screen.findByLabelText("Authenticator code");
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(onConnected).not.toHaveBeenCalled();
  expect(onClose).toHaveBeenCalledOnce();
  expect(app.CancelCloudMFA).toHaveBeenCalledWith("local");
  expect(app.VerifyCloudMFA).not.toHaveBeenCalled();
});

it("refuses a failed reauthentication without echoing the verifier or native error", async () => {
  const app = bindings();
  app.VerifyCloudMFA.mockRejectedValue(new Error("private diagnostic"));
  const onClose = vi.fn();
  render(<CloudReloginModal connId="conn" onClose={onClose} />);
  await screen.findByDisplayValue("u@example.test");
  fill("Password", "example");
  fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  await screen.findByLabelText("Authenticator code");
  fill("Authenticator code", "123456");
  fireEvent.click(screen.getByRole("button", { name: "Verify" }));
  expect((await screen.findByRole("alert")).textContent).toBe("Verification failed. Sign in again.");
  expect(screen.queryByDisplayValue("123456")).toBeNull();
  expect(onClose).not.toHaveBeenCalled();
});

it("keeps an SSO password exact and waits for the bound follow-up challenge", async () => {
  const app = bindings();
  app.ConnectCloudSSO.mockResolvedValueOnce({
    challenge: { id: "first", factors: [{ id: "password", kind: "password" }] },
  });
  app.VerifyCloudMFA.mockResolvedValueOnce({
    challenge: { id: "second", factors: [{ id: "one", kind: "totp" }] },
  });
  const onConnected = vi.fn();
  render(<CloudConnectModal open onClose={vi.fn()} onConnected={onConnected} />);
  fill("Cloud URL", "https://example.test");
  fireEvent.click(await screen.findByRole("button", { name: "Continue with test" }));
  await screen.findByLabelText("Account password");
  fill("Account password", " exact fixture ");
  fireEvent.click(screen.getByRole("button", { name: "Verify" }));
  await screen.findByLabelText("Authenticator code");
  expect(onConnected).not.toHaveBeenCalled();
  expect(app.VerifyCloudMFA).toHaveBeenCalledWith("first", 0, " exact fixture ");
  expect(screen.queryByDisplayValue(" exact fixture ")).toBeNull();
  fill("Authenticator code", "123456");
  fireEvent.click(screen.getByRole("button", { name: "Verify" }));
  await waitFor(() => expect(onConnected).toHaveBeenCalledOnce());
  expect(app.VerifyCloudMFA).toHaveBeenLastCalledWith("second", 0, "123456");
});

it("confirms a linked identity in the browser without submitting a code", async () => {
  const app = bindings();
  app.ConnectCloud.mockResolvedValueOnce({
    challenge: { id: "local", factors: [{ id: "linked", kind: "link" }] },
  });
  const onConnected = vi.fn();
  render(<CloudConnectModal open onClose={vi.fn()} onConnected={onConnected} />);
  fill("Cloud URL", "https://example.test");
  fill("Email", "u@example.test");
  fill("Password", "example");
  fireEvent.click(screen.getByRole("button", { name: "Connect" }));
  const confirm = await screen.findByRole("button", { name: "Continue in browser" });
  expect(screen.queryByLabelText("Authenticator code")).toBeNull();
  expect(app.VerifyCloudMFA).not.toHaveBeenCalled();
  fireEvent.click(confirm);
  await waitFor(() => expect(onConnected).toHaveBeenCalledOnce());
  expect(app.VerifyCloudMFA).toHaveBeenCalledWith("local", 0, "");
});

it("discards the previous answer when switching to a linked identity", async () => {
  const app = bindings();
  app.LoginCloud.mockResolvedValueOnce({
    challenge: {
      id: "signin",
      factors: [{ id: "one", kind: "totp" }, { id: "linked", kind: "link" }],
    },
  });
  const onClose = vi.fn();
  render(<CloudReloginModal connId="conn" onClose={onClose} />);
  await screen.findByDisplayValue("u@example.test");
  fill("Password", "example");
  fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  await screen.findByLabelText("Authenticator code");
  fill("Authenticator code", "123456");
  expect(screen.getByRole("option", { name: "Linked SSO identity" })).toBeTruthy();
  fireEvent.change(screen.getByRole("combobox"), { target: { value: "1" } });
  expect(screen.queryByLabelText("Authenticator code")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Continue in browser" }));
  await waitFor(() => expect(onClose).toHaveBeenCalledOnce());
  expect(app.VerifyCloudMFA).toHaveBeenCalledWith("signin", 1, "");
});
