// What the forms of a provider and of a model hold, and what the server takes.

import type { GatewayModel, GatewayProvider, ModelWrite, ProviderWrite } from "@/api/llmGatewayPlatform";

import { eurosText, parseEuros } from "./money";

/** What a model lacks to serve, in words (admin.Lacks*). */
export const LACKS: Record<string, string> = {
  provider_missing: "its provider does not exist",
  provider_off: "its provider is off",
  price_missing: "a price is missing",
  not_certified: "it has not passed its certification",
  suspended: "it is suspended",
  rate_missing: "the exchange rate is missing",
};

export const lacksText = (m: GatewayModel): string => m.lacks.map((l) => LACKS[l] ?? l).join(", ");

export interface ProviderDraft {
  id: string;
  name: string;
  baseURL: string;
  key: string;
  allOrgs: boolean;
  orgs: string[];
  enabled: boolean;
  failuresUnbilled: boolean;
}

export const providerDraft = (p?: GatewayProvider): ProviderDraft => ({
  id: p?.id ?? "",
  name: p?.name ?? "",
  baseURL: p?.base_url ?? "",
  key: "",
  allOrgs: p?.all_orgs ?? true,
  orgs: p?.orgs ?? [],
  enabled: p?.enabled ?? true,
  failuresUnbilled: p?.failures_unbilled ?? false,
});

export function readProvider(d: ProviderDraft, was?: GatewayProvider): ProviderWrite | { error: string } {
  if (!d.id.trim()) return { error: "Give the provider an ID, such as scaleway." };
  if (!d.baseURL.trim()) return { error: "Write the provider's address." };
  if (!d.allOrgs && d.orgs.length === 0) return { error: "Choose one organization at least, or all of them." };
  if (!d.key && !was?.key_last4) return { error: "Paste the provider's key." };
  if (was && !d.key && d.baseURL.trim() !== was.base_url) {
    return { error: "The key was given for another address: paste it again with this one." };
  }
  return {
    id: d.id.trim(), rev: was?.rev ?? 0, name: d.name.trim(), base_url: d.baseURL.trim(), enabled: d.enabled,
    all_orgs: d.allOrgs, failures_unbilled: d.failuresUnbilled,
    ...(d.allOrgs ? {} : { orgs: d.orgs }),
    ...(d.key ? { key: d.key } : {}),
  };
}

/** cuts says whose calls a change of provider refuses from now on, or null when it refuses none. */
export function cuts(was: GatewayProvider, now: ProviderWrite, nameOf: (org: string) => string): string | null {
  if (!was.enabled) return null;
  if (!now.enabled) return "Every model it serves is refused from now on.";
  if (now.all_orgs) return null;
  const kept = now.orgs ?? [];
  if (was.all_orgs) return `Only ${kept.map(nameOf).join(", ")} can call its models from now on: the calls of every other organization are refused.`;
  const lost = was.orgs.filter((o) => !kept.includes(o));
  return lost.length > 0 ? `The calls of ${lost.map(nameOf).join(", ")} to its models are refused from now on.` : null;
}

export const PRICES = ["input", "cached", "output"] as const;
export type Price = (typeof PRICES)[number];
export const PRICE_NAME: Record<Price, string> = { input: "Input", cached: "Cached input", output: "Output" };

export interface ModelDraft {
  name: string;
  provider: string;
  upstream: string;
  window: string;
  maxOutput: string;
  outputField: string;
  efforts: string;
  images: boolean;
  allowanceBase: string;
  allowancePerItem: string;
  prices: Record<Price, string>;
}

const priceText = (micros?: number): string => (micros === undefined ? "" : eurosText(micros));

export const modelDraft = (m?: GatewayModel): ModelDraft => ({
  name: m?.name ?? "",
  provider: m?.provider ?? "",
  upstream: m?.upstream ?? "",
  window: m ? String(m.window) : "",
  maxOutput: m ? String(m.max_output) : "",
  outputField: m?.output_field ?? "max_tokens",
  efforts: m?.efforts.join(", ") ?? "",
  images: m?.images ?? false,
  allowanceBase: String(m?.allowance_base ?? 0),
  allowancePerItem: String(m?.allowance_per_item ?? 0),
  prices: { input: priceText(m?.input_price), cached: priceText(m?.cached_price), output: priceText(m?.output_price) },
});

const count = (text: string): number | null => (/^\d{1,9}$/.test(text.trim()) ? Number(text) : null);

/**
 * readModel is what the server takes. A price nobody wrote is left out, which is not
 * the same as free: the model does not serve before the three are known.
 */
export function readModel(d: ModelDraft, was: GatewayModel | undefined, force: boolean): ModelWrite | { error: string } {
  if (!d.name.trim()) return { error: "Give the model the name its callers use." };
  if (!d.provider) return { error: "Choose the provider that serves it." };
  if (!d.upstream.trim()) return { error: "Write the model's ID at the provider." };
  const window = count(d.window);
  const maxOutput = count(d.maxOutput);
  const base = count(d.allowanceBase);
  const perItem = count(d.allowancePerItem);
  if (!window) return { error: "Context window: write a number of tokens, such as 128000." };
  if (!maxOutput) return { error: "Longest answer: write a number of tokens, such as 8192." };
  if (base === null || perItem === null) return { error: "Template allowance: write a number of tokens, or 0." };
  const prices: Partial<Record<`${Price}_price`, number>> = {};
  for (const p of PRICES) {
    if (d.prices[p].trim() === "") continue;
    const micros = parseEuros(d.prices[p]);
    if (micros === null) return { error: `${PRICE_NAME[p]} price: write euros such as 0.40, or 0 when it is free.` };
    prices[`${p}_price`] = micros;
  }
  return {
    name: d.name.trim(), rev: was?.rev ?? 0, provider: d.provider, upstream: d.upstream.trim(), window, max_output: maxOutput,
    output_field: d.outputField, efforts: d.efforts.split(/[\s,]+/).filter(Boolean), images: d.images,
    allowance_base: base, allowance_per_item: perItem, ...prices, ...(force ? { force } : {}),
  };
}
