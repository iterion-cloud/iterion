import { ApiError, request } from "./client";
import type { components } from "./schema";

// Whether, and on which methods, an identity provider's sign-ins stand for
// the second factor (ADR-191 §6). Mirrors pkg/server/sso_trust_routes.go.
export type ProviderTrust = components["schemas"]["ProviderTrustView"];
export type ProviderTrustInput = components["schemas"]["providerTrustReq"];
export type DeploymentProvider = components["schemas"]["deploymentProviderView"];

export function orgTrustPath(orgID: string, providerID: string) {
  return `/orgs/${encodeURIComponent(orgID)}/sso/providers/${encodeURIComponent(providerID)}/trust`;
}

export function deploymentTrustPath(provider: string) {
  return `/admin/sso/providers/${encodeURIComponent(provider)}/trust`;
}

// platformQuery makes a super-admin act on an organization's provider under
// the platform's authority instead of its own role there.
export function platformQuery(asPlatform: boolean) {
  return asPlatform ? "?as_platform=1" : "";
}

/** A refusal that acting under the platform's authority lifts. */
export function platformLifts(error: unknown): boolean {
  return error instanceof ApiError && error.body?.required_actor === "super_admin" && error.body.reason === "leaves_unprotected";
}

export function getProviderTrust(path: string, signal: AbortSignal): Promise<ProviderTrust> {
  return request(path, { signal, cache: "no-store" });
}

export function putProviderTrust(path: string, input: ProviderTrustInput, asPlatform: boolean): Promise<ProviderTrust> {
  return request(path + platformQuery(asPlatform), { method: "PUT", body: JSON.stringify(input) });
}

export async function listDeploymentProviders(signal: AbortSignal): Promise<DeploymentProvider[]> {
  const answer = await request<components["schemas"]["deploymentProvidersResponse"]>("/admin/sso/providers", { signal, cache: "no-store" });
  return answer.providers;
}
