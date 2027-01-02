// Shared-memory REST client. Mirrors pkg/server/memory_routes.go +
// pkg/knowledge/iface.go. Spaces are addressed by query params; the
// tenant/user come from the server-verified identity. Team pages must
// address their subject explicitly, even if another tab changed teams.

import { apiRequest, FeatureUnavailableError, guard404, request } from "./client";
import { studioBase } from "@/lib/scope";

export { FeatureUnavailableError };

export type MemoryVisibility =
  | "private"
  | "bot"
  | "project"
  | "cross_project"
  | "user"
  | "org"
  | "global";

export interface MemorySpaceRef {
  name: string;
  visibility: MemoryVisibility;
  bot?: string; // required when visibility==="bot"
  project?: string; // optional ProjectID qualifier
}

export interface MemoryUsage {
  used_bytes: number;
  quota_bytes: number;
}

export interface MemoryDocumentMeta {
  path: string;
  title?: string;
  description?: string;
  tags?: string[];
  size: number;
  checksum?: string;
  revision?: number;
  updated_by?: string;
  updated_at?: string;
  blob_key?: string;
}

function spaceQuery(ref: MemorySpaceRef, extra?: Record<string, string>): string {
  const sp = new URLSearchParams();
  sp.set("name", ref.name);
  sp.set("visibility", ref.visibility);
  if (ref.bot) sp.set("bot", ref.bot);
  if (ref.project) sp.set("project", ref.project);
  if (extra) for (const [k, v] of Object.entries(extra)) sp.set(k, v);
  return sp.toString();
}

// Accept only unambiguous URL segments in share links. Other names remain
// readable through the regular memory browser.
function segment(s: string): boolean {
  return !!s && s !== "." && s !== ".." && /^[a-zA-Z0-9._~-]+$/.test(s);
}

export function memoryDocumentURL(team: string, ref: MemorySpaceRef, path: string): string | null {
  if (ref.visibility !== "org" || ref.project || ref.bot ||
      !segment(team) || !segment(ref.name) || !path.split("/").every(segment)) return null;
  return window.location.origin + studioBase() + "/teams/" + team + "/memory/" + ref.name + "/" + path;
}

function teamRead(team: string, signal?: AbortSignal): RequestInit {
  if (!segment(team)) throw new Error("Missing or invalid team.");
  return { headers: { "X-Iterion-Team": team }, cache: "no-store", signal };
}

export function getMemoryUsage(team: string, ref: MemorySpaceRef): Promise<MemoryUsage> {
  return guard404("memory", () => request<MemoryUsage>(`/memory/usage?${spaceQuery(ref)}`, teamRead(team)));
}

export async function listMemoryDocuments(
  team: string, ref: MemorySpaceRef, dir?: string,
): Promise<MemoryDocumentMeta[]> {
  return guard404("memory", async () => {
    const extra = dir ? { dir } : undefined;
    const r = await request<{ documents: MemoryDocumentMeta[] }>(
      `/memory/docs?${spaceQuery(ref, extra)}`, teamRead(team),
    );
    return r.documents ?? [];
  });
}

export function readMemoryDocument(
  team: string, ref: MemorySpaceRef, path: string, signal?: AbortSignal,
): Promise<string> {
  return apiRequest<string>(
    `/api/memory/doc?${spaceQuery(ref, { path })}`, teamRead(team, signal), false, "text",
  );
}

// A plain anchor cannot carry the team's header and might export a different space.
export function exportMemorySpace(team: string, ref: MemorySpaceRef): Promise<Blob> {
  return apiRequest<Blob>(`/api/memory/export?${spaceQuery(ref)}`, teamRead(team), false, "blob");
}
