import { expect, type Page, type Request, type Response } from "@playwright/test";
import { independentPage, test, type Server } from "./fixture";

const inventory = "/api/me/mfa";
const begin = inventory + "/totp/begin";
const finish = inventory + "/totp/finish";
const verify = "/api/auth/mfa/verify";
const security = "/studio/account?tab=security";
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true });
const onPath = (path: string) => (r: Response) => new URL(r.url()).pathname === path;

async function submit(page: Page, label: string, path: string, status = 200) {
  const [response] = await Promise.all([page.waitForResponse(onPath(path)), button(page, label).click()]);
  if (response.status() !== status) throw new Error("HTTP status " + response.status());
  return response;
}

async function credentials(page: Page, password: string, account = "member", status = 200) {
  await page.locator("#email").fill(account + "@example.test");
  await page.locator("#password").fill(password);
  const response = await submit(page, "Sign in", "/api/auth/login", status);
  if (status === 200) await page.locator("#password").waitFor({ state: "hidden" });
  return response;
}

async function login(page: Page, server: Server, status = 200) {
  await page.goto(server.origin + "/studio/login");
  return credentials(page, server.password, "member", status);
}

async function profile(page: Page, server: Server, restricted = false, account = "member") {
  const me = await page.request.get(server.origin + "/api/auth/me");
  expect(me.status()).toBe(200);
  const user = await me.json();
  expect(user.user.email === account + "@example.test" && !!user.session_lineage).toBe(true);
  expect(!!user.restricted).toBe(restricted);
  return user;
}

async function openSecurity(page: Page, server: Server) {
  await page.goto(server.origin + security);
  await page.getByRole("heading", { name: "Security", exact: true }).waitFor();
  await button(page, "Add authenticator").waitFor();
}

async function setup(page: Page, server: Server) {
  const response = await submit(page, "Add authenticator", begin);
  const enrollment = await response.json();
  await page.getByLabel("Authenticator setup QR code").waitFor();
  await page.getByText("Enter a setup key manually").click();
  const key = await page.locator("details code").textContent();
  expect(!!key && new URL(enrollment.uri).searchParams.get("secret") === key).toBe(true);
  if (enrollment.transport_warning) await page.getByText(enrollment.transport_warning).waitFor();
  await page.locator("#totp-confirmation").fill(await server.command("code", { uri: enrollment.uri }));
  return enrollment.uri as string;
}

async function save(page: Page, result: Response) {
  const data = await result.json();
  const dialog = page.getByRole("dialog", { name: "Save your recovery codes" });
  await dialog.waitFor();
  const codes = await dialog.locator("li").allTextContents();
  expect(codes.length === 10 && codes.every((code, index) => code === data.codes?.[index])).toBe(true);
  if (data.transport_warning) await dialog.getByText(data.transport_warning).waitFor();
  if (data.legacy) await dialog.getByText(/legacy/i).waitFor();
  await button(page, "I saved my codes").click();
  await dialog.waitFor({ state: "hidden" });
  return codes[0]!;
}

async function enroll(page: Page, server: Server) {
  await server.command("arm");
  await login(page, server);
  await openSecurity(page, server);
  const uri = await setup(page, server);
  const first = await save(page, await submit(page, "Verify and add", finish));
  return { uri, first };
}

async function challenge(page: Page, server: Server) {
  const response = await login(page, server, 403);
  const data = await response.json();
  expect(data.error_code === "mfa_required" && !!data.challenge?.ticket && !data.access_token).toBe(true);
  expect((await page.request.get(server.origin + inventory)).status()).toBe(401);
  await page.getByText("Verify your sign-in", { exact: true }).waitFor();
  const exposed = await page.evaluate(ticket => [location.href, JSON.stringify(localStorage),
    JSON.stringify(sessionStorage)].some(item => item.includes(ticket)), data.challenge.ticket);
  expect(exposed).toBe(false);
}

async function answer(page: Page, proof: string, recovery = false, status = 200) {
  const choice = page.getByLabel("Verification method");
  if (await choice.isVisible()) {
    const option = choice.getByRole("option", { name: recovery ? "Recovery code" : /^Authenticator/ }).first();
    await choice.selectOption({ value: (await option.getAttribute("value"))! });
  }
  await page.getByLabel(recovery ? "One-time recovery code" : "Authenticator code").fill(proof);
  const result = await submit(page, "Verify", verify, status);
  if (status === 200) await page.getByText("Verify your sign-in", { exact: true }).waitFor({ state: "hidden" });
  else await page.getByText(/invalid or expired proof/i).waitFor();
  return result;
}

test("dormant account", async ({ server, page }) => {
  await login(page, server);
  await openSecurity(page, server);
  expect((await page.request.get(server.origin + inventory)).status()).toBe(200);
  const refusal = await submit(page, "Add authenticator", begin, 403);
  expect((await refusal.json()).error_code === "mfa_not_armed").toBe(true);
  await page.getByText(/not enabled setup/).waitFor();
});

test("enrollment replaces the current root and revokes another lineage", async ({ server, page, browser }) => {
  await server.command("arm");
  const other = await independentPage(browser, server);
  try {
    await login(other, server);
    await login(page, server);
    const before = await profile(page, server);
    await openSecurity(page, server);
    const uri = await setup(page, server);
    await page.locator("#totp-confirmation").fill(await server.command("invalid", { uri }));
    await submit(page, "Verify and add", finish, 401);
    await page.getByText(/code is invalid or expired/).waitFor();
    await page.locator("#totp-confirmation").fill(await server.command("code", { uri }));
    await save(page, await submit(page, "Verify and add", finish));
    expect((await profile(page, server)).session_lineage !== before.session_lineage).toBe(true);
    expect((await other.request.get(server.origin + inventory)).status()).toBe(401);
    await page.reload();
    await button(page, "Regenerate recovery codes").waitFor();
    expect(await button(page, "I saved my codes").count()).toBe(0);
  } finally { await other.close(); }
});

