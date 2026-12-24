// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useSyncExternalStore } from "react";
import { recordSessionIdentity } from "@/api/signOutMachine";
import { ApiError } from "@/api/auth";
import { expectNoViolationsStrict, setupMatchMedia } from "@/__tests__/a11y/axeHelpers";
import { continueChallenge, consumeStudioChallenge, currentSignIn, forgetSignIn, subscribeSignIn, safeDestination } from "./signInAttempt";
import { consumeProofReturn, freshLoginURL } from "./freshProof";
import VerifySignIn from "./VerifySignIn";

const deps = vi.hoisted(() => ({
  adopt: vi.fn(), send: vi.fn(), signIn: vi.fn(), signedOut: vi.fn(), navigate: vi.fn(),
}));

vi.mock("@/api/auth", async (original) => ({ ...await original<object>(), sendAuth: deps.send }));
vi.mock("./AuthContext", () => ({
  useAuth: () => ({ completeSignIn: deps.signIn, credentialSignedOut: deps.signedOut,
    user: { id: "owner" }, sessionLineage: "first", adoptStepUp: deps.adopt }),
}));
vi.mock("wouter", () => ({ useLocation: () => ["/login", deps.navigate] }));
setupMatchMedia();
afterEach(() => {
  cleanup();
  forgetSignIn();
  sessionStorage.clear();
  vi.unstubAllGlobals();
  history.replaceState(null, "", "/");
  vi.useRealTimers();
  vi.resetAllMocks();
});

function prompt(method = "totp") {
  return {
    ticket: "one", methods: [method], factors: [{ id: "first", kind: method }],
    expires_at: new Date(Date.now() + 60_000).toISOString(),
  };
}

function required(method = "totp") {
  return new ApiError("Verification required", 403, { error_code: "mfa_required", challenge: prompt(method) });
}

function Gate() {
  const attempt = useSyncExternalStore(subscribeSignIn, currentSignIn);
  return attempt ? <VerifySignIn attempt={attempt} key={attempt.version} /> : null;
}

function sent(index: number) {
  const request = deps.send.mock.calls[index];
  if (!request) throw new Error("Expected a verification request");
  return request[1];
}

function submit(label: string, value: string) {
  fireEvent.change(screen.getByLabelText(label), { target: { value } });
  fireEvent.click(screen.getByRole("button", { name: "Verify" }));
}

it("replaces a chained challenge, clears each form and preserves exact answers", async () => {
  continueChallenge(required("password"), "/studio/account", true);
  deps.send.mockRejectedValueOnce(required()).mockResolvedValueOnce({ user: { id: "owner" } });
  const { container } = render(<Gate />);
  await expectNoViolationsStrict(container, "verification");
  expect(screen.getByText(/new password is in effect/)).toBeTruthy();
  submit("Account password", " exact ");
  await screen.findByLabelText("Authenticator code");
  expect(screen.queryByDisplayValue(" exact ")).toBeNull();
  expect(deps.signIn).not.toHaveBeenCalled();
  submit("Authenticator code", "001234");
  await waitFor(() => expect(deps.navigate).toHaveBeenCalledWith("/studio/account", { replace: true }));
  expect(deps.signIn).toHaveBeenCalledWith({ user: { id: "owner" } }, "delivery");
  expect(deps.send.mock.calls.map(([, init]) => JSON.parse(init.body).code)).toEqual([" exact ", "001234"]);
  expect(currentSignIn()).toBeNull();
});

it("admits only offered methods and distinguishes authenticators", async () => {
  const challenge = prompt();
  challenge.factors.push({ id: "second", kind: "totp" });
  continueChallenge({ status: 403, body: { error_code: "mfa_required", challenge } }, "/studio");
  deps.send.mockRejectedValue(new ApiError("Invalid", 401));
  render(<Gate />);
  fireEvent.change(screen.getByRole("combobox"), { target: { value: "1" } });
  submit("Authenticator code", "000001");
  await screen.findByText(/Invalid or expired proof/);
  expect(deps.send).toHaveBeenCalledOnce();
  expect(JSON.parse(sent(0).body).factor_id).toBe("second");
  expect(deps.signIn).not.toHaveBeenCalled();
  expect(screen.queryByDisplayValue("000001")).toBeNull();
});

it("does not adopt a receipt or a late answer after cancellation", async () => {
  continueChallenge(required("recovery"), "/studio");
  deps.send.mockResolvedValueOnce({ done: true });
  render(<Gate />);
  submit("One-time recovery code", "fixture");
  await screen.findByText(/Only a receipt/);
  expect(deps.signIn).not.toHaveBeenCalled();
  expect(deps.signedOut).toHaveBeenCalledOnce();
  act(() => { continueChallenge(required(), "/studio"); });
  let resolve!: (value: unknown) => void;
  deps.send.mockReturnValueOnce(new Promise(done => { resolve = done; }));
  submit("Authenticator code", "000001");
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  expect(sent(1).signal.aborted).toBe(true);
  await act(async () => { resolve({ user: { id: "owner" } }); });
  expect(deps.signIn).not.toHaveBeenCalled();
  expect(deps.navigate).toHaveBeenCalledOnce();
});

