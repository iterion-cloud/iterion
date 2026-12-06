import { request } from "./client";
import type { RunSummary } from "./runs";
import { beginRowRequest } from "@/lib/lostRuns";
import { noteRunBirths } from "./runs/rowBirths";

export interface WorkspaceInstallation {
  id: string;
  connection_id: string;
  repository: string;
  provider: string;
}
export interface BotWorkspace {
  team_id: string;
  bot: string;
  target: string;
  installations: WorkspaceInstallation[];
  runs: RunSummary[];
  has_more: boolean;
  history_notice: string;
}

export async function getBotWorkspace(
  team: string,
  bot: string,
  target: string,
  limit: number,
): Promise<BotWorkspace> {
  const seq = beginRowRequest();
  const q = new URLSearchParams({ target, limit: String(limit) });
  const result = await request<BotWorkspace>(
    `/teams/${encodeURIComponent(team)}/bots/${encodeURIComponent(bot)}/workspace?${q}`,
  );
  noteRunBirths("", result.runs, seq);
  return result;
}

export interface WorkspaceSetting {
  name: string;
  value?: string;
  inherited?: string;
  override?: string;
  source: string;
}
export interface WorkspaceRouting {
  sources?: Record<string, string>;
  [field: string]: unknown;
}
export interface WorkspaceConfiguration {
  model_roles?: { selector: string; label: string }[];
  team_id: string;
  bot: string;
  target: string;
  source: string;
  observed_at: string;
  edit?: WorkspaceEditSnapshot;
  preview?: boolean;
  webhook_enabled?: boolean;
  source_version?: number;
  can_manage: boolean;
  defaults_visible: boolean;
  settings: WorkspaceSetting[];
  routing?: WorkspaceRouting;
  inherited_routing?: WorkspaceRouting;
  pool?: { pool_id: string; scope_id?: string };
  funding?: import("./credentialPreview").CredentialPreview;
  funding_notice?: string;
  notices: string[];
}
export async function getWorkspaceConfiguration(
  team: string,
  bot: string,
  target: string,
  source: string,
): Promise<WorkspaceConfiguration> {
  const result = await request<WorkspaceConfiguration>(
    `/teams/${encodeURIComponent(team)}/bots/${encodeURIComponent(bot)}/workspace/configuration?${new URLSearchParams({ target, source })}`,
  );
  if (
    result.team_id !== team ||
    result.bot !== bot ||
    result.target !== target ||
    result.source !== source
  )
    throw new Error("Configuration response does not match this workspace.");
  return result;
}

export interface WorkspaceExpectation {
  integration_id: string;
  version: number;
  webhook_id: string;
  webhook_version: number;
}
export interface WorkspaceEditSnapshot {
  expected: WorkspaceExpectation;
  bots: string[];
  launch_vars: Record<string, string> | null;
  routing: Record<string, unknown> | null;
  pool: {
    pool_id?: string;
    enabled?: boolean;
    strategy?: Record<string, unknown>;
  } | null;
}
export interface WorkspaceProposal {
  expected: WorkspaceExpectation;
  launch_vars?: Record<string, string>;
  routing?: Record<string, unknown> | null;
  pool?: WorkspaceEditSnapshot["pool"];
}
export async function previewWorkspaceEdit(
  context: { team: string; bot: string; target: string },
  proposal: WorkspaceProposal,
): Promise<WorkspaceConfiguration> {
  const result = await request<WorkspaceConfiguration>(
    `/teams/${encodeURIComponent(context.team)}/bots/${encodeURIComponent(context.bot)}/workspace/configuration/preview?${new URLSearchParams({ target: context.target, source: "webhook" })}`,
    { method: "POST", body: JSON.stringify(proposal) },
  );
  if (
    result.team_id !== context.team ||
    result.bot !== context.bot ||
    result.target !== context.target ||
    result.source !== "webhook" ||
    !result.preview
  )
    throw new Error("Preview does not match this workspace.");
  return result;
}
export function applyWorkspaceEdit(
  team: string,
  target: string,
  proposal: WorkspaceProposal,
  removeOverrides: boolean,
): Promise<import("./forgeConnections").ForgeProvisionResult> {
  return request(
    `/teams/${encodeURIComponent(team)}/forge/repo-bots/${encodeURIComponent(target)}`,
    {
      method: "PATCH",
      body: JSON.stringify({
        ...proposal,
        ...(removeOverrides ? { launch_vars_replace: true } : {}),
      }),
    },
  );
}
