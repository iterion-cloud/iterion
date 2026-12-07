import { request } from "./client";
export interface AuthorizationDefinition { action: string; roles: string[] | null; owner: boolean; grantable: boolean; implies?: string[] }
export interface AuthorizationPolicy { definitions: AuthorizationDefinition[] }
export interface AuthorizationSettings { overrides: Record<string, string[]>; updated_at: string; updated_by: string }
export interface AuthorizationView { stored: AuthorizationSettings | null; defaults: AuthorizationPolicy[]; effective: AuthorizationPolicy[]; roles: string[]; configurable: string[] }
export const getAuthorization = () => request<AuthorizationView>("/admin/settings/authorization");
export const putAuthorization = (overrides: Record<string, string[]>, expected_updated_at: string) => request<AuthorizationView>("/admin/settings/authorization", {method:"PUT",body:JSON.stringify({overrides,expected_updated_at})});
