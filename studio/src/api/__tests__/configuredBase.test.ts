// @vitest-environment jsdom
import { expect, it, vi } from "vitest";

it("scopes typed writes to the configured API without stamping external writes", async () => {
  vi.stubEnv("VITE_API_URL", "/prefix/api");
  try {
    const { apiRequest, recordSessionIdentity, publishExplicitTeam } = await import("../client");
    const { disableMyToken } = await import("../pats");
    recordSessionIdentity({ account: "alice", lineage: "root" });
    publishExplicitTeam("one");
    const calls: { path: string; headers: Headers }[] = [];
    vi.stubGlobal("fetch", async (path: string, init: RequestInit) => {
      calls.push({ path, headers: new Headers(init.headers) });
      return Response.json({});
    });
    await disableMyToken("old");
    await apiRequest("https://external.invalid/api/item", { method: "POST" });
    expect(calls[0]?.path).toBe("/prefix/api/me/tokens/old/disable");
    const headers = calls[0]?.headers;
    expect(headers?.get("X-Iterion-Expected-Actor")).toBe("alice");
    expect(headers?.get("X-Iterion-Expected-Lineage")).toBe("root");
    expect(headers?.get("X-Iterion-Team")).toBe("one");
    expect(headers?.get("Idempotency-Key")).toMatch(/^[a-f0-9]{32}$/);
    for (const name of ["X-Iterion-Expected-Actor", "X-Iterion-Expected-Lineage", "X-Iterion-Team", "Idempotency-Key"]) {
      expect(calls[1]?.headers.has(name)).toBe(false);
    }
  } finally {
    vi.unstubAllEnvs();
    vi.unstubAllGlobals();
  }
});
