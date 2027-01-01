import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link } from "wouter";

import { Card } from "@/components/ui/Card";
import { Combobox } from "@/components/ui/Combobox";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { TableSkeleton } from "@/components/ui/Table";
import { BudgetActions } from "@/components/Gateway/BudgetActions";
import { BudgetBadge, BudgetLine, BudgetWindows } from "@/components/Gateway/BudgetState";
import { limited, stopText } from "@/components/Gateway/budget";
import { byBudget, byName, type Order } from "@/components/Gateway/find";
import { FindList } from "@/components/Gateway/FindList";
import { ReadFailure } from "@/components/Gateway/ReadFailure";
import { Setup } from "@/components/Gateway/Setup";
import { setupSteps } from "@/components/Gateway/setupSteps";
import { useDrill } from "@/components/Gateway/useDrill";
import { useEveryPage } from "@/components/Gateway/useEveryPage";
import { useGatewayWrite, type GatewayWrite } from "@/components/Gateway/useGatewayWrite";
import { GATEWAY_QUERY } from "@/api/llmGateway";
import { getOrgGateway, getPlatformGateway, orgBudget, platformBudget, type GatewayCatalog, type GatewayPlatform } from "@/api/llmGatewayPlatform";

import { useGatewayOrgs } from "./useGatewayOrgs";

type Org = GatewayPlatform["orgs"][number];
const orgName = (o: Org): string => o.name || o.org_id;
const ORGS: Array<Order<Org>> = [byName(orgName), ...byBudget<Org>()];

/** PlatformBudgets is what the whole gateway may spend, and each organization of it. */
export function PlatformBudgets({ catalog, onModels }: { catalog?: GatewayCatalog; onModels: () => void }) {
  const query = useEveryPage(["platform"], getPlatformGateway);
  const list = useGatewayWrite();
  const drill = useDrill("org");
  const offered = (catalog?.models ?? []).map((m) => m.name);
  const pages = query.data?.pages ?? [];
  const v = pages[0];
  if (!v) return query.isError ? <ReadFailure what="The budgets" query={query} /> : <TableSkeleton rows={3} cols={4} />;
  const orgs = pages.flatMap((p) => p.orgs);
  const unlimited = v.budget.state !== "unopened" && limited(v.budget).length === 0;
  return (
    <div className="space-y-6">
      <ReadFailure what="The budgets" query={query} />
      {catalog && <Setup steps={setupSteps(v.budget, orgs, catalog)} onModels={onModels} />}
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
        <FindList what="organizations" rows={orgs} id={(o) => o.org_id} texts={(o) => [o.name, o.org_id]} orders={ORGS}>
          {(o) => <OrgRow o={o} offered={offered} list={list} href={drill.href(o.org_id)} />}
        </FindList>
        {query.hasNextPage && !query.isError && <p className="text-xs text-fg-muted">Reading the other organizations…</p>}
        {/* Another one is chosen once those that have a budget are all known. */}
        {!query.hasNextPage && <NewOrg known={orgs.map((o) => o.org_id)} offered={offered} list={list} />}
      </Card>
    </div>
  );
}

function OrgRow({ o, offered, list, href }: { o: Org; offered: string[]; list: GatewayWrite; href: string }) {
  const name = orgName(o);
  return (
    <>
      <div className="min-w-0 basis-56 grow space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <Link href={href} className="break-words text-sm font-medium underline-offset-2 hover:underline">{name}</Link>
          <BudgetBadge budget={o.budget} />
        </div>
        {o.budget.state === "closed" && <p className="text-xs text-warning-fg">Access {stopText(o.budget)}.</p>}
        {o.budget.models.length > 0 && <p className="break-words text-xs text-fg-muted">Only {o.budget.models.join(", ")}</p>}
      </div>
      <div className="min-w-0 basis-52 grow"><BudgetLine budget={o.budget} /></div>
      <div className="flex flex-wrap gap-1 sm:w-52 sm:justify-end">
        <BudgetActions who={name} budget={o.budget} writes={orgBudget(o.org_id)} offered={offered} list={list} opens />
      </div>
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
