import { spawn, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";

import { expect, test } from "@playwright/test";

import { scrubbedEnv } from "../env.mjs";
import { studio } from "../lib/paths";
import { seed } from "../lib/state";

function freePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const server = net.createServer();
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const address = server.address();
      if (address === null || typeof address === "string") {
        server.close(() => reject(new Error("no loopback port assigned")));
        return;
      }
      const { port } = address;
      server.close((error) => (error ? reject(error) : resolve(port)));
    });
  });
}

async function waitForHttp(
  url: string,
  child: ChildProcess,
  output: () => string,
): Promise<void> {
  const deadline = Date.now() + 30_000;
  while (Date.now() < deadline) {
    if (child.exitCode !== null || child.signalCode !== null) {
      throw new Error(`studio exited before becoming ready:\n${output()}`);
    }
    try {
      const response = await fetch(url);
      if (response.ok) return;
    } catch {
      // The listener is still binding; poll again.
    }
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  throw new Error(`studio did not answer ${url} within 30s:\n${output()}`);
}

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

// A test child runs with its cwd inside the checkout, so the CLI's dotenv walk
// reaches the developer's gitignored root `.env` unless the child arrives as
// an engine child. This test puts that `.env` in a scratch checkout and drives
// the real server through scrubbedEnv with hostile inherited dotenv switches.
test("scrubbed children ignore a checkout .env", async () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "iterion-studio-e2e-dotenv-"));
  const repo = path.join(tmp, "repo");
  const workspace = path.join(repo, "studio", "e2e", ".tmp", "workspace");
  const home = path.join(workspace, "home");
  const bots = path.join(workspace, "bots");
  const storeDir = path.join(workspace, ".iterion");
  for (const dir of [home, bots, storeDir]) {
    fs.mkdirSync(dir, { recursive: true });
  }
  // The shape git accepts as a repository: the dotenv walk stops at its root.
  fs.mkdirSync(path.join(repo, ".git", "objects"), { recursive: true });
  fs.mkdirSync(path.join(repo, ".git", "refs"), { recursive: true });
  fs.writeFileSync(path.join(repo, ".git", "HEAD"), "ref: refs/heads/main\n");
  // Synthetic, never a real credential: makes an unwanted load observable.
  fs.writeFileSync(
    path.join(repo, ".env"),
    "ZAI_API_KEY=iterion-e2e-scratch-synthetic\n",
  );

  const scrubbed = scrubbedEnv({
    ...process.env,
    ITERION_ENGINE_CHILD: "0",
    ITERION_DOTENV_FORCE: "1",
    ITERION_DOTENV_ENDPOINTS: "allow",
    ZAI_API_KEY: "iterion-e2e-host-synthetic",
  });

  const cli = seed().cli;
  const env = { ...scrubbed, ...cli.env, HOME: home, ITERION_HOME: home };
  const port = await freePort();
  const origin = `http://127.0.0.1:${port}`;
  const child = spawn(
    cli.bin,
    [
      "studio",
      "--port",
      String(port),
      "--no-browser",
      "--dir",
      workspace,
      "--store-dir",
      storeDir,
      "--bots-path",
      bots,
    ],
    { cwd: workspace, env, stdio: ["ignore", "pipe", "pipe"] },
  );
  let output = "";
  child.stdout.on("data", (chunk) => {
    output += String(chunk);
  });
  child.stderr.on("data", (chunk) => {
    output += String(chunk);
  });
  try {
    await waitForHttp(`${origin}/api/server/info`, child, () => output);
    const response = await fetch(`${origin}/api/backends/detect`);
    expect(response.ok).toBeTruthy();
    const report = (await response.json()) as {
      providers: { name: string; available: boolean }[];
    };
    const available = report.providers
      .filter((p) => p.available)
      .map((p) => p.name)
      .sort();
    expect(available).toEqual(["xai"]);
    expect(scrubbed.ITERION_ENGINE_CHILD).toBe("1");
    expect(scrubbed.ITERION_DOTENV_FORCE).toBeUndefined();
    expect(scrubbed.ITERION_DOTENV_ENDPOINTS).toBeUndefined();
    expect(scrubbed.ZAI_API_KEY).toBeUndefined();
  } finally {
    child.kill("SIGTERM");
    await new Promise<void>((resolve) => {
      if (child.exitCode !== null || child.signalCode !== null) {
        resolve();
        return;
      }
      const killTimer = setTimeout(() => child.kill("SIGKILL"), 5_000);
      const giveUpTimer = setTimeout(resolve, 10_000);
      giveUpTimer.unref();
      child.once("exit", () => {
        clearTimeout(killTimer);
        clearTimeout(giveUpTimer);
        resolve();
      });
    });
    fs.rmSync(tmp, { recursive: true, force: true });
  }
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
