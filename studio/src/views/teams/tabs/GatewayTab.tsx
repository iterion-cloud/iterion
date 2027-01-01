import { useState } from "react";
import { useQuery } from "@tanstack/react-query";

import { Button } from "@/components/ui/Button";
import { Card } from "@/components/ui/Card";
import { Checkbox } from "@/components/ui/Checkbox";
import { CopyButton } from "@/components/ui/CopyButton";
import { EmptyState } from "@/components/ui/EmptyState";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Tabs } from "@/components/ui/Tabs";
import PanelLoading from "@/components/shared/PanelLoading";
import { AboveBanner, BudgetBadge, BudgetLine, BudgetWindows } from "@/components/Gateway/BudgetState";
import { BudgetActions } from "@/components/Gateway/BudgetActions";
import { hasStop, personName, stopText } from "@/components/Gateway/budget";
import { Connect } from "@/components/Gateway/Connect";
import { CreateKeyDrawer } from "@/components/Gateway/CreateKeyDrawer";
import { DefaultQuota } from "@/components/Gateway/DefaultQuota";
import { KeyList } from "@/components/Gateway/KeyList";
import { KeyPages } from "@/components/Gateway/KeyPages";
import { limitsText } from "@/components/Gateway/limits";
import { ReadFailure } from "@/components/Gateway/ReadFailure";
import { SecretDialog } from "@/components/Gateway/SecretDialog";
import { Usage } from "@/components/Gateway/Usage";
import { useGatewayWrite, type GatewayWrite } from "@/components/Gateway/useGatewayWrite";
import { useConfirm } from "@/hooks/useConfirm";
import { studioBase } from "@/lib/scope";
import {
  GATEWAY_QUERY,
  getTeamGateway,
  listGatewayKeys,
  memberBudget,
  reopenMember,
  setMemberKeys,
  type GatewayCallable,
  type GatewayIssued,
  type GatewayKey,
  type GatewayMember,
  type GatewayTeam,
} from "@/api/llmGateway";

interface Props {
  teamID: string;
  /** For the title, where the page around does not name the team. */
  name?: string;
}

/**
 * GatewayTab is the LLM gateway of one team, for who decides on it. Another team is
 * another page: a secret or a form of the one before never shows in it.
 */
export default function GatewayTab(props: Props) {
  return <TeamGateway key={props.teamID} {...props} />;
}

function TeamGateway({ teamID, name }: Props) {
  const query = useQuery({ queryKey: [GATEWAY_QUERY, "team", teamID], queryFn: () => getTeamGateway(teamID) });
  const [view, setView] = useState<"budgets" | "usage">("budgets");
  if (query.isPending) return <PanelLoading label="Loading the gateway…" />;
  const v = query.data;
  if (!v) return <ReadFailure what="The gateway of this team" query={query} />;
  if (v.budget.state === "unopened") {
    return (
      <EmptyState
        title="Not open to this team"
        message="The LLM gateway opens to a team once its organization gives it a budget. Ask an administrator of the organization."
      />
    );
  }

  return (
    <div className="space-y-6">
      <div>
        <h2 className="text-lg font-semibold">{name ? `LLM gateway of ${name}` : "LLM gateway"}</h2>
        <p className="mt-0.5 text-xs text-fg-subtle">Who spends on the models of the organization, and how much.</p>
      </div>
      <ReadFailure what="The gateway of this team" query={query} />
      <AboveBanner above={v.above} />
      <Tabs value={view} onValueChange={setView} items={[{ value: "budgets", label: "Budgets and keys" }, { value: "usage", label: "Usage" }]} />
      {view === "usage" ? <Card><Usage scope={{ level: "team", id: teamID }} /></Card> : <Budgets teamID={teamID} v={v} />}
    </div>
  );
}

