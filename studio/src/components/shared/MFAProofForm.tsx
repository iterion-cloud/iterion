import { useRef, useState } from "react";
import { Button, Input, Select } from "@/components/ui";

interface ProofProps {
  factors: { id: string; kind: string }[];
  onCancel: () => void;
  onAnswer: (choice: number, answer: string) => Promise<void>;
}

export default function MFAProofForm({ factors, onCancel, onAnswer }: ProofProps) {
  const sending = useRef(false);
  const [choice, setChoice] = useState(0);
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const kind = factors[choice]?.kind;
  const recovery = kind === "recovery";
  const password = kind === "password";
  const link = kind === "link";
  const answer = link ? "" : password ? code : code.trim();
  const canSubmit = !busy && !!kind && (link || !!answer);
  const submit = async () => {
    if (!canSubmit) return;
    if (sending.current) return;
    sending.current = true;
    setBusy(true);
    setCode("");
    try {
      await onAnswer(choice, answer);
    } finally {
      sending.current = false;
      setBusy(false);
    }
  };

  return (
      <form className="flex flex-col gap-3" onSubmit={(event) => {
        event.preventDefault();
        void submit();
      }}>
        {factors.length > 1 && (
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
              {factors.map((factor, index) => (
                <option key={index} value={index}>
                  {factor.kind === "link" ? (factors.filter(f => f.kind === "link").length > 1 ? `Linked SSO identity (${factor.id})` : "Linked SSO identity")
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
  );
}
