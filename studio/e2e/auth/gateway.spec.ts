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

test("an administrator of a team issues a key, stops it, and ends it", async ({ server, page }) => {
  const team = await server.command("gateway");
  await login(page, server);
  await page.goto(`${server.origin}/studio/teams/${team}?tab=gateway`);
  await page.getByText("€87.50 left.", { exact: true }).waitFor();
  await page.getByText("https://llm.example.org/v1", { exact: true }).waitFor();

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
  await row.getByText("€12.50 left.", { exact: true }).waitFor();
  await row.getByText(`…${first.slice(-4)}`, { exact: true }).waitFor();
  await button(page, "Pause documentation").click();
  await row.getByText("Paused", { exact: true }).waitFor();
  await button(page, "Resume documentation").click();
  await expect(row.getByText("Paused", { exact: true })).toHaveCount(0);

  await button(page, "Rotate documentation").click();
  await button(page, "Get a new secret").click();
  const second = await shown(page);
  expect(second).not.toBe(first);
  await button(page, "I saved it, close").click();
  await gone(page, second);
  await row.getByText("Its previous secret still works until", { exact: false }).waitFor();
  await button(page, "Stop the previous secret of documentation now").click();
  await expect(row.getByText("Its previous secret still works until", { exact: false })).toHaveCount(0);

  await button(page, "Revoke documentation").click();
  await page.getByRole("dialog").getByRole("button", { name: "Revoke", exact: true }).click();
  await row.getByText("Revoked", { exact: true }).waitFor();
  await page.reload();
  await page.getByRole("checkbox", { name: "Show the revoked and expired ones" }).waitFor();
  await expect(row).toHaveCount(0);
  await page.getByRole("checkbox", { name: "Show the revoked and expired ones" }).check();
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

  await page.goto(server.origin + "/studio/account?tab=gateway");
  await button(page, "New key").click();
  await page.getByLabel("Name", { exact: true }).fill("my laptop");
  await button(page, "Create the key").click();
  const secret = await shown(page);
  await button(page, "I saved it, close").click();
  await gone(page, secret);
  await page.getByRole("listitem").filter({ hasText: "my laptop" }).waitFor();
  // Nothing sticks out of the screen.
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
});

test("a super-admin bounds the gateway, and what stops an organization is said to its members", async ({ server, page, browser }) => {
  await server.command("gateway");
  await login(page, server, "manager");
  await page.goto(server.origin + "/studio/admin/gateway");
  await page.getByText("€87.50 left.", { exact: true }).first().waitFor();
  await button(page, "Limits of the whole gateway").click();
  await page.getByLabel("Daily (€)").fill("20");
  await button(page, "Save limits").click();
  await page.getByText("€7.50 left.", { exact: true }).waitFor();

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
  await other.getByText("No model is offered to this organization yet.", { exact: true }).waitFor();
  await other.close();
});