test("invalid proof is counted once, cancellation and expiry require a restart", async ({ server, page, browser }) => {
  await server.command("advance", { seconds: -60 });
  const { uri } = await enroll(page, server);
  const fresh = await independentPage(browser, server);
  try {
    await challenge(fresh, server);
    const calls: string[] = [];
    fresh.on("request", r => {
      const path = new URL(r.url()).pathname;
      if ([verify, "/api/auth/refresh", "/api/auth/logout"].includes(path)) calls.push(path);
    });
    await answer(fresh, await server.command("invalid", { uri }), false, 401);
    expect(calls).toEqual([verify]);
    await button(fresh, "Cancel").click();
    await fresh.locator("#email").waitFor();
    await challenge(fresh, server);
    await server.command("advance", { seconds: 301 });
    await answer(fresh, await server.command("code", { uri }), false, 401);
    await button(fresh, "Cancel").click();
    // Restore the clock after the expiry check, one interval beyond enrollment.
    await server.command("advance", { seconds: -271 });
    await challenge(fresh, server);
    await answer(fresh, await server.command("code", { uri }));
    await openSecurity(fresh, server);
    await profile(fresh, server);
  } finally { await fresh.close(); }
});

test("only the new recovery batch works and every code is consumed once", async ({ server, page, browser }) => {
  const { first } = await enroll(page, server);
  await button(page, "Regenerate recovery codes").click();
  const next = await save(page, await submit(page, "Regenerate", inventory + "/recovery"));
  const fresh = await independentPage(browser, server);
  try {
    await challenge(fresh, server);
    await answer(fresh, first, true, 401);
    await answer(fresh, next, true);
    await profile(fresh, server);
    await fresh.context().clearCookies();
    await challenge(fresh, server);
    await answer(fresh, next, true, 401);
    expect((await fresh.request.get(server.origin + inventory)).status()).toBe(401);
  } finally { await fresh.close(); }
});

for (const role of ["teamless", "config_editor", "config_curator"] as const) {
  test("account security remains available for " + role, async ({ server, page }) => {
    await server.command(role);
    await server.command("arm");
    await login(page, server);
    const me = await profile(page, server);
    expect(role === "teamless" ? !me.active_team_id : me.active_role === role).toBe(true);
    await openSecurity(page, server);
    await page.getByRole("heading", { name: "Account security" }).waitFor();
    await setup(page, server);
    await button(page, "Cancel").click();
    await button(page, "Add authenticator").waitFor();
  });
}

async function startSSO(page: Page, server: Server) {
  await page.goto(server.origin + "/login?next=" + encodeURIComponent(security));
  const [callback] = await Promise.all([
    page.waitForResponse(onPath("/api/auth/oidc/testsso/callback")),
    button(page, "Continue with Test SSO").click(),
  ]);
  return callback;
}

test("SSO state expires before callback, a fresh flow reaches the local destination", async ({ server, page }) => {
  await server.command("link");
  await server.command("arm");
  await server.command("expireSSO");
  await startSSO(page, server);
  await page.getByText(/sign-in took too long/).waitFor();
  expect((await page.request.get(server.origin + inventory)).status()).toBe(401);
  await startSSO(page, server);
  await page.getByRole("heading", { name: "Security", exact: true }).waitFor();
  await profile(page, server);
});

for (const scope of ["global", "organization"]) {
  test(scope + " SSO challenge survives the browser callback and keeps only its local destination", async ({ server, page, browser }) => {
    await server.command("link");
    await server.command("advance", { seconds: -60 });
    const { uri } = await enroll(page, server);
    await server.command("advance", { seconds: 30 });
    const fresh = await independentPage(browser, server);
    try {
      const target = scope === "organization" ? await server.command("orgSSO") : undefined;
      const callback = await startSSO(fresh, server);
      expect(callback.status()).toBe(200);
      expect(callback.headers()["cache-control"] === "no-store").toBe(true);
      await fresh.getByText("Verify your sign-in", { exact: true }).waitFor();
      expect((await fresh.request.get(server.origin + inventory)).status()).toBe(401);
      expect(new URL(fresh.url()).pathname === "/login").toBe(true);
      expect(await fresh.evaluate(() => [location.href, JSON.stringify(localStorage), JSON.stringify(sessionStorage)]
        .every(item => !/ticket|challenge|factor_id|[?&](state|code)=/i.test(item)))).toBe(true);
      expect(await button(fresh, "Restart sign-in").count()).toBe(0);
      if (await fresh.getByLabel("Account password").isVisible()) {
        await fresh.getByLabel("Account password").fill(server.password);
        await submit(fresh, "Verify", verify, 403);
      }
      await answer(fresh, await server.command("code", { uri }));
      await fresh.getByRole("heading", { name: "Security", exact: true }).waitFor();
      const me = await profile(fresh, server);
      if (scope === "organization") expect(!!target && me.active_team_id === target).toBe(true);
    } finally { await fresh.close(); }
  });
}

async function manager(page: Page, server: Server, armed: boolean) {
  if (armed) await server.command("arm");
  await page.goto(server.origin + "/login");
  await credentials(page, server.adminPassword, "manager");
  await page.goto(server.origin + "/studio/admin/users");
  const row = page.getByRole("row").filter({ hasText: "member@example.test" });
  await row.waitFor();
  return row;
}

