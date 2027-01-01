import { useState } from "react";
import { useQuery } from "@tanstack/react-query";

import { Button } from "@/components/ui/Button";
import { Card } from "@/components/ui/Card";
import { EmptyState } from "@/components/ui/EmptyState";
import { InlineBanner } from "@/components/ui/InlineBanner";
import PanelLoading from "@/components/shared/PanelLoading";
import { AboveBanner, BudgetBadge, BudgetWindows } from "@/components/Gateway/BudgetState";
import { reopening, stopText } from "@/components/Gateway/budget";
import { Connect } from "@/components/Gateway/Connect";
import { CreateKeyDrawer } from "@/components/Gateway/CreateKeyDrawer";
import { KeyList } from "@/components/Gateway/KeyList";
import { KeyPages } from "@/components/Gateway/KeyPages";
import { limitsText } from "@/components/Gateway/limits";
import { ReadFailure } from "@/components/Gateway/ReadFailure";
import { SecretDialog } from "@/components/Gateway/SecretDialog";
import { Usage } from "@/components/Gateway/Usage";
import { useEveryPage } from "@/components/Gateway/useEveryPage";
import { useGatewayWrite } from "@/components/Gateway/useGatewayWrite";
import { useAuth } from "@/auth/AuthContext";
import { useConfirm } from "@/hooks/useConfirm";
import { GATEWAY_QUERY, getMyGateway, type GatewayIssued, type GatewayMyTeam } from "@/api/llmGateway";

/**
 * GatewayPanel is what the signed-in person may spend through the LLM gateway, in
 * each of their teams, and their own keys.
 */
export default function GatewayPanel() {
  const query = useQuery({ queryKey: [GATEWAY_QUERY, "mine"], queryFn: () => getMyGateway() });
  if (query.isPending) return <PanelLoading label="Loading your gateway…" />;
  const mine = query.data;
  return (
    <div className="space-y-6">
      <div>
        <h2 className="text-lg font-semibold">LLM gateway</h2>
        <p className="mt-0.5 text-xs text-fg-subtle">
          What you may spend on the models of your organization, and the keys that do it.
        </p>
      </div>
      <ReadFailure what="Your budgets" query={query} />
      {mine?.teams.length === 0 && (
        <EmptyState
          title="No access yet"
          message="None of your teams has a budget on the LLM gateway. An administrator of the organization gives a team one."
        />
      )}
      {mine?.teams.map((t) => <TeamCard key={t.team_id} t={t} baseURL={mine.base_url} />)}
    </div>
  );
}

function TeamCard({ t, baseURL }: { t: GatewayMyTeam; baseURL?: string }) {
  const { user } = useAuth();
  const [creating, setCreating] = useState(false);
  const [issued, setIssued] = useState<GatewayIssued | null>(null);
  const [used, setUsed] = useState(false);
  const list = useGatewayWrite();
  const { confirm, dialog } = useConfirm();
  // The page has the first keys of each team already.
  const keys = useEveryPage(["keys", "mine", t.team_id], async (after) => {
    const page = await getMyGateway({ team_id: t.team_id, after: after ?? "" });
    const team = page.teams.find((x) => x.team_id === t.team_id);
    return { keys: team?.keys ?? [], next: team?.next };
  }, { first: { keys: t.keys, next: t.next }, enabled: !!t.next });
  const closed = t.budget.state === "closed";
  const name = t.name || t.team_id;
  return (
    <Card className="space-y-5" role="region" aria-label={`LLM gateway of ${name}`}>
      <div className="flex flex-wrap items-center gap-2">
        <h3 className="text-base font-semibold">{name}</h3>
        <BudgetBadge budget={t.budget} />
      </div>
      <AboveBanner above={t.above} />
      {closed && (
        <InlineBanner tone="warning" layout="inline" title="Your access in this team is closed">
          It was {stopText(t.budget)}. {reopening(t.budget)}
        </InlineBanner>
      )}
      {t.budget.state === "paused" && (
        <InlineBanner tone="warning" layout="inline" title="Your access in this team is paused">
          An administrator of the team resumes it.
        </InlineBanner>
      )}
      <section className="space-y-2">
        <h4 className="text-sm font-medium">Your budget</h4>
        {t.budget.state === "unopened" ? (
          <p className="text-sm text-fg-muted">
            {limitsText(t.budget.limits)
              ? `Your first key comes with ${limitsText(t.budget.limits)}.`
              : "Your first key comes without a limit of your own."}
          </p>
        ) : (
          <BudgetWindows budget={t.budget} />
        )}
        <p className="text-xs text-fg-muted">The budgets of the team and of the organization apply too.</p>
      </section>
      <section className="space-y-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h4 className="text-sm font-medium">Your keys</h4>
          {t.member_keys && !closed && (
            <Button size="sm" variant="primary" onClick={() => setCreating(true)}>New key</Button>
          )}
        </div>
        {!t.member_keys && (
          <p className="text-xs text-fg-muted">
            This team does not let its members create keys: one of its administrators creates them.
          </p>
        )}
        {list.failure && (
          <InlineBanner tone="danger" layout="inline" dismissable onDismiss={list.clear}>{list.failure.text}</InlineBanner>
        )}
        <KeyPages query={keys} known={t.next ? undefined : t.keys}>
          {(read, more) => (
            <KeyList
              keys={read}
              empty={more ? undefined : "You have no key in this team."}
              team={t.team_id}
              list={list}
              confirm={confirm}
              onIssued={setIssued}
            />
          )}
        </KeyPages>
      </section>
      <section className="space-y-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h4 className="text-sm font-medium">What you used</h4>
          <Button size="sm" aria-expanded={used} onClick={() => setUsed(!used)}>{used ? "Hide" : "Show"}</Button>
        </div>
        {used && <Usage scope={{ level: "mine", id: t.team_id }} />}
      </section>
      <section className="space-y-2">
        <h4 className="text-sm font-medium">Connect your tool</h4>
        <Connect baseURL={baseURL} models={t.callable_models} />
      </section>
      {creating && user && (
        <CreateKeyDrawer
          team={t.team_id}
          teamName={name}
          by={{ self: user.id }}
          onClose={() => setCreating(false)}
          onIssued={(i) => { setCreating(false); setIssued(i); }}
        />
      )}
      {issued && <SecretDialog issued={issued} baseURL={baseURL} models={t.callable_models} onClose={() => setIssued(null)} />}
      {dialog}
    </Card>
  );
}
