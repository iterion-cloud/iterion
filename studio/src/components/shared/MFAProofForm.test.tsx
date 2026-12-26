// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { EmailOTPOutcome } from "@/api/emailOTP";
import MFAProofForm from "./MFAProofForm";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

const factors = [{ id: "first", kind: "totp" }, { id: "mailbox", kind: "email_otp" }];

function mount(send?: (choice: number) => Promise<EmailOTPOutcome>) {
  const answer = vi.fn(async () => {});
  render(<MFAProofForm factors={factors} onAnswer={answer} onCancel={() => {}} onSendCode={send} />);
  fireEvent.change(screen.getByRole("combobox"), { target: { value: "1" } });
  return answer;
}

const button = (name: string | RegExp) => screen.getByRole("button", { name });

// paste delivers text to input as a browser does: a maxlength cuts the
// pasted text before the input event (jsdom's change event does not).
function paste(input: HTMLElement, text: string) {
  const field = input as HTMLInputElement;
  fireEvent.change(field, { target: { value: field.maxLength >= 0 ? text.slice(0, field.maxLength) : text } });
}

async function click(name: string | RegExp) {
  await act(async () => { fireEvent.click(button(name)); });
}

it("sends a code for the chosen mailbox, then verifies an 8-digit answer", async () => {
  const send = vi.fn(async (): Promise<EmailOTPOutcome> => ({ kind: "sent", expiresAt: Date.now() + 600_000, resendAt: Date.now() + 60_000 }));
  const answer = mount(send);
  expect(screen.getByRole("option", { name: "Emailed code" })).toBeTruthy();
  expect(screen.queryByLabelText("Emailed code")).toBeNull();
  expect((button("Verify") as HTMLButtonElement).disabled).toBe(true);
  await click("Send code");
  expect(send).toHaveBeenCalledWith(1);
  expect(screen.getByRole("status").textContent).toMatch(/Code sent/);
  paste(screen.getByLabelText("Emailed code"), "1234567");
  expect((button("Verify") as HTMLButtonElement).disabled).toBe(true);
  paste(screen.getByLabelText("Emailed code"), " 12345678 ");
  await click("Verify");
  expect(answer).toHaveBeenCalledWith(1, "12345678");
});

it("reads a pasted selection of the mail as its eight digits", async () => {
  for (const text of [" 12345678", "\u00a012345678", "is 12345678", "12345678.", "1234 5678", "1234-5678", "1234\u200b5678"]) {
    const send = vi.fn(async (): Promise<EmailOTPOutcome> => ({ kind: "sent", expiresAt: Date.now() + 600_000, resendAt: Date.now() + 60_000 }));
    const answer = mount(send);
    await click("Send code");
    paste(screen.getByLabelText("Emailed code"), text);
    expect((button("Verify") as HTMLButtonElement).disabled, JSON.stringify(text)).toBe(false);
    await click("Verify");
    expect(answer).toHaveBeenCalledWith(1, "12345678");
    cleanup();
  }
});

it("reads a pasted selection by its one eight-digit run, full-width digits included", async () => {
  const mail = "Your iterion verification code is 12345678.\n\nIt expires at 15:04 UTC and can be used once. If you did not try to sign in,\nsomeone may know your password: change it in your account security\nsettings.";
  // Text holding a letter reads as its one delimited run of eight digits;
  // digits, spaces and punctuation alone read as their digits.
  for (const text of ["Tue, 24 Dec 2026 code 12345678", mail, "code \uff11\uff12\uff13\uff14\uff15\uff16\uff17\uff18", "\uff11\uff12\uff13\uff14\uff15\uff16\uff17\uff18", "\uff11\uff12\uff13\uff14 \uff15\uff16\uff17\uff18"]) {
    const send = vi.fn(async (): Promise<EmailOTPOutcome> => ({ kind: "sent", expiresAt: Date.now() + 600_000, resendAt: Date.now() + 60_000 }));
    const answer = mount(send);
    await click("Send code");
    paste(screen.getByLabelText("Emailed code"), text);
    expect((button("Verify") as HTMLButtonElement).disabled, JSON.stringify(text)).toBe(false);
    await click("Verify");
    expect(answer, JSON.stringify(text)).toHaveBeenCalledWith(1, "12345678");
    cleanup();
  }
});

it("reads a code typed or pasted in Arabic-Indic, Devanagari or other decimal digits as its ASCII digits", async () => {
  const arabic = "\u0661\u0662\u0663\u0664\u0665\u0666\u0667\u0668";
  const devanagari = "\u0967\u0968\u0969\u096a\u096b\u096c\u096d\u096e";
  // Eastern Pwo Karen digits (U+116DA–U+116E3) follow the Myanmar Pa-O
  // digits with no gap: "1" is the eleventh decimal digit in a row.
  const karen = "\u{116db}\u{116dc}\u{116dd}\u{116de}\u{116df}\u{116e0}\u{116e1}\u{116e2}";
  for (const text of [arabic, devanagari, karen, `code ${arabic}`, "\u0661\u0662\u0663\u0664 \u0665\u0666\u0667\u0668", "\u0967\u0968\u0969\u096a-\u096b\u096c\u096d\u096e"]) {
    for (const how of ["typed", "pasted"]) {
      const send = vi.fn(async (): Promise<EmailOTPOutcome> => ({ kind: "sent", expiresAt: Date.now() + 600_000, resendAt: Date.now() + 60_000 }));
      const answer = mount(send);
      await click("Send code");
      const field = screen.getByLabelText("Emailed code") as HTMLInputElement;
      if (how === "pasted") {
        paste(field, text);
      } else {
        // One key at a time: each key appends its character to what the
        // field already holds.
        for (const key of text) fireEvent.change(field, { target: { value: field.value + key } });
      }
      expect(field.value, `${how} ${JSON.stringify(text)}`).toBe("12345678");
      expect((button("Verify") as HTMLButtonElement).disabled, `${how} ${JSON.stringify(text)}`).toBe(false);
      await click("Verify");
      expect(answer, `${how} ${JSON.stringify(text)}`).toHaveBeenCalledWith(1, "12345678");
      cleanup();
    }
  }
});

