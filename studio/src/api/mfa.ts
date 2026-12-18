import { request } from "./client";
import type { components } from "./schema";

type Schema = components["schemas"];
export type FactorView = Schema["factorView"];
export type Enrollment = Required<Pick<Schema["beginFactorResponse"], "id" | "ticket" | "uri" | "expires_at">> & {
  transport_warning?: string;
};
export type FactorResult = Omit<Schema["factorResponse"], "access_token">;

function valid(value: unknown): value is string {
  return typeof value === "string" && value.length > 0;
}

function malformed(): never {
  throw new Error("The server did not confirm the security change. Check your account before continuing.");
}

export async function listFactors(signal?: AbortSignal): Promise<FactorView[]> {
  const result = await request<Schema["factorListResponse"]>("/me/mfa", { signal });
  if (!Array.isArray(result?.factors) || !result.factors.every(row =>
    valid(row?.id) && valid(row.method) && typeof row.algorithm === "string")) malformed();
  return result.factors.map(({ id, method, algorithm, unusable, regeneration_recommended }) =>
    ({ id, method, algorithm, unusable: unusable === true, regeneration_recommended: regeneration_recommended === true }));
}

export async function beginTOTP(signal?: AbortSignal): Promise<Enrollment> {
  const result = await request<Schema["beginFactorResponse"]>("/me/mfa/totp/begin", { method: "POST", signal });
  const { id, ticket, uri, expires_at, transport_warning } = result ?? {};
  if (!valid(id) || !valid(ticket) || !valid(uri) || !uri.startsWith("otpauth://totp/") ||
      !(Date.parse(expires_at) > Date.now())) malformed();
  return { id, ticket, uri, expires_at, transport_warning };
}

async function change(path: string, init: RequestInit): Promise<FactorResult> {
  const reply = await request<Schema["factorResponse"]>("/me/mfa/" + path, init);
  if (reply?.done !== true || !valid(reply.act_id)) malformed();
  const { act_id, replayed, legacy, codes, restricted, transport_warning } = reply;
  // A receipt confirms the act only. Even a malformed replay must never
  // trigger delivery of a session or another copy of a recovery batch.
  if (replayed === true || replayed === undefined) return { done: true, act_id, replayed: true };
  if (replayed !== false || (restricted !== undefined && typeof restricted !== "boolean") ||
      (codes !== undefined && (!Array.isArray(codes) || !codes.length || !codes.every(valid)))) malformed();
  return { done: true, act_id, replayed, legacy, codes, restricted, transport_warning };
}

export function finishTOTP(input: Schema["enrollFactorRequest"], signal?: AbortSignal) {
  return change("totp/finish", { method: "POST", body: JSON.stringify(input), signal });
}

export function regenerateRecovery(signal?: AbortSignal) {
  return change("recovery", { method: "POST", signal });
}

export async function removeFactor(id: string, signal?: AbortSignal) {
  if (!valid(id) || id === "." || id === "..") malformed();
  return change("factors/" + encodeURIComponent(id), { method: "DELETE", signal });
}
