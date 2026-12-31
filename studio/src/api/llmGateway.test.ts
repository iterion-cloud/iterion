import { describe, expect, it } from "vitest";

import { ApiError } from "./client";
import { drawRequest, gatewayFailure } from "./llmGateway";

describe("what a failed write says", () => {
  it("never says that a write was not made when nobody knows", () => {
    for (const e of [
      new ApiError(503, "API error 503", "llm_gateway_unavailable"),
      new ApiError(500, "API error 500"),
      new TypeError("Failed to fetch"),
      // A success whose answer a proxy cut short.
      new ApiError(200, "expected JSON from /api/x"),
    ]) {
      expect(gatewayFailure(e).text).toContain("may have been done");
    }
    expect(gatewayFailure(new ApiError(503, "API error 503", "gateway_done_unread")).text).toContain("It was done");
  });

  it("does not speak of a write after a read", () => {
    expect(gatewayFailure(new TypeError("Failed to fetch"), "read").text).toBe("The gateway did not answer.");
  });

  it("quotes a refusal it has no words for, without the server's own prefix", () => {
    const e = new ApiError(400, "API error 400: x", "gateway_invalid", "gateway administration: ledger: week limit -5 is outside 0..10");
    expect(gatewayFailure(e)).toEqual({ text: "week limit -5 is outside 0..10", code: "gateway_invalid" });
    expect(gatewayFailure(new ApiError(418, "API error 418: tea")).text).toBe("API error 418: tea");
  });
});

it("a request is one the server takes, and another each time", () => {
  const drawn = new Set(Array.from({ length: 50 }, drawRequest));
  expect(drawn.size).toBe(50);
  for (const r of drawn) expect(r).toMatch(/^[0-9a-f]{32}$/);
});
