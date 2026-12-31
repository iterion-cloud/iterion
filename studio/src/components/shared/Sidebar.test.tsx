// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";

vi.mock("./NavLinks", async () => {
  const { Link } = await import("wouter");
  // A link to the page it is on, and one that only an open sidebar has.
  return { default: ({ collapsed }: { collapsed: boolean }) => <><Link href="/runs">Runs</Link>{!collapsed && <Link href="/runs/r1">A run</Link>}<a href="/runs" target="_blank" rel="noreferrer">Elsewhere</a></> };
});
vi.mock("./OrgSwitcher", () => ({ default: () => null }));
vi.mock("./RepoSwitcher", () => ({ default: () => null }));
vi.mock("./SidebarContext", () => ({ default: () => null }));
vi.mock("@/views/Legal/LegalSidebarLinks", () => ({ LegalSidebarLinks: () => null }));

import { useUIStore } from "@/store/ui";
import Sidebar from "./Sidebar";

// A screen whose width changes: a phone that turns, a page that is zoomed in.
let narrow = false;
let listeners: Set<() => void>;
const turn = (to: boolean) => act(() => { narrow = to; listeners.forEach((l) => l()); });

beforeEach(() => {
  narrow = false;
  listeners = new Set();
  localStorage.clear();
  window.history.replaceState(null, "", "/runs");
  useUIStore.setState({ sidebarCollapsed: false, narrowSidebarOpen: false });
  vi.stubGlobal("matchMedia", (q: string) => ({
    get matches() { return q === "(max-width: 767px)" && narrow; },
    addEventListener: (_: string, l: () => void) => listeners.add(l),
    removeEventListener: (_: string, l: () => void) => listeners.delete(l),
  }));
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const folded = () => screen.queryByRole("button", { name: "Expand sidebar" }) !== null;

describe("the sidebar", () => {
  it("keeps what was chosen on a wide screen", () => {
    render(<Sidebar />);
    expect(folded()).toBe(false);
    fireEvent.click(screen.getByRole("button", { name: "Collapse sidebar" }));
    expect(folded()).toBe(true);
    expect(localStorage.getItem("iterion.sidebarCollapsed")).toBe("1");
  });

  it("starts folded on a narrow screen, and folds again once it led somewhere", () => {
    narrow = true;
    render(<Sidebar />);
    expect(folded()).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "Expand sidebar" }));
    expect(folded()).toBe(false);
    for (const to of ["/bots", "/bots?tab=mine"]) {
      act(() => window.history.pushState(null, "", to));
      expect(folded()).toBe(true);
      fireEvent.click(screen.getByRole("button", { name: "Expand sidebar" }));
      expect(folded()).toBe(false);
    }
  });

  const open = () => {
    narrow = true;
    render(<Sidebar />);
    fireEvent.click(screen.getByRole("button", { name: "Expand sidebar" }));
  };

  it("folds once a link of its own was followed, to the same page too", () => {
    open();
    fireEvent.click(screen.getByRole("link", { name: "Elsewhere" }));
    expect(folded()).toBe(false);
    fireEvent.click(screen.getByRole("link", { name: "Runs" }));
    expect(folded()).toBe(true);
  });

  it("leaves the focus on its button, whatever went with the fold", () => {
    open();
    const button = screen.getByRole("button", { name: "Collapse sidebar" });
    screen.getByRole("link", { name: "A run" }).focus();
    fireEvent.click(screen.getByRole("link", { name: "A run" }));
    expect(folded()).toBe(true);
    expect(document.activeElement).toBe(button);
    expect(button.getAttribute("aria-expanded")).toBe("false");
    // A focus that is on the page stays there.
    fireEvent.click(button);
    button.blur();
    act(() => window.history.pushState(null, "", "/bots"));
    expect(folded()).toBe(true);
    expect(document.activeElement).toBe(document.body);
  });

  it.each([["a wide screen", false], ["a rail", true]])("does not take the focus of %s", (_, phone) => {
    narrow = phone;
    render(<Sidebar />);
    const link = screen.getByRole("link", { name: "Runs" });
    link.focus();
    fireEvent.click(link);
    expect(folded()).toBe(phone);
    expect(document.activeElement).toBe(link);
  });

  it("is folded again on a narrow screen that was wide meanwhile", () => {
    open();
    const link = screen.getByRole("link", { name: "A run" });
    link.focus();
    turn(false);
    expect(document.activeElement).toBe(link);
    turn(true);
    expect(folded()).toBe(true);
  });

  it("changes nothing of the choice made on a wide screen", () => {
    render(<Sidebar />);
    turn(true);
    expect(folded()).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "Expand sidebar" }));
    fireEvent.click(screen.getByRole("button", { name: "Collapse sidebar" }));
    expect(localStorage.getItem("iterion.sidebarCollapsed")).toBeNull();
    turn(false);
    expect(folded()).toBe(false);
  });
});