it("sends a link without code and rejects an invalid redirect", async () => {
  continueChallenge(required("link"), "/studio/account?tab=security");
  deps.send.mockResolvedValueOnce({ authorize_url: "data:text/plain,unsupported" });
  render(<Gate />);
  fireEvent.click(screen.getByRole("button", { name: "Continue in browser" }));
  await screen.findByText(/could not confirm/);
  expect(JSON.parse(sent(0).body)).toEqual({
    ticket: "one", factor_id: "first", method: "link", next: "/studio/account?tab=security",
  });
  expect(deps.signIn).not.toHaveBeenCalled();
});

it("forgets an expired live challenge", () => {
  vi.useFakeTimers();
  continueChallenge(required(), "/studio");
  render(<Gate />);
  act(() => vi.advanceTimersByTime(61_000));
  expect(currentSignIn()?.prompt).toBeNull();
  expect(screen.getByRole("button", { name: "Restart sign-in" })).toBeTruthy();
});

it("removes callback data before routing and fails closed on malformed or unsupported choices", () => {
  for (const challenge of [prompt(), prompt("unknown"), { ...prompt(), methods: ["other"] }, null]) {
    const node = document.createElement("script");
    node.id = "iterion-sign-in";
    node.type = "application/json";
    node.textContent = challenge ? JSON.stringify({ challenge, next: "/studio/account" }) : "{";
    document.head.append(node);
    history.replaceState(null, "", "/api/auth/oidc/test/callback?state=example");
    consumeStudioChallenge();
    expect(document.getElementById(node.id)).toBeNull();
    expect(location.href).not.toContain("state=");
    expect(location.pathname).toBe("/login");
    expect(!!currentSignIn()?.prompt).toBe(challenge?.methods[0] === "totp");
    forgetSignIn();
    consumeStudioChallenge();
    expect(currentSignIn()).toBeNull();
  }
  expect(safeDestination("//other.test")).toBe("/studio");
  expect(safeDestination("/path/..//other.test")).toBe("/studio");
});

it("correlates one fresh sign-in in this tab without persisting form data or arbitrary destinations", () => {
  const start = () => {
    const url = new URL(freshLoginURL("owner", "/studio/admin/users?key=private"), location.origin);
    expect(JSON.stringify(sessionStorage)).not.toContain("private");
    const target = url.searchParams.get("next");
    if (!target) throw new Error("Expected a return destination");
    const next = new URL(target, location.origin);
    expect(next.pathname).toBe("/auth/reauth-return");
    return next.search;
  };
  const id = start();
  expect(consumeProofReturn("owner", id)).toBe("/studio/admin/users");
  expect(consumeProofReturn("owner", id)).toBeNull();
  expect(consumeProofReturn("other", start())).toBeNull();
  expect(consumeProofReturn("owner", start() + "1")).toBeNull();
  vi.useFakeTimers();
  const expired = start();
  vi.advanceTimersByTime(11 * 60_000);
  expect(consumeProofReturn("owner", expired)).toBeNull();
});

it.each([
  ["/studio/admin/settings/mfa-policy?next=discard#draft", "/studio/admin/settings/mfa-policy"],
  ["/studio/teams/team-1?tab=discard", "/studio/teams/team-1?tab=mfa-policy"],
  ["/studio/orgs/org_2#discard", "/studio/orgs/org_2?tab=governance"],
  ["/studio/teams/team%2Fdiscard", "/studio/account?tab=security"],
  ["//discard.test/studio/admin/settings/mfa-policy", "/studio/account?tab=security"],
])("restores only a validated MFA review screen from %s", (source, expected) => {
  const login = new URL(freshLoginURL("actor", source), location.origin);
  const destination = new URL(login.searchParams.get("next") ?? "", location.origin);
  expect(JSON.stringify(sessionStorage)).not.toContain("discard");
  expect(consumeProofReturn("actor", destination.search)).toEqual(expected);
  expect(consumeProofReturn("actor", destination.search)).toBeNull();
});

