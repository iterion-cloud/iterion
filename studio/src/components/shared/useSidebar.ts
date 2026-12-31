import { useCallback, useSyncExternalStore } from "react";

import { useUIStore } from "@/store/ui";

const NARROW = "(max-width: 767px)";

const query = () => (typeof window === "undefined" ? undefined : window.matchMedia?.(NARROW));

function subscribe(changed: () => void): () => void {
  const q = query();
  q?.addEventListener("change", changed);
  return () => q?.removeEventListener("change", changed);
}

/** useNarrowScreen says that the screen is a phone's, or a page zoomed in to the width of one. */
export const useNarrowScreen = (): boolean => useSyncExternalStore(subscribe, () => query()?.matches ?? false, () => false);

/**
 * useSidebar is whether the sidebar is folded, and what folds or unfolds it. On a narrow
 * screen it would take half of the page: it is folded there until somebody opens it, for
 * that time only. What they chose on a wide screen is kept for the wide screen.
 */
export function useSidebar(): { collapsed: boolean; toggle: () => void } {
  const narrow = useNarrowScreen();
  const chosen = useUIStore((s) => s.sidebarCollapsed);
  const toggleChosen = useUIStore((s) => s.toggleSidebarCollapsed);
  const open = useUIStore((s) => s.narrowSidebarOpen);
  const setOpen = useUIStore((s) => s.setNarrowSidebarOpen);
  const toggleOpen = useCallback(() => setOpen(!open), [open, setOpen]);
  return narrow ? { collapsed: !open, toggle: toggleOpen } : { collapsed: chosen, toggle: toggleChosen };
}
