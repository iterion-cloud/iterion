import { spawnSync } from "node:child_process";
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, statSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import { curlExample, opencodeConfig, opencodeKey } from "./example";

describe("the command that saves the key of opencode", () => {
  let home: string;
  beforeEach(() => { home = mkdtempSync(join(tmpdir(), "gateway-key-")); });
  afterEach(() => rmSync(home, { recursive: true }));
  const file = () => join(home, ".config/opencode/llm-gateway.key");
  const paste = (typed: string) =>
    spawnSync("bash", ["-c", opencodeKey()], { input: typed, env: { HOME: home, PATH: process.env.PATH ?? "" }, encoding: "utf8" });

  it("leaves it to its owner alone, as it was pasted, and never shows it", () => {
    const ran = paste("itgw_a$b\\c\n");
    expect(ran.status).toBe(0);
    expect(ran.stdout + ran.stderr).toBe("Paste the key, then Enter: ");
    expect(readFileSync(file(), "utf8")).toBe("itgw_a$b\\c");
    expect(statSync(file()).mode & 0o777).toBe(0o600);
    expect(readdirSync(join(home, ".config/opencode"))).toEqual(["llm-gateway.key"]);
  });

  it("replaces a file that others may read, and one that points elsewhere", () => {
    mkdirSync(join(home, ".config/opencode"), { recursive: true });
    writeFileSync(file(), "old");
    chmodSync(file(), 0o644);
    expect(paste("itgw_new\n").status).toBe(0);
    expect([readFileSync(file(), "utf8"), statSync(file()).mode & 0o777]).toEqual(["itgw_new", 0o600]);

    rmSync(file());
    const other = join(home, "other");
    writeFileSync(other, "mine");
    symlinkSync(other, file());
    expect(paste("itgw_newer\n").status).toBe(0);
    expect([readFileSync(file(), "utf8"), readFileSync(other, "utf8")]).toEqual(["itgw_newer", "mine"]);

    // Nor is what an interrupted try left beside it written into.
    symlinkSync(other, join(home, ".config/opencode/llm-gateway.new"));
    expect(paste("itgw_newest\n").status).toBe(0);
    expect([readFileSync(file(), "utf8"), readFileSync(other, "utf8")]).toEqual(["itgw_newest", "mine"]);
  });

  it("keeps the key there is when the new one cannot be written", () => {
    mkdirSync(join(home, ".config/opencode"), { recursive: true });
    writeFileSync(file(), "old");
    const full = opencodeKey().replace('printf %s "$key" >', 'false >');
    expect(full).not.toBe(opencodeKey());
    const ran = spawnSync("bash", ["-c", full], { input: "itgw_new\n", env: { HOME: home, PATH: process.env.PATH ?? "" } });
    expect(ran.status).not.toBe(0);
    expect(readFileSync(file(), "utf8")).toBe("old");
  });

  it("keeps the key there is when nothing is pasted", () => {
    mkdirSync(join(home, ".config/opencode"), { recursive: true });
    writeFileSync(file(), "old");
    for (const nothing of ["", "\n"]) {
      expect(paste(nothing).status).not.toBe(0);
      expect(readFileSync(file(), "utf8")).toBe("old");
    }
  });
});

describe("a first call with curl", () => {
  it("is one command whatever the address and the model hold", () => {
    const home = mkdtempSync(join(tmpdir(), "gateway-curl-"));
    try {
      const url = "https://x.example.org/a&b;$(touch pwned)'c/v1";
      const model = "it's $(touch pwned)";
      // curl says what it was given, and calls nobody.
      const run = spawnSync("bash", ["-c", `curl() { printf '%s\\n' "$@"; }\n${curlExample(url, model)}`], { input: "itgw_k\n", cwd: home, encoding: "utf8", env: { PATH: process.env.PATH ?? "" } });
      expect(run.stderr).toBe("");
      const args = run.stdout.trimEnd().split("\n");
      expect(args[0]).toBe(`${url}/chat/completions`);
      expect(args).toContain("Authorization: Bearer itgw_k");
      expect(JSON.parse(args[args.length - 1] ?? "")).toMatchObject({ model });
      expect(readdirSync(home)).toEqual([]);
    } finally {
      rmSync(home, { recursive: true });
    }
  });
});

describe("the configuration of opencode", () => {
  it("is JSON whatever a model is called", () => {
    const name = 'a["b"]\n[c';
    const read = JSON.parse(opencodeConfig("https://x/v1", [{ name, window: 10, max_output: 2, images: true }])) as {
      model: string;
      providers: Record<string, { models: Record<string, { modelID: string; capabilities: { input: string[] } }> }>;
    };
    expect(read.model).toBe(`llm-gateway/${name}`);
    expect(read.providers["llm-gateway"]?.models[name]).toMatchObject({ modelID: name, capabilities: { input: ["text", "image"] } });
  });
});