it.each(["owner", "other"])("continues a linked step-up only in its original tab for %s", async actor => {
  const login = new URL(freshLoginURL(actor, "/studio/admin/users"), location.origin);
  const next = login.searchParams.get("next");
  const script = document.createElement("script");
  script.id = "iterion-sign-in";
  script.type = "application/json";
  script.textContent = JSON.stringify({ challenge: prompt(), next, step_up: {
    act_id: "a".repeat(32), category: "account_security", scope: { kind: "account" }, proof_kind: "held",
    maximum_age_seconds: 900, minimum: "aal2",
  } });
  document.head.append(script);
  consumeStudioChallenge();
  recordSessionIdentity({ account: "owner", lineage: "first" });
  deps.adopt.mockResolvedValue(true);
  const verify = vi.fn(async (path: string, init: RequestInit) => {
    expect(path).toBe("/api/me/mfa/step-up/verify");
    const id = new Headers(init.headers).get("Idempotency-Key");
    return Response.json({ act_id: id, user: { id: "owner" }, session_lineage: "second" });
  });
  vi.stubGlobal("fetch", verify);
  render(<Gate />);
  submit("Authenticator code", "fixture");
  if (actor === "owner") {
    await waitFor(() => expect(deps.navigate).toHaveBeenCalledWith(next, { replace: true }));
    expect(deps.adopt).toHaveBeenCalledOnce();
    expect(verify).toHaveBeenCalledOnce();
    expect(consumeProofReturn(actor, new URL(next ?? "", location.origin).search)).toBe("/studio/admin/users");
  } else {
    await screen.findByText(/Verification not confirmed/);
    expect(verify).not.toHaveBeenCalled();
    expect(deps.adopt).not.toHaveBeenCalled();
    expect(deps.navigate).not.toHaveBeenCalled();
  }
  expect(deps.send).not.toHaveBeenCalled();
  expect(deps.signIn).not.toHaveBeenCalled();
});

it("emails a code for a sign-in challenge, keeps it past the first expiry and answers with it", async () => {
  vi.useFakeTimers();
  continueChallenge(required("email_otp"), "/studio");
  const mail = vi.fn(async (_path: string, _init: RequestInit) =>
    Response.json({ expires_at: new Date(Date.now() + 600_000).toISOString() }, { status: 202 }));
  vi.stubGlobal("fetch", mail);
  deps.send.mockResolvedValueOnce({ user: { id: "owner" } });
  render(<Gate />);
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Send code" })); });
  expect(mail).toHaveBeenCalledOnce();
  expect(mail.mock.calls[0]![0]).toBe("/api/auth/mfa/email-otp");
  expect(JSON.parse(mail.mock.calls[0]![1].body as string)).toEqual({ ticket: "one" });
  act(() => vi.advanceTimersByTime(61_000));
  expect(currentSignIn()?.prompt).not.toBeNull();
  fireEvent.change(screen.getByLabelText("Emailed code"), { target: { value: "12345678" } });
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Verify" })); });
  expect(JSON.parse(sent(0).body)).toEqual({ ticket: "one", method: "email_otp", factor_id: "first", code: "12345678" });
  expect(deps.signIn).toHaveBeenCalledOnce();
});

it("keeps the challenge open when the last recovery code cannot complete it", async () => {
  continueChallenge(required("recovery"), "/studio");
  deps.send.mockRejectedValueOnce(new ApiError("refused", 409, { error_code: "mfa_last_code_cannot_continue" }));
  render(<Gate />);
  submit("One-time recovery code", "last-code");
  await screen.findByText("Your last recovery code cannot complete this sign-in and was not used. Choose another method.");
  expect(currentSignIn()?.prompt).not.toBeNull();
  expect(deps.signIn).not.toHaveBeenCalled();
});

it("keeps a step-up open when the last recovery code cannot complete it", async () => {
  const login = new URL(freshLoginURL("owner", "/studio/admin/users"), location.origin);
  const script = document.createElement("script");
  script.id = "iterion-sign-in";
  script.type = "application/json";
  script.textContent = JSON.stringify({ challenge: prompt("recovery"), next: login.searchParams.get("next"), step_up: {
    act_id: "a".repeat(32), category: "account_security", scope: { kind: "account" }, proof_kind: "held",
    maximum_age_seconds: 900, minimum: "aal2",
  } });
  document.head.append(script);
  consumeStudioChallenge();
  recordSessionIdentity({ account: "owner", lineage: "first" });
  const verify = vi.fn(async (_path: string, init: RequestInit) => {
    const id = new Headers(init.headers).get("Idempotency-Key") ?? "";
    return Response.json({ act_id: id, error_code: "mfa_last_code_cannot_continue" }, { status: 409, headers: { "Idempotency-Key": id } });
  });
  vi.stubGlobal("fetch", verify);
  render(<Gate />);
  submit("One-time recovery code", "last-code");
  await screen.findByText("Your last recovery code cannot complete this verification and was not used. Choose another method.");
  expect(verify).toHaveBeenCalledOnce();
  expect(currentSignIn()?.prompt).not.toBeNull();
  expect(deps.adopt).not.toHaveBeenCalled();
  expect(deps.navigate).not.toHaveBeenCalled();
});
