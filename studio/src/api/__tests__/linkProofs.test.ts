// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { recordSessionIdentity } from "../client";
import { linkProofURL } from "../linkProofs";

const need = { purpose: "provider_act", target: "org:ox/oidc-p", link_id: "link:1", provider: "oidc-p", by: "ask", as_platform: true };
let url: string | undefined;
const sent: unknown[] = [];

beforeEach(() => {
  sent.length = 0;
  recordSessionIdentity({ account: "alice", lineage: "first" });
  vi.stubGlobal("fetch", vi.fn(async (path: string, init?: RequestInit) => {
    sent.push([init?.method, path, JSON.parse(init?.body as string)]);
    return Response.json({ authorize_url: url });
  }));
});
afterEach(() => vi.unstubAllGlobals());

it("asks for the named link's proof and the page to return to", async () => {
  url = "https://idp.example/authorize?state=s";
  await expect(linkProofURL(need, "/studio/account?tab=security")).resolves.toBe(url);
  expect(sent).toEqual([["POST", "/api/me/mfa/link-proofs", {
    purpose: "provider_act", target: "org:ox/oidc-p", link_id: "link:1", as_platform: true, next: "/studio/account?tab=security",
  }]]);
});

it.each([undefined, "javascript:alert(1)", "https://user:pass@idp.example/"])("goes nowhere on %s", async (answer) => {
  url = answer;
  await expect(linkProofURL(need, "/studio")).rejects.toThrow();
});
