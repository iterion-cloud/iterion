import { useState } from "react";
import { useQuery } from "@tanstack/react-query";

import { Tabs } from "@/components/ui/Tabs";
import PanelLoading from "@/components/shared/PanelLoading";
import { Back } from "@/components/Gateway/Back";
import { ReadFailure } from "@/components/Gateway/ReadFailure";
import { useDrill } from "@/components/Gateway/useDrill";
import { GATEWAY_QUERY } from "@/api/llmGateway";
import { getGatewayCatalog, type GatewayCatalog } from "@/api/llmGatewayPlatform";
import OrgGatewayTab from "@/views/orgs/OrgGatewayTab";

import { CatalogPanel } from "./CatalogPanel";
import { PlatformBudgets } from "./PlatformBudgets";
import { useGatewayOrgs } from "./useGatewayOrgs";

type View = "budgets" | "models";

/** How often the page reads again while a certification runs. */
const CERTIFYING_EVERY = 3_000;

const certifying = (c?: GatewayCatalog): boolean => !!c?.models.some((m) => m.certification?.state === "running");

/** GatewayConsole is the LLM gateway for who administers all of it: a super-admin, or the gateway's own role. */
export default function GatewayConsole() {
  const [view, setView] = useState<View>("budgets");
  const query = useQuery({
    queryKey: [GATEWAY_QUERY, "catalog"],
    queryFn: getGatewayCatalog,
    refetchInterval: (q) => (certifying(q.state.data) ? CERTIFYING_EVERY : false),
  });
  const catalog = query.data;
  const { orgs } = useGatewayOrgs();
  const drill = useDrill("org", ["team"]);
  if (drill.open) {
    return (
      <div className="space-y-4">
        <Back href={drill.href(null)}>The whole gateway</Back>
        <OrgGatewayTab orgID={drill.open} name={orgs.find((o) => o.id === drill.open)?.name ?? drill.open} />
      </div>
    );
  }
  return (
    <div className="space-y-6">
      <div>
        <h2 className="text-lg font-semibold">LLM gateway</h2>
        <p className="mt-0.5 text-xs text-fg-subtle">What it may spend, who spends it, and the models it serves.</p>
      </div>
      <Tabs
        variant="underline"
        value={view}
        onValueChange={(v) => setView(v as View)}
        items={[{ value: "budgets", label: "Budgets" }, { value: "models", label: "Models and providers" }]}
      />
      {view === "budgets" && <PlatformBudgets offered={(catalog?.models ?? []).map((m) => m.name)} />}
      {view === "models" && (
        <>
          <ReadFailure what="The models" query={query} />
          {catalog ? <CatalogPanel catalog={catalog} /> : query.isPending && <PanelLoading label="Loading the models…" />}
        </>
      )}
    </div>
  );
}
