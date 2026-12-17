import { afterEach, describe, expect, it, vi } from "vitest";

import {
  getMergeConflicts,
  MERGE_CONFLICT_ADMISSION_CODE,
  MERGE_CONFLICT_BOUNDS_CODE,
  MERGE_CONFLICT_ORG_SHARE_CODE,
  MERGE_PENDING_OVER_BOUND_CODE,
  resolveMergeConflict,
  resolveMergeConflictWithAgent,
} from "./conflicts";

afterEach(() => {
  vi.unstubAllGlobals();
});

function refusal(status: number, code: string): Response {
  return new Response(JSON.stringify({ error: "internal server error", error_code: code }), {
    status,
    headers: { "Content-Type": "application/json", "Retry-After": "5" },
  });
}

const calls = [
  () => getMergeConflicts("run-1"),
  () => resolveMergeConflict("run-1", { path: "a.txt", content: "x\n" }),
  () => resolveMergeConflictWithAgent("run-1"),
];

describe("conflict route refusals", () => {
  it("says the ceiling is reached and to retry, for each route's 503", async () => {
    for (const call of calls) {
      vi.stubGlobal("fetch", vi.fn().mockResolvedValue(refusal(503, MERGE_CONFLICT_ADMISSION_CODE)));
      await expect(call()).rejects.toMatchObject({
        status: 503,
        errorCode: MERGE_CONFLICT_ADMISSION_CODE,
        message: expect.stringMatching(/memory ceiling.*retry in a few seconds/),
      });
    }
  });

  it("says the organization's share is held, for each route's 429", async () => {
    for (const call of calls) {
      vi.stubGlobal("fetch", vi.fn().mockResolvedValue(refusal(429, MERGE_CONFLICT_ORG_SHARE_CODE)));
      await expect(call()).rejects.toMatchObject({
        status: 429,
        errorCode: MERGE_CONFLICT_ORG_SHARE_CODE,
        message: expect.stringMatching(/organization's .*share.*retry/),
      });
    }
  });

  it("says to abort and merge again, for each route's 409 on an over-bound pending merge", async () => {
    for (const call of calls) {
      vi.stubGlobal("fetch", vi.fn().mockResolvedValue(refusal(409, MERGE_PENDING_OVER_BOUND_CODE)));
      await expect(call()).rejects.toMatchObject({
        status: 409,
        errorCode: MERGE_PENDING_OVER_BOUND_CODE,
        message: expect.stringContaining("abort the merge and merge again"),
      });
    }
  });

  it("names the operator's bounds, for each route's 500", async () => {
    for (const call of calls) {
      vi.stubGlobal("fetch", vi.fn().mockResolvedValue(refusal(500, MERGE_CONFLICT_BOUNDS_CODE)));
      await expect(call()).rejects.toMatchObject({
        status: 500,
        errorCode: MERGE_CONFLICT_BOUNDS_CODE,
        message: expect.stringContaining("ITERION_MERGE_CONFLICT_MAX_TOTAL_MB"),
      });
    }
  });

  it("leaves any other refusal as the server wrote it", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ error: "conflicts: run not found" }), {
          status: 404,
          headers: { "Content-Type": "application/json" },
        }),
      ),
    );
    await expect(getMergeConflicts("run-1")).rejects.toMatchObject({
      status: 404,
      message: expect.stringContaining("conflicts: run not found"),
    });
  });
});
