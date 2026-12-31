import { apiBase } from "@/lib/scope";

// EmailOTPOutcome is one answer of the email OTP send route, read into the
// states the proof form shows. Times are epoch milliseconds.
//  - sent: a code left; resendAt is when another may be asked for, absent
//    when the challenge can mail no other.
//  - throttled: asked too early (resend spacing, per-account limit or a
//    request bucket); retryAt comes from Retry-After.
//  - exhausted: the challenge mailed its last code, which still answers.
//  - unavailable: the code was counted but could not be emailed.
//  - not_offered: the challenge does not offer the mailbox.
//  - gone: the challenge expired, was used or no longer names the mailbox.
export type EmailOTPOutcome =
  | { kind: "sent"; expiresAt: number; resendAt?: number }
  | { kind: "throttled"; retryAt: number }
  | { kind: "exhausted" | "unavailable" | "not_offered" | "gone" };

const endpoint = apiBase().replace(/\/$/, "") + "/auth/mfa/email-otp";

function instant(value: unknown) {
  const at = typeof value === "string" ? Date.parse(value) : NaN;
  return Number.isFinite(at) ? at : undefined;
}

// sendEmailOTP asks the server to email a code for a sign-in challenge. The
// ticket is the only credential. The send is not repeated on any failure:
// each send counts against the challenge's and the account's limits.
export async function sendEmailOTP(ticket: string, signal?: AbortSignal): Promise<EmailOTPOutcome> {
  const response = await fetch(endpoint, {
    method: "POST", credentials: "include", cache: "no-store", redirect: "error", signal,
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ ticket }),
  });
  const body = await response.json().catch(() => undefined) as Record<string, unknown> | undefined;
  const code = body?.error_code;
  if (response.status === 202) {
    const expiresAt = instant(body?.expires_at);
    const resendAt = body?.resend_after === undefined ? undefined : instant(body.resend_after);
    if (expiresAt === undefined || (body?.resend_after !== undefined && resendAt === undefined)) {
      throw new Error("Unexpected email code reply.");
    }
    return resendAt === undefined ? { kind: "sent", expiresAt } : { kind: "sent", expiresAt, resendAt };
  }
  if (response.status === 429) {
    if (code === "email_otp_sends_exhausted") return { kind: "exhausted" };
    const seconds = Number(response.headers.get("Retry-After"));
    if (Number.isSafeInteger(seconds) && seconds > 0) return { kind: "throttled", retryAt: Date.now() + seconds * 1000 };
  }
  if (response.status === 503 && code === "email_otp_unavailable") return { kind: "unavailable" };
  if (response.status === 403 && code === "email_otp_not_offered") return { kind: "not_offered" };
  if (response.status === 410) return { kind: "gone" };
  throw new Error("Email code refused (HTTP " + response.status + (typeof code === "string" ? ", " + code : "") + ").");
}
