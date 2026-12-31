// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import { expectNoViolationsStrict, setupMatchMedia } from "@/__tests__/a11y/axeHelpers";
import { ApiError as AuthError, listProviders, revokeAllMySessions } from "@/api/auth";
import { ApiError, currentFormGeneration, currentSessionGeneration } from "@/api/client";
import { listMyTokens, purgeMyToken } from "@/api/pats";
import {
  beginTOTP, finishTOTP, listFactors, regenerateRecovery, removeFactor,
  type Enrollment, type FactorResult,
} from "@/api/mfa";
import { FactorDeliveryProvider } from "../FactorDelivery";
import SecurityPage from "../SecurityPage";

setupMatchMedia();
const auth = {
  status: "authenticated",
  user: { id: "owner", email: "owner@example.test", recovery_pending: false, is_super_admin: true },
  mfaRecordsArmed: true as boolean | undefined,
  mfaRestricted: false,
  accountRestricted: false,
  orgs: [] as { org_id: string; org_name: string; personal?: boolean; teams: { team_id: string; team_name: string }[] }[],
  selectTeam: vi.fn(),
  selectOrg: vi.fn(),
  sessionLineage: "before",
  formLineage: undefined as string | undefined,
  treeStale: false,
  completeSignIn: vi.fn(),
  reloadIdentity: vi.fn(),
  reauthenticate: vi.fn(),
  signOut: vi.fn(),
};

vi.mock("@/auth/AuthContext", () => ({ useAuth: () => auth }));
vi.mock("@/api/mfa", () => ({
  beginTOTP: vi.fn(), listFactors: vi.fn(), finishTOTP: vi.fn(), regenerateRecovery: vi.fn(), removeFactor: vi.fn(),
}));
vi.mock("@/api/client", async original => ({
  ...await original<typeof import("@/api/client")>(), currentSessionGeneration: vi.fn(), currentFormGeneration: vi.fn(),
}));
vi.mock("@/api/auth", async original => ({
  ...await original<typeof import("@/api/auth")>(), listProviders: vi.fn(), revokeAllMySessions: vi.fn(),
}));
vi.mock("@/api/pats", () => ({
  listMyTokens: vi.fn(), disableMyToken: vi.fn(), revokeMyToken: vi.fn(), purgeMyToken: vi.fn(),
}));

const authenticator = { id: "f1", method: "totp", algorithm: "SHA512" };
const recovery = { id: "r1", method: "recovery", algorithm: "recovery" };
const issued: FactorResult = { done: true, replayed: false, act_id: "act", codes: ["first-example", "second-example"] };
const pending = (): Enrollment => ({
  uri: "otpauth://totp/Iterion:example?secret=EXAMPLEA&algorithm=SHA512&digits=6&period=30",
  ticket: "setup-example",
  id: "example",
  expires_at: new Date(Date.now() + 60_000).toISOString(),
  transport_warning: "Use a private connection.",
});

beforeEach(() => {
  vi.resetAllMocks();
  auth.formLineage = undefined;
  Object.assign(auth, { accountRestricted: false, orgs: [], mfaRestricted: false, mfaRecordsArmed: true, sessionLineage: "before", treeStale: false });
  Object.assign(auth.user, { id: "owner", recovery_pending: false });
  vi.mocked(currentSessionGeneration).mockReturnValue(10);
  vi.mocked(currentFormGeneration).mockImplementation(() => currentSessionGeneration());
  vi.mocked(listFactors).mockResolvedValue([]);
  vi.mocked(beginTOTP).mockResolvedValue(pending());
  auth.completeSignIn.mockImplementation(async () => {
    vi.mocked(currentSessionGeneration).mockReturnValue(11);
    auth.sessionLineage = "after";
  });
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  localStorage.clear();
  sessionStorage.clear();
});

function mount() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } });
  const loc = memoryLocation({ path: "/studio/account?tab=security" });
  const root = () => (
    <QueryClientProvider client={qc}>
      <Router hook={loc.hook} base="/studio">
        <FactorDeliveryProvider>
          <SecurityPage />
        </FactorDeliveryProvider>
      </Router>
    </QueryClientProvider>
  );
  const view = render(root());
  return { ...view, qc, loc, refresh: () => view.rerender(root()) };
}

async function press(name: string) {
  fireEvent.click(await screen.findByRole("button", { name }));
}

