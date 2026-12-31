import { useId, useState } from "react";

import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Card } from "@/components/ui/Card";
import { FieldLabel } from "@/components/ui/FieldLabel";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { Meter } from "@/components/ui/Meter";
import { lacksText, providerDraft, readProvider } from "@/components/Gateway/catalog";
import { eurosText, formatEuros, parseEuros } from "@/components/Gateway/money";
import { useGatewayWrite, type GatewayWrite } from "@/components/Gateway/useGatewayWrite";
import { useConfirm, type Confirmer } from "@/hooks/useConfirm";
import { formatDateTime } from "@/lib/format";
import {
  certifyGatewayModel,
  putGatewayProvider,
  putGatewayRate,
  switchGatewayModel,
  unsuspendGatewayModel,
  type GatewayCatalog,
  type GatewayCertification,
  type GatewayModel,
  type GatewayProvider,
} from "@/api/llmGatewayPlatform";

import { ModelDrawer } from "./ModelDrawer";
import { ProviderDrawer } from "./ProviderDrawer";

/** CatalogPanel is what the gateway serves: the models, who serves them, and the exchange rate. */
export function CatalogPanel({ catalog }: { catalog: GatewayCatalog }) {
  // The drawer follows what is read: it holds a name, never a copy.
  const [open, setOpen] = useState<{ kind: "model" | "provider"; id?: string } | null>(null);
  const list = useGatewayWrite();
  const { confirm, dialog } = useConfirm();
  const close = () => setOpen(null);
  const { providers, models, rate } = catalog;
  return (
    <div className="space-y-6">
      {list.failure && (
        <InlineBanner tone="danger" layout="inline" dismissable onDismiss={list.clear}>{list.failure.text}</InlineBanner>
      )}
      <Card className="space-y-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="text-sm font-medium">Models</h3>
          <Button size="sm" variant="primary" disabled={providers.length === 0} onClick={() => setOpen({ kind: "model" })}>New model</Button>
        </div>
        {models.length === 0 ? (
          <p className="py-3 text-sm text-fg-muted">
            {providers.length === 0 ? "Add a provider first, then the models it serves." : "No model yet."}
          </p>
        ) : (
          <ul className="divide-y divide-border-subtle">
            {models.map((m) => (
              <ModelRow key={m.name} m={m} list={list} confirm={confirm} onEdit={() => setOpen({ kind: "model", id: m.name })} />
            ))}
          </ul>
        )}
      </Card>
      <Card className="space-y-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="text-sm font-medium">Providers</h3>
          <Button size="sm" variant="primary" onClick={() => setOpen({ kind: "provider" })}>New provider</Button>
        </div>
        {providers.length === 0 ? (
          <p className="py-3 text-sm text-fg-muted">No provider yet: the gateway has nobody to send a call to.</p>
        ) : (
          <ul className="divide-y divide-border-subtle">
            {providers.map((p) => (
              <ProviderRow key={p.id} p={p} list={list} confirm={confirm} onEdit={() => setOpen({ kind: "provider", id: p.id })} />
            ))}
          </ul>
        )}
      </Card>
      <RateCard rate={rate} />
      {open?.kind === "model" && (
        <ModelDrawer model={models.find((m) => m.name === open.id)} providers={providers} onClose={close} />
      )}
      {open?.kind === "provider" && <ProviderDrawer provider={providers.find((p) => p.id === open.id)} onClose={close} />}
      {dialog}
    </div>
  );
}

interface RowProps {
  list: GatewayWrite;
  confirm: Confirmer;
  onEdit: () => void;
}

const price = (micros?: number): string => (micros === undefined ? "unknown" : formatEuros(micros));

