import { spawn } from "node:child_process";
import { once } from "node:events";
import { mkdirSync } from "node:fs";
import { createInterface } from "node:readline";
import type { Readable } from "node:stream";
import { test as base, expect, type Browser, type BrowserContext } from "@playwright/test";

export interface Server {
  origin: string;
  password: string;
  adminPassword: string;
  command: (op: "arm" | "step" | "stepManager" | "enforce" | "unknown" | "known" | "advance" | "invalid" | "legacy" | "code" | "link" | "sticky" | "expireSSO" | "orgSSO" |
    "rotate" | "erase" | "invite" | "revoke" | "sameTeam" | "teamless" | "config_editor" | "config_curator" | "mail" |
    "emailOTP" | "otp" | "gateway" | "used", extra?: { uri?: string; seconds?: number }) => Promise<string>;
}

async function loopbackOnly(context: BrowserContext, origin: string) {
  await context.route("**/*", route => new URL(route.request().url()).origin === origin
    ? route.continue() : route.abort());
}

// A second independent cookie jar, as opposed to a tab on the same session.
export async function independentPage(browser: Browser, server: Server) {
  const page = await browser.newPage({ serviceWorkers: "block" });
  await loopbackOnly(page.context(), server.origin);
  return page;
}

export const test = base.extend<{ server: Server; _setupArtifacts: void }>({
  // Pinned Playwright's automatic fixture writes error-context.md even
  // with tracing off. Suppress that recorder before it observes any page.
  _setupArtifacts: async ({}, use) => { await use(); },
  server: async ({ context }, use, info) => {
    const home = info.outputPath("home");
    mkdirSync(home, { recursive: true, mode: 0o700 });
    const child = spawn(process.env.ITERION_STUDIO_TEST_BINARY!, ["-test.run=^TestStudioAuthenticationServer$"], {
      cwd: home, stdio: ["pipe", "ignore", "ignore", "pipe"],
      env: {
        HOME: home, ITERION_HOME: home, TMPDIR: home, XDG_CACHE_HOME: home,
        ITERION_STUDIO_AUTH_FIXTURE: "1", GOMAXPROCS: "8",
      },
    });
    const done = once(child, "exit");
    const pipe = createInterface({ input: child.stdio[3] as Readable });
    const responses = pipe[Symbol.asyncIterator]();
    const read = async () => {
      const row = await responses.next();
      if (row.done) throw new Error("Authentication fixture closed");
      return JSON.parse(row.value);
    };
    try {
      const boot: Omit<Server, "command"> = await read();
      const { origin } = boot;
      // No readiness probe. This is the first HTTP request, on a fresh
      // cookie jar with redirect following explicitly disabled.
      const gate = await context.request.get(origin + "/api/me/mfa", { maxRedirects: 0 });
      expect(gate.status()).toBe(401);
      expect(gate.headers()["content-type"]?.startsWith("application/json")).toBe(true);
      const infoResponse = await context.request.get(origin + "/api/server/info", { maxRedirects: 0 });
      expect(infoResponse.status()).toBe(200);
      const serverInfo = await infoResponse.json();
      expect(serverInfo.mode === "cloud" && serverInfo.auth_required === true).toBe(true);
      await loopbackOnly(context, origin);
      await use({
        ...boot,
        command: async (op, extra) => {
          child.stdin!.write(JSON.stringify({ op, ...extra }) + "\n");
          return read();
        },
      });
    } finally {
      child.stdin!.end();
      const timer = setTimeout(() => child.kill("SIGKILL"), 3000);
      const [code] = await done;
      clearTimeout(timer);
      expect(code).toBe(0);
    }
  },
});
