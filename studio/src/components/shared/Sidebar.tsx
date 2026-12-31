import { useCallback, useEffect, useRef, type MouseEvent } from "react";
import { Link, useLocation, useSearch } from "wouter";
import { MixerHorizontalIcon,
  DoubleArrowLeftIcon,
  GearIcon,
} from "@radix-ui/react-icons";

import NavLinks from "./NavLinks";
import OrgSwitcher from "./OrgSwitcher";
import RepoSwitcher from "./RepoSwitcher";
import SidebarContext from "./SidebarContext";
import { SIDEBAR_W_COLLAPSED, SIDEBAR_W_EXPANDED } from "./sidebarWidth";
import { useNarrowScreen, useSidebar } from "./useSidebar";
import { BrandMark } from "@/components/ui/BrandMark";
import { BrandWordmark } from "@/components/ui/BrandWordmark";
import { useUIStore } from "@/store/ui";
import { LegalSidebarLinks } from "@/views/Legal/LegalSidebarLinks";

function openSettings() {
  window.dispatchEvent(new CustomEvent("iterion:open-settings"));
}

// Sidebar is the persistent vertical chrome on the left of the studio.
// It hosts the iterion logo, the project + ⌘K context block, primary
// nav, and the footer with backend status / theme / user team chip.
//
// Collapse state is persisted in localStorage via the UI store, but on a
// narrow screen (useSidebar). When collapsed (3.5rem) every row degrades to
// an icon-only square button with native tooltips that preserve the labels.
export default function Sidebar() {
  const { collapsed, toggle } = useSidebar();
  // Open over a phone's page, it folds again once the page is another one, or a link of its
  // own led to the same. So it does once the screen is wide. A keyboard that was in it finds
  // itself on the button that opens it, for the link it was on may go with the fold.
  const aside = useRef<HTMLElement>(null);
  const button = useRef<HTMLButtonElement>(null);
  const narrow = useNarrowScreen();
  const fold = useCallback(() => {
    const { narrowSidebarOpen, setNarrowSidebarOpen } = useUIStore.getState();
    if (!narrowSidebarOpen) return;
    if (narrow && aside.current?.contains(document.activeElement)) button.current?.focus();
    setNarrowSidebarOpen(false);
  }, [narrow]);
  const [location] = useLocation();
  const search = useSearch();
  useEffect(fold, [fold, location, search]);
  const followed = (e: MouseEvent) => {
    if (e.defaultPrevented && (e.target as Element).closest("a")) fold();
  };

  return (
    <aside
      ref={aside}
      onClick={followed}
      className={`shrink-0 ${collapsed ? SIDEBAR_W_COLLAPSED : SIDEBAR_W_EXPANDED} h-full bg-surface-1 border-r border-border-default flex flex-col transition-[width] duration-150 ease-out overflow-hidden`}
      aria-label="Primary"
    >
      {/* Brand + fold control. Expanded: the logo links Home and the
          ‹‹ button collapses. Collapsed: the logo *is* the expand control
          — clicking it unfolds the rail, so fold (‹‹, top) and unfold
          (the logo) live in the same top-left spot. Both are one button, which
          keeps the focus and says which of the two it is now. */}
      <div
        className={`shrink-0 h-12 flex items-center ${collapsed ? "justify-center px-1.5" : "gap-2 px-3"} border-b border-border-default`}
      >
        {!collapsed && (
          <Link
            href="/"
            className="flex items-center gap-2 min-w-0 rounded hover:bg-surface-2 transition-colors"
            title="Iterion home"
            aria-label="Iterion home"
          >
            <BrandMark className="h-7 w-7 shrink-0" />
            <BrandWordmark />
          </Link>
        )}
        <button
          ref={button}
          type="button"
          onClick={toggle}
          className={`inline-flex items-center justify-center rounded hover:bg-surface-2 transition-colors ${collapsed ? "" : "ml-auto h-6 w-6 text-fg-subtle hover:text-fg-default"}`}
          title={collapsed ? "Expand sidebar" : "Collapse sidebar"}
          aria-label={collapsed ? "Expand sidebar" : "Collapse sidebar"}
          aria-expanded={!collapsed}
        >
          {collapsed ? <BrandMark className="h-7 w-7 shrink-0" /> : <DoubleArrowLeftIcon className="w-3.5 h-3.5" />}
        </button>
      </div>

      {/* Dedicated organization switcher — the single, prominent place to
          switch org / open org settings / (super-admin) create one. Keeps the
          org context out of the bottom account chip. */}
      <div className={`shrink-0 ${collapsed ? "px-1.5 pt-2" : "px-2 pt-2"}`}>
        <OrgSwitcher collapsed={collapsed} />
      </div>

      {/* Repo-first context: the active repository scopes most views and
          pre-fills repo-targeting actions. Cloud-only; the zero-repo state
          doubles as the connect CTA. */}
      <div className={`shrink-0 ${collapsed ? "px-1.5 pt-1.5" : "px-2 pt-1.5"}`}>
        <RepoSwitcher collapsed={collapsed} />
      </div>

      {/* Context block: project + search/command palette */}
      <div className={`shrink-0 ${collapsed ? "px-1.5 py-2" : "px-2 py-2"}`}>
        <SidebarContext collapsed={collapsed} />
      </div>

      {/* Primary nav */}
      <div className={`flex-1 min-h-0 overflow-y-auto ${collapsed ? "px-1.5" : "px-2"}`}>
        <NavLinks collapsed={collapsed} />
      </div>

      {/* Footer: single Settings entry + user/team chip. Backend
          credentials and theme moved into the Settings dialog so the
          two sit together in a coherent panel instead of competing as
          mismatched chrome at the bottom of the sidebar. */}
      <div
        className={`shrink-0 border-t border-border-default ${collapsed ? "px-1.5 py-2 flex flex-col items-center gap-1.5" : "px-2 py-2 flex flex-col gap-1.5"}`}
      >
        <a
          href="/sitemap"
          className={`inline-flex items-center gap-2 text-xs text-fg-muted hover:text-fg-default hover:bg-surface-2 rounded ${collapsed ? "justify-center h-7 w-7" : "w-full px-2 py-1"}`}
          title="Plan du site — Sitemap"
          aria-label="Sitemap"
        >
          <MixerHorizontalIcon className="w-4 h-4 shrink-0" />
          {!collapsed && <span>Sitemap</span>}
        </a>
        {/* The operator's legal pages, reachable from every signed-in page
            (RGAA 12; ADR-160) — nothing when none is configured. */}
        <LegalSidebarLinks collapsed={collapsed} />
        {collapsed ? (
          <button
            type="button"
            onClick={openSettings}
            className="inline-flex items-center justify-center h-7 w-7 rounded text-fg-subtle hover:text-fg-default hover:bg-surface-2 transition-colors"
            title="Preferences"
            aria-label="Open preferences"
          >
            <GearIcon className="w-4 h-4" />
          </button>
        ) : (
          <button
            type="button"
            onClick={openSettings}
            className="flex w-full items-center gap-2 px-2 py-1 text-xs rounded text-fg-default hover:bg-surface-2 transition-colors"
          >
            <GearIcon className="w-4 h-4 shrink-0" />
            <span>Preferences</span>
          </button>
        )}
      </div>
    </aside>
  );
}