function confirm(name: string) {
  fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name }));
}

async function verify() {
  const input = await screen.findByLabelText("Authenticator code");
  fireEvent.change(input, { target: { value: "000012" } });
  await press("Verify and add");
}

function hasCodes() {
  return !!screen.queryByText("first-example");
}

describe("account security", () => {
  it("offers a restricted session the teams it can still work in", async () => {
    auth.mfaRestricted = true;
    auth.orgs = [
      { org_id: "o", org_name: "Acme", teams: [{ team_id: "t", team_name: "Tools" }] },
      { org_id: "own", org_name: "Personal", personal: true, teams: [{ team_id: "mine", team_name: "My space" }] },
      { org_id: "empty", org_name: "Bare", teams: [] },
    ];
    auth.selectTeam.mockRejectedValueOnce(new Error("refused for now"));
    const { container } = mount();
    await expectNoViolationsStrict(container, "restricted session with open teams");
    await press("Open Acme / Tools");
    expect(await screen.findByText("refused for now")).toBeTruthy();
    await press("Open My space");
    expect(auth.selectTeam.mock.calls).toEqual([["t"], ["mine"]]);
    await press("Open Bare");
    expect(auth.selectOrg).toHaveBeenCalledWith("empty");
  });

  it("offers no other team when none is open", () => {
    auth.mfaRestricted = true;
    mount();
    expect(screen.queryByText("Work in another team")).toBeNull();
  });

  it("asks an account-restricted session to enrol without calling it restricted", async () => {
    auth.accountRestricted = true;
    auth.orgs = [{ org_id: "o", org_name: "Acme", teams: [{ team_id: "t", team_name: "Tools" }] }];
    mount();
    expect(screen.getByText("Account security")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Back" })).toBeTruthy();
    expect(screen.getByText("Remove access by token ID")).toBeTruthy();
    expect(screen.queryByText("Work in another team")).toBeNull();
    expect(listFactors).not.toHaveBeenCalled();
    await press("Add authenticator");
    expect(beginTOTP).toHaveBeenCalledOnce();
  });

  it("restricted super-admin can begin enrollment without reading inventories", async () => {
    auth.mfaRestricted = true;
    auth.mfaRecordsArmed = undefined;
    auth.user.recovery_pending = true;
    const { container } = mount();
    expect(screen.getByText("Restricted session")).toBeTruthy();
    expect(screen.getByText("Recovery pending")).toBeTruthy();
    expect(screen.getByText(/has not reported/)).toBeTruthy();
    expect(screen.queryByText("Back")).toBeNull();
    expect(screen.queryByText(/Generate recovery codes/)).toBeNull();
    expect(beginTOTP).not.toHaveBeenCalled();
    await expectNoViolationsStrict(container, "restricted sign-in");
    await press("Sign in again");
    expect(auth.reauthenticate).toHaveBeenCalledWith("~/studio/account?tab=security");
    await press("Add authenticator");
    expect(await screen.findByLabelText("Authenticator code")).toBeTruthy();
    expect(listFactors).not.toHaveBeenCalled();
    expect(listMyTokens).not.toHaveBeenCalled();
    expect(listProviders).not.toHaveBeenCalled();
  });

  it("keeps revoked access cleanup explicit and never sends an invalid ID", async () => {
    auth.mfaRestricted = true;
    vi.mocked(purgeMyToken).mockResolvedValue({ invitations_revoked: [], invitations_error: "unavailable" });
    mount();
    fireEvent.click(screen.getByText("Remove access by token ID"));
    const input = screen.getByLabelText("Personal access token ID (UUID)");
    fireEvent.change(input, { target: { value: "invalid" } });
    expect(screen.getByRole<HTMLButtonElement>("button", { name: "Purge revoked" }).disabled).toBe(true);
    fireEvent.change(input, { target: { value: "00000000-0000-4000-8000-000000000001" } });
    await press("Purge revoked");
    expect(purgeMyToken).not.toHaveBeenCalled();
    confirm("Purge revoked");
    expect(await screen.findByText(/Some invitations/)).toBeTruthy();
    expect(screen.queryByText(/request completed/)).toBeNull();
    expect(listMyTokens).not.toHaveBeenCalled();
  });

  it("explains refusal to sign out everywhere if a link would be lost", async () => {
    auth.mfaRestricted = true;
    vi.mocked(revokeAllMySessions).mockRejectedValue(new AuthError("", 403, { error_code: "restricted_session" }));
    mount();
    await press("Sign out everywhere");
    expect(screen.getByText(/will refuse this action/)).toBeTruthy();
    confirm("Sign out everywhere");
    expect(await screen.findByText(/could remove a linked identity/)).toBeTruthy();
    expect(auth.signOut).not.toHaveBeenCalled();
  });

  it.each([[404, /security is unavailable/], [500, /Could not load sign-in methods/]] as const)(
    "reports an inventory failure (%s) separately from an empty result", async (status, title) => {
      vi.mocked(listFactors).mockRejectedValueOnce(new ApiError(status, ""));
      mount();
      expect(screen.getByText(/Loading sign-in methods/)).toBeTruthy();
      expect(await screen.findByText(title)).toBeTruthy();
      expect(screen.queryByText(/No second factor/)).toBeNull();
      expect(screen.queryByText("Add authenticator")).toBeNull();
      await press("Retry");
      expect(await screen.findByText("No second factor enrolled.")).toBeTruthy();
    },
  );

  it("marks readable earlier recovery codes separately from unusable ones", async () => {
    vi.mocked(listFactors)
      .mockResolvedValueOnce([authenticator, { ...recovery, regeneration_recommended: true }])
      .mockResolvedValueOnce([{ ...recovery, unusable: true }]);
    const { qc } = mount();
    expect(await screen.findByText(/earlier key/)).toBeTruthy();
    expect(screen.getByText("Authenticator · f1")).toBeTruthy();
    expect(screen.getByText("SHA512")).toBeTruthy();
    expect(screen.queryByText("Unusable")).toBeNull();
    await act(() => qc.invalidateQueries({ queryKey: ["account-factors"] }));
    expect(await screen.findByText("Unusable")).toBeTruthy();
    expect(screen.queryByText(/earlier key/)).toBeNull();
  });

  it("renders a local QR and manual key, cleans up on cancellation and expires on time", async () => {
    auth.mfaRestricted = true;
    vi.useFakeTimers();
    mount();
    const start = () => act(async () => { fireEvent.click(screen.getByText("Add authenticator")); });
    await start();
    expect(screen.getByLabelText("Authenticator setup QR code").tagName).toBe("svg");
    expect(document.querySelector("img")).toBeNull();
    expect(screen.getByText(/Use a private connection/)).toBeTruthy();
    fireEvent.click(screen.getByText("Enter a setup key manually"));
    expect(!!screen.queryByText("EXAMPLEA")).toBe(true);
    expect(screen.getByText(/SHA512 · 6 digits · every 30 seconds/)).toBeTruthy();
    fireEvent.click(screen.getByText("Cancel"));
    expect(!!screen.queryByText("EXAMPLEA")).toBe(false);
    await start();
    act(() => vi.advanceTimersByTime(61_000));
    expect(!!screen.queryByText("EXAMPLEA")).toBe(false);
    expect(screen.getByText(/Setup expired/)).toBeTruthy();
    expect(finishTOTP).not.toHaveBeenCalled();
  });

  it.each(["pagehide", "generation"])("suppresses late setup after %s", async reason => {
    auth.mfaRestricted = true;
    let finish!: (value: Enrollment) => void;
    vi.mocked(beginTOTP).mockReturnValue(new Promise(resolve => { finish = resolve; }));
    mount();
    await press("Add authenticator");
    if (reason === "pagehide") fireEvent(window, new Event("pagehide"));
    if (reason === "generation") vi.mocked(currentSessionGeneration).mockReturnValue(11);
    await act(async () => finish(pending()));
    expect(!!screen.queryByLabelText("Authenticator code")).toBe(false);
  });

  it("retires a setup key when an in-place proof replaces its lineage", async () => {
    auth.mfaRestricted = true;
    auth.formLineage = "before";
    const { refresh } = mount();
    await press("Add authenticator");
    expect(await screen.findByLabelText("Authenticator code")).toBeTruthy();
    auth.sessionLineage = "successor";
    refresh();
    expect(screen.queryByLabelText("Authenticator code")).toBeNull();
    expect(finishTOTP).not.toHaveBeenCalled();
  });

  it.each(["expired", "invalid"])("rejects an %s setup response before rendering", async reason => {
    auth.mfaRestricted = true;
    const enrollment = pending();
    if (reason === "expired") enrollment.expires_at = new Date(Date.now() - 1).toISOString();
    if (reason === "invalid") enrollment.uri = "https://example.test/";
    vi.mocked(beginTOTP).mockResolvedValue(enrollment);
    mount();
    await press("Add authenticator");
    expect(await screen.findByText(/unavailable or expired/)).toBeTruthy();
    expect(!!screen.queryByLabelText("Authenticator setup QR code")).toBe(false);
  });

  it("handles a dormant server observation and a server refusal", async () => {
    auth.mfaRecordsArmed = false;
    vi.mocked(beginTOTP).mockRejectedValue(new ApiError(403, "", "mfa_not_armed"));
    mount();
    expect(screen.getByText(/not active at the last check/)).toBeTruthy();
    await press("Add authenticator");
    expect(await screen.findByText(/has not enabled setup/)).toBeTruthy();
    expect(screen.queryByLabelText("Authenticator code")).toBeNull();
  });

  it("explains an enrolment refused at the account's credential cap", async () => {
    vi.mocked(beginTOTP).mockRejectedValue(new ApiError(409, "", "credential_limit_reached"));
    mount();
    await press("Add authenticator");
    expect(await screen.findByText(/already holds as many authenticators and connected SSO identities/)).toBeTruthy();
    expect(screen.queryByLabelText("Authenticator code")).toBeNull();
  });

  it("lets a wrong code be retried without retaining the submitted proof or echoing transport text", async () => {
    vi.mocked(finishTOTP).mockRejectedValue(new ApiError(401, "untrusted diagnostic", "mfa_invalid"));
    mount();
    await press("Add authenticator");
    await verify();
    expect(await screen.findByText(/invalid or expired/)).toBeTruthy();
    expect(vi.mocked(finishTOTP).mock.calls.length).toBe(1);
    expect(screen.getByLabelText<HTMLInputElement>("Authenticator code").value.length).toBe(0);
    expect(screen.queryByText(/untrusted diagnostic/)).toBeNull();
    expect(auth.completeSignIn).not.toHaveBeenCalled();
  });

  it("preserves the first recovery batch across a delivered full session only until saved", async () => {
    vi.mocked(finishTOTP).mockResolvedValue({ ...issued, restricted: false, legacy: true, transport_warning: "Private connection required" });
    const { qc, refresh } = mount();
    await press("Add authenticator");
    await verify();
    expect(await screen.findByText("Save your recovery codes")).toBeTruthy();
    refresh();
    expect(auth.completeSignIn).toHaveBeenCalledWith(undefined, "delivery");
    const submission = vi.mocked(finishTOTP).mock.calls[0]?.[0];
    expect(submission?.id === "example" && submission.code === "000012" && submission.ticket === "setup-example").toBe(true);
    expect(screen.getByText("Legacy authenticator")).toBeTruthy();
    expect(screen.getByText("Private connection required")).toBeTruthy();
    expect(hasCodes()).toBe(true);
    const persisted = JSON.stringify([localStorage, sessionStorage, qc.getQueriesData({}), qc.getMutationCache().getAll()]);
    expect(/first-example|EXAMPLEA|setup-example|000012/.test(persisted)).toBe(false);
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    expect(await screen.findByText("Discard codes")).toBeTruthy();
    confirm("Keep viewing");
    confirm("I saved my codes");
    expect(hasCodes()).toBe(false);
    expect(screen.queryByLabelText("Authenticator code")).toBeNull();
  });

  it("requires confirmation for regeneration and handles a receipt without a second delivery", async () => {
    vi.mocked(listFactors).mockResolvedValue([recovery]);
    vi.mocked(regenerateRecovery).mockResolvedValue({ ...issued, replayed: true, restricted: false });
    mount();
    await press("Regenerate recovery codes");
    expect(screen.getByText(/will stop working/)).toBeTruthy();
    confirm("Cancel");
    expect(regenerateRecovery).not.toHaveBeenCalled();
    await press("Regenerate recovery codes");
    confirm("Regenerate");
    expect(await screen.findByText(/cannot be shown again/)).toBeTruthy();
    expect(hasCodes()).toBe(false);
    expect(auth.completeSignIn).not.toHaveBeenCalled();
    expect(auth.reloadIdentity).toHaveBeenCalledOnce();
  });

  it.each([undefined, false, true])("uses replacement evidence, never factor counts (restricted %s)", async restricted => {
    vi.mocked(listFactors).mockResolvedValue([authenticator, recovery]);
    vi.mocked(removeFactor).mockResolvedValue({ done: true, replayed: false, act_id: "remove", restricted });
    auth.completeSignIn.mockImplementation(async () => {
      vi.mocked(currentSessionGeneration).mockReturnValue(11);
      auth.mfaRestricted = restricted === true;
      auth.sessionLineage = "replacement";
    });
    const { refresh } = mount();
    await press("Remove Authenticator · f1");
    expect(screen.getByText(/Removing the last method/)).toBeTruthy();
    expect(removeFactor).not.toHaveBeenCalled();
    confirm("Remove");
    await waitFor(() => expect(removeFactor).toHaveBeenCalledWith("f1", expect.any(AbortSignal)));
    expect(auth.completeSignIn).toHaveBeenCalledTimes(restricted === undefined ? 0 : 1);
    expect(auth.reloadIdentity).toHaveBeenCalledTimes(restricted === undefined ? 1 : 0);
    refresh();
    expect(listFactors).toHaveBeenCalledTimes(restricted === true ? 1 : 2);
  });

  it.each(["pagehide", "lineage", "account", "route"])("forgets the regeneration batch on %s", async reason => {
    vi.mocked(listFactors).mockResolvedValue([authenticator]);
    vi.mocked(regenerateRecovery).mockResolvedValue(issued);
    const { refresh, loc } = mount();
    await press("Generate recovery codes");
    confirm("Regenerate");
    await waitFor(() => expect(hasCodes()).toBe(true));
    if (reason === "pagehide") fireEvent(window, new Event("pagehide"));
    if (reason === "lineage") auth.sessionLineage = "switched";
    if (reason === "account") auth.user.id = "different";
    if (reason === "route") act(() => loc.navigate("/studio/"));
    refresh();
    expect(hasCodes()).toBe(false);
    auth.sessionLineage = "before";
    auth.user.id = "owner";
    refresh();
    expect(hasCodes()).toBe(false);
  });

  it.each(["account", "lineage", "stale", "generation"])("suppresses late delivery on changed %s", async reason => {
    vi.mocked(listFactors).mockResolvedValue([recovery]);
    vi.mocked(regenerateRecovery).mockResolvedValue(issued);
    auth.reloadIdentity.mockImplementation(async () => {
      if (reason === "account") auth.user.id = "other";
      if (reason === "lineage") auth.sessionLineage = "other";
      if (reason === "stale") auth.treeStale = true;
      if (reason === "generation") vi.mocked(currentSessionGeneration).mockReturnValue(12);
    });
    mount();
    await press("Regenerate recovery codes");
    confirm("Regenerate");
    expect(await screen.findByText("Recovery codes replaced.")).toBeTruthy();
    expect(hasCodes()).toBe(false);
  });
});

it("drops a pending batch when navigation precedes identity confirmation", async () => {
  vi.mocked(listFactors).mockResolvedValue([recovery]);
  vi.mocked(regenerateRecovery).mockResolvedValue(issued);
  let resolve!: () => void;
  auth.reloadIdentity.mockImplementation(() => new Promise<void>(done => { resolve = done; }));
  const { loc } = mount();
  await press("Regenerate recovery codes");
  confirm("Regenerate");
  await waitFor(() => expect(auth.reloadIdentity).toHaveBeenCalledOnce());
  act(() => loc.navigate("/studio/runs"));
  await act(async () => { resolve(); });
  expect(hasCodes()).toBe(false);
});

it.each([
  ["failed", "Could not restore this sign-in identity."],
  ["admin_reset_required", /Only a sign-in provider protects this account/],
])("consumes the outer restricted callback (%s) before mounting a workspace router", (code, text) => {
  auth.mfaRestricted = true;
  history.replaceState(null, "", "/studio/account?sso_link_error=" + code);
  try {
    render(<QueryClientProvider client={new QueryClient()}><SecurityPage restricted /></QueryClientProvider>);
    expect(!!screen.queryByText(text)).toBe(true);
    expect(location.search).toBe("");
  } finally {
    history.replaceState(null, "", "/");
  }
});