async function reset(page: Page, armed: boolean) {
  const row = page.getByRole("row").filter({ hasText: "member@example.test" });
  await row.getByRole("button", { name: "Reset password", exact: true }).click();
  await page.getByText(armed ? /Protection was active/ : /Protection was inactive/).waitFor();
  const [response] = await Promise.all([
    page.waitForResponse(r => new URL(r.url()).pathname.endsWith("/reset-password")),
    button(page, "Confirm").click(),
  ]);
  expect(response.status()).toBe(200);
  const dialog = page.getByRole("dialog", { name: /Temporary password/ });
  const temporary = (await dialog.locator("code").textContent())!;
  expect(!!temporary && temporary === (await response.json()).temp_password).toBe(true);
  await button(page, "Dismiss").click();
  await page.reload();
  await row.waitFor();
  expect(await dialog.count()).toBe(0);
  return temporary;
}

test("dormant administrator reset presents the temporary password once", async ({ server, page }) => {
  await manager(page, server, false);
  await reset(page, false);
});

test("armed administrator reset of a disabled target preserves the disabled status", async ({ server, page }) => {
  const row = await manager(page, server, true);
  await row.getByRole("button", { name: "Disable", exact: true }).click();
  await button(page, "Confirm").click();
  const enable = row.getByRole("button", { name: "Re-enable", exact: true });
  await enable.waitFor();
  await reset(page, true);
  await enable.waitFor();
});

async function mailedReset(page: Page, server: Server, password: string, status = 200) {
  await page.goto(server.origin + "/auth/forgot-password");
  await page.locator("#forgot-email").fill("member@example.test");
  await submit(page, "Send reset link", "/api/auth/password/reset/request");
  const link = await server.command("mail");
  expect(new URL(link).origin === server.origin).toBe(true);
  await page.goto(link);
  await page.locator("#reset-password").fill(password);
  await page.locator("#reset-password-confirm").fill(password);
  return submit(page, "Reset password & sign in", "/api/auth/password/reset/confirm", status);
}

test("reset, forced rotation and mailed change lead to a restricted session", async ({ server, page, browser }) => {
  const row = await manager(page, server, true);
  const temporary = await reset(page, true);
  const owner = await independentPage(browser, server);
  try {
    const navigation: string[] = [];
    owner.on("framenavigated", frame => navigation.push(frame.url()));
    await owner.goto(server.origin + "/login");
    await credentials(owner, temporary, "member", 403);
    await owner.locator("#forced-new-password").fill(server.password + "a");
    await owner.locator("#forced-confirm-password").fill(server.password + "a");
    await submit(owner, "Set new password & sign in", "/api/auth/password/change");
    expect(navigation.every(url => !url.includes(temporary))).toBe(true);
    await profile(owner, server);
    await owner.context().clearCookies();
    await mailedReset(owner, server, server.password + "b");
    const restricted = owner.getByRole("heading", { name: "Restricted session" });
    await restricted.waitFor();
    await profile(owner, server, true);
    await owner.getByText("Recovery pending", { exact: true }).waitFor();
    const paths: string[] = [];
    owner.on("request", r => {
      const path = new URL(r.url()).pathname;
      if (path.startsWith("/api/")) paths.push(path);
    });
    for (const target of ["/cli-auth", await server.command("invite"), security]) {
      await owner.goto(new URL(target, server.origin).href);
      await restricted.waitFor();
      await button(owner, "Sign in again").waitFor();
    }
    expect(paths.every(path => ["/api/server/info", "/api/auth/me", "/api/me/mfa/policy"].includes(path))).toBe(true);
    await row.getByRole("button", { name: "Access & origin" }).click();
    await page.getByText("Recovery pending", { exact: true }).waitFor();
    await button(owner, "Sign in again").click();
    await owner.locator("#password").waitFor();
  } finally { await owner.close(); }
});

const changePassword = "/api/me/password";

async function typeChange(page: Page, server: Server) {
  await page.goto(server.origin + "/studio/account?tab=profile");
  await page.locator("#settings-current-password").fill(server.password);
  await page.locator("#settings-new-password").fill(server.password + "x");
  await page.locator("#settings-confirm-password").fill(server.password + "x");
}

test("an in-session password change carries the proven factor and requires it again at login", async ({ server, page }) => {
  await server.command("advance", { seconds: -60 });
  const { uri } = await enroll(page, server);
  await typeChange(page, server);
  const before = await profile(page, server);
  await submit(page, "Change password", changePassword);
  await page.getByText("Password updated.").waitFor();
  expect((await profile(page, server)).session_lineage !== before.session_lineage).toBe(true);
  await page.context().clearCookies();
  await page.goto(server.origin + "/login");
  await credentials(page, server.password + "x", "member", 403);
  await page.getByText("Verify your sign-in", { exact: true }).waitFor();
  await server.command("advance", { seconds: 30 });
  await answer(page, await server.command("code", { uri }));
  await profile(page, server);
});

