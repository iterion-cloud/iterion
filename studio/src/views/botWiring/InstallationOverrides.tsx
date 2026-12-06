import { Link } from "wouter";
import { botWorkspaceHref } from "@/views/botWorkspace/context";
import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { type ForgeIntegration, type ForgeBotTrigger, type LaunchVarsRefusal, updateForgeRepoBots, updateForgeBotTrigger, launchVarsRefusalOf } from "@/api/forgeConnections";
import { RoutingPolicyEditor } from "@/components/shared/RoutingPolicyEditor";
import { SettingsDetails } from "@/components/shared/SettingsDetails";
import { InlineBanner } from "@/components/ui";
import { errorMessage } from "@/lib/errorHints";
import LaunchVarsRefusalBanner from "@/views/RepoDetail/LaunchVarsRefusalBanner";
import RepoRoutingSection from "@/views/RepoDetail/RepoRoutingSection";

function stringMap(v: unknown): v is Record<string, string> {
  return !!v && typeof v === "object" && !Array.isArray(v) && Object.values(v).every((x) => typeof x === "string");
}

export default function InstallationOverrides({ teamID, integration, bot, canManage, onSaved }: {
  teamID: string; integration: ForgeIntegration; bot: string; canManage: boolean; onSaved: () => Promise<void>;
}) {
  const [routingFeedback, setRoutingFeedback] = useState<string | null>(null);
  const workspaceBot = bot || (integration.bot_ids.length === 1 ? integration.bot_ids[0] : "");
  return <div>
    {workspaceBot && <div className="py-4 space-y-2">
      <Link href={botWorkspaceHref({team: teamID, bot: workspaceBot, target: integration.id, tab: "configuration"})} className="inline-block rounded border border-border-control px-3 py-2 text-sm text-accent-text underline">Configure bot in this repository →</Link>
      <p className="text-sm text-fg-muted">Inherited values, overrides, funding and a preview before applying changes.</p>
    </div>}
    <details className="py-3"><summary className="cursor-pointer text-sm font-medium">Advanced installation controls</summary>
    <p className="my-3 text-xs text-fg-muted">Raw declarations and policies for operators. Routine edits use the bot workspace.</p>
    <OverrideEditor key={`vars:${teamID}:${integration.id}`} teamID={teamID} integration={integration} canManage={canManage} onSaved={onSaved} />
    {bot && <OverrideEditor key={`bot:${teamID}:${integration.id}:${bot}`} teamID={teamID} integration={integration} bot={bot} canManage={canManage} onSaved={onSaved} />}
    <SettingsDetails title="Model routing" description={integration.routing == null ? "No override at this level" : "Declared on this installation"} feedback={routingFeedback}>
      <RepoRoutingSection teamID={teamID} integration={integration} canManage={canManage} onSaved={onSaved} onFeedback={setRoutingFeedback} />
    </SettingsDetails>
    <SettingsDetails title="Other shared settings" description="Installation declarations">
      <dl className="space-y-2 text-sm">
        <div><dt className="font-medium">Labels that pause automations</dt><dd>{integration.hold_labels?.join(", ") || "None declared"}</dd></div>
        <div><dt className="font-medium">Issue label filter</dt><dd>{integration.label_allowlist?.join(", ") || "No restriction declared"}</dd></div>
        <div><dt className="font-medium">Concurrency</dt><dd>{integration.overlap || "No override declared"}</dd></div>
        <div><dt className="font-medium">Auto-fix after review failure</dt><dd>{integration.auto_fix_on_gate_failure ? "Enabled" : "Disabled"}</dd></div>
        <div><dt className="font-medium">Funding pool</dt><dd>{integration.pool ? "Declared on this installation" : "No block declared at this level"}</dd></div>
      </dl>
      <p className="text-xs text-fg-muted">These are stored declarations. Effective routing also depends on parent policies, the bot and the launch context.</p>
    </SettingsDetails>
    </details>
  </div>;
}

