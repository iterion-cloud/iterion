import { afterEach, expect, it, vi } from "vitest";
import { sendEmailOTP } from "./emailOTP";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

function reply(status: number, body: unknown, headers: Record<string, string> = {}) {
  const fetch = vi.fn(async () => Response.json(body, { status, headers }));
  vi.stubGlobal("fetch", fetch);
  return fetch;
}

it("posts the ticket once and reads the sent code's times", async () => {
  const fetch = reply(202, { expires_at: "2020-01-01T00:10:00Z", resend_after: "2020-01-01T00:01:00Z" });
  expect(await sendEmailOTP("ticket")).toEqual({
    kind: "sent", expiresAt: Date.parse("2020-01-01T00:10:00Z"), resendAt: Date.parse("2020-01-01T00:01:00Z"),
  });
  expect(fetch).toHaveBeenCalledOnce();
  const [url, init] = fetch.mock.calls[0] as unknown as [string, RequestInit];
  expect(url.endsWith("/api/auth/mfa/email-otp")).toBe(true);
  expect(init.method).toBe("POST");
  expect(JSON.parse(init.body as string)).toEqual({ ticket: "ticket" });
  reply(202, { expires_at: "2020-01-01T00:10:00Z" });
  expect(await sendEmailOTP("ticket")).toEqual({ kind: "sent", expiresAt: Date.parse("2020-01-01T00:10:00Z") });
  reply(202, { expires_at: "2020-01-01T00:10:00Z", resend_after: "soon" });
  await expect(sendEmailOTP("ticket")).rejects.toThrow(/Unexpected/);
});

it("tells a throttled send from an exhausted challenge", async () => {
  vi.useFakeTimers({ now: 1_000_000 });
  reply(429, { error_code: "email_otp_throttled" }, { "Retry-After": "42" });
  expect(await sendEmailOTP("ticket")).toEqual({ kind: "throttled", retryAt: 1_000_000 + 42_000 });
  reply(429, { error_code: "email_otp_sends_exhausted" });
  expect(await sendEmailOTP("ticket")).toEqual({ kind: "exhausted" });
  reply(429, { error_code: "email_otp_throttled" });
  await expect(sendEmailOTP("ticket")).rejects.toThrow(/429/);
});

it("maps the typed refusals and throws on anything else", async () => {
  reply(503, { error_code: "email_otp_unavailable" });
  expect(await sendEmailOTP("ticket")).toEqual({ kind: "unavailable" });
  reply(403, { error_code: "email_otp_not_offered" });
  expect(await sendEmailOTP("ticket")).toEqual({ kind: "not_offered" });
  reply(410, { error_code: "mfa_challenge_gone" });
  expect(await sendEmailOTP("ticket")).toEqual({ kind: "gone" });
  reply(503, { error_code: "mfa_state_unknown" });
  await expect(sendEmailOTP("ticket")).rejects.toThrow(/mfa_state_unknown/);
  reply(403, { error: "origin" });
  await expect(sendEmailOTP("ticket")).rejects.toThrow(/403/);
});