for (const same of [true, false]) {
  test("lost replacement delivery, " + (same ? "same owner receipt" : "different owner refused"), async ({ server, page, playwright }) => {
    await server.command("sameTeam");
    await server.command("arm");
    await login(page, server);
    const before = await profile(page, server);
    await typeChange(page, server);

    // Relay exactly once through an independent cookie jar. A real request
    // commits and the connection then drops before any Set-Cookie is delivered.
    const relay = await playwright.request.newContext({ storageState: await page.context().storageState() });
    let delivered = false;
    let attempts = 0;
    let originalBody: string | null = null;
    let id: string | undefined;
    let exact = false;
    await page.route("**" + changePassword, async route => {
      const request = route.request();
      const headers = await request.allHeaders();
      if (++attempts === 1) {
        id = headers["idempotency-key"];
        originalBody = request.postData();
        const response = await relay.fetch(request, { maxRedirects: 0 });
        delivered = response.status() === 200 && !!response.headers()["set-cookie"];
        await route.abort("connectionreset");
      } else {
        exact = !!id && headers["idempotency-key"] === id && !!originalBody && request.postData() === originalBody &&
          headers["x-iterion-expected-actor"] === before.user.id &&
          !!headers["x-iterion-expected-lineage"] && headers["x-iterion-expected-lineage"] !== before.session_lineage;
        await route.continue();
      }
    });
    try {
      await button(page, "Change password").click();
      await page.getByText("Result unknown", { exact: true }).waitFor();
      expect(delivered).toBe(true);
      expect((await page.request.get(server.origin + inventory)).status()).toBe(401);
      expect(await button(page, "Retry same request").count()).toBe(1);
      await button(page, "Retry same request").click();
      await page.getByText("Sign in to recover this result", { exact: true }).waitFor();
      expect(attempts).toBe(1);

      const [tab] = await Promise.all([
        page.context().waitForEvent("page"),
        page.getByRole("link", { name: "Sign in again in a new tab" }).click(),
      ]);
      const account = same ? "member" : "manager";
      await credentials(tab, same ? server.password + "x" : server.adminPassword, account);
      const signedIn = await profile(tab, server, false, account);
      expect(signedIn.active_team_id === before.active_team_id).toBe(true);
      expect(attempts).toBe(1);
      if (same) {
        const response = await submit(page, "Retry same request", changePassword);
        const receipt = await response.json();
        expect(exact && receipt.done === true && receipt.act_id === id).toBe(true);
        expect(!response.headers()["set-cookie"] && !receipt.access_token && !receipt.codes).toBe(true);
        await page.getByText(/Password changed. Sign in with your new password/).waitFor();
      } else {
        await button(page, "Retry same request").click();
        await button(page, "Retry same request").waitFor({ state: "hidden" });
        await page.waitForLoadState("networkidle");
      }
      expect(attempts).toBe(same ? 2 : 1);
      expect((await profile(tab, server, false, account)).session_lineage === signedIn.session_lineage).toBe(true);
    } finally { await relay.dispose(); }
  });
}

test("another account on the same team cannot inherit a 401 replay", async ({ server, page, context }) => {
  await server.command("sameTeam");
  await server.command("arm");
  await login(page, server);
  await openSecurity(page, server);
  const original = await profile(page, server);
  let dispatches = 0;
  let release!: () => void;
  let observe!: (status: number) => void;
  const hold = new Promise<void>(resolve => { release = resolve; });
  const refused = new Promise<number>(resolve => { observe = resolve; });
  await page.route("**" + begin, async route => {
    if (++dispatches > 1) return route.continue();
    const response = await route.fetch({ maxRedirects: 0 });
    observe(response.status());
    await hold;
    await route.fulfill({ response });
  });
  // The client may abort a now-stale request before Chromium delivers
  // its response. In either case wait for the real request to finish and
  // require the server's 401 above the delivery barrier.
  const settled = new Promise<void>(resolve => {
    const done = (request: Request) => {
      if (new URL(request.url()).pathname === begin) resolve();
    };
    page.on("requestfinished", done);
    page.on("requestfailed", done);
  });
  await server.command("revoke");
  await button(page, "Add authenticator").click();
  const tab = await context.newPage();
  try {
    expect(await refused).toBe(401);
    await tab.goto(server.origin + "/login?reauth=1");
    await credentials(tab, server.adminPassword, "manager");
    const switched = await profile(tab, server, false, "manager");
    expect(switched.active_team_id === original.active_team_id && switched.user.id !== original.user.id).toBe(true);
  } finally { release(); }
  await settled;
  await page.waitForLoadState("networkidle");
  await profile(tab, server, false, "manager");
  expect(dispatches).toBe(1);
  expect(await page.locator("#totp-confirmation").count()).toBe(0);
});

test("intermediate removal keeps the root, last removal replaces it", async ({ server, page }) => {
  await enroll(page, server);
  const root = (await profile(page, server)).session_lineage;
  for (const [label, final] of [[/^Remove Recovery codes$/, false], [/^Remove Authenticator/, true]] as const) {
    await page.getByRole("button", { name: label }).click();
    const [response] = await Promise.all([
      page.waitForResponse(r => new URL(r.url()).pathname.startsWith(inventory + "/factors/")),
      button(page, "Remove").click(),
    ]);
    expect(response.status()).toBe(200);
    await page.getByRole("button", { name: label }).waitFor({ state: "hidden" });
    expect((await profile(page, server)).session_lineage !== root).toBe(final);
  }
  await page.reload();
  await button(page, "Add authenticator").waitFor();
  const response = await page.request.get(server.origin + inventory);
  expect((await response.json()).factors.length).toBe(0);
});

test("sign-out invalidates both tabs after enrollment and allows a new sign-in", async ({ server, page, context }) => {
  await server.command("advance", { seconds: -60 });
  const { uri } = await enroll(page, server);
  const root = (await profile(page, server)).session_lineage;
  const tab = await context.newPage();
  await openSecurity(tab, server);
  await page.getByRole("button", { name: /^Account menu/ }).first().click();
  await submit(page, "Sign out", "/api/auth/logout", 204);
  await tab.reload();
  await tab.locator("#email").waitFor();
  expect((await page.request.get(server.origin + inventory)).status()).toBe(401);
  await server.command("advance", { seconds: 30 });
  await challenge(tab, server);
  await answer(tab, await server.command("code", { uri }));
  expect((await profile(tab, server)).session_lineage !== root).toBe(true);
  await openSecurity(page, server);
  await button(page, "Regenerate recovery codes").waitFor();
});

test("mailed password change commits before second-factor verification", async ({ server, page, browser }) => {
  await server.command("advance", { seconds: -60 });
  const { uri } = await enroll(page, server);
  const fresh = await independentPage(browser, server);
  try {
    await mailedReset(fresh, server, server.password + "m", 403);
    await fresh.getByText(/new password is in effect/).waitFor();
    expect((await fresh.request.get(server.origin + inventory)).status()).toBe(401);
    expect((await page.request.get(server.origin + inventory)).status()).toBe(401);
    await server.command("advance", { seconds: 30 });
    await answer(fresh, await server.command("code", {uri}));
    await profile(fresh, server);
  } finally { await fresh.close(); }
});

