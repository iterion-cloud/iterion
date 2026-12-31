import { useId, useState, type ReactNode } from "react";

import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { Drawer } from "@/components/ui/Drawer";
import { FieldLabel } from "@/components/ui/FieldLabel";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";
import { modelDraft, PRICE_NAME, PRICES, readModel, type ModelDraft } from "@/components/Gateway/catalog";
import { Changed } from "@/components/Gateway/Changed";
import { useGatewayWrite } from "@/components/Gateway/useGatewayWrite";
import { putGatewayModel, type GatewayModel, type GatewayProvider } from "@/api/llmGatewayPlatform";

/**
 * ModelDrawer declares a model, or changes one. While it is on, only its prices
 * change: the rest is what its certification proved.
 */
export function ModelDrawer({ model, providers, onClose }: { model?: GatewayModel; providers: GatewayProvider[]; onClose: () => void }) {
  const id = useId();
  const [opened, setOpened] = useState(model);
  const [draft, setDraft] = useState(() => modelDraft(model));
  const [force, setForce] = useState(false);
  const [invalid, setInvalid] = useState<string | null>(null);
  const { busy, failure, run } = useGatewayWrite();
  const changed = model?.rev !== opened?.rev;
  const on = !!opened?.enabled;
  const set = (part: Partial<ModelDraft>) => setDraft((d) => ({ ...d, ...part }));

  const save = async () => {
    const body = readModel(draft, opened, force);
    setInvalid("error" in body ? body.error : null);
    if (!("error" in body) && await run(() => putGatewayModel(body))) onClose();
  };

  const field = (key: "name" | "upstream" | "window" | "maxOutput" | "efforts" | "allowanceBase" | "allowancePerItem", label: ReactNode, placeholder?: string) => (
    <div>
      <FieldLabel htmlFor={`${id}-${key}`}>{label}</FieldLabel>
      <Input
        id={`${id}-${key}`}
        size="md"
        autoComplete="off"
        placeholder={placeholder}
        disabled={on || (key === "name" && !!opened)}
        value={draft[key]}
        onChange={(e) => set({ [key]: e.target.value })}
      />
    </div>
  );

  return (
    <Drawer
      open
      onOpenChange={(v) => { if (!v) onClose(); }}
      title={opened ? `Model ${opened.name}` : "New model"}
      description={on
        ? "It is on: only its prices change. Turn it off for the rest, and certify it again."
        : "It serves nothing until it is certified and turned on."}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          <Button variant="primary" loading={busy} disabled={changed} onClick={() => void save()}>Save the model</Button>
        </>
      }
    >
      <div className="space-y-4">
        {changed && <Changed what="model" onTake={() => { setOpened(model); setDraft(modelDraft(model)); setForce(false); }} />}
        {field("name", "Name its callers use, which does not change", "deepseek-v4")}
        <div>
          <FieldLabel htmlFor={`${id}-provider`}>Provider</FieldLabel>
          <Select id={`${id}-provider`} size="md" disabled={on} value={draft.provider} onChange={(e) => set({ provider: e.target.value })}>
            <option value="">Choose a provider…</option>
            {providers.map((p) => <option key={p.id} value={p.id}>{p.name || p.id}</option>)}
          </Select>
        </div>
        {field("upstream", "Its ID at the provider", "deepseek-v4-instruct")}
        <fieldset>
          <legend className="mb-2 text-xs text-fg-muted">
            Prices in euros before tax, per million tokens. 0 is free; empty is unknown, and the model waits for it.
          </legend>
          <div className="grid grid-cols-3 gap-3">
            {PRICES.map((p) => (
              <div key={p}>
                <FieldLabel htmlFor={`${id}-${p}`}>{PRICE_NAME[p]} (€)</FieldLabel>
                <Input
                  id={`${id}-${p}`}
                  size="md"
                  inputMode="decimal"
                  autoComplete="off"
                  value={draft.prices[p]}
                  onChange={(e) => set({ prices: { ...draft.prices, [p]: e.target.value } })}
                />
              </div>
            ))}
          </div>
        </fieldset>
        <div className="grid grid-cols-2 gap-3">
          {field("window", "Context window (tokens)", "128000")}
          {field("maxOutput", "Longest answer (tokens)", "8192")}
        </div>
        {field("efforts", "Reasoning efforts it takes, if any", "low, medium, high")}
        <Checkbox
          label="It reads images, billed as tokens of its window"
          disabled={on}
          checked={draft.images}
          onChange={(e) => set({ images: e.target.checked })}
        />
        <details>
          <summary className="cursor-pointer text-xs text-fg-muted">How the provider reads a request</summary>
          <div className="mt-3 space-y-4">
            <div>
              <FieldLabel htmlFor={`${id}-field`}>Field of the longest answer</FieldLabel>
              <Select id={`${id}-field`} size="md" disabled={on} value={draft.outputField} onChange={(e) => set({ outputField: e.target.value })}>
                <option value="max_tokens">max_tokens</option>
                <option value="max_completion_tokens">max_completion_tokens</option>
              </Select>
            </div>
            <p className="text-xs text-fg-muted">
              The tokens its template adds to what is sent. The certification fails when they are too low.
            </p>
            <div className="grid grid-cols-2 gap-3">
              {field("allowanceBase", "Per request")}
              {field("allowancePerItem", "Per message and per tool")}
            </div>
          </div>
        </details>
        {invalid && <InlineBanner tone="danger" layout="inline">{invalid}</InlineBanner>}
        {failure && !changed && (
          <InlineBanner tone="danger" layout="inline">
            {failure.code === "gateway_model_narrower"
              ? "This name served more than that: a larger window, a longer answer, images or an effort. Runs under way may count on it. Give the smaller model another name, or say that you mean it."
              : failure.text}
            {failure.code === "gateway_model_narrower" && (
              <Checkbox className="mt-2" label="Offer less under the same name" checked={force} onChange={(e) => setForce(e.target.checked)} />
            )}
          </InlineBanner>
        )}
      </div>
    </Drawer>
  );
}
