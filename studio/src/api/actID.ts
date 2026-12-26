import { showNotice } from "./actNotices";

// ADR-191 §8 and auth.WithActID use a client-chosen 128-bit request ID.
// Generate it before the first send. Never degrade to a clock or Math.random.
export const ACT_HEADER = "Idempotency-Key";

export function newActID(): string {
  if (typeof globalThis.crypto?.getRandomValues !== "function") {
    throw new Error("Secure randomness is unavailable. The request was not sent.");
  }
  const bytes = globalThis.crypto.getRandomValues(new Uint8Array(16));
  return Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
}

export function asActID(value: unknown): string | undefined {
  return typeof value === "string" && /^[a-f0-9]{32}$/i.test(value) ? value.toLowerCase() : undefined;
}

// Older servers may omit echoes. In particular a 204 can carry only the
// header. Never accept a contradictory body or a second, disagreeing header.
export function checkActID(sent: string, r: Response, body?: Record<string, unknown>): boolean {
  const echoes: unknown[] = [];
  for (const header of [ACT_HEADER, "act_id"]) {
    if (r.headers?.has(header)) echoes.push(r.headers.get(header));
  }
  if (body && typeof body === "object" && "act_id" in body) echoes.push(body.act_id);
  if (echoes.some((id) => asActID(id) !== sent)) {
    throw new Error("The response did not match this request. Its outcome is unknown. Check the operation before continuing.");
  }
  return echoes.length > 0;
}

// Refresh and logout own their bounded retry loops. They still share
// correlation and the failover warning, even for an HTTP 401 removal.
export async function inspectSessionResult(id: string, r: Response, route: "refresh" | "logout") {
  let body: Record<string, unknown> | undefined;
  let incomplete = false;
  if (r.status !== 204 && (r.body || r.headers?.get("content-type")?.includes("json"))) {
    try {
      const value: unknown = await r.json();
      if (value && typeof value === "object" && !Array.isArray(value)) body = value as Record<string, unknown>;
      else incomplete = true;
    } catch {
      // Delivery of headers can change the cookie even when the stream
      // breaks. A broken body is distinct from a legacy empty answer.
      incomplete = true;
    }
  }
  checkActID(id, r, body);
  if (body?.applied === true && body.durable === false) removalWarning(id);
  if (incomplete && ((route === "logout" && r.ok) || r.status === 401)) {
    showNotice({ kind: "warning", actID: id, title: "Access removal could not be verified",
      detail: "The response was interrupted. A failover could restore access. Ask the operator to check the removal." });
  }
  return {
    restricted: body?.restricted === true,
    mfaUnknown: r.status === 503 && body?.error_code === "mfa_state_unknown",
    incomplete,
  };
}

export const REMOVAL_WARNING = {
  title: "Access removed on the primary server",
  detail: "A failover could restore access. Ask the operator to confirm and replay the removal after recovery.",
};

export function removalWarning(id: string): void {
  showNotice({ kind: "warning", ...REMOVAL_WARNING, actID: id });
}