test("accepting an invitation waits for the challenge and revisiting finds the same team", async ({ server, page, browser }) => {
  const invitation = await server.command("invite");
  await server.command("advance", { seconds: -60 });
  const { uri } = await enroll(page, server);
  const fresh = await independentPage(browser, server);
  try {
    let count = 0;
    const accept = "/api/auth/invitations/accept";
    fresh.on("request", r => { if (new URL(r.url()).pathname === accept) count++; });
    const next = new URL(invitation);
    await fresh.goto(server.origin + "/login?next=" + encodeURIComponent(next.pathname + next.search));
    await credentials(fresh, server.password, "member", 403);
    await fresh.getByText("Verify your sign-in", { exact: true }).waitFor();
    expect(count).toBe(0);
    await server.command("advance", { seconds: 30 });
    await answer(fresh, await server.command("code", {uri}));
    const [accepted] = await Promise.all([
      fresh.waitForResponse(onPath(accept)),
      fresh.getByRole("button", { name: /^Join / }).click(),
    ]);
    expect(accepted.status()).toBe(200);
    await fresh.waitForURL(url => url.pathname.startsWith("/studio/teams/"));
    const team = (await profile(fresh, server)).active_team_id;
    expect(!!team && count === 1).toBe(true);
    const [consumed] = await Promise.all([fresh.waitForResponse(onPath(accept)), fresh.goto(invitation)]);
    expect(consumed.status()).toBe(409);
    await fresh.waitForURL(url => url.pathname.startsWith("/studio/teams/"));
    expect((await profile(fresh, server)).active_team_id === team).toBe(true);
  } finally { await fresh.close(); }
});

test("restricted reauthentication, followed by administrator-assisted recovery", async ({ server, page, browser }) => {
  // Start after the initial rotation so this scenario, including re-entry,
  // remains inside the real shared password route budget.
  await server.command("arm");
  await server.command("rotate");
  await mailedReset(page, server, server.password + "b");
  await button(page, "Sign in again").click();
  await credentials(page, server.password + "b");
  await page.getByRole("heading", { name: "Restricted session" }).waitFor();
  await profile(page, server, true);
  const admin = await independentPage(browser, server);
  try {
    await manager(admin, server, false);
    const temporary = await reset(admin, true);
    expect((await page.request.get(server.origin + "/api/auth/me")).status()).toBe(401);
    await page.goto(server.origin + "/auth/password/change");
    await page.locator("#forced-email").fill("member@example.test");
    await page.locator("#forced-current-password").fill(temporary);
    await page.locator("#forced-new-password").fill(server.password + "c");
    await page.locator("#forced-confirm-password").fill(server.password + "c");
    await submit(page, "Set new password & sign in", "/api/auth/password/change");
    await profile(page, server);
    await openSecurity(page, server);
  } finally { await admin.close(); }
});

test("linked proof after a mailed change keeps the local destination", async ({ server, page }) => {
  await server.command("link");
  await server.command("arm");
  await server.command("sticky");
  await mailedReset(page, server, server.password + "m", 403);
  await page.getByText(/new password is in effect/).waitFor();
  expect((await page.request.get(server.origin + inventory)).status()).toBe(401);
  await submit(page, "Continue in browser", verify);
  await page.waitForURL(url => url.pathname.startsWith("/studio"));
  await profile(page, server);
});

test("an older authenticator triggers a visible warning with its recovery codes", async ({ server, page }) => {
  await server.command("arm");
  await login(page, server);
  await openSecurity(page, server);
  const uri = await setup(page, server);
  await page.locator("#totp-confirmation").fill(await server.command("legacy", { uri }));
  const result = await submit(page, "Verify and add", finish);
  expect((await result.json()).legacy).toBe(true);
  await save(page, result);
});

test("the administrator no longer sees a usable reset or address after erasure", async ({ server, page }) => {
  const row = await manager(page, server, true);
  await reset(page, true);
  await server.command("erase");
  await page.reload();
  const erased = page.getByRole("row").filter({ hasText: /erased/i });
  await erased.waitFor();
  expect(await row.count()).toBe(0);
  expect(await erased.getByRole("button", { name: "Reset password" }).count()).toBe(0);
});

const stepVerify = "/api/me/mfa/step-up/verify";
const resume = "Submit same request";

async function enterAuthenticator(page: Page, server: Server, uri: string) {
  const dialog = page.getByRole("dialog", { name: /Fresh proof required/ });
  await dialog.waitFor();
  const method = dialog.getByLabel("Verification method");
  if (await method.isVisible()) {
    const option = method.getByRole("option", { name: /^Authenticator/ }).first();
    await method.selectOption({ value: (await option.getAttribute("value"))! });
  }
  await dialog.getByLabel("Authenticator code").fill(await server.command("code", { uri }));
}