function Budgets({ teamID, v }: { teamID: string; v: GatewayTeam }) {
  const [creating, setCreating] = useState(false);
  const [issued, setIssued] = useState<GatewayIssued | null>(null);
  const list = useGatewayWrite();
  const { confirm, dialog } = useConfirm();
  const names = new Map(v.members.map((m) => [m.user_id, personName(m)]));
  const ownerOf = (k: GatewayKey): string =>
    k.member ? (names.get(k.member) ?? "A former member") : k.bot ? `Bot ${k.bot}` : "The team";

  return (
    <>
      {list.failure && (
        <InlineBanner tone="danger" layout="inline" dismissable onDismiss={list.clear}>{list.failure.text}</InlineBanner>
      )}

      <Card className="space-y-3">
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-sm font-medium">Budget of the team</h3>
          <BudgetBadge budget={v.budget} />
        </div>
        <BudgetWindows budget={v.budget} />
        <p className="text-xs text-fg-muted">
          {v.budget.models.length > 0 && `Only ${v.budget.models.join(", ")}. `}
          An administrator of the organization sets it. The organization's own budget applies too.
        </p>
      </Card>

      <Card className="space-y-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="text-sm font-medium">Members</h3>
          <Checkbox
            label="Members may create their own keys"
            checked={v.member_keys}
            disabled={list.busy}
            onChange={(e) => void list.run(() => setMemberKeys(teamID, v.budget.rev, e.target.checked))}
          />
        </div>
        <DefaultQuota team={teamID} rev={v.budget.rev} limits={v.member_limits} />
        {v.member_keys && (
          <p className="flex flex-wrap items-center gap-x-2 text-xs text-fg-muted">
            A member of the team gets a key by themselves from their account.
            <CopyButton label="copy the link to send them" value={`${window.location.origin}${studioBase()}/account?tab=gateway`} />
          </p>
        )}
        {v.members.length === 0 ? (
          <p className="py-3 text-sm text-fg-muted">This team has no member.</p>
        ) : (
          <ul className="divide-y divide-border-subtle">
            {v.members.map((m) => <MemberRow key={m.user_id} m={m} teamID={teamID} offered={v.offered_models} list={list} />)}
          </ul>
        )}
      </Card>

      <Card className="space-y-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="text-sm font-medium">Keys</h3>
          <Button size="sm" variant="primary" onClick={() => setCreating(true)}>New key</Button>
        </div>
        <KeyPages
          name={`team-${teamID}`}
          read={(after) => listGatewayKeys(teamID, after)}
          empty="No key yet. Create one for a service, a member or a bot."
        >
          {(keys) => (
            <KeyList
              keys={keys}
              team={teamID}
              admin={{ offered: v.offered_models, ownerOf }}
              list={list}
              confirm={confirm}
              onIssued={setIssued}
            />
          )}
        </KeyPages>
      </Card>

      <Card className="space-y-2">
        <h3 className="text-sm font-medium">Connect a tool</h3>
        <Connect baseURL={v.base_url} models={v.callable_models} />
      </Card>

      {creating && (
        <CreateKeyDrawer
          team={teamID}
          teamName={v.name ?? ""}
          by={{ members: v.members, offered: v.offered_models }}
          onClose={() => setCreating(false)}
          onIssued={(i) => { setCreating(false); setIssued(i); }}
        />
      )}
      {issued && <SecretDialog issued={issued} baseURL={v.base_url} models={callableBy(v, issued.key)} onClose={() => setIssued(null)} />}
      {dialog}
    </>
  );
}

/** callableBy are the models that whoever uses k may call: a member may have a list of their own. */
function callableBy(v: GatewayTeam, k: GatewayKey): GatewayCallable[] {
  const only = v.members.find((m) => m.user_id === k.member)?.budget.models ?? [];
  return only.length > 0 ? v.callable_models.filter((m) => only.includes(m.name)) : v.callable_models;
}

function MemberRow({
  m,
  teamID,
  offered,
  list,
}: {
  m: GatewayMember;
  teamID: string;
  offered: string[];
  list: GatewayWrite;
}) {
  const name = personName(m);
  const closed = m.budget.state === "closed";
  return (
    <li className="flex flex-wrap items-start gap-x-6 gap-y-3 py-3">
      <div className="min-w-0 basis-56 grow space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="min-w-0 text-sm font-medium [overflow-wrap:anywhere]">{name}</span>
          <BudgetBadge budget={m.budget} />
        </div>
        {m.email && m.email !== name && <p className="break-words text-xs text-fg-muted">{m.email}</p>}
        {closed && <p className="text-xs text-warning-fg">Access {stopText(m.budget)}.</p>}
        {m.budget.models.length > 0 && <p className="break-words text-xs text-fg-muted">Only {m.budget.models.join(", ")}</p>}
      </div>
      <div className="min-w-0 basis-52 grow">
        {m.budget.state === "unopened" ? (
          <p className="text-xs text-fg-muted">
            No key yet. {limitsText(m.budget.limits) ? `Starts with ${limitsText(m.budget.limits)}.` : "Starts without a limit of their own."}
          </p>
        ) : (
          <BudgetLine budget={m.budget} />
        )}
      </div>
      <div className="flex flex-wrap gap-1">
        {hasStop(m.budget, "removed") && (
          <Button
            size="sm"
            aria-label={`Open the access of ${name} again`}
            disabled={list.busy}
            onClick={() => void list.run(() => reopenMember(teamID, m.user_id, m.budget.rev))}
          >
            Open again
          </Button>
        )}
        <BudgetActions who={name} budget={m.budget} writes={memberBudget(teamID, m.user_id)} offered={offered} list={list} />
      </div>
    </li>
  );
}
