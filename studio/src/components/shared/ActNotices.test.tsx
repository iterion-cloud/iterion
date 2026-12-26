// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { askProof, attemptSignal, confirmRetry, leaveActContext, showNotice } from "@/api/actNotices";
import { removalWarning } from "@/api/actID";
import ActNotices from "./ActNotices";

const reauthenticate = vi.hoisted(() => vi.fn());
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => ({ reauthenticate }) }));

beforeEach(() => {
  sessionStorage.clear();
  window.history.replaceState(null, "", "/studio/account?tab=security&unrelated=drop");
});
afterEach(() => {
  cleanup();
  leaveActContext();
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  sessionStorage.clear();
});

function ask(wait = 0, ttl = 60_000): Promise<boolean> {
  const signal = attemptSignal(true);
  let answer = Promise.resolve(false);
  act(() => {
    answer = confirmRetry({
      kind: "retry", reauthenticate: true, retryAt: Date.now() + wait,
      title: "Unknown", detail: "Check this request.", actID: "a".repeat(32),
    }, signal, ttl);
  });
  return answer;
}

it("starts step-up only by explicit click, returning to Security without unrelated parameters", () => {
  render(<ActNotices />);
  act(() => showNotice({ kind: "step-up", title: "Fresh proof", detail: "Prove the factor again." }));
  expect(screen.getByRole("dialog", { name: "Fresh proof" })).toBeTruthy();
  expect(reauthenticate).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Sign in again" }));
  expect(reauthenticate).toHaveBeenCalledWith("/studio/account?tab=security");
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("keeps a safe removal notice across the signed-out transition", () => {
  render(<ActNotices />);
  act(() => {
    removalWarning("b".repeat(32));
    leaveActContext();
    window.history.pushState(null, "", "/login");
  });
  expect(screen.getByRole("dialog", { name: "Access removed on the primary server" })).toBeTruthy();
  expect(screen.getByText(/failover could restore access/)).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Close" }));
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("offers an isolated sign-in, honors Retry-After and awaits the user's decision", async () => {
  vi.useFakeTimers();
  render(<ActNotices />);
  const result = ask(2000);
  const link = screen.getByRole("link", { name: "Sign in again in a new tab" });
  expect(link.getAttribute("href")).toBe("/login?reauth=1");
  expect(link.getAttribute("target")).toBe("_blank");
  expect(link.getAttribute("rel")).toBe("noopener noreferrer");
  const button = screen.getByRole<HTMLButtonElement>("button", { name: "Retry in 2s" });
  expect(button.disabled).toBe(true);
  act(() => { vi.advanceTimersByTime(1000); });
  act(() => { vi.advanceTimersByTime(1000); });
  fireEvent.click(screen.getByRole("button", { name: "Retry same request" }));
  await expect(result).resolves.toBe(true);
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("withdraws expired retry offers", async () => {
  vi.useFakeTimers();
  render(<ActNotices />);
  const result = ask(0, 100);
  act(() => { vi.advanceTimersByTime(100); });
  await expect(result).resolves.toBe(false);
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("leaves only a one-bit notice on pagehide, never the request or reference", async () => {
  render(<ActNotices />);
  const result = ask();
  fireEvent(window, new Event("pagehide"));
  await expect(result).resolves.toBe(false);
  expect(Object.values(sessionStorage)).toEqual(["1"]);
  fireEvent(window, new Event("pageshow"));
  expect(screen.getByText(/cannot be retried safely/)).toBeTruthy();
  expect(sessionStorage.length).toBe(0);
});

it("forgets a pending request when the owner navigates away", async () => {
  render(<ActNotices />);
  const result = ask();
  act(() => window.history.pushState(null, "", "/studio/admin"));
  await expect(result).resolves.toBe(false);
  expect(screen.queryByRole("dialog")).toBeNull();
});

it.each(["proof", "resume"] as const)("restores focus to a re-enabled action after cancelling %s", async kind => {
  vi.stubGlobal("requestAnimationFrame", (fn: FrameRequestCallback) => setTimeout(() => fn(performance.now()), 1));
  render(<><button>Start a change</button><ActNotices /></>);
  const source = screen.getByRole<HTMLButtonElement>("button", { name: "Start a change" });
  source.focus();
  source.disabled = true;
  source.blur();
  const status = { title: "Verify", detail: "Check action", actID: "a".repeat(32) };
  let result = Promise.resolve(true);
  act(() => {
    result = kind === "proof"
      ? askProof({ ...status, kind, factors: [{ kind: "password", id: "password" }] }, attemptSignal(false), 60_000, vi.fn())
      : confirmRetry({ ...status, kind }, attemptSignal(false), 60_000);
  });
  const cancel = screen.getByRole("button", { name: "Cancel" });
  cancel.focus();
  fireEvent.click(cancel);
  await expect(result).resolves.toBe(false);
  source.disabled = false;
  await waitFor(() => expect(document.activeElement === source).toBe(true));
});
