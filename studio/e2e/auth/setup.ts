import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { join, resolve } from "node:path";
import type { FullConfig } from "@playwright/test";

export default function setup(config: FullConfig) {
  const output = config.projects[0]!.outputDir;
  mkdirSync(output, { recursive: true });
  const dir = mkdtempSync(join(output, "server-"));
  const clean = () => rmSync(dir, { recursive: true, force: true });
  try {
    const root = resolve(config.rootDir, "../../..");
    const index = readFileSync(join(root, "pkg/server/static/index.html"), "utf8");
    if (!index.includes("/assets/")) throw new Error("Missing compiled Studio");
    const binary = join(dir, "server.test");
    execFileSync("go", ["test", "-c", "-o", binary, "./pkg/server"], { cwd: root, stdio: "ignore" });
    process.env.ITERION_STUDIO_TEST_BINARY = binary;
    return clean;
  } catch {
    clean();
    throw new Error("Could not build the embedded Studio authentication server");
  }
}
