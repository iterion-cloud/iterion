import { expect, test } from "@playwright/test";

import { studio } from "../lib/paths";
import { seed } from "../lib/state";

// studio-ui.launch-modal — the Launch view builds its form from the
// workflow the server parsed: the bot's manifest identity, the `vars:`
// block split into required inputs vs optional ones, the per-node engine
// overrides, and the validation that blocks a launch with a required var
// missing.

const LAUNCH = studio("/runs/new?file=bots/launch-fixture/main.bot");

// The server boots from the fixture's own environment: host provider
// credentials are scrubbed and one synthetic key is set, so the available
// providers do not depend on the host environment.
test("backend detection ignores host provider credentials", async ({
  request,
}) => {
  const response = await request.get("/api/backends/detect");
  expect(response.ok()).toBeTruthy();
  const report = (await response.json()) as {
    providers: { name: string; available: boolean }[];
    backends: { name: string; available: boolean }[];
  };
  const available = report.providers
    .filter((p) => p.available)
    .map((p) => p.name)
    .sort();
  expect(available).toEqual(
    seed().mockOpenAIControlUrl ? ["openai", "xai"] : ["xai"],
  );
  expect(report.backends.find((b) => b.name === "claw")?.available).toBe(true);
});

test("bot picker resolves ?bot= to the catalog entry's workflow", async ({
  page,
}) => {
  await page.goto(studio("/runs/new?bot=launch-fixture"));
  await expect(
    page.getByRole("heading", { name: "Launch Fixture" }),
  ).toBeVisible();
  await expect(
    page.getByText("bots/launch-fixture/main.bot").first(),
  ).toBeVisible();
});

test("launch form renders the declared vars in their disclosure buckets", async ({
  page,
}) => {
  await page.goto(LAUNCH);

  // Identity comes from the bot's manifest.yaml, read off the filesystem.
  await expect(
    page.getByRole("heading", { name: "Launch Fixture" }),
  ).toBeVisible();
  await expect(
    page.getByText(
      "An agent-bearing fixture the studio UI e2e suite renders in the Launch form.",
    ),
  ).toBeVisible();

  // `mission: string` (no default) is a required primary input…
  const mission = page.getByRole("textbox", { name: /^mission/ });
  await expect(mission).toBeVisible();
  await expect(mission).toHaveValue("");

  // …while `target_branch: string = "main"` is optional, folded into the
  // Bot options disclosure, pre-filled with the DSL default.
  await expect(mission).toBeVisible();
  await page.getByRole("button", { name: /^Bot options/ }).click();
  await expect(page.getByRole("textbox", { name: /^target_branch/ })).toHaveValue(
    "main",
  );
});

test("launch is blocked until the required var is supplied", async ({
  page,
}) => {
  await page.goto(LAUNCH);

  await expect(page.getByRole("status")).toContainText(
    "Required input missing: mission",
  );

  await page.getByRole("textbox", { name: /^mission/ }).fill("audit the fixture");
  await expect(page.getByText("Required input missing")).toHaveCount(0);
});

test("engine options expose the workflow's own LLM node for retargeting", async ({
  page,
}) => {
  await page.goto(LAUNCH);

  await page.getByRole("button", { name: /^Engine options/ }).click();
  await page.getByRole("button", { name: /Model & backend per node/ }).click();
  // `survey` is the only agent node the fixture declares; it must be
  // offered as a per-node model override target.
  await expect(page.getByText("survey", { exact: true }).first()).toBeVisible();
  // The workflow opts out of sandboxing, and the form says so.
  await expect(page.getByText("Sandbox: none")).toBeVisible();
});

// The model-capability caption describes the model the fallback route names.
// Offline the spec aggregator contributes nothing, so the assertion is on the
// curated context window and on the source that says the answer can still
// improve; the published price needs a fetched table.
test("the fallback section captions its model's capabilities", async ({
  page,
}) => {
  // The per-node model picker dropped ModelCapsCaption in 6eea0ce899 (the
  // product chose the cleaner picker); the caption survives on the fallback
  // route, which is off until a backend is chosen and then captions the
  // model typed for that route. This spec pins the caption where it renders.
  await page.goto(LAUNCH);

  await page.getByRole("button", { name: /^Engine options/ }).click();
  await page.getByRole("button", { name: /Model & backend per node/ }).click();

  const caption = page.getByTestId("model-caps-caption");
  // Off unless set: no route, no caption.
  const fallbackBackend = page.getByRole("combobox", { name: "Fallback backend" });
  await expect(fallbackBackend).toHaveValue("");
  await expect(caption).toHaveCount(0);

  await expect(fallbackBackend.locator('option[value="claw"]')).toBeEnabled();
  await fallbackBackend.selectOption("claw");
  // The fixture's own curated-known model, so the offline suite can read it.
  // An input with a suggestion list is a combobox to assistive tech.
  await page.getByRole("combobox", { name: "Fallback model" }).fill("anthropic/glm-5.2");
  await expect(caption).toHaveCount(1);
  await expect(caption).toHaveAttribute("title", /^anthropic\/glm-5\.2 — /);
  await expect(caption).toContainText("1M context");
  await expect(caption).toContainText("curated");
  // Zero is unknown, never free — the caption must never print a $0 rate.
  await expect(caption).not.toContainText("$0.00");
});

// A workflow with NO agent/judge node must still be launchable: the
// cost-preview endpoint answers `{"nodes": null, "notes": ["no_llm_nodes"]}`
// for it, and CostPreviewChip must tolerate the null and simply hide (the
// chip is decoration, never a gate). This suite originally caught the
// null-deref crashing the whole Launch view into its error boundary for
// any tool+compute-only bot (reproduced with bots/demo-bot).
test("a workflow with no LLM nodes still renders a launchable view", async ({
  page,
}) => {
  await page.goto(studio("/runs/new?file=bots/demo-bot/main.bot"));
  await expect(page.getByRole("button", { name: "Launch" })).toBeVisible();
  await expect(page.getByText("Launch view crashed")).toHaveCount(0);
});
