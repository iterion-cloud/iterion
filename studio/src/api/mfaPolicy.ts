import { ApiError, request } from "./client";
import type { components } from "./schema";
import { currentHeldIdentity, signOutInProgress } from "./signOutMachine";

export type PolicyActor = { account: string; lineage: string; team: string };
export type PolicyLevel = { scope: "platform" } | { scope: "org"; orgID: string } | { scope: "team"; teamID: string };
export type Assurance = "aal1" | "aal2" | "phishing_resistant";

export interface PolicySpec {
  roles?: Record<string, { required?: boolean; minimum?: Assurance }>;
  mode?: "every_login" | "on_risk";
  risk_rules?: string[] | null;
  primaries?: string[] | null;
  methods?: string[] | null;
  classes?: string[] | null;
  algorithms?: string[] | null;
  totp_algorithms?: string[] | null;
  passwordless_classes?: string[] | null;
  passwordless_algorithms?: string[] | null;
  broken?: string[] | null;
  grace_seconds?: number;
  remember_seconds?: number;
  floor_seconds?: number;
  require_pq_transport?: boolean;
  categories?: Record<string, { minimum?: Assurance; max_age_seconds?: number }>;
  provider_classes?: components["schemas"]["ProviderReopen"][];
}

export interface PolicyView {
  ancestor_revisions?: Record<string, number>;
  scope: string;
  revision: number;
  policy: PolicySpec;
  effective: PolicySpec;
  sources: Record<string, string[]>;
  armed: boolean;
  warnings?: string[];
  holds?: { scope: string; until: string; fields: string[] }[];
}

export interface Exemption {
  revision: number;
  expires_at?: string;
  reason?: string;
  active: boolean;
}

export interface MyPolicy {
  user_id: string;
  lineage: string;
  armed: boolean;
  warnings?: { scope: string; minimum: Assurance; deadline: string }[];
  reason?: "enrol" | "primary_untrusted" | "no_method" | "admin_reset" | "proof_required";
  allowed_totp?: string[];
  totp_requires_pq?: string[];
  require_pq_transport?: boolean;
}

function segment(id: string) {
  if (!id || id === "." || id === ".." || id.includes("/")) throw new Error("Missing scope.");
  return encodeURIComponent(id);
}

export function scopeName(level: PolicyLevel) {
  switch (level.scope) {
    case "platform": return "platform";
    case "org": return "org:" + level.orgID;
    case "team": return "team:" + level.teamID;
  }
}

function policyPath(level: PolicyLevel) {
  switch (level.scope) {
    case "platform": return "/admin/mfa/policy";
    case "org": return "/orgs/" + segment(level.orgID) + "/mfa/policy";
    case "team": return "/teams/" + segment(level.teamID) + "/mfa/policy";
  }
}

function exemptionPath(userID: string) {
  return "/admin/users/" + segment(userID) + "/mfa/exemption";
}

function read<T>(path: string, actor: PolicyActor, signal: AbortSignal) {
  return request<T>(path, {
    signal, cache: "no-store",
    headers: {
      "X-Iterion-Expected-Actor": actor.account,
      "X-Iterion-Expected-Lineage": actor.lineage,
      ...(actor.team && { "X-Iterion-Team": actor.team }),
    },
  });
}

function requireRevision(value: number) {
  if (!Number.isSafeInteger(value) || value < 0) throw new Error("Invalid revision.");
}

export async function getPolicy(level: PolicyLevel, actor: PolicyActor, signal: AbortSignal) {
  const view = await read<PolicyView>(policyPath(level), actor, signal);
  requireRevision(view.revision);
  if (view.scope !== scopeName(level) || !view.effective || !view.policy || typeof view.armed !== "boolean") {
    throw new Error("Unexpected policy.");
  }
  return view;
}

export async function getExemption(userID: string, actor: PolicyActor, signal: AbortSignal) {
  const view = await read<Exemption>(exemptionPath(userID), actor, signal);
  requireRevision(view.revision);
  if (typeof view.active !== "boolean") throw new Error("Unexpected exemption.");
  return view;
}

export async function getMyPolicy(actor: PolicyActor, signal: AbortSignal) {
  const view = await read<MyPolicy>("/me/mfa/policy", actor, signal);
  if (view.user_id !== actor.account || view.lineage !== actor.lineage || typeof view.armed !== "boolean") {
    throw new Error("Unexpected session.");
  }
  return view;
}

export function getInventory(actor: PolicyActor, signal: AbortSignal) {
  return read<components["schemas"]["factorInventoryResponse"]>("/admin/mfa/inventory", actor, signal);
}

// The shared request path freezes the held identity on writes. Never let a
// still-open dialog use credentials that arrived after its policy was read.
// A receipt is confirmation only. Always read the current view separately.
async function write(actor: PolicyActor, signal: AbortSignal, path: string, body?: unknown) {
  signal.throwIfAborted();
  const held = currentHeldIdentity();
  if (signOutInProgress() || !actor.account || !actor.lineage ||
      held.account !== actor.account || held.lineage !== actor.lineage) {
    throw new ApiError(409, "Session changed.", "session_changed");
  }
  await request(path, { method: body ? "PUT" : "DELETE", body: JSON.stringify(body), signal, cache: "no-store" });
}

export function savePolicy(level: PolicyLevel, actor: PolicyActor, signal: AbortSignal, revision: number, policy: PolicySpec) {
  return write(actor, signal, policyPath(level), { revision, policy });
}

export function saveExemption(userID: string, actor: PolicyActor, signal: AbortSignal, revision: number,
  grant: { expires_at: string; reason: string } | null) {
  const path = exemptionPath(userID);
  return grant
    ? write(actor, signal, path, { revision, ...grant })
    : write(actor, signal, path + "?revision=" + revision);
}