test("timed proof replaces only its initiator and waits for explicit resumption", async ({ server, page, playwright }) => {
  await server.command("advance", { seconds: -30 });
  const { uri } = await enroll(page, server);
  await server.command("advance", { seconds: 30 });
  await server.command("enforce");
  await server.command("step");
  const before = await profile(page, server);
  const old = await playwright.request.newContext({ storageState: await page.context().storageState() });
  try {
    let sockets = 0;
    page.on("websocket", ws => { if (new URL(ws.url()).pathname === "/api/ws") sockets++; });
    await openSecurity(page, server);
    await expect.poll(() => sockets > 0).toBe(true);
    const sent: Request[] = [];
    page.on("request", r => { if (new URL(r.url()).pathname === begin) sent.push(r); });
    const refusal = await submit(page, "Add authenticator", begin, 403);
    const body = await refusal.json();
    expect(body.error_code === "step_up_required" && body.category === "account_security" &&
      body.maximum_age_seconds === 900 && body.scope.kind === "account" && !!body.challenge?.ticket).toBe(true);
    await enterAuthenticator(page, server, uri);
    const proof = await submit(page, "Verify", stepVerify);
    await button(page, resume).waitFor();
    expect(sent.length).toBe(1);
    expect((await old.get(server.origin + inventory)).status()).toBe(401);
    const after = await profile(page, server);
    expect(after.session_lineage !== before.session_lineage && after.session_lineage === (await proof.json()).session_lineage).toBe(true);
    await expect.poll(() => sockets > 1).toBe(true);
    const exposed = await page.evaluate(ticket => [location.href, JSON.stringify(history.state), JSON.stringify(localStorage),
      JSON.stringify(sessionStorage)].some(item => item?.includes(ticket)), body.challenge.ticket);
    expect(exposed).toBe(false);
    await submit(page, resume, begin);
    await page.getByLabel("Authenticator setup QR code").waitFor();
    expect(sent.length === 2 && sent[0]!.headers()["idempotency-key"] === body.act_id &&
      sent[1]!.headers()["idempotency-key"] === body.act_id &&
      sent[1]!.headers()["x-iterion-expected-lineage"] === after.session_lineage).toBe(true);
  } finally { await old.dispose(); }
});

for (const outcome of ["cancel", "reload", "changed actor", "lost reply", "lost body", "revoked"]) {
  test("interrupted step-up does not resend after " + outcome, async ({ server, page, context, playwright }) => {
    await server.command("arm");
    await login(page, server);
    await server.command("enforce");
    await server.command("step");
    await openSecurity(page, server);
    let writes = 0;
    page.on("request", r => { if (new URL(r.url()).pathname === begin) writes++; });
    await submit(page, "Add authenticator", begin, 403);
    const dialog = page.getByRole("dialog", { name: /Fresh proof required/ });
    await dialog.getByLabel("Account password").fill(server.password);
    if (outcome === "cancel") {
      await dialog.getByRole("button", { name: "Cancel" }).click();
      await dialog.waitFor({ state: "hidden" });
      await expect(button(page, "Add authenticator")).toBeFocused();
    } else if (outcome === "reload") {
      await page.reload();
      await button(page, "Add authenticator").waitFor();
    } else if (outcome === "lost reply" || outcome === "lost body") {
      const before = await profile(page, server);
      const relay = await playwright.request.newContext({ storageState: await context.storageState() });
      try {
        let committed = false;
        await page.route(server.origin + stepVerify, async route => {
          const response = await relay.fetch(route.request(), { maxRedirects: 0 });
          committed = response.status() === 200;
          if (outcome === "lost body") await route.fulfill({ response, body: "{" });
          else await route.abort();
        });
        await button(page, "Verify").click();
        await page.getByText("Verification not confirmed").waitFor();
        expect(committed).toBe(true);
        if (outcome === "lost body") {
          expect((await profile(page, server)).session_lineage !== before.session_lineage).toBe(true);
        } else {
          expect((await page.request.get(server.origin + inventory)).status()).toBe(401);
        }
      } finally { await relay.dispose(); }
    } else {
      if (outcome === "changed actor") {
        const tab = await context.newPage();
        await tab.goto(server.origin + "/login?reauth=1");
        await credentials(tab, server.adminPassword, "manager");
        await tab.close();
      } else {
        await server.command("revoke");
      }
      await submit(page, "Verify", stepVerify, outcome === "changed actor" ? 409 : 401);
      await page.getByText("Verification not confirmed").waitFor();
    }
    expect(writes).toBe(1);
    expect(await button(page, resume).count()).toBe(0);
  });
}

test("a late renewal from another tab cannot restore a signed-out root", async ({ server, page, context, playwright }) => {
  await server.command("arm");
  await login(page, server);
  await openSecurity(page, server);
  const tab = await context.newPage();
  let deliver!: () => void;
  const hold = new Promise<void>(resolve => { deliver = resolve; });
  // Removing the access cookie affects both tabs. A background read in
  // the first could otherwise renew before the second even loads. Leave
  // sign-out free to proceed and keep the context's origin check in place.
  await page.route(server.origin + "/api/**", async route => {
    if (route.request().method() === "GET") await hold;
    await route.fallback();
  });
  const refresh = server.origin + "/api/auth/refresh";
  let status: number | undefined;
  let setsCookie = false;
  let intercepted: Request | undefined;
  let delivered = false;
  tab.on("requestfinished", request => {
    if (request === intercepted) delivered = true;
  });
  // route.fetch shares cookies with the browser. Isolate the real reply
  // until after sign-out so the tab also receives Set-Cookie late.
  const relay = await playwright.request.newContext();
  try {
    await tab.route(refresh, async route => {
      intercepted = route.request();
      const response = await relay.fetch(intercepted, { maxRedirects: 0 });
      setsCookie = !!response.headers()["set-cookie"];
      status = response.status();
      await hold;
      await route.fulfill({ response });
    }, { times: 1 });
    try {
      // Expire only access. The real refresh cookie is path-bound.
      await context.clearCookies({ path: "/" });
      await tab.goto(server.origin + security);
      await expect.poll(() => status).toBeDefined();
      expect(status).toBe(200);
      expect(setsCookie).toBe(true);
      await page.getByRole("button", { name: /^Account menu/ }).first().click();
      await submit(page, "Sign out", "/api/auth/logout", 204);
    } finally { deliver(); }
    await expect.poll(() => delivered).toBe(true);
    await tab.waitForLoadState("networkidle");
    await tab.reload();
    await tab.locator("#email").waitFor();
    expect((await tab.request.get(server.origin + inventory)).status()).toBe(401);
  } finally { await relay.dispose(); }
});

const policyScreen = "/studio/admin/settings/mfa-policy";
const policyPath = "/api/admin/mfa/policy";

