import { useState } from "react";

import { Button } from "@/components/ui/Button";
import { CopyButton } from "@/components/ui/CopyButton";
import { Dialog } from "@/components/ui/Dialog";
import { InlineBanner } from "@/components/ui/InlineBanner";
import type { GatewayCallable, GatewayIssued } from "@/api/llmGateway";

import { Connect } from "./Connect";

/**
 * SecretDialog shows a secret once. Nothing keeps it but the state of who opened
 * this, so only its button closes it: a click beside it would lose the secret.
 */
export function SecretDialog({
  issued,
  baseURL,
  models,
  onClose,
}: {
  issued: GatewayIssued;
  baseURL?: string;
  /** What its owner may call; the key may have a shorter list. */
  models: GatewayCallable[];
  onClose: () => void;
}) {
  const only = issued.key.budget.models;
  const [refused, setRefused] = useState(false);
  return (
    <Dialog
      open
      hideClose
      onOpenChange={() => {}}
      widthClass="max-w-2xl"
      title={`Key ${issued.key.name || issued.key.last4}`}
      description="Copy it now: it is kept nowhere and cannot be shown again."
      footer={<Button variant="primary" onClick={onClose}>I saved it, close</Button>}
    >
      <div className="space-y-5">
        <div className="flex items-center gap-2 rounded border border-border-default bg-surface-0 p-3">
          <code className="min-w-0 flex-1 break-all font-mono text-sm">{issued.secret}</code>
          <CopyButton value={issued.secret} describes="the key" onCopied={() => setRefused(false)} onRefused={() => setRefused(true)} />
        </div>
        {refused && (
          <InlineBanner tone="warning" layout="inline" title="The browser did not allow the copy">
            Select the key above and copy it by hand before you close this.
          </InlineBanner>
        )}
        <section className="space-y-2">
          <h3 className="text-sm font-medium">Connect your tool</h3>
          <Connect baseURL={baseURL} models={only.length > 0 ? models.filter((m) => only.includes(m.name)) : models} />
        </section>
      </div>
    </Dialog>
  );
}
