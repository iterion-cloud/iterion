// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { useServerInfoStore } from "@/store/serverInfo";
import type { ServerInfo } from "@/api/types";
import IdentityProvidersPage from "./IdentityProvidersPage";

const auth = { user: { id: "root", is_super_admin: true } };
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => auth, useMaybeAuth: () => auth }));
vi.mock("./AdminNav", () => ({ default: () => null }));

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("shows each configured provider over its own trust route", async () => {
  const trust = { key: "platform:sso", idp_satisfies_mfa: false, required_amr: [], issuer_family: "", effective_family: "generic",
    state: "off", refused: false, armed: true, revision: 0, epoch: 0, issuer: "", jwks_uri: "", warnings: [] };
  const paths: string[] = [];
  vi.stubGlobal("fetch", vi.fn(async (path: string) => {
    paths.push(path);
    return Response.json(path.endsWith("/trust") ? { ...trust, refused: path.includes("google") }
      : { providers: [{ provider: "google", display_name: "Google", trust }, { provider: "sso", display_name: "Corp", trust }] });
  }));
  useServerInfoStore.setState({ info: { mode: "cloud" } as ServerInfo });
  render(<QueryClientProvider client={new QueryClient()}><IdentityProvidersPage /></QueryClientProvider>);
  expect(await screen.findByLabelText("Trust Corp's second factor")).toBeTruthy();
  expect(screen.queryByLabelText("Trust Google's second factor")).toBeNull();
  expect(paths.sort()).toEqual(["/api/admin/sso/providers", "/api/admin/sso/providers/google/trust", "/api/admin/sso/providers/sso/trust"]);
});
