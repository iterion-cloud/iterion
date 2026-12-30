import { Button } from "@/components/ui/Button";
import { CopyButton } from "@/components/ui/CopyButton";
import { Dialog } from "@/components/ui/Dialog";
import type { GatewayIssued } from "@/api/llmGateway";

import { Connect } from "./Connect";

/**
 * SecretDialog shows a secret once. Nothing keeps it but the state of who opened
 * this, so only its button closes it: a click beside it would lose the secret.
 */
export function SecretDialog({
  issued,
  baseURL,
  offered,
  onClose,
}: {
  issued: GatewayIssued;
  baseURL?: string;
  offered: string[];
  onClose: () => void;
}) {
  const models = issued.key.budget.models;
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
          <CopyButton value={issued.secret} describes="the key" />
        </div>
        <Connect baseURL={baseURL} offered={models.length > 0 ? offered.filter((m) => models.includes(m)) : offered} />
      </div>
    </Dialog>
  );
}