function ModelRow({ m, list, confirm, onEdit }: RowProps & { m: GatewayModel }) {
  const running = m.certification?.state === "running";
  const cost = m.certification_cost;

  const turnOff = async () => {
    const sure = await confirm({
      title: `Turn ${m.name} off?`,
      message: "Its calls are refused from now on: the runs that use it fail at their next one.",
      confirmLabel: "Turn off",
      confirmVariant: "danger",
    });
    if (sure) await list.run(() => switchGatewayModel(m, false));
  };
  const certify = async (most: number) => {
    const again = m.certified_at
      ? " Its certification stands meanwhile. If a call uses more than what is held for it, the model loses it, and cannot serve before another one passes."
      : "";
    const sure = await confirm({
      title: `Certify ${m.name}${m.certified_at ? " again" : ""}?`,
      message: `It sends some 500 calls to ${m.provider}, to prove that no call can cost more than the gateway holds for it. The provider bills them, up to ${formatEuros(most)} if no call does, and no budget of the gateway counts them.${again}`,
      confirmLabel: `Spend up to ${formatEuros(most)}`,
    });
    if (sure) await list.run(() => certifyGatewayModel(m, most));
  };
  const putBack = async () => {
    const sure = await confirm({
      title: `Put ${m.name} back in service?`,
      message: "A call used more than the gateway had held for it, so a budget may have been passed. Make sure that you know why first: the call is named on this page.",
      confirmLabel: "Put it back",
    });
    if (sure) await list.run(() => unsuspendGatewayModel(m));
  };

  return (
    <li className="flex flex-wrap items-start gap-x-6 gap-y-3 py-3 lg:grid lg:grid-cols-[3fr_2fr_17rem]">
      <div className="min-w-0 basis-64 grow space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="break-all font-mono text-sm font-medium">{m.name}</span>
          <Badge variant={m.enabled ? "success" : "neutral"}>{m.enabled ? "On" : "Off"}</Badge>
          {m.suspended_at && <Badge variant="danger">Suspended</Badge>}
        </div>
        <p className="break-words text-xs text-fg-muted">
          {m.provider} · <span className="font-mono">{m.upstream}</span> · {m.window.toLocaleString("en-US")} tokens
          {m.images && " · images"}
          {m.efforts.length > 0 && ` · efforts ${m.efforts.join(", ")}`}
        </p>
        <p className="text-xs text-fg-muted">
          Per million tokens: input {price(m.input_price)}, cached {price(m.cached_price)}, output {price(m.output_price)}
        </p>
        {m.lacks.length > 0 && (
          <p className={`text-xs ${m.enabled ? "text-danger-fg" : "text-warning-fg"}`}>
            {m.enabled ? "It serves nothing" : "It cannot be turned on"}: {lacksText(m)}.
          </p>
        )}
        {m.suspended_at && (
          <p className="break-words text-xs text-danger-fg">
            Suspended {formatDateTime(m.suspended_at)}: the call <span className="font-mono">{m.suspended_by}</span> used more than was held for it
            {(m.suspended_times ?? 0) > 1 && `, and ${(m.suspended_times ?? 0) - 1} more since`}.
          </p>
        )}
      </div>
      <div className="min-w-0 basis-52 grow"><Certification m={m} c={m.certification} /></div>
      <div className="flex flex-wrap gap-1 lg:justify-end">
        {m.suspended_at && (
          <Button size="sm" aria-label={`Put ${m.name} back in service`} disabled={list.busy} onClick={() => void putBack()}>Put back</Button>
        )}
        {cost !== undefined && (
          <Button
            size="sm"
            aria-label={`Certify ${m.name}${m.certified_at ? " again" : ""}`}
            disabled={list.busy || running}
            onClick={() => void certify(cost)}
          >
            {m.certified_at ? "Certify again" : "Certify"}
          </Button>
        )}
        {m.enabled ? (
          <Button size="sm" aria-label={`Turn ${m.name} off`} disabled={list.busy} onClick={() => void turnOff()}>Turn off</Button>
        ) : (
          <Button
            size="sm"
            aria-label={`Turn ${m.name} on`}
            disabled={list.busy || m.lacks.length > 0}
            onClick={() => void list.run(() => switchGatewayModel(m, true))}
          >
            Turn on
          </Button>
        )}
        <Button size="sm" aria-label={`Edit ${m.name}`} onClick={onEdit}>Edit</Button>
      </div>
    </li>
  );
}

