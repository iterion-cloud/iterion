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
  default: ({ card, presentation }: { card: PipelineBoardCard; presentation: string }) => {
    if (card.run_id === "crash/here") throw new Error("Details failed");
    return <h1>{presentation} of {card.title}</h1>;
  },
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
function runCard(run_id: string) {
  return normalizePipelineBoardCard({
    id: `run:${run_id}`, kind: "run", column_id: "in_progress", title: run_id, run_id,
  });
}

function serve(nativeTracker: boolean, runs: string[] = []) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: string | URL | Request) => {
      const path = String(input).split("?")[0] ?? "";
      const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
      if (path === "/api/server/info") {
        return json({ auth_required: false, mode: "local", native_tracker_enabled: nativeTracker });
      }
      if (path === "/api/v1/pipeline-board") {
        return json({ columns: [], cards: [OTHER_WIRE, TARGET_WIRE, ...runs.map(runCard)], concurrency: {} });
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

  it("opens a run whose id ends in a literal percent", async () => {
    serve(true, ["nightly-50%"]);
    const path = cardRoutePath(runCard("nightly-50%"));
    expect(path).toBe("/pipelines/cards/run/nightly-50%25");
    renderAt(path + "/?tab=run#details");
    expect(await screen.findByRole("heading", { name: "page of nightly-50%" }, { timeout: 5000 })).toBeTruthy();
  });

  it("distinguishes a slash from the literal text %2F even on in-place navigation", async () => {
    serve(true, ["a/b", "a%2Fb"]);
    const slash = cardRoutePath(runCard("a/b"));
    const literal = cardRoutePath(runCard("a%2Fb"));
    expect(slash).toBe("/pipelines/cards/run/a%2Fb");
    expect(literal).toBe("/pipelines/cards/run/a%252Fb");
    renderAt(slash);
    expect(await screen.findByRole("heading", { name: "page of a/b" }, { timeout: 5000 })).toBeTruthy();
    await act(async () => navigate(STUDIO_BASE + literal));
    expect(await screen.findByRole("heading", { name: "page of a%2Fb" }, { timeout: 5000 })).toBeTruthy();
  });

  it("reports an invalid escape without crashing", async () => {
    serve(true);
    renderAt("/pipelines/cards/run/%ZZ");
    expect(await screen.findByText("Invalid card link", undefined, { timeout: 5000 })).toBeTruthy();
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

  describe("after the details panel crashed", () => {
    beforeEach(() => {
      vi.spyOn(console, "error").mockImplementation(() => undefined);
    });
    afterEach(() => {
      vi.restoreAllMocks();
    });

    async function crashOnDetails() {
      serve(true, ["crash/here", "crash%2Fhere"]);
      renderAt(cardRoutePath(runCard("crash/here")));
      expect(await screen.findByText("Pipeline card view crashed", undefined, { timeout: 5000 })).toBeTruthy();
    }

    it("opens the next card even if wouter gives both paths the same location", async () => {
      await crashOnDetails();
      await act(async () => {
        navigate(STUDIO_BASE + cardRoutePath(runCard("crash%2Fhere")));
      });
      expect(
        await screen.findByRole("heading", { name: "page of crash%2Fhere" }, { timeout: 5000 }),
      ).toBeTruthy();
      expect(screen.queryByText("Pipeline card view crashed")).toBeNull();
    });

    it("opens the board", async () => {
      await crashOnDetails();
      await act(async () => {
        navigate(STUDIO_BASE + "/pipelines");
      });
      expect(await screen.findByRole("heading", { name: "Pipeline board" }, { timeout: 5000 })).toBeTruthy();
      expect(screen.queryByText(/crashed/)).toBeNull();
    });
  });
});