it("keeps Verify disabled when a paste holds no single eight-digit code", async () => {
  // A selection from inside the code to the expiry holds eight digits, as
  // does a text whose letters or compatibility numbers sit between digits:
  // none of them is one delimited run.
  for (const text of ["24 Dec 2026, code 1234567", "123456789", "codes 12345678 and 87654321", "20261224 12345678", "\u0661\u0662\u0663\u0664\u0665\u0666\u0667\u0668\u0669",
    "5678.\n\nIt expires at 15:04 UTC and can be used once.", "5678.\nIt expires at 15:04 UTC", "\u2473 345678", "12a34b56c78", "code: 1234 5678"]) {
    const send = vi.fn(async (): Promise<EmailOTPOutcome> => ({ kind: "sent", expiresAt: Date.now() + 600_000, resendAt: Date.now() + 60_000 }));
    const answer = mount(send);
    await click("Send code");
    paste(screen.getByLabelText("Emailed code"), text);
    expect((button("Verify") as HTMLButtonElement).disabled, JSON.stringify(text)).toBe(true);
    await act(async () => { fireEvent.submit(button("Verify").closest("form")!); });
    expect(answer, JSON.stringify(text)).not.toHaveBeenCalled();
    cleanup();
  }
});

it("counts down to the announced resend time before another send", async () => {
  vi.useFakeTimers();
  const send = vi.fn(async (): Promise<EmailOTPOutcome> => ({ kind: "sent", expiresAt: Date.now() + 600_000, resendAt: Date.now() + 60_000 }));
  mount(send);
  await click("Send code");
  const resend = button(/Resend code in 60 s/) as HTMLButtonElement;
  expect(resend.disabled).toBe(true);
  await act(async () => { vi.advanceTimersByTime(59_000); });
  expect((button(/Resend code in 1 s/) as HTMLButtonElement).disabled).toBe(true);
  await act(async () => { vi.advanceTimersByTime(1_000); });
  await click("Resend code");
  expect(send).toHaveBeenCalledTimes(2);
});

it("honours a throttled send's Retry-After", async () => {
  vi.useFakeTimers();
  const send = vi.fn(async (): Promise<EmailOTPOutcome> => ({ kind: "throttled", retryAt: Date.now() + 30_000 }));
  mount(send);
  await click("Send code");
  expect(screen.getByRole("status").textContent).toBe("Too many codes requested. Try again in 30 s.");
  expect((button(/in 30 s/) as HTMLButtonElement).disabled).toBe(true);
  expect(screen.queryByLabelText("Emailed code")).toBeNull();
  await act(async () => { vi.advanceTimersByTime(30_000); });
  expect((button("Send code") as HTMLButtonElement).disabled).toBe(false);
});

it("stops sending after the last code and after a send that cannot be resent", async () => {
  const exhausted = vi.fn(async (): Promise<EmailOTPOutcome> => ({ kind: "exhausted" }));
  const answer = mount(exhausted);
  await click("Send code");
  expect(screen.getByRole("status").textContent).toMatch(/last code for this verification was already sent/);
  expect((button("Resend code") as HTMLButtonElement).disabled).toBe(true);
  fireEvent.change(screen.getByLabelText("Emailed code"), { target: { value: "87654321" } });
  await click("Verify");
  expect(answer).toHaveBeenCalledWith(1, "87654321");
  cleanup();
  const last = vi.fn(async (): Promise<EmailOTPOutcome> => ({ kind: "sent", expiresAt: Date.now() + 600_000 }));
  mount(last);
  await click("Send code");
  expect(screen.getByRole("status").textContent).toMatch(/No other code can be sent/);
  expect((button("Resend code") as HTMLButtonElement).disabled).toBe(true);
});

it("shows the not-offered state of a dormant method and keeps the form unanswerable", async () => {
  const send = vi.fn(async (): Promise<EmailOTPOutcome> => ({ kind: "not_offered" }));
  mount(send);
  await click("Send code");
  expect(screen.getByRole("status").textContent).toBe("Emailed codes are not available for this verification. Choose another method.");
  expect((button("Send code") as HTMLButtonElement).disabled).toBe(true);
  expect(screen.queryByLabelText("Emailed code")).toBeNull();
  expect((button("Verify") as HTMLButtonElement).disabled).toBe(true);
});

it("lets the user ask again after an unavailable mailer or a failed send", async () => {
  const send = vi.fn<(choice: number) => Promise<EmailOTPOutcome>>()
    .mockResolvedValueOnce({ kind: "unavailable" }).mockRejectedValueOnce(new Error("offline"));
  mount(send);
  await click("Send code");
  expect(screen.getByRole("status").textContent).toMatch(/could not be emailed/);
  await click("Send code");
  expect(screen.getByRole("status").textContent).toMatch(/Could not send a code/);
  expect((button("Send code") as HTMLButtonElement).disabled).toBe(false);
  expect(screen.queryByLabelText("Emailed code")).toBeNull();
});

it("refuses the emailed code where no send is available", () => {
  mount();
  expect(screen.getByText(/Emailed codes cannot be requested here/)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Send code" })).toBeNull();
  expect((button("Verify") as HTMLButtonElement).disabled).toBe(true);
});
