// What the gateway needs before a first call passes, from its budgets and its catalog.

import type { GatewayCatalog, GatewayPlatform } from "@/api/llmGatewayPlatform";

import { lacksText } from "./catalog";

export interface Step {
  what: string;
  done: boolean;
  /** What to do, or what is there. */
  how: string;
  /** Where it is done: this page, or the one of the models. */
  on: "budgets" | "models";
}

/** setupSteps are in the order in which they are done. */
export function setupSteps(budget: GatewayPlatform["budget"], orgs: GatewayPlatform["orgs"], catalog: GatewayCatalog): Step[] {
  const provider = catalog.providers.find((p) => p.enabled);
  const serving = catalog.models.filter((m) => m.enabled && m.lacks.length === 0);
  // The one that is the nearest to serve says what is left to do.
  const next = [...catalog.models].sort((a, b) => a.lacks.length - b.lacks.length)[0];
  // A budget that is paused is one: the page says that it is paused.
  const funded = orgs.filter((o) => o.budget.state !== "unopened");
  // As the gateway judges a call: the provider takes the organization, and no budget leaves the model out.
  const passes = (o: GatewayPlatform["orgs"][number]) => serving.some((m) =>
    [budget, o.budget].every((b) => b.models.length === 0 || b.models.includes(m.name)) &&
    catalog.providers.some((p) => p.id === m.provider && (p.all_orgs || p.orgs.includes(o.org_id))));
  const unserved = serving.length > 0 && !funded.some(passes);
  return [
    {
      what: "A budget for the whole gateway",
      done: budget.state !== "unopened",
      how: "Nothing passes without one.",
      on: "budgets",
    },
    {
      what: "A provider",
      done: !!provider,
      how: catalog.providers.length > 0 ? "Turn one on." : "Add the one that serves your models, with its key.",
      on: "models",
    },
    {
      what: "A model that serves",
      done: serving.length > 0,
      how: !next
        ? "Add one with its prices, then certify it."
        : next.lacks.length > 0 ? `${next.name} does not serve yet: ${lacksText(next)}.` : `${next.name} is ready: turn it on.`,
      on: "models",
    },
    {
      what: "An organization with a budget",
      done: funded.length > 0 && !unserved,
      how: funded.length > 0
        ? "None of those that have one may call a model that serves: see whom its provider serves, and the models of the budgets."
        : "Give it one below. Its administrators then share it between their teams.",
      on: funded.length > 0 ? "models" : "budgets",
    },
  ];
}
