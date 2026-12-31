// @vitest-environment jsdom
import { act, cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import NativeRemovalAlert from "./NativeRemovalAlert";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("warns about primary-only native removal without associating a pane request", () => {
  const off = vi.fn();
  const events = new Map<string, (payload?: unknown) => void>();
  vi.stubGlobal("runtime", {
    EventsEmit: vi.fn(),
    EventsOn(name: string, handler: (payload?: unknown) => void) {
      events.set(name, handler);
      return off;
    },
  });
  const { unmount } = render(<NativeRemovalAlert />);
  act(() => events.get("cloud:auth-expired")?.());
  expect(screen.queryByRole("dialog")).toBeNull();
  act(() => events.get("cloud:removal-warning")?.());
  const dialog = screen.getByRole("dialog", { name: /Access removed/ });
  expect(dialog.textContent).toContain("failover");
  expect(dialog.textContent).not.toContain("Reference");
  unmount();
  expect(off).toHaveBeenCalledOnce();
});

it("recovers a warning emitted before the main frame subscribed", async () => {
  const events = new Map<string, () => void>();
  const signals: string[] = [];
  vi.stubGlobal("runtime", {
    EventsOn(name: string, handler: () => void) {
      events.set(name, handler);
      return () => { events.delete(name); };
    },
    EventsEmit(name: string) {
      signals.push(name);
      if (name === "cloud:removal-check") events.get("cloud:removal-warning")?.();
    },
  });
  render(<NativeRemovalAlert />);
  expect(!!screen.queryByRole("dialog")).toBe(true);
  expect(signals).toEqual(["cloud:removal-check", "cloud:removal-seen"]);
});
