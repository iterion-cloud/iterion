import { expect, type Page } from "@playwright/test";
import { independentPage, test, type Server } from "./fixture";

const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true });

async function login(page: Page, server: Server, who: "member" | "manager" = "member") {
  await page.goto(server.origin + "/studio/login");
  await page.locator("#email").fill(`${who}@example.test`);
  await page.locator("#password").fill(who === "member" ? server.password : server.adminPassword);
  await button(page, "Sign in").click();
  await page.locator("#password").waitFor({ state: "hidden" });
}

// One of the actions that wait in the menu of a row.
async function pick(page: Page, who: string, action: string) {
  await button(page, `More actions on ${who}`).click();
  await page.getByRole("menuitem", { name: action, exact: true }).click();
}

// The secret on the screen, once its dialog is open.
async function shown(page: Page) {
  const dialog = page.getByRole("dialog");
  await dialog.getByText("it is kept nowhere", { exact: false }).waitFor();
  return (await dialog.locator("code").first().textContent()) ?? "";
}

// Nothing of the page or of the browser still holds the secret.
async function gone(page: Page, secret: string) {
  await expect(page.getByRole("dialog")).toHaveCount(0);
  const kept = await page.evaluate(() =>
    [document.documentElement.outerHTML, location.href, JSON.stringify(localStorage), JSON.stringify(sessionStorage), JSON.stringify(history.state)].join("\n"));
  expect(kept.includes(secret)).toBe(false);
}

// Nothing sticks out of the screen, nor of the part of it that scrolls: only a text to
// copy may be wider than what shows it.
async function fits(page: Page) {
  expect(await page.evaluate(() =>
    [...document.querySelectorAll("*")]
      .filter((e) => e.tagName !== "PRE" && e.scrollWidth > e.clientWidth + 1 && ["auto", "scroll"].includes(getComputedStyle(e).overflowX))
      .map((e) => `${e.tagName}.${e.className}: ${e.scrollWidth} in ${e.clientWidth}`))).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
}

test("an administrator of a team issues a key, stops it, and ends it", async ({ server, page }) => {
  const team = await server.command("gateway");
  await login(page, server);
  await page.goto(`${server.origin}/studio/teams/${team}?tab=gateway`);
  await page.getByText("€87.50", { exact: true }).waitFor();
  await page.getByRole("tab", { name: "Other tools" }).click();
  await page.getByText("https://llm.example.org/v1", { exact: true }).waitFor();
  await page.getByRole("tab", { name: "opencode" }).click();
  await fits(page);

  await button(page, "New key").click();
  await page.getByLabel("Name", { exact: true }).fill("documentation");
  await page.getByLabel("Monthly (€)").fill("12,50");
  await button(page, "Create the key").click();
  const first = await shown(page);
  expect(first.length).toBeGreaterThan(30);
  // Only its button closes it: a click beside it or Escape would lose the secret.
  await page.keyboard.press("Escape");
  await page.mouse.click(2, 2);
  expect(await shown(page)).toBe(first);
  await button(page, "I saved it, close").click();
  await gone(page, first);

  const row = page.getByRole("listitem").filter({ hasText: "documentation" });
  await row.getByText("€12.50 left", { exact: true }).waitFor();
  await row.getByText(`…${first.slice(-4)}`, { exact: true }).waitFor();
  await button(page, "Pause documentation").click();
  await row.getByText("Paused", { exact: true }).waitFor();
  await button(page, "Resume documentation").click();
  await expect(row.getByText("Paused", { exact: true })).toHaveCount(0);

  await pick(page, "documentation", "Rotate the secret…");
  await button(page, "Get a new secret").click();
  const second = await shown(page);
  expect(second).not.toBe(first);
  await button(page, "I saved it, close").click();
  await gone(page, second);
  await row.getByText("Its previous secret still works until", { exact: false }).waitFor();
  await button(page, "Stop the previous secret of documentation now").click();
  await page.getByRole("dialog").getByRole("button", { name: "Stop it", exact: true }).click();
  await expect(row.getByText("Its previous secret still works until", { exact: false })).toHaveCount(0);

  await pick(page, "documentation", "Revoke…");
  await page.getByRole("dialog").getByRole("button", { name: "Revoke", exact: true }).click();
  await row.getByText("Revoked", { exact: true }).waitFor();
  await page.reload();
  await page.getByRole("checkbox", { name: "Show the revoked and expired ones (1)" }).waitFor();
  await expect(row).toHaveCount(0);
  await page.getByRole("checkbox", { name: "Show the revoked and expired ones (1)" }).check();
  await row.getByText("Revoked", { exact: true }).waitFor();
});