async function openPolicy(page: Page, server: Server) {
  const reading = page.waitForResponse(onPath(policyPath));
  await page.goto(server.origin + policyScreen);
  const response = await reading;
  expect(response.status()).toBe(200);
  expect(response.headers()["cache-control"] === "no-store").toBe(true);
  await page.getByLabel("team:viewer requirement").waitFor();
}

test("MFA policy edits require review and a competing revision must be reloaded", async ({ server, page, context }) => {
  expect((await page.request.get(server.origin + policyPath)).status()).toBe(401);
  await manager(page, server, true);
  await openPolicy(page, server);
  const other = await context.newPage();
  try {
    await openPolicy(other, server);
    await other.getByLabel("team:member requirement").selectOption("true");
    await page.getByLabel("team:viewer requirement").selectOption("true");
    await button(page, "Review changes").click();
    await submit(page, "Acknowledge and save", policyPath);
    await page.getByText(/Change confirmed/).waitFor();
    await button(other, "Review changes").click();
    const conflict = await submit(other, "Acknowledge and save", policyPath, 409);
    expect((await conflict.json()).error_code === "mfa_policy_conflict").toBe(true);
    await button(other, "Reload latest").click();
    expect(await other.getByLabel("team:viewer requirement").inputValue()).toBe("true");
    expect(await other.getByLabel("team:member requirement").inputValue()).toBe("");
    expect(await button(other, "Review changes").isDisabled()).toBe(true);
  } finally { await other.close(); }
});

test("MFA policy grace leads to security and a bounded exemption can be revoked", async ({ server, page }) => {
  await server.command("arm");
  await server.command("enforce");
  const row = await manager(page, server, false);
  await page.getByText(/Meet aal2 for platform/).waitFor();
  await row.getByRole("button", { name: "Access & origin" }).click();
  await page.getByText("No active exemption.").waitFor();
  const tomorrow = new Date(Date.now() + 2 * 86_400_000).toISOString().slice(0, 16);
  await page.getByLabel("Expiry (local time)").fill(tomorrow);
  await page.getByLabel("Audit reason").fill("Replacing a device");
  await button(page, "Review exemption").click();
  await button(page, "Grant exemption").click();
  await page.getByText(/Exempt until/).waitFor();
  await button(page, "Revoke exemption").click();
  await button(page, "Revoke now").click();
  await page.getByText("No active exemption.").waitFor();
  await button(page, "Close").last().click();
  await page.getByRole("link", { name: "Review account security" }).click();
  await button(page, "Add authenticator").waitFor();
});

test("MFA policy availability pauses access and recovers the same session", async ({ server, page }) => {
  await login(page, server);
  const before = await profile(page, server);
  await server.command("unknown");
  await page.goto(server.origin + security);
  await page.getByText("MFA status is unavailable", { exact: true }).waitFor();
  expect(await button(page, "Sign out").isVisible()).toBe(true);
  await server.command("known");
  await page.reload();
  await button(page, "Add authenticator").waitFor();
  expect((await profile(page, server)).session_lineage === before.session_lineage).toBe(true);
});

for (const loseReply of [false, true]) {
  test("MFA policy relaxation needs confirmation" + (loseReply ? " and recovers a lost reply" : ""), async ({ server, page }) => {
    await server.command("advance", { seconds: -30 });
    await manager(page, server, true);
    await openSecurity(page, server);
    const uri = await setup(page, server);
    await save(page, await submit(page, "Verify and add", finish));
    await server.command("advance", { seconds: 30 });
    await server.command("enforce");
    await server.command("stepManager");
    await openPolicy(page, server);
    const writes: Request[] = [];
    page.on("request", r => {
      if (r.method() === "PUT" && new URL(r.url()).pathname === policyPath) writes.push(r);
    });
    await page.getByLabel("super_admin requirement").selectOption("false");
    await button(page, "Review changes").click();
    const response = await submit(page, "Acknowledge and save", policyPath, 403);
    const refusal = await response.json();
    expect(refusal.error_code === "step_up_required").toBe(true);
    expect(!!refusal.challenge).toBe(true);
    expect(refusal.challenge.methods.includes("totp")).toBe(true);
    await enterAuthenticator(page, server, uri);
    await submit(page, "Verify", stepVerify);
    await button(page, resume).waitFor();
    expect(writes.length).toBe(1);
    if (loseReply) {
      let committed = false;
      await page.route(server.origin + policyPath, async route => {
        if (route.request().method() !== "PUT") return route.continue();
        const effect = await route.fetch({ maxRedirects: 0 });
        committed = effect.status() === 200;
        await route.abort();
      }, { times: 1 });
      await button(page, resume).click();
      await button(page, "Retry same request").waitFor();
      expect(committed && writes.length === 2).toBe(true);
      const replay = await submit(page, "Retry same request", policyPath);
      const current = await replay.json();
      const previous = JSON.parse(writes[0]!.postData()!).revision;
      // A policy receipt returns the current view. An exact replay
      // confirms one revision and cannot apply the relaxation twice.
      expect(replay.headers()["idempotency-key"] === refusal.act_id &&
        current.revision === previous + 1 && current.scope === "platform" &&
        current.policy?.roles?.super_admin?.required === false).toBe(true);
    } else {
      await submit(page, resume, policyPath);
    }
    await page.getByText(/Change confirmed/).waitFor();
    expect(writes.length).toBe(loseReply ? 3 : 2);
    expect(writes.every(r => r.postData() === writes[0]!.postData() &&
      r.headers()["idempotency-key"] === refusal.act_id)).toBe(true);
  });
}

