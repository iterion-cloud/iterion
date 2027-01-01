import { useId, useState } from "react";

import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { Combobox } from "@/components/ui/Combobox";
import { Drawer } from "@/components/ui/Drawer";
import { FieldLabel } from "@/components/ui/FieldLabel";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { RadioGroup } from "@/components/ui/RadioGroup";
import { cuts, providerDraft, readProvider } from "@/components/Gateway/catalog";
import { Changed } from "@/components/Gateway/Changed";
import { ReadFailure } from "@/components/Gateway/ReadFailure";
import { useGatewayWrite } from "@/components/Gateway/useGatewayWrite";
import { useConfirm } from "@/hooks/useConfirm";
import { putGatewayProvider, type GatewayProvider } from "@/api/llmGatewayPlatform";

import { useGatewayOrgs } from "./useGatewayOrgs";

/** ProviderDrawer adds a provider, or changes one. Its key goes in and never comes out. */
export function ProviderDrawer({ provider, onClose }: { provider?: GatewayProvider; onClose: () => void }) {
  const id = useId();
  const { orgs, query: names } = useGatewayOrgs();
  const { confirm, dialog } = useConfirm();
  const [opened, setOpened] = useState(provider);
  const [draft, setDraft] = useState(() => providerDraft(provider));
  const [invalid, setInvalid] = useState<string | null>(null);
  const { busy, failure, run } = useGatewayWrite();
  const changed = provider?.rev !== opened?.rev;
  const set = (part: Partial<typeof draft>) => setDraft((d) => ({ ...d, ...part }));
  const nameOf = (org: string) => orgs.find((o) => o.id === org)?.name ?? org;

  const save = async () => {
    const body = readProvider(draft, opened);
    setInvalid("error" in body ? body.error : null);
    if ("error" in body) return;
    const cut = opened && cuts(opened, body, nameOf);
    const sure = !cut || await confirm({ title: `Save ${opened.name || opened.id}?`, message: cut, confirmLabel: "Save", confirmVariant: "danger" });
    if (sure && await run(() => putGatewayProvider(body))) onClose();
  };

  return (
    <Drawer
      open
      onOpenChange={(v) => { if (!v) onClose(); }}
      title={opened ? `Provider ${opened.name || opened.id}` : "New provider"}
      description="A company that serves models over the OpenAI API, and the account that pays it."
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>Cancel</Button>
          <Button variant="primary" loading={busy} disabled={changed} onClick={() => void save()}>Save the provider</Button>
        </>
      }
    >
      <div className="space-y-4">
        {changed && <Changed what="provider" onTake={() => { setOpened(provider); setDraft(providerDraft(provider)); }} />}
        {!opened && (
          <div>
            <FieldLabel htmlFor={`${id}-id`}>ID, which does not change</FieldLabel>
            <Input id={`${id}-id`} size="md" autoComplete="off" placeholder="scaleway" value={draft.id} onChange={(e) => set({ id: e.target.value })} />
          </div>
        )}
        <div>
          <FieldLabel htmlFor={`${id}-name`}>Name</FieldLabel>
          <Input id={`${id}-name`} size="md" autoComplete="off" placeholder="Scaleway" value={draft.name} onChange={(e) => set({ name: e.target.value })} />
        </div>
        <div>
          <FieldLabel htmlFor={`${id}-url`}>Address of its OpenAI-compatible API</FieldLabel>
          <Input
            id={`${id}-url`}
            size="md"
            type="url"
            className="font-mono"
            autoComplete="off"
            placeholder="https://api.example.com/v1"
            value={draft.baseURL}
            onChange={(e) => set({ baseURL: e.target.value })}
          />
        </div>
        <div>
          <FieldLabel htmlFor={`${id}-key`}>
            {opened?.key_last4 ? `Its key: …${opened.key_last4}. Empty keeps it` : "Its key"}
          </FieldLabel>
          <Input
            id={`${id}-key`}
            size="md"
            type="password"
            className="font-mono"
            // Not "off": a browser ignores that here, and fills in the saved
            // password of the account.
            autoComplete="new-password"
            value={draft.key}
            onChange={(e) => set({ key: e.target.value })}
          />
          <p className="mt-1 text-xs text-fg-muted">It is sealed for this address. No page and no answer shows it again.</p>
        </div>
        <RadioGroup
          name={`${id}-orgs`}
          label="Whom it serves"
          value={draft.allOrgs ? "all" : "some"}
          onChange={(v) => set({ allOrgs: v === "all" })}
          options={[
            { value: "all", label: "Every organization that has a budget" },
            { value: "some", label: "Only these organizations" },
          ]}
        />
        {!draft.allOrgs && (
          <div className="space-y-2 pl-6">
            <ReadFailure what="The list of the organizations" query={names} />
            {draft.orgs.map((o) => (
              <div key={o} className="flex items-center gap-2 text-sm">
                <span className="min-w-0 break-words">{nameOf(o)}</span>
                <Button size="sm" variant="ghost" aria-label={`Remove ${nameOf(o)}`} onClick={() => set({ orgs: draft.orgs.filter((x) => x !== o) })}>
                  Remove
                </Button>
              </div>
            ))}
            <Combobox
              value=""
              options={orgs.filter((o) => !draft.orgs.includes(o.id)).map((o) => ({ value: o.id, label: o.name, description: o.id }))}
              placeholder="Add an organization, by name or ID…"
              onChange={(o) => { if (o && !draft.orgs.includes(o)) set({ orgs: [...draft.orgs, o] }); }}
              freeSolo
            />
          </div>
        )}
        <div className="flex flex-col gap-2">
          <Checkbox label="On: its models can serve" checked={draft.enabled} onChange={(e) => set({ enabled: e.target.checked })} />
          <Checkbox
            label="The provider does not charge for the calls that it fails"
            checked={draft.failuresUnbilled}
            onChange={(e) => set({ failuresUnbilled: e.target.checked })}
          />
          <p className="pl-6 text-xs text-fg-muted">
            Tick it only if its terms of billing say so: such a call then costs the budgets nothing. Without it, a call
            that fails after it was sent counts for all that it could have cost.
          </p>
        </div>
        {invalid && <InlineBanner tone="danger" layout="inline">{invalid}</InlineBanner>}
        {failure && !changed && <InlineBanner tone="danger" layout="inline">{failure.text}</InlineBanner>}
        {dialog}
      </div>
    </Drawer>
  );
}