test("a member creates a key once the team lets them, on a phone", async ({ server, page }) => {
  const team = await server.command("gateway");
  await page.setViewportSize({ width: 390, height: 844 });
  await login(page, server);
  await page.goto(server.origin + "/studio/account?tab=gateway");
  await page.getByText("This team does not let its members create keys", { exact: false }).waitFor();
  await expect(button(page, "New key")).toHaveCount(0);

  await page.goto(`${server.origin}/studio/teams/${team}?tab=gateway`);
  await page.getByRole("checkbox", { name: "Members may create their own keys" }).click();
  await expect(page.getByRole("checkbox", { name: "Members may create their own keys" })).toBeChecked();
  await button(page, "Edit the default quota").click();
  await page.getByLabel("Monthly (€)").fill("50");
  await page.getByLabel("Calls per minute").fill("30");
  await fits(page);
  await button(page, "Save the default quota").click();
  await page.getByText("€50.00 per month, 30 calls per minute", { exact: true }).waitFor();

  // The link to send is the page where they do it.
  await page.context().grantPermissions(["clipboard-read", "clipboard-write"], { origin: server.origin });
  await button(page, "copy the link to send them").click();
  await page.getByText("copied", { exact: true }).waitFor();
  await page.goto(await page.evaluate(() => navigator.clipboard.readText()));
  await button(page, "New key").click();
  await page.getByLabel("Tool", { exact: true }).fill("opencode");
  const name = await page.getByLabel("Name", { exact: true }).inputValue();
  expect(name).toMatch(/^[a-z0-9.-]+\/member\/opencode$/);
  await button(page, "Create the key").click();
  const secret = await shown(page);
  await expect(page.getByRole("dialog").getByLabel("the opencode configuration", { exact: true })).toContainText('"baseURL": "https://llm.example.org/v1"');
  await button(page, "I saved it, close").click();
  await gone(page, secret);
  await page.getByRole("listitem").filter({ hasText: name }).waitFor();
  await page.getByRole("list", { name: "Quotas" }).getByText("30 at most", { exact: true }).waitFor();
  await fits(page);
  await page.goto(`${server.origin}/studio/teams/${team}?tab=gateway`);
  await page.getByRole("listitem").filter({ hasText: name }).waitFor();
  await fits(page);
});

test("a super-admin bounds the gateway, and what stops an organization is said to its members", async ({ server, page, browser }) => {
  await server.command("gateway");
  await login(page, server, "manager");
  await page.goto(server.origin + "/studio/admin/gateway");
  await page.getByText("€87.50", { exact: true }).first().waitFor();
  await button(page, "Limits of the whole gateway").click();
  await page.getByLabel("Daily (€)").fill("20");
  await button(page, "Save limits").click();
  await page.getByText("€7.50", { exact: true }).waitFor();

  await page.getByRole("tab", { name: "Models and providers" }).click();
  await page.getByText("mistral/deep:v4", { exact: true }).waitFor();
  await page.getByLabel("Dollars for one euro").fill("1.2");
  await button(page, "Save the rate").click();
  await expect(button(page, "Save the rate")).toBeDisabled();
  await button(page, "Turn mistral/deep:v4 off").click();
  await page.getByRole("dialog").getByRole("button", { name: "Turn off", exact: true }).click();
  await button(page, "Turn mistral/deep:v4 on").waitFor();

  await page.getByRole("tab", { name: "Budgets" }).click();
  const row = page.getByRole("listitem").filter({ has: page.getByRole("button", { name: /^Limits of / }) });
  await row.getByRole("button", { name: /^Pause / }).click();
  await row.getByText("Paused", { exact: true }).waitFor();
  await row.getByRole("link").click();
  await page.getByRole("heading", { name: "Budget of the organization" }).waitFor();
  await row.getByRole("link").click();
  await page.getByRole("heading", { name: "Budget of the team" }).waitFor();
  await page.goBack();
  await page.getByRole("heading", { name: "Budget of the organization" }).waitFor();

  const other = await independentPage(browser, server);
  await login(other, server);
  await other.goto(server.origin + "/studio/account?tab=gateway");
  await other.getByText("The organization is paused.", { exact: false }).waitFor();
  await other.getByText("No model can be called yet", { exact: false }).waitFor();
  await other.close();
});

test("who used the gateway is read at each level, on a phone too, and opens in a spreadsheet", async ({ server, page, browser }) => {
  const team = await server.command("gateway");
  await server.command("used");
  await login(page, server);
  await page.goto(`${server.origin}/studio/teams/${team}?tab=gateway`);
  await page.getByRole("tab", { name: "Usage" }).click();
  await page.getByLabel("Period").selectOption("week");
  await page.getByLabel("Group by").selectOption("key");
  const key = page.getByRole("row").filter({ hasText: "team/member/opencode" });
  await key.getByText("€15.00", { exact: true }).locator("visible=true").waitFor();
  await page.getByText("€0.50 is estimated", { exact: false }).waitFor();
  await fits(page);

  const saving = page.waitForEvent("download");
  await button(page, "Download CSV").click();
  const file = await (await saving).createReadStream();
  let text = "";
  for await (const part of file) text += part;
  expect(text.split("\n")[0]).toBe("organization_id,organization,team_id,team,person_id,person,key_id,key,bot,calls,failed_calls,input_tokens,cached_tokens,output_tokens,euros_before_tax,estimated_calls,estimated_euros,corrected_euros");
  expect(text).toMatch(/,team\/member\/opencode,,3,0,30,12,6,15\.000000,0,0\.000000,0\.000000\n/);
  expect(text).not.toContain("@");

  await page.setViewportSize({ width: 390, height: 844 });
  await key.getByText("€15.00", { exact: true }).locator("visible=true").waitFor();
  await fits(page);
  await page.goto(server.origin + "/studio/account?tab=gateway");
  await button(page, "Show").click();
  await page.getByRole("group", { name: /^Spent €/ }).waitFor();
  await expect(page.getByRole("table").getByText("services/revi", { exact: false })).toHaveCount(0);
  await fits(page);

  const other = await independentPage(browser, server);
  await login(other, server, "manager");
  await other.goto(server.origin + "/studio/admin/gateway");
  await other.getByRole("tab", { name: "Usage" }).click();
  await other.getByText("Certifying mistral/deep:v4 cost about €1.21 more", { exact: false }).waitFor();
  await other.close();
});
