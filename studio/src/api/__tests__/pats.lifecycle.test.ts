// The lifecycle helpers of the PAT client: the list asks for the dead tokens
// only on request, a purge's 204 reads as a sweep that ended nothing, and a
// token's status puts revocation first.
import { beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("@/api/typed", async () => {
  const actual = await vi.importActual<typeof import("@/api/typed")>("@/api/typed");
  return { ...actual, apiGet: vi.fn(), apiPost: vi.fn() };
});

import { apiGet, apiPost } from "@/api/typed";
import { ApiError } from "@/api/client";
import {
  createGatewayProvisionToken,
  createMyToken,
  enableMyToken,
  listMyTokens,
  purgeMyToken,
  regenerateMyToken,
  tokenStatus,
  type PersonalAccessToken,
} from "@/api/pats";

beforeEach(() => {
  vi.mocked(apiGet).mockReset();
  vi.mocked(apiPost).mockReset();
});

const base: PersonalAccessToken = {
  id: "p1",
  name: "ci",
  token_last4: "abcd",
  created_at: "2026-11-01T00:00:00Z",
  user_id: "u",
};

describe("PAT act receipts", () => {
  const receipt = { done: true, act_id: "a".repeat(32) };

  it("keeps the first delivery for creation and regeneration", async () => {
    const created = { pat: base, token: "fixture" };
    const regenerated = { ...created, replaced: "p0", invitations_revoked: [] };
    vi.mocked(apiPost).mockResolvedValueOnce(created as never).mockResolvedValueOnce(regenerated as never);
    await expect(createMyToken({ name: base.name })).resolves.toEqual(created);
    await expect(regenerateMyToken("p0")).resolves.toEqual(regenerated);
  });

  it("explains how to recover when the first delivery was lost", async () => {
    vi.mocked(apiPost).mockResolvedValue(receipt as never);
    await expect(createMyToken({ name: base.name })).rejects.toThrow(/Revoke it and create another/);
    await expect(regenerateMyToken("p0")).rejects.toThrow(/Revoke it and create another/);
    expect(apiPost).toHaveBeenCalledTimes(2);
  });

  it("accepts a receipt for re-enabling, which delivers no plaintext", async () => {
    vi.mocked(apiPost).mockResolvedValueOnce(receipt as never);
    await expect(enableMyToken(base.id)).resolves.toEqual(receipt);
  });
});

describe("gateway provisioning tokens", () => {
  const input = { name: base.name, team_id: "team", expires_in_days: 7 };
  const pat = { ...base, team_id: input.team_id, gateway_provision: true };

  it("uses the dedicated endpoint and preserves the scope on delivery and listing", async () => {
    vi.mocked(apiPost).mockResolvedValueOnce({ pat, token: "fixture" } as never);
    await expect(createGatewayProvisionToken(input)).resolves.toEqual({ pat, token: "fixture" });
    expect(apiPost).toHaveBeenCalledWith("/api/me/gateway-provision-tokens", { body: input });
    vi.mocked(apiGet).mockResolvedValueOnce({ tokens: [pat] } as never);
    await expect(listMyTokens()).resolves.toEqual([pat]);
  });

  it("never falls back to creating an ordinary PAT on an older server", async () => {
    vi.mocked(apiPost).mockRejectedValueOnce(new ApiError(404, "not found"));
    await expect(createGatewayProvisionToken(input)).rejects.toThrow("not found");
    expect(apiPost).toHaveBeenCalledTimes(1);
  });

  it.each([{ ...base, team_id: input.team_id }, { ...pat, team_id: "other" }])(
    "withholds delivery unless both scope and team match: %o", async (returned) => {
      vi.mocked(apiPost).mockResolvedValueOnce({ pat: returned, token: "fixture" } as never);
      await expect(createGatewayProvisionToken(input)).rejects.toThrow(/Revoke the token/);
    },
  );

  it("requires a team and never delivers a receipt as a token", async () => {
    await expect(createGatewayProvisionToken({ ...input, team_id: " " })).rejects.toThrow(/Choose a team/);
    expect(apiPost).not.toHaveBeenCalled();
    vi.mocked(apiPost).mockResolvedValueOnce({ done: true, act_id: "a".repeat(32) } as never);
    await expect(createGatewayProvisionToken(input)).rejects.toThrow(/Revoke it and create another/);
  });
});

describe("listMyTokens", () => {
  it("asks for the revoked tokens only when told to", async () => {
    vi.mocked(apiGet).mockResolvedValue({ tokens: [] } as never);
    await listMyTokens();
    expect(vi.mocked(apiGet)).toHaveBeenLastCalledWith("/api/me/tokens", undefined);
    await listMyTokens({ includeRevoked: true });
    expect(vi.mocked(apiGet)).toHaveBeenLastCalledWith("/api/me/tokens", {
      query: { include_revoked: true },
    });
  });
});

describe("purgeMyToken", () => {
  it("reads a 204 as a purge that ended nothing", async () => {
    vi.mocked(apiPost).mockResolvedValueOnce(undefined as never);
    await expect(purgeMyToken("p1")).resolves.toEqual({
      invitations_revoked: [],
      invitations_revoked_elsewhere: undefined,
      invitations_error: undefined,
    });
    expect(vi.mocked(apiPost)).toHaveBeenCalledWith("/api/me/tokens/{token_id}/purge", {
      params: { token_id: "p1" },
    });
  });
});

describe("purgeMyToken when the sweep could not finish", () => {
  it("names what the sweep did end and the reason, rather than throwing", async () => {
    const ended = [{ id: "i1", email: "lucas@example.org", team_id: "ta", role: "member" }];
    vi.mocked(apiPost).mockRejectedValueOnce(
      new ApiError(409, "API error 409: token p1 is kept", "pat_sweep_unfinished", "token p1 is kept", {
        error: "token p1 is kept",
        error_code: "pat_sweep_unfinished",
        invitations_revoked: ended,
        invitations_error: "revoking invitation i2 failed",
      }),
    );
    await expect(purgeMyToken("p1")).resolves.toEqual({
      invitations_revoked: ended,
      invitations_revoked_elsewhere: undefined,
      invitations_error: "revoking invitation i2 failed",
    });
  });

  it("rethrows any other refusal", async () => {
    vi.mocked(apiPost).mockRejectedValueOnce(
      new ApiError(409, "API error 409: not revoked", "pat_not_revoked", "not revoked", { error_code: "pat_not_revoked" }),
    );
    await expect(purgeMyToken("p1")).rejects.toThrow("not revoked");
  });
});

describe("tokenStatus", () => {
  const now = new Date("2026-11-10T00:00:00Z");
  it.each([
    ["active", base],
    ["active", { ...base, disabled_by_floor: false }],
    ["disabled", { ...base, disabled_by_floor: true }],
    ["expired", { ...base, disabled_by_floor: true, expires_at: "2026-11-05T00:00:00Z" }],
    ["revoked", { ...base, disabled_by_floor: true, revoked_at: "2026-11-03T00:00:00Z" }],
    ["disabled", { ...base, disabled_at: "2026-11-02T00:00:00Z" }],
    ["expired", { ...base, expires_at: "2026-11-05T00:00:00Z" }],
    ["expired", { ...base, disabled_at: "2026-11-02T00:00:00Z", expires_at: "2026-11-05T00:00:00Z" }],
    ["revoked", { ...base, disabled_at: "2026-11-02T00:00:00Z", revoked_at: "2026-11-03T00:00:00Z" }],
    ["active", { ...base, expires_at: "2026-12-01T00:00:00Z" }],
  ] as const)("reads %s", (want, token) => {
    expect(tokenStatus(token, now)).toBe(want);
  });
});
