import { createHash, randomBytes } from "node:crypto";
import { once } from "node:events";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { expect, request, type Page } from "@playwright/test";
import { test, type Server } from "./fixture";

const devices = "/api/me/agora/devices";
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true });

// What an Agora client keeps for itself, and the page it opens.
function client(server: Server, query: Record<string, string> = {}) {
  const verifier = randomBytes(32).toString("base64url");
  const challenge = createHash("sha256").update(verifier).digest("base64url");
  const search = new URLSearchParams({ code_challenge: challenge, code_challenge_method: "S256", label: "laptop", ...query });
  return { verifier, page: server.origin + "/agora-auth?" + search.toString() };
}

async function login(page: Page, server: Server) {
  await page.locator("#email").fill("member@example.test");
  await page.locator("#password").fill(server.password);
  await button(page, "Sign in").click();
  await page.locator("#password").waitFor({ state: "hidden" });
}

// A client on another machine: it shares no cookie with the browser.
async function elsewhere(server: Server) {
  const http = await request.newContext({ baseURL: server.origin, maxRedirects: 0 });
  const status = async (path: string, token: string) =>
    (await http.get(path, { headers: { Authorization: "Bearer " + token } })).status();
  const exchange = (code: string, verifier: string) =>
    http.post("/api/auth/agora/exchange", { data: { code, code_verifier: verifier } });
  return { status, exchange, close: () => http.dispose() };
}

async function enable(page: Page, server: Server) {
  const me = await (await page.request.get(server.origin + "/api/auth/me")).json();
  await page.goto(server.origin + "/studio/orgs/" + me.active_org_id + "?tab=governance");
  const box = page.getByRole("checkbox", { name: "Enable Agora for this organisation" });
  expect(await box.isChecked()).toBe(false);
  const [saved] = await Promise.all([
    page.waitForResponse(r => r.request().method() === "PATCH" && r.url().includes(me.active_org_id)),
    box.click(),
  ]);
  expect(saved.status()).toBe(200);
  await expect(box).toBeChecked();
}

test("a person approves a device on screen, sees it used, then revokes it", async ({ server, page }) => {
  const http = await elsewhere(server);
  await page.goto(server.origin + "/studio/login");
  await login(page, server);

  const agora = client(server);
  await page.goto(agora.page);
  await page.getByText("Agora is not enabled for any of your organisations.", { exact: false }).waitFor();
  await enable(page, server);

  await page.goto(agora.page);
  await page.getByRole("heading", { name: "Approve an Agora device", exact: true }).waitFor();
  expect(await page.getByLabel("Device name").inputValue()).toBe("laptop");
  await button(page, "Approve").click();
  await page.getByText("Paste this code into the Agora client you started.", { exact: false }).waitFor();
  const code = (await page.locator(".font-mono span").first().textContent()) ?? "";

  const traded = await http.exchange(code, agora.verifier);
  expect(traded.status()).toBe(201);
  const { token } = await traded.json();
  expect((await http.exchange(code, agora.verifier)).status()).toBe(401);
  expect(await http.status("/api/agora/versions", token)).toBe(200);
  expect(await http.status("/api/auth/me", token)).toBe(401);

  await page.goto(server.origin + "/studio/account");
  await page.getByRole("tab", { name: "Access tokens", exact: true }).click();
  const row = page.getByRole("table", { name: "Agora devices" }).getByRole("row").filter({ hasText: "laptop" });
  await row.getByText("active", { exact: true }).waitFor();
  expect(await row.getByText("never", { exact: true }).count()).toBe(0);

  await button(page, "Revoke laptop").click();
  const [revoked] = await Promise.all([
    page.waitForResponse(r => r.request().method() === "DELETE" && r.url().includes(devices)),
    page.getByRole("dialog").getByRole("button", { name: "Revoke", exact: true }).click(),
  ]);
  expect(revoked.status()).toBe(204);
  await page.getByText("No devices yet.", { exact: false }).waitFor();
  expect(await http.status("/api/agora/versions", token)).toBe(401);
  await http.close();
});

test("a signed-out person comes back to the approval, and the client's listener gets the code", async ({ server, page }) => {
  const calls: URL[] = [];
  const listener = createServer((r, w) => {
    calls.push(new URL(r.url!, "http://127.0.0.1"));
    w.end("done");
  }).listen(0, "127.0.0.1");
  await once(listener, "listening");
  const back = "http://127.0.0.1:" + (listener.address() as AddressInfo).port;
  await page.context().route(back + "/**", route => route.continue());
  const http = await elsewhere(server);
  try {
    await page.goto(server.origin + "/studio/login");
    await login(page, server);
    await enable(page, server);
    await page.context().clearCookies();

    // The client's address may carry a query. What looks like an answer in it goes.
    const answered = back + "/callback?tab=1&code=old&error=old";
    const agora = client(server, { redirect_uri: answered, state: "s-1" });
    await page.goto(agora.page);
    await login(page, server);
    await page.getByRole("heading", { name: "Approve an Agora device", exact: true }).waitFor();
    await button(page, "Approve").click();
    await page.waitForURL(back + "/callback?**");
    const answer = calls.find(u => u.pathname === "/callback")!.searchParams;
    expect([...answer.keys()]).toEqual(["tab", "code", "state"]);
    expect(answer.get("state")).toBe("s-1");
    expect((await http.exchange(answer.get("code")!, agora.verifier)).status()).toBe(201);

    calls.length = 0;
    await page.goto(client(server, { redirect_uri: answered, state: "s-2" }).page);
    await button(page, "Cancel").click();
    await page.waitForURL(back + "/callback?**");
    const refusal = calls.find(u => u.pathname === "/callback")!.searchParams;
    expect(refusal.toString()).toBe("tab=1&error=access_denied&state=s-2");
  } finally {
    await http.close();
    listener.close();
  }
});
