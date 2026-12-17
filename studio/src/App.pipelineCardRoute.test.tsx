// @vitest-environment jsdom
//
// The pipeline card page is where every "open full page" link of the board
// and every "Open pipeline" assistant action lands: cardRoutePath(card). The
// top-level Switch must mount it, otherwise the link falls through to the
// home page. The page itself is real here — it reads the URL key, polls the
// board and picks the card — and only the heavy details panel is stubbed.
import { Suspense, type ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen } from "@testing-library/react";
import { navigate } from "wouter/use-browser-location";

vi.mock("@/components/shared/AppShell", () => ({
  default: ({ children }: { children: ReactNode }) => <Suspense fallback={null}>{children}</Suspense>,
}));
vi.mock("@/components/shared/GlobalCommandPalette", () => ({ default: () => null }));
vi.mock("@/components/shared/Toast", () => ({ default: () => null }));
vi.mock("@/views/SettingsDialog", () => ({ default: () => null }));
vi.mock("@/components/shared/CloudReloginModal", () => ({ default: () => null }));
vi.mock("@/components/Home/HomeView", () => ({ default: () => <h1>Signed-in home</h1> }));
vi.mock("@/views/CloudLanding", () => ({ default: () => <h1>cloud landing</h1>, PublicTopBar: () => null }));
vi.mock("@/hooks/useProjectSwitchListener", () => ({ useProjectSwitchListener: () => undefined }));
vi.mock("@/hooks/useProjectScopeSync", () => ({ useProjectScopeSync: () => undefined }));
vi.mock("@/views/ProjectSwitcher", () => ({ default: () => null }));
vi.mock("@/hooks/useDesktop", () => ({ useDesktop: () => ({ ready: true, isDesktop: false }) }));
vi.mock("@/views/PipelineBoard", () => ({ default: () => <h1>Pipeline board</h1> }));
vi.mock("@/views/PipelineBoard/PipelineCardDetails", () => ({
  default: ({ card, presentation }: { card: PipelineBoardCard; presentation: string }) => (
    <h1>
      {presentation} of {card.title}
    </h1>
  ),
}));
vi.mock("@/components/Home/RecentFilesPanel", () => ({ default: () => <div>recent files</div> }));

import App from "@/App";
import { normalizePipelineBoardCard, type PipelineBoardCard } from "@/api/pipelineBoards";
import { STUDIO_BASE } from "@/lib/scope";
import { useServerInfoStore } from "@/store/serverInfo";
import { useTabsStore } from "@/store/tabs";
import { cardRoutePath } from "@/views/PipelineBoard/cardRoute";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

// The issue id carries a ':' — the shape native board ids have — so the
// route has to hand the page an encoded segment it decodes back.
const TARGET_WIRE = {
  id: "task:native:3a81df64",
  kind: "task",
  column_id: "opened",
  title: "Ship the card route",
  issue_id: "native:3a81df64",
};
const OTHER_WIRE = {
  id: "task:native:77aa",
  kind: "task",
  column_id: "opened",
  title: "Another task",
  issue_id: "native:77aa",
};
const TARGET = normalizePipelineBoardCard(TARGET_WIRE);

function serve(nativeTracker: boolean) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string | URL | Request) => {
      const path = String(input).split("?")[0] ?? "";
      const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
      if (path === "/api/server/info") {
        return json({ auth_required: false, mode: "local", native_tracker_enabled: nativeTracker });
      }
      if (path === "/api/v1/pipeline-board") {
        return json({ columns: [], cards: [OTHER_WIRE, TARGET_WIRE], concurrency: {} });
      }
      return json({});
    }),
  );
}

function renderAt(path: string) {
  window.history.replaceState({}, "", STUDIO_BASE + path);
  render(
    <QueryClientProvider client={new QueryClient()}>
      <App />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  useServerInfoStore.setState({ info: null, loading: false, error: null });
  useTabsStore.setState({ tabs: [], activeEditorTabId: null, activeRunTabId: null, currentProjectKey: null });
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("the pipeline card route", () => {
  it("opens the card page of the card a board link names", async () => {
    serve(true);
    const path = cardRoutePath(TARGET);
    expect(path).toBe("/pipelines/cards/issue/native%3A3a81df64");
    renderAt(path);
    expect(
      await screen.findByRole("heading", { name: "page of Ship the card route" }, { timeout: 5000 }),
    ).toBeTruthy();
    expect(screen.queryByText("Signed-in home")).toBeNull();
    expect(screen.queryByText("Pipeline board")).toBeNull();
  });

  it("keeps /pipelines on the board", async () => {
    serve(true);
    renderAt("/pipelines");
    expect(await screen.findByRole("heading", { name: "Pipeline board" }, { timeout: 5000 })).toBeTruthy();
  });

  it("says the feature is unavailable when the server has no native tracker", async () => {
    serve(false);
    renderAt(cardRoutePath(TARGET));
    expect(
      await screen.findByText(
        "The pipeline board sits on the native kanban tracker, which isn't wired on this server.",
        undefined,
        { timeout: 5000 },
      ),
    ).toBeTruthy();
    expect(screen.getByRole("heading", { name: "Pipeline card" })).toBeTruthy();
    expect(screen.queryByText("Signed-in home")).toBeNull();
  });

  // A card link whose id segment holds %25 makes the page throw a URIError:
  // the router decodes the path once and the page decodes the id again. The top-level Switch reuses one boundary
  // instance for every route, so the crash must clear when the location
  // changes instead of following the user to the next page.
  describe("after a malformed card link crashed the page", () => {
    beforeEach(() => {
      vi.spyOn(console, "error").mockImplementation(() => undefined);
    });
    afterEach(() => {
      vi.restoreAllMocks();
    });

    async function crashOnMalformedLink() {
      serve(true);
      renderAt("/pipelines/cards/issue/%25");
      expect(await screen.findByText("Pipeline card view crashed", undefined, { timeout: 5000 })).toBeTruthy();
    }

    it("opens the next card link", async () => {
      await crashOnMalformedLink();
      await act(async () => {
        navigate(STUDIO_BASE + cardRoutePath(TARGET));
      });
      expect(
        await screen.findByRole("heading", { name: "page of Ship the card route" }, { timeout: 5000 }),
      ).toBeTruthy();
      expect(screen.queryByText("Pipeline card view crashed")).toBeNull();
    });

    it("opens the board", async () => {
      await crashOnMalformedLink();
      await act(async () => {
        navigate(STUDIO_BASE + "/pipelines");
      });
      expect(await screen.findByRole("heading", { name: "Pipeline board" }, { timeout: 5000 })).toBeTruthy();
      expect(screen.queryByText(/crashed/)).toBeNull();
    });
  });
});
