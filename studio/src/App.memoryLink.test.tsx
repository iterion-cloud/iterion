// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import App from "@/App";
import { useServerInfoStore } from "@/store/serverInfo";

vi.mock("@/hooks/useDesktop", () => ({ useDesktop: () => ({ ready: true, isDesktop: false }) }));
vi.mock("@/components/shared/AppShell", () => ({ default: () => <div>Operator shell</div> }));
vi.mock("@/views/ConfigEditorShell", () => ({ default: () => <div>Configuration shell</div> }));
vi.mock("@/views/VigiePortal", () => ({ default: () => <div>Configuration shell</div> }));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it.each([
  ["config_editor", "current"], ["config_editor", "listed"], ["config_curator", "listed"],
  ["config_editor", "standalone"], ["config_curator", "standalone"],
  ["config_editor", "empty"], ["config_curator", "empty"], ["viewer", "empty"],
] as const)("opens only the linked reader with %s in the active team (org tree: %s)", async (role, tree) => {
  const target = tree === "current" ? "b" : "a";
  const reads: string[] = [];
  vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
    if (url === "/api/server/info") return Response.json({ auth_required: true, mode: "cloud" });
    if (url === "/api/auth/me") return Response.json({
      user: { id: "reader", status: "active", email: "reader@example.org" },
      active_team_id: "b", active_org_id: tree === "empty" ? null : "example", active_role: role,
      orgs: tree === "empty" ? [] : [{ org_id: "example", org_name: "Example", org_role: "member", teams: [
        ...(tree === "listed" ? [{ team_id: "a", team_name: "Team A", role: "viewer" }] : []),
        { team_id: "b", team_name: "Team B", role },
      ] }],
    });
    if (String(url).startsWith("/api/memory/doc?")) {
      reads.push(new Headers(init?.headers).get("X-Iterion-Team") ?? "");
      return new Response("Shared document");
    }
    return Response.json({});
  }));
  useServerInfoStore.setState({ info: null, loading: false, error: null });
  window.history.replaceState({}, "", `/studio/teams/${target}/memory/notes/index.md`);
  render(<QueryClientProvider client={new QueryClient()}><App /></QueryClientProvider>);
  await screen.findByText("Shared document");
  expect(reads).toEqual([target]);
  expect(screen.queryByText("Operator shell")).toBeNull();
  expect(screen.queryByText("Configuration shell")).toBeNull();
});
