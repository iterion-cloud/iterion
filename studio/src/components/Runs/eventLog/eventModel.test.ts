import { describe, expect, it } from "vitest";

import { EVENT_BADGE, previewData } from "./eventModel";

describe("previewData", () => {
  it("distinguishes a proactive cooldown skip from a fresh fallback", () => {
    const preview = previewData({
      reason: "usage_window",
      cooldown: true,
      cooldown_until: "2026-08-24T12:20:00Z",
      attempts: 0,
    });

    expect(preview).toContain("cooldown=true");
    expect(preview).toContain("cooldown_until=2026-08-24T12:20:00Z");
    expect(preview).toContain("attempts=0");
  });
});

it("shows a schema mismatch as a warning with field names", () => {
  expect(EVENT_BADGE.node_output_schema_mismatch).toBe("bg-warning-soft text-warning-fg");
  const preview = previewData({ schema: "verdict", fields: ["ok", "reason"] });
  expect(preview).toContain("schema=verdict");
  expect(preview).toContain("fields=ok,reason");
});

it("surfaces the credential provenance stamped by the funding route", () => {
  const keyFingerprint = "0123456789abcdef";
  const keyPreview = previewData({
    model: "acp/gpt-5.4",
    credential_channel: "run key",
    credential_slot: "openai",
    credential_fingerprint: keyFingerprint,
  });
  expect(keyPreview).toContain("credential_channel=run key");
  expect(keyPreview).toContain("credential_slot=openai");
  expect(keyPreview).toContain("credential_fingerprint=01234567");
  expect(keyPreview).not.toContain(keyFingerprint);
  const accountFingerprint = "account:anthropic:" + "0123456789abcdef".repeat(4);
  const accountPreview = previewData({
    credential_channel: "run forfait",
    credential_slot: "anthropic",
    credential_fingerprint: accountFingerprint,
  });
  expect(accountPreview).toContain("credential_fingerprint=01234567");
  expect(accountPreview).not.toContain("account:anthropic:");
  const redacted = previewData({
    credential_channel: "pinned key",
    credential_slot: "anthropic",
  });
  expect(redacted).toContain("credential_channel=pinned key");
  expect(redacted).not.toContain("credential_fingerprint");
});
