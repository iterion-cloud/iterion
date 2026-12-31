import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "wouter";

import { Button } from "@/components/ui/Button";
import { Card } from "@/components/ui/Card";
import { Combobox } from "@/components/ui/Combobox";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { TableSkeleton } from "@/components/ui/Table";
import { BudgetActions } from "@/components/Gateway/BudgetActions";
import { BudgetBadge, BudgetLine, BudgetWindows } from "@/components/Gateway/BudgetState";
import { limited, stopText } from "@/components/Gateway/budget";
import { ReadFailure } from "@/components/Gateway/ReadFailure";
import { useDrill } from "@/components/Gateway/useDrill";
import { useGatewayWrite, type GatewayWrite } from "@/components/Gateway/useGatewayWrite";
import { GATEWAY_QUERY } from "@/api/llmGateway";
import { getOrgGateway, getPlatformGateway, orgBudget, platformBudget, type GatewayPlatform } from "@/api/llmGatewayPlatform";

import { useGatewayOrgs } from "./useGatewayOrgs";

/** PlatformBudgets is what the whole gateway may spend, and each organization of it. */
export function PlatformBudgets({ offered }: { offered: string[] }) {
  const query = usePage();
  const list = useGatewayWrite();
  const v = query.data;
  if (!v) return <PageState query={query} />;
  const unlimited = v.budget.state !== "unopened" && limited(v.budget).length === 0;
  return (
    <div className="space-y-6">
      <ReadFailure what="The budgets" query={query} />
      {list.failure && (
        <InlineBanner tone="danger" layout="inline" dismissable onDismiss={list.clear}>{list.failure.text}</InlineBanner>
      )}
      <Card className="space-y-3">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="flex flex-wrap items-center gap-2">
            <h3 className="text-sm font-medium">Budget of the whole gateway</h3>
            <BudgetBadge budget={v.budget} />
          </div>
          <div className="flex flex-wrap gap-1">
            <BudgetActions who="the whole gateway" budget={v.budget} writes={platformBudget} offered={offered} list={list} opens />
          </div>
        </div>
        {v.budget.state === "unopened" ? (
          <p className="text-sm text-fg-muted">No budget yet: every call is refused until there is one.</p>
        ) : (
          <BudgetWindows budget={v.budget} />
        )}
        {unlimited && (
          <InlineBanner tone="warning" layout="inline">
            Nothing bounds what the gateway spends as a whole: only the budgets of the organizations do.
          </InlineBanner>
        )}
      </Card>
      <Card className="space-y-2">
        <h3 className="text-sm font-medium">Organizations</h3>
        <p className="text-xs text-fg-muted">
          The gateway opens to an organization with its budget. Its own administrators share it between their teams.
        </p>
        <OrgRows v={v} offered={offered} list={list} />
        <NewOrg known={v.orgs.map((o) => o.org_id)} offered={offered} list={list} />
      </Card>
    </div>
  );
}

const usePage = (after?: string) =>
  useQuery({ queryKey: [GATEWAY_QUERY, "platform", after ?? ""], queryFn: () => getPlatformGateway(after) });

function PageState({ query }: { query: ReturnType<typeof usePage> }) {
  return query.isError ? <ReadFailure what="The budgets" query={query} /> : <TableSkeleton rows={3} cols={4} />;
}

function OrgRows({ v, offered, list }: { v: GatewayPlatform; offered: string[]; list: GatewayWrite }) {
  const [more, setMore] = useState(false);
  const drill = useDrill("org");
  return (
    <>
      <ul className="divide-y divide-border-subtle">
        {v.orgs.map((o) => {
          const name = o.name || o.org_id;
          return (
            <li key={o.org_id} className="flex flex-wrap items-start gap-x-6 gap-y-3 py-3">
              <div className="min-w-0 basis-56 grow space-y-1">
                <div className="flex flex-wrap items-center gap-2">
                  <Link href={drill.href(o.org_id)} className="break-words text-sm font-medium underline-offset-2 hover:underline">
                    {name}
                  </Link>
                  <BudgetBadge budget={o.budget} />
                </div>
                {o.budget.state === "closed" && <p className="text-xs text-warning-fg">Access {stopText(o.budget)}.</p>}
                {o.budget.models.length > 0 && <p className="break-words text-xs text-fg-muted">Only {o.budget.models.join(", ")}</p>}
              </div>
              <div className="min-w-0 basis-52 grow"><BudgetLine budget={o.budget} /></div>
              <div className="flex flex-wrap gap-1">
                <BudgetActions who={name} budget={o.budget} writes={orgBudget(o.org_id)} offered={offered} list={list} opens />
              </div>
            </li>
          );
        })}
      </ul>
      {v.next && (more
        ? <MoreOrgs after={v.next} offered={offered} list={list} />
        : <Button size="sm" onClick={() => setMore(true)}>More organizations</Button>)}
    </>
  );
}

function MoreOrgs({ after, offered, list }: { after: string; offered: string[]; list: GatewayWrite }) {
  const query = usePage(after);
  if (!query.data) return <PageState query={query} />;
  return (
    <>
      <ReadFailure what="These organizations" query={query} />
      <OrgRows v={query.data} offered={offered} list={list} />
    </>
  );
}

/**
 * NewOrg opens the gateway to an organization, with its first budget. It reads the
 * one it may have: the list above is a page of them.
 */
function NewOrg({ known, offered, list }: { known: string[]; offered: string[]; list: GatewayWrite }) {
  const { orgs, query: names } = useGatewayOrgs();
  const [org, setOrg] = useState("");
  const name = orgs.find((o) => o.id === org)?.name ?? org;
  const chosen = useQuery({ queryKey: [GATEWAY_QUERY, "org", org], queryFn: () => getOrgGateway(org), enabled: !!org });
  return (
    <div className="flex flex-wrap items-center gap-2 border-t border-border-subtle pt-3">
      <ReadFailure what="The list of the organizations" query={names} />
      <ReadFailure what="This organization" query={chosen} />
      <div className="min-w-0 basis-64 grow sm:grow-0">
        <Combobox
          value={org}
          options={orgs.filter((o) => !known.includes(o.id)).map((o) => ({ value: o.id, label: o.name, description: o.id }))}
          placeholder="Another organization, by name or ID…"
          onChange={setOrg}
          freeSolo
        />
      </div>
      {org && chosen.data && !known.includes(org) && (
        <>
          <BudgetBadge budget={chosen.data.budget} />
          <BudgetActions
            // Another organization is another form.
            key={org}
            who={name}
            budget={chosen.data.budget}
            writes={orgBudget(org)}
            offered={offered}
            list={list}
            opens
          />
        </>
      )}
    </div>
  );
}