function OverrideEditor({ teamID, integration, bot, canManage, onSaved }: {
  teamID: string; integration: ForgeIntegration; bot?: string; canManage: boolean; onSaved: () => Promise<void>;
}) {
  const [busy, setBusy] = useState(false);
  const [feedback, setFeedback] = useState<string | null>(null);
  const [replacement, setReplacement] = useState<{ vars: Record<string, string>; refusal: LaunchVarsRefusal } | null>(null);
  const qc = useQueryClient();
  const saved = bot ? integration.bot_triggers?.[bot] ?? { labels: null } : integration.launch_vars ?? {};
  const save = async (value: unknown, replace = false) => {
    if (!canManage) return;
    if (bot ? !value || typeof value !== "object" || Array.isArray(value) : !stringMap(value)) {
      setFeedback(bot ? "An object is required; labels: null restores manifest labels." : "A string-valued object is required. {} removes all variable overrides from this installation."); return;
    }
    setBusy(true); setFeedback(null); setReplacement(null);
    try {
      const result = bot
        ? await updateForgeBotTrigger(teamID, integration.id, bot, value as ForgeBotTrigger)
        : await updateForgeRepoBots(teamID, integration.id, undefined, undefined, value as Record<string, string>, undefined, replace || undefined);
      setFeedback(result.pending_approval ? "Change awaiting organization approval; it has not been applied yet." : `Change applied.${result.warnings?.length ? ` ${result.warnings.join(" · ")}` : ""}`);
      await onSaved();
      void qc.invalidateQueries({ queryKey: ["bot-wiring", teamID] });
      void qc.invalidateQueries({ queryKey: ["wiring-audit", teamID] });
    } catch (e) {
      const refusal = launchVarsRefusalOf(e);
      if (!bot && refusal) {
        setFeedback(refusal.kind === "retry" ? "Temporary failure: retry the same request." : `Replacement refused: ${refusal.keys.join(", ") || "stored values have changed"}. Check the overrides before retrying.`);
        setReplacement({ vars: value as Record<string, string>, refusal });
      } else setFeedback(errorMessage(e));
    } finally { setBusy(false); }
  };
  return <SettingsDetails title={bot ? `Issue triggers · ${bot}` : "Shared launch variables"} description={bot ? "Overrides for this bot on this repository" : `${Object.keys(integration.launch_vars ?? {}).length} override(s) · all bots on this installation`} feedback={feedback}>
    {feedback && <InlineBanner tone="info" layout="inline"><span role="status">{feedback}</span></InlineBanner>}
    <RoutingPolicyEditor heading={bot ? "Issue trigger overrides" : "Shared variables"}
      scopeLabel={bot ? `${bot} · ${integration.repo_full_name}` : `${integration.repo_full_name} · ${integration.bot_ids.length} bots`}
      description={bot ? "These settings affect this bot’s issue triggers on this installation. Pull request reviews are separate. labels: null inherits the manifest; [] accepts every label. launch_vars overrides shared variables for issue triggers. This object replaces only this bot’s entry." : "This object replaces all variables declared on this installation, for its webhooks and schedules. Other repositories are unchanged. Removing a key removes its override at this level; it does not set a default value."}
      storedPolicy={saved} canManage={canManage} busy={busy} saveError={null} onSave={(v) => void save(v)} />
    {replacement && <LaunchVarsRefusalBanner
      refusal={replacement.refusal} pins={integration.launch_vars ?? {}} busy={busy}
      onEcho={() => {
        const echoed = { ...replacement.vars };
        const pins = integration.launch_vars ?? {};
        const keys = replacement.refusal.kind === "drop" ? replacement.refusal.keys : Object.keys(pins);
        for (const key of keys) if (pins[key] !== undefined) echoed[key] = pins[key];
        void save(echoed);
      }}
      onReplace={() => void save(replacement.vars, true)}
      onRetry={() => void save(replacement.vars)}
      onDismiss={() => setReplacement(null)}
    />}
  </SettingsDetails>;
}
