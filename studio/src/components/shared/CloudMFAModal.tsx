import { useState } from "react";

import { Button, Dialog, Input, Select } from "@/components/ui";
import { desktop, type CloudMFAPrompt } from "@/lib/desktopBridge";

interface Props {
  prompt: CloudMFAPrompt;
  onChallenge: (prompt: CloudMFAPrompt) => void;
  onVerified: () => void;
  onCancel: () => void;
  onFailed: () => void;
}

// The native side keeps the challenge ticket. This form only sees a local
// handle and the public choice list. Leaving the dialog cancels the handle.
export default function CloudMFAModal({ prompt, onChallenge, onVerified, onCancel, onFailed }: Props) {
  const [choice, setChoice] = useState(0);
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const kind = prompt.factors[choice]?.kind;
  const recovery = kind === "recovery";
  const password = kind === "password";
  const link = kind === "link";
  const answer = link ? "" : password ? code : code.trim();
  const canSubmit = !busy && (link || !!answer);
  const submit = async () => {
    if (!canSubmit) return;
    setBusy(true);
    setCode("");
    try {
      const result = await desktop.verifyCloudMFA(prompt.id, choice, answer);
      if (result.challenge) onChallenge(result.challenge);
      else if (result.project || result.user) onVerified();
      else onFailed();
    } catch {
      onFailed();
    }
  };

  return (
    <Dialog
      open
      title="Verify your sign-in"
      widthClass="max-w-md"
      onOpenChange={(open) => {
        if (!open) onCancel();
      }}
    >
      <form className="flex flex-col gap-3" onSubmit={(event) => {
        event.preventDefault();
        void submit();
      }}>
        {prompt.factors.length > 1 && (
          <label className="flex flex-col gap-1 text-xs font-medium">
            Verification method
            <Select
              size="md"
              value={choice}
              disabled={busy}
              onChange={(event) => {
                setChoice(Number(event.target.value));
                setCode("");
              }}
            >
              {prompt.factors.map((factor, index) => (
                <option key={factor.id} value={index}>
                  {factor.kind === "link" ? "Linked SSO identity"
                    : factor.kind === "password" ? "Account password"
                    : factor.kind === "recovery" ? "Recovery code"
                    : `Authenticator (${factor.id})`}
                </option>
              ))}
            </Select>
          </label>
        )}
        {link ? (
          <p className="text-sm">Confirm your linked SSO identity in your browser, then return to Iterion.</p>
        ) : (
          <label className="flex flex-col gap-1 text-xs font-medium">
            {password ? "Account password" : recovery ? "One-time recovery code" : "Authenticator code"}
            <Input
              autoFocus
              type="password"
              autoComplete={password ? "current-password" : "one-time-code"}
              inputMode={password || recovery ? "text" : "numeric"}
              value={code}
              onChange={(event) => setCode(event.target.value)}
              disabled={busy}
              size="md"
            />
          </label>
        )}
        <div className="flex justify-end gap-2 pt-1">
          <Button type="button" variant="ghost" size="sm" onClick={onCancel}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" size="sm" disabled={!canSubmit}>
            {busy ? "Verifying…" : link ? "Continue in browser" : "Verify"}
          </Button>
        </div>
      </form>
    </Dialog>
  );
}