function Certification({ m, c }: { m: GatewayModel; c?: GatewayCertification }) {
  if (c?.state === "running") {
    return (
      <div className="space-y-1">
        <Meter label="Certification" value={c.done} max={c.calls} fixedTone="live" />
        <p className="text-xs text-fg-muted">{formatEuros(c.spent)} of {formatEuros(c.most)} at most</p>
      </div>
    );
  }
  return (
    <div className="space-y-1">
      {m.certified_at && <p className="text-xs text-success-fg">Certified {formatDateTime(m.certified_at)}</p>}
      {/* The last run says nothing of a model that changed since, and a passed one is the line above. */}
      {m.uncertifiable ? (
        <p className="break-words text-xs text-warning-fg">It cannot be certified {m.certified_at && "again "}as it is: {m.uncertifiable}.</p>
      ) : c && !c.current ? (
        <p className="text-xs text-fg-muted">
          Changed since its last certification, which cost {c.state === "interrupted" && "at least "}{formatEuros(c.spent)}.
        </p>
      ) : c?.state === "failed" ? (
        <p className="break-words text-xs text-danger-fg">
          {m.certified_at ? "Its last certification" : "Certification"} failed {formatDateTime(c.ended_at)}, for {formatEuros(c.spent)}: {c.why || "no reason was kept"}
        </p>
      ) : c?.state === "interrupted" ? (
        <p className="text-xs text-warning-fg">
          {m.certified_at ? "Its last certification was" : "Certification"} interrupted. At the last count, it had made {c.done} of {c.calls} calls
          for {formatEuros(c.spent)}; the provider may bill more. Nothing starts it again but you.
        </p>
      ) : (
        !m.certified_at && <p className="text-xs text-fg-muted">Never certified.</p>
      )}
    </div>
  );
}

function ProviderRow({ p, list, confirm, onEdit }: RowProps & { p: GatewayProvider }) {
  const name = p.name || p.id;
  const turn = async (enabled: boolean) => {
    const sure = enabled || await confirm({
      title: `Turn ${name} off?`,
      message: "Every model it serves is refused from now on.",
      confirmLabel: "Turn off",
      confirmVariant: "danger",
    });
    const body = readProvider({ ...providerDraft(p), enabled }, p);
    if (sure && !("error" in body)) await list.run(() => putGatewayProvider(body));
  };
  return (
    <li className="flex flex-wrap items-start gap-x-6 gap-y-3 py-3">
      <div className="min-w-0 basis-64 grow space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="break-words text-sm font-medium">{name}</span>
          <Badge variant={p.enabled ? "success" : "neutral"}>{p.enabled ? "On" : "Off"}</Badge>
        </div>
        <p className="break-all font-mono text-xs text-fg-muted">{p.base_url}</p>
        <p className="text-xs text-fg-muted">
          {p.key_last4 ? `Key …${p.key_last4}` : "No key"} · {p.all_orgs ? "Every organization" : `${p.orgs.length} organization${p.orgs.length > 1 ? "s" : ""}`}
          {p.failures_unbilled && " · failed calls are not billed"}
        </p>
      </div>
      <div className="flex flex-wrap gap-1">
        <Button size="sm" aria-label={`Turn ${name} ${p.enabled ? "off" : "on"}`} disabled={list.busy} onClick={() => void turn(!p.enabled)}>
          Turn {p.enabled ? "off" : "on"}
        </Button>
        <Button size="sm" aria-label={`Edit ${name}`} onClick={onEdit}>Edit</Button>
      </div>
    </li>
  );
}

function RateCard({ rate }: { rate: GatewayCatalog["rate"] }) {
  const id = useId();
  const { busy, failure, run } = useGatewayWrite();
  // What is typed holds for the rate that was on the screen.
  const [typed, setTyped] = useState<{ rev: number; text: string } | null>(null);
  const text = typed?.rev === rate.rev ? typed.text : rate.usd > 0 ? eurosText(rate.usd) : "";
  const usd = parseEuros(text);
  return (
    <Card className="space-y-2">
      <h3 className="text-sm font-medium">Exchange rate</h3>
      <p className="text-xs text-fg-muted">
        The gateway counts in euros, and the caps of iterion's runs in dollars. This rate changes no budget here.
      </p>
      <form
        className="flex flex-wrap items-end gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          if (usd) void run(() => putGatewayRate(rate.rev, usd));
        }}
      >
        <div className="w-40">
          <FieldLabel htmlFor={id}>Dollars for one euro</FieldLabel>
          <Input
            id={id}
            size="md"
            inputMode="decimal"
            autoComplete="off"
            placeholder="1.17"
            error={text.trim() !== "" && !usd}
            value={text}
            onChange={(e) => setTyped({ rev: rate.rev, text: e.target.value })}
          />
        </div>
        <Button size="md" type="submit" loading={busy} disabled={!usd || usd === rate.usd}>Save the rate</Button>
        {rate.at && <span className="text-xs text-fg-muted">Since {formatDateTime(rate.at)}</span>}
      </form>
      {rate.usd === 0 && <p className="text-xs text-warning-fg">No model can be turned on without it.</p>}
      {failure && <InlineBanner tone="danger" layout="inline">{failure.text}</InlineBanner>}
    </Card>
  );
}
