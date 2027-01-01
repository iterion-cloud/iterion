import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "wouter";

import { Card } from "@/components/ui/Card";
import { EmptyState } from "@/components/ui/EmptyState";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Tabs } from "@/components/ui/Tabs";
import PanelLoading from "@/components/shared/PanelLoading";
import { BudgetActions } from "@/components/Gateway/BudgetActions";
import { AboveBanner, BudgetBadge, BudgetLine, BudgetWindows } from "@/components/Gateway/BudgetState";
import { stopText } from "@/components/Gateway/budget";
import { Back } from "@/components/Gateway/Back";
import { byBudget, byName, type Order } from "@/components/Gateway/find";
import { FindList } from "@/components/Gateway/FindList";
import { ReadFailure } from "@/components/Gateway/ReadFailure";
import { Usage } from "@/components/Gateway/Usage";
import { useDrill } from "@/components/Gateway/useDrill";
import { useGatewayWrite, type GatewayWrite } from "@/components/Gateway/useGatewayWrite";
import { GATEWAY_QUERY } from "@/api/llmGateway";
import { getOrgGateway, teamBudget, type GatewayOrg } from "@/api/llmGatewayPlatform";
import GatewayTab from "@/views/teams/tabs/GatewayTab";

interface Props {
  orgID: string;
  /** For the title, where the page around does not name the organization. */
  name?: string;
}

/**
 * OrgGatewayTab is the LLM gateway of one organization: its budget, and what its
 * teams get of it. A team opens in place: who has the gateway's role may have no
 * right to the rest of the team's page.
 */
export default function OrgGatewayTab(props: Props) {
  return <OrgGateway key={props.orgID} {...props} />;
}

function OrgGateway({ orgID, name }: Props) {
  const drill = useDrill("team");
  const query = useQuery({ queryKey: [GATEWAY_QUERY, "org", orgID], queryFn: () => getOrgGateway(orgID) });
  const list = useGatewayWrite();
  const [view, setView] = useState<"budgets" | "usage">("budgets");
  if (query.isPending) return <PanelLoading label="Loading the gateway…" />;
  const v = query.data;
  const failure = <ReadFailure what="The gateway of this organization" query={query} />;
  if (!v) return failure;
  const team = v.teams.find((t) => t.team_id === drill.open);
  if (team) {
    return (
      <div className="space-y-4">
        <Back href={drill.href(null)}>Every team</Back>
        <GatewayTab teamID={team.team_id} name={teamName(team)} />
      </div>
    );
  }
  if (v.budget.state === "unopened") {
    return (
      <EmptyState
        title="Not open to this organization"
        message="The LLM gateway opens to an organization once it has a budget. Ask an administrator of the platform."
      />
    );
  }
  return (
    <div className="space-y-6">
      <div>
        <h2 className="text-lg font-semibold">{name ? `LLM gateway of ${name}` : "LLM gateway"}</h2>
        <p className="mt-0.5 text-xs text-fg-subtle">What the organization may spend, and what each of its teams gets of it.</p>
      </div>
      {failure}
      <AboveBanner above={v.above} />
      <Tabs value={view} onValueChange={setView} items={[{ value: "budgets", label: "Budgets" }, { value: "usage", label: "Usage" }]} />
      {view === "usage" ? <Card><Usage scope={{ level: "org", id: orgID }} /></Card> : <Budgets v={v} list={list} href={drill.href} />}
    </div>
  );
}

type Team = GatewayOrg["teams"][number];
const teamName = (t: Team): string => t.name || t.team_id;
const TEAMS: Array<Order<Team>> = [byName(teamName), ...byBudget<Team>()];

function Budgets({ v, list, href }: { v: GatewayOrg; list: GatewayWrite; href: (team: string) => string }) {
  return (
    <>
      {list.failure && (
        <InlineBanner tone="danger" layout="inline" dismissable onDismiss={list.clear}>{list.failure.text}</InlineBanner>
      )}
      <Card className="space-y-3">
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-sm font-medium">Budget of the organization</h3>
          <BudgetBadge budget={v.budget} />
        </div>
        <BudgetWindows budget={v.budget} />
        <p className="text-xs text-fg-muted">
          An administrator of the platform sets it.{" "}
          {v.offered_models.length > 0
            ? <>Models offered: <span className="font-mono">{v.offered_models.join(", ")}</span>.</>
            : "No model is offered to this organization yet."}
        </p>
      </Card>
      <Card className="space-y-2">
        <h3 className="text-sm font-medium">Teams</h3>
        {v.teams.length === 0 ? (
          <p className="py-3 text-sm text-fg-muted">This organization has no team.</p>
        ) : (
          <FindList what="teams" rows={v.teams} id={(t) => t.team_id} texts={(t) => [t.name, t.team_id]} orders={TEAMS}>
            {(t) => <TeamRow t={t} org={v} list={list} href={href(t.team_id)} />}
          </FindList>
        )}
      </Card>
    </>
  );
}

function TeamRow({ t, org, list, href }: { t: Team; org: GatewayOrg; list: GatewayWrite; href: string }) {
  const name = teamName(t);
  const unopened = t.budget.state === "unopened";
  return (
    <>
      <div className="min-w-0 basis-56 grow space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          {unopened ? (
            <span className="break-words text-sm font-medium">{name}</span>
          ) : (
            <Link href={href} className="break-words text-sm font-medium underline-offset-2 hover:underline">
              {name}
            </Link>
          )}
          <BudgetBadge budget={t.budget} />
        </div>
        {t.budget.state === "closed" && <p className="text-xs text-warning-fg">Access {stopText(t.budget)}.</p>}
        {t.budget.models.length > 0 && <p className="break-words text-xs text-fg-muted">Only {t.budget.models.join(", ")}</p>}
        {t.member_keys && <p className="text-xs text-fg-muted">Its members may create keys.</p>}
      </div>
      <div className="min-w-0 basis-52 grow">
        {unopened ? <p className="text-xs text-fg-muted">No access.</p> : <BudgetLine budget={t.budget} />}
      </div>
      <div className="flex flex-wrap gap-1 sm:w-52 sm:justify-end">
        <BudgetActions
          who={name}
          budget={t.budget}
          writes={teamBudget(org.org_id, t.team_id)}
          offered={org.offered_models}
          list={list}
          opens
        />
      </div>
    </>
  );
}
