// A DSL reading the server refused at its memory bound (503
// dsl_read_admission, whose body carries only the public 5xx text) reads as
// a sentence that says to retry, on the parse route the editor calls.
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { DSL_READ_ADMISSION_CODE, parseSource } from "@/api/client";

beforeEach(() => {
  vi.stubGlobal("fetch", vi.fn(async () =>
    new Response(JSON.stringify({ error: "internal server error", error_code: DSL_READ_ADMISSION_CODE }), {
      status: 503,
      headers: { "Content-Type": "application/json", "Retry-After": "2" },
    }),
  ));
});

afterEach(() => {
  vi.unstubAllGlobals();
});

it("a parse refused at the server's reading bound says to retry", async () => {
  const err = await parseSource("agent a:\n  model: \"x/y\"\n").catch((e: unknown) => e);
  expect(err).toMatchObject({ status: 503, errorCode: DSL_READ_ADMISSION_CODE });
  const message = (err as Error).message;
  expect(message).toContain("retry in a few seconds");
  expect(message).not.toContain("internal server error");
});

it("another 5xx keeps the server's text", async () => {
  vi.mocked(fetch).mockImplementationOnce(async () =>
    new Response(JSON.stringify({ error: "internal server error", error_code: "something_else" }), {
      status: 500,
      headers: { "Content-Type": "application/json" },
    }),
  );
  const err = await parseSource("agent a:\n").catch((e: unknown) => e);
  expect((err as Error).message).toBe("API error 500: internal server error");
});
