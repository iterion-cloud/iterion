import { useEffect, useRef, useState } from "react";
import { Button, Input, Select } from "@/components/ui";
import type { EmailOTPOutcome } from "@/api/emailOTP";
import { formatDateTime } from "@/lib/format";

interface ProofProps {
  factors: { id: string; kind: string }[];
  onCancel: () => void;
  onAnswer: (choice: number, answer: string) => Promise<void>;
  // Emails a code for the chosen mailbox. Without it the form cannot ask
  // for one and the emailed-code method is shown as unavailable here.
  onSendCode?: (choice: number) => Promise<EmailOTPOutcome>;
}

const emailedCode = /^[0-9]{8}$/;

// asciiDigits writes every decimal digit (\p{Nd}) of text as its ASCII
// digit. Unicode assigns decimal digits only in runs of ten code points
// holding 0 to 9, so a digit's value is the number of decimal digits just
// before it, modulo ten.
function asciiDigits(text: string) {
  return text.replace(/\p{Nd}/gu, (digit) => {
    const at = digit.codePointAt(0)!;
    let before = 0;
    while (/^\p{Nd}$/u.test(String.fromCodePoint(at - before - 1))) before++;
    return String(before % 10);
  });
}

// emailedCodeDigits reads what was typed or pasted (NFKC-normalised, so
// full-width digits count, and every script's decimal digits written as
// ASCII, so "١٢٣٤" reads "1234") as the emailed code. Text made only of
// digits, spaces, punctuation and invisible format characters, holding at
// most eight digits, reads as those digits: a code typed so far
// ("1234 5678"). Any other text — a letter, a symbol, a compatibility
// number such as "⑳" that NFKC turns into digits — reads as its one run of
// eight digits between non-digits ("is 12345678.", "Tue, 24 Dec 2026, code
// 12345678"), and with no such run, or several, it stays as it is and the
// form keeps Verify disabled: a wrong guess would spend one of the
// challenge's attempts, and a selection from inside the code to the expiry
// ("5678. It expires at 15:04") holds eight scattered digits. The field
// carries no maxlength, which a browser applies to a paste before the
// digits are read.
function emailedCodeDigits(value: string) {
  const text = asciiDigits(value.normalize("NFKC"));
  const digits = text.replace(/[^0-9]/g, "");
  if (digits.length <= 8 && /^[\p{Nd}\p{Z}\p{P}\p{Cf}\s]*$/u.test(value)) return digits;
  const runs = text.match(/(?<![0-9])[0-9]{8}(?![0-9])/g) ?? [];
  return runs.length === 1 ? runs[0] : text;
}

function factorLabel(factor: { id: string; kind: string }, factors: { kind: string }[]) {
  switch (factor.kind) {
    case "link": return factors.filter(f => f.kind === "link").length > 1 ? `Linked SSO identity (${factor.id})` : "Linked SSO identity";
    case "password": return "Account password";
    case "recovery": return "Recovery code";
    case "email_otp": return "Emailed code";
    default: return `Authenticator (${factor.id})`;
  }
}

// Seconds left until at, rounded up, while a wait is pending.
function useCountdown(at: number | undefined) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (at === undefined || at <= Date.now()) return;
    setNow(Date.now());
    const timer = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(timer);
  }, [at]);
  return at === undefined || at <= now ? 0 : Math.ceil((at - now) / 1000);
}

function sendNotice(outcome: EmailOTPOutcome | "failed" | undefined, wait: number) {
  if (!outcome) return "We email an 8-digit code to your account address. It is valid for 10 minutes.";
  if (outcome === "failed") return "Could not send a code. Try again or choose another method.";
  switch (outcome.kind) {
    case "sent": return `Code sent. It is valid until ${formatDateTime(new Date(outcome.expiresAt).toISOString())}.` +
      (outcome.resendAt === undefined ? " No other code can be sent for this verification." : "");
    case "throttled": return wait > 0 ? `Too many codes requested. Try again in ${wait} s.` : "You can request a code again.";
    case "exhausted": return "The last code for this verification was already sent. Enter it, or restart sign-in for a new one.";
    case "unavailable": return "The code could not be emailed. Try again later or choose another method.";
    case "not_offered": return "Emailed codes are not available for this verification. Choose another method.";
    case "gone": return "This verification expired or was already used. Restart sign-in.";
  }
}

export default function MFAProofForm({ factors, onCancel, onAnswer, onSendCode }: ProofProps) {
  const sending = useRef(false);
  const mailing = useRef(false);
  const [choice, setChoice] = useState(0);
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [mailBusy, setMailBusy] = useState(false);
  const [mail, setMail] = useState<EmailOTPOutcome | "failed">();
  const [mailed, setMailed] = useState(false);
  const kind = factors[choice]?.kind;
  const recovery = kind === "recovery";
  const password = kind === "password";
  const link = kind === "link";
  const email = kind === "email_otp";
  const answer = link ? "" : password ? code : code.trim();
  const waitUntil = mail && mail !== "failed"
    ? mail.kind === "sent" ? mail.resendAt : mail.kind === "throttled" ? mail.retryAt : undefined
    : undefined;
  const wait = useCountdown(waitUntil);
  const closed = mail !== undefined && mail !== "failed" &&
    (mail.kind === "exhausted" || mail.kind === "not_offered" || mail.kind === "gone" ||
      (mail.kind === "sent" && mail.resendAt === undefined));
  const canMail = !!onSendCode && email && !busy && !mailBusy && !closed && wait === 0;
  const canSubmit = !busy && !!kind && (link || (email ? mailed && emailedCode.test(answer) : !!answer));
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
  const sendCode = async () => {
    if (!canMail || !onSendCode || mailing.current) return;
    mailing.current = true;
    setMailBusy(true);
    try {
      const outcome = await onSendCode(choice);
      setMail(outcome);
      if (outcome.kind === "sent" || outcome.kind === "exhausted") setMailed(true);
    } catch {
      setMail("failed");
    } finally {
      mailing.current = false;
      setMailBusy(false);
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
                <option key={index} value={index}>{factorLabel(factor, factors)}</option>
              ))}
            </Select>
          </label>
        )}
        {link ? (
          <p className="text-sm">Confirm your linked SSO identity in your browser, then return to Iterion.</p>
        ) : email && !onSendCode ? (
          <p className="text-sm">Emailed codes cannot be requested here. Choose another method or sign in from a browser.</p>
        ) : (
          <>
            {email && (
              <div className="flex flex-col gap-2">
                <p className="text-sm" role="status">{mailBusy ? "Sending a code…" : sendNotice(mail, wait)}</p>
                <div>
                  <Button type="button" variant="secondary" size="sm" disabled={!canMail} onClick={() => void sendCode()}>
                    {wait > 0 ? `Resend code in ${wait} s` : mailed ? "Resend code" : "Send code"}
                  </Button>
                </div>
              </div>
            )}
            {(!email || mailed) && (
              <label className="flex flex-col gap-1 text-xs font-medium">
                {password ? "Account password" : recovery ? "One-time recovery code" : email ? "Emailed code" : "Authenticator code"}
                <Input
                  autoFocus
                  type="password"
                  autoComplete={password ? "current-password" : "one-time-code"}
                  inputMode={password || recovery ? "text" : "numeric"}
                  value={code}
                  onChange={(event) => setCode(email ? emailedCodeDigits(event.target.value) : event.target.value)}
                  disabled={busy}
                  size="md"
                />
              </label>
            )}
          </>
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
