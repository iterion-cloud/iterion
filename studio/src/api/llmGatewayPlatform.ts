// REST client of what an organization and the platform decide on the LLM gateway.
// Mirrors pkg/server/llm_gateway_routes.go and llm_gateway_catalog_routes.go. Prices
// are micro-euros per million tokens before tax.

import type { components } from "./schema";
import type { BudgetWrites } from "./llmGateway";
import { apiDelete, apiGet, apiPost, apiPut } from "./typed";

type Schemas = components["schemas"];
export type GatewayOrg = Schemas["GatewayOrgView"];
export type GatewayPlatform = Schemas["GatewayPlatformView"];
export type GatewayCatalog = Schemas["GatewayCatalogView"];
export type GatewayProvider = Schemas["GatewayProviderView"];
export type GatewayModel = Schemas["GatewayModelView"];
export type GatewayCertification = Schemas["GatewayCertificationView"];
export type ProviderWrite = Schemas["GatewayProviderRequest"];
export type ModelWrite = Schemas["GatewayModelRequest"];

export const getOrgGateway = (org: string): Promise<GatewayOrg> =>
  apiGet("/api/orgs/{id}/gateway", { params: { id: org } });

export const getPlatformGateway = (after?: string): Promise<GatewayPlatform> =>
  apiGet("/api/gateway", { query: { after } });

export const getGatewayCatalog = (): Promise<GatewayCatalog> => apiGet("/api/gateway/catalog");

export function teamBudget(org: string, team: string): BudgetWrites {
  const params = { id: org, team_id: team };
  return {
    limits: (body) => apiPut("/api/orgs/{id}/gateway/teams/{team_id}/limits", { params, body }),
    pause: (body) => apiPut("/api/orgs/{id}/gateway/teams/{team_id}/pause", { params, body }),
    topUp: (body) => apiPut("/api/orgs/{id}/gateway/teams/{team_id}/top-up", { params, body }),
  };
}

export function orgBudget(org: string): BudgetWrites {
  const params = { id: org };
  return {
    limits: (body) => apiPut("/api/gateway/orgs/{id}/limits", { params, body }),
    pause: (body) => apiPut("/api/gateway/orgs/{id}/pause", { params, body }),
    topUp: (body) => apiPut("/api/gateway/orgs/{id}/top-up", { params, body }),
  };
}

export const platformBudget: BudgetWrites = {
  limits: (body) => apiPut("/api/gateway/limits", { body }),
  pause: (body) => apiPut("/api/gateway/pause", { body }),
  topUp: (body) => apiPut("/api/gateway/top-up", { body }),
};

export const putGatewayRate = (rev: number, usd: number): Promise<GatewayCatalog> =>
  apiPut("/api/gateway/rate", { body: { rev, usd } });

export const putGatewayProvider = (body: ProviderWrite): Promise<GatewayCatalog> =>
  apiPut("/api/gateway/providers", { body });

export const putGatewayModel = (body: ModelWrite): Promise<GatewayCatalog> =>
  apiPut("/api/gateway/models", { body });

export const switchGatewayModel = (m: GatewayModel, enabled: boolean): Promise<GatewayCatalog> =>
  apiPut("/api/gateway/models/enabled", { body: { name: m.name, rev: m.rev, enabled } });

export const certifyGatewayModel = (m: GatewayModel, most: number): Promise<GatewayCatalog> =>
  apiPost("/api/gateway/models/certify", { body: { name: m.name, rev: m.rev, most } });

/** unsuspendGatewayModel forgives the overrun on the screen, and no later one. */
export const unsuspendGatewayModel = (m: GatewayModel): Promise<GatewayCatalog> =>
  apiPost("/api/gateway/models/unsuspend", {
    body: { name: m.name, rev: m.rev, suspended_by: m.suspended_by ?? "", suspended_times: m.suspended_times ?? 0 },
  });

/** setGatewayAdmin gives or takes the role that administers the gateway, over one organization or everywhere. */
export async function setGatewayAdmin(user: string, on: boolean, org?: string): Promise<void> {
  const opts = { params: { id: user }, query: { org_id: org } };
  await (on ? apiPut("/api/admin/users/{id}/gateway-admin", opts) : apiDelete("/api/admin/users/{id}/gateway-admin", opts));
}
