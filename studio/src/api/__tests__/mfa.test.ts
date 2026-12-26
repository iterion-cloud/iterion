import { expect, it, vi } from "vitest";
import { beginTOTP, finishTOTP, listFactors, regenerateRecovery, removeFactor } from "../mfa";
import { request } from "../client";

vi.mock("../client", () => ({ request: vi.fn() }));

it("distinguishes a first delivery from a receipt, including explicit unrestricted", async () => {
  const input = { id: "fixture", code: "000012", ticket: "one" };
  const wire = { done: true, replayed: false, act_id: "id", restricted: false, codes: ["once"], access_token: "unused" };
  vi.mocked(request).mockResolvedValueOnce(wire);
  const first = await finishTOTP(input);
  expect(first.restricted).toBe(false);
  expect("access_token" in first).toBe(false);
  expect(request).toHaveBeenLastCalledWith("/me/mfa/totp/finish", expect.objectContaining({ body: JSON.stringify(input) }));
  vi.mocked(request).mockResolvedValueOnce({ ...wire, replayed: true });
  const replay = await regenerateRecovery();
  expect(replay).toEqual({ done: true, replayed: true, act_id: "id" });
  vi.mocked(request).mockResolvedValueOnce({ done: true, act_id: "id" });
  expect((await removeFactor("one/two")).replayed).toBe(true);
  expect(request).toHaveBeenLastCalledWith("/me/mfa/factors/one%2Ftwo", expect.objectContaining({ method: "DELETE" }));
});

it("rejects incomplete or expired enrollment and malformed deliveries", async () => {
  vi.mocked(request).mockResolvedValueOnce({ uri: "https://example.test", id: "test", ticket: "one", expires_at: "2099-01-01" });
  await expect(beginTOTP()).rejects.toThrow();
  vi.mocked(request).mockResolvedValueOnce({ uri: "otpauth://totp/a", id: "test", ticket: "one", expires_at: "2001-01-01" });
  await expect(beginTOTP()).rejects.toThrow();
  vi.mocked(request).mockResolvedValueOnce({ done: true, replayed: false, act_id: "id", restricted: null });
  await expect(regenerateRecovery()).rejects.toThrow();
  vi.mocked(request).mockResolvedValueOnce({ factors: [{ id: "", method: "unknown" }] });
  await expect(listFactors()).rejects.toThrow();
  await expect(removeFactor("..")).rejects.toThrow();
});