test("an armed account refuses a PAT without issuing a challenge", async ({ server, page, playwright }) => {
  await server.command("arm");
  await login(page, server);
  const minted = await page.request.post(server.origin + "/api/me/tokens", { data: { name: "test" } });
  expect(minted.status()).toBe(201);
  const value = (await minted.json()).token;
  expect(typeof value === "string" && !!value).toBe(true);
  const pat = await playwright.request.newContext({ extraHTTPHeaders: { Authorization: "Bearer " + value } });
  try {
    expect((await pat.get(server.origin + "/api/auth/me")).status()).toBe(200);
    await server.command("enforce");
    await server.command("step");
    const refused = await pat.post(server.origin + "/api/me/sessions/revoke-all", { data: {}, maxRedirects: 0 });
    expect(refused.status()).toBe(403);
    const body = await refused.json();
    expect(body.error_code === "mfa_pat_refused" && !body.challenge && !refused.headers()["set-cookie"]).toBe(true);
    expect((await pat.get(server.origin + "/api/auth/me")).status()).toBe(200);
    await profile(page, server);
  } finally { await pat.dispose(); }
});

test("the scoped desktop pane verifies and resumes within its connection", async ({ server, page }) => {
  await server.command("arm");
  await login(page, server);
  await server.command("enforce");
  await server.command("step");
  // Exercise the real scoped Studio bundle and HTTP handlers. Here only
  // demux routing is simulated. The native jar is tested in Go.
  const scope = "/x/cloud";
  await page.addInitScript(prefix => Object.assign(window, { __ITERION_SCOPE__: prefix }), scope);
  let scopedAnswers = 0;
  let scopedBegins = 0;
  await page.route(server.origin + scope + "/**", async route => {
    const url = new URL(route.request().url());
    const path = url.pathname.slice(scope.length);
    if (path === "/_ws/info") {
      await route.fulfill({ json: { ws_base: server.origin.replace(/^http/, "ws"), needs_ticket: false } });
      return;
    }
    if (path === stepVerify) scopedAnswers++;
    if (path === begin) scopedBegins++;
    await route.continue({ url: server.origin + path + url.search });
  });
  await page.goto(server.origin + scope + security);
  await button(page, "Add authenticator").click();
  await page.getByLabel("Account password").fill(server.password);
  await button(page, "Verify").click();
  await button(page, resume).waitFor();
  expect(scopedAnswers === 1 && scopedBegins === 1).toBe(true);
  await button(page, resume).click();
  await page.getByLabel("Authenticator setup QR code").waitFor();
  expect(scopedBegins).toBe(2);
});

const emailOTP = "/api/auth/mfa/email-otp";

test("an email code request is refused before any challenge exists", async ({ server, page }) => {
  const empty = await page.request.post(server.origin + emailOTP, { data: {}, maxRedirects: 0 });
  expect(empty.status()).toBe(400);
  const forged = await page.request.post(server.origin + emailOTP, { data: { ticket: "forged.ticket" }, maxRedirects: 0 });
  expect(forged.status()).toBe(410);
  expect((await forged.json()).error_code).toBe("mfa_challenge_gone");
  // An anonymous ask of any /api/me path answers 401, mounted or not: the
  // step-up route is asked with a session, which only its handler answers.
  await login(page, server);
  const stepSend = server.origin + "/api/me/mfa/step-up/email-otp";
  const stepEmpty = await page.request.post(stepSend, { data: {}, maxRedirects: 0 });
  expect(stepEmpty.status()).toBe(400);
  const stepForged = await page.request.post(stepSend, { data: { ticket: "forged.ticket" }, maxRedirects: 0 });
  expect(stepForged.status()).toBe(410);
  expect((await stepForged.json()).error_code).toBe("mfa_challenge_gone");
});

test("emailed codes stay dormant until the server arms them", async ({ server, page }) => {
  await manager(page, server, true);
  await openPolicy(page, server);
  await page.getByText("Sign-in methods and algorithms").click();
  await page.getByLabel("Set second methods here").check();
  await page.getByLabel("Second methods · email_otp").check();
  await button(page, "Review changes").click();
  const refusal = await submit(page, "Acknowledge and save", policyPath, 403);
  expect((await refusal.json()).error_code).toBe("email_otp_not_armed");
  await page.getByText(/Emailed codes cannot be allowed yet/).waitFor();
});

// An emailed code stands in the team and not at the account level (ADR-191
// W01): the workspace opens, and the account's own acts ask for a factor.
test("an emailed code opens the team that accepts it, and the account asks for a factor", async ({ server, page }) => {
  await server.command("arm");
  await server.command("emailOTP");
  await challenge(page, server);
  await page.getByText("We email an 8-digit code to your account address.", { exact: false }).waitFor();
  expect(await button(page, "Verify").isDisabled()).toBe(true);
  const sent = await submit(page, "Send code", emailOTP, 202);
  const body = await sent.json();
  expect(Date.parse(body.expires_at) > Date.now() && Date.parse(body.resend_after) > Date.now()).toBe(true);
  await page.getByText(/Code sent/).waitFor();
  await page.getByRole("button", { name: /Resend code in \d+ s/ }).waitFor();
  await page.getByLabel("Emailed code").fill(await server.command("otp"));
  const verified = await submit(page, "Verify", verify);
  expect((await verified.json()).user?.email).toBe("member@example.test");
  await page.getByText("Verify your sign-in", { exact: true }).waitFor({ state: "hidden" });
  const me = await profile(page, server);
  expect(me.account_restricted === true && me.orgs.length > 0 && !!me.active_team_id).toBe(true);
  await page.goto(server.origin + "/studio/account?tab=profile");
  await page.getByText(/Changing your account needs a second factor/).waitFor();
  const refusal = await page.request.get(server.origin + "/api/me/sso/links");
  expect(refusal.status()).toBe(403);
  expect((await refusal.json()).scope).toBe("account");
  await button(page, "Open Security").click();
  await setup(page, server);
  await save(page, await submit(page, "Verify and add", finish));
  expect((await profile(page, server)).account_restricted).toBeUndefined();
  await button(page, "Regenerate recovery codes").waitFor();
});
