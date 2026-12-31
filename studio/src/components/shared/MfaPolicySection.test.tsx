// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { aLiveExpiry } from "@/test/time";
import { expectNoViolationsStrict, setupMatchMedia } from "@/__tests__/a11y/axeHelpers";
import { publishExplicitTeam, recordSessionIdentity } from "@/api/client";
import { getMyPolicy, getPolicy, type Exemption, type MyPolicy, type PolicyView } from "@/api/mfaPolicy";
import MfaExemption from "@/views/admin/users/MfaExemption";
import MfaPolicySection from "./MfaPolicySection";
import MfaGuidance, { PolicyGuidance } from "./MfaGuidance";
import { useMyPolicy } from "@/hooks/useMyPolicy";

setupMatchMedia();
const actor = { account: "admin", lineage: "original", team: "t" };
const auth = { user: { id: actor.account, is_super_admin: true }, sessionLineage: actor.lineage, activeTeamID: actor.team };
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => auth, useMaybeAuth: () => auth }));

let policy: PolicyView;
let exemption: Exemption;
let my: MyPolicy;
let reject: number;
let rejectCode: string | undefined;
const calls: { path: string; method: string; headers: Headers; body?: unknown }[] = [];
const writes = () => calls.filter(({ method }) => method !== "GET");

beforeEach(() => {
  auth.sessionLineage = "original";
  recordSessionIdentity(actor);
  publishExplicitTeam(actor.team);
  policy = {
    scope: "platform", revision: 12, policy: { roles: { "team:owner": { required: true } } },
    effective: { methods: ["totp"], roles: { "team:owner": { required: true, minimum: "aal2" } } },
    sources: { "roles.team:owner": ["platform"] }, armed: true,
    warnings: ["Some methods cannot meet this minimum."],
    holds: [{ scope: "platform", fields: ["methods"], until: aLiveExpiry() }],
  };
  exemption = { revision: 3, active: false };
  my = { user_id: actor.account, lineage: actor.lineage, armed: true };
  reject = 0;
  rejectCode = undefined;
  calls.length = 0;
  vi.stubGlobal("fetch", vi.fn(async (path: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    const headers = new Headers(init?.headers);
    const body = typeof init?.body === "string" ? JSON.parse(init.body) : undefined;
    calls.push({ method, headers, body, path });
    if (method !== "GET") {
      if (reject) return Response.json({ error: "private details", ...(rejectCode && { error_code: rejectCode }) }, { status: reject });
      if (path.includes("/exemption")) {
        exemption = { ...body, active: method === "PUT", revision: exemption.revision + 1 };
      } else {
        policy = { ...policy, revision: policy.revision + 1, policy: body.policy };
      }
      return Response.json({ done: true, act_id: headers.get("Idempotency-Key") });
    }
    if (path === "/api/me/mfa/policy") return Response.json(my);
    if (path.endsWith("/inventory")) return Response.json({ factors: [{ count: 4, method: "totp", algorithm: "SHA512", class: "symmetric" }] });
    if (path.endsWith("/exemption")) return Response.json(exemption);
    return Response.json(policy);
  }));
});

afterEach(() => {
  cleanup();
  publishExplicitTeam(null);
  vi.unstubAllGlobals();
});

function mount(ui: ReactNode) {
  const client = new QueryClient();
  const wrapped = (child: ReactNode) => <QueryClientProvider client={client}>{child}</QueryClientProvider>;
  const result = render(wrapped(ui));
  return { ...result, show: (child: ReactNode) => result.rerender(wrapped(child)) };
}

const button = (name: string) => screen.getByRole("button", { name });
const select = (name: string, value: string) => fireEvent.change(screen.getByLabelText(name), { target: { value } });
const platform = <MfaPolicySection level={{ scope: "platform" }} />;

describe("policy management", () => {
  it("shows sources, holds and inventory, preserves inheritance and explicitly refuses an empty list", async () => {
    const { container } = mount(platform);
    await screen.findByText(/from platform/);
    expect(screen.getByText(/Eligible existing credentials/)).toBeTruthy();
    await screen.findByText(/SHA512 · symmetric · 4/);
    await expectNoViolationsStrict(container, "MFA policy");
    select("team:owner requirement", "");
    fireEvent.click(screen.getByText("Sign-in methods and algorithms"));
    fireEvent.click(screen.getByLabelText("Set second methods here"));
    fireEvent.click(screen.getByLabelText("Second methods · totp"));
    fireEvent.click(button("Review changes"));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByText("inherit → none")).toBeTruthy();
    expect(writes()).toHaveLength(0);
    fireEvent.click(button("Cancel"));
    await waitFor(() => expect(button("Review changes").matches(":disabled")).toBe(false));
    expect(writes()).toHaveLength(0);
    fireEvent.click(button("Review changes"));
    fireEvent.click(button("Acknowledge and save"));
    await screen.findByText(/Change confirmed/);
    expect(writes()).toMatchObject([{ path: "/api/admin/mfa/policy", method: "PUT", body: { revision: 12 } }]);
    expect(writes()[0]?.body).toEqual({ revision: 12, policy: { methods: [] } });
    expect(screen.getByText(/Revision 13/)).toBeTruthy();
    for (const { headers } of calls) {
      expect(headers.get("X-Iterion-Expected-Actor")).toBe(actor.account);
      expect(headers.get("X-Iterion-Expected-Lineage")).toBe(actor.lineage);
    }
  });

  it("lists the weaker keys accepted from providers and withdraws one", async () => {
    const reopened = (key: string) => ({ key, issuer: "https://" + key, epoch: 1, classes: ["legacy"] });
    policy.policy.provider_classes = [reopened("one"), reopened("two")];
    policy.warnings = ["provider_classes_reopened"];
    mount(platform);
    expect(await screen.findByText(/accepts a weaker signing key from some identity providers/)).toBeTruthy();
    fireEvent.click(button("Stop accepting weaker keys from one"));
    fireEvent.click(button("Review changes"));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByText("provider_classes.one")).toBeTruthy();
    expect(within(dialog).getByText("legacy → none")).toBeTruthy();
    fireEvent.click(button("Acknowledge and save"));
    await screen.findByText(/Change confirmed/);
    expect(writes()[0]?.body).toMatchObject({ policy: { provider_classes: [reopened("two")] } });
  });

  it("requires a standalone emergency change and preserves a removed age as zero", async () => {
    mount(platform);
    await screen.findByText(/from platform/);
    fireEvent.click(screen.getByText("Fresh proof by action"));
    select("platform maximum age (seconds)", "0");
    fireEvent.click(screen.getByText("Emergency class withdrawal"));
    fireEvent.click(screen.getByLabelText("Set broken classes here"));
    fireEvent.click(screen.getByLabelText("Broken classes · symmetric"));
    expect((button("Review changes") as HTMLButtonElement).disabled).toBe(true);
    fireEvent.click(screen.getByLabelText("Set broken classes here"));
    fireEvent.click(button("Review changes"));
    fireEvent.click(button("Acknowledge and save"));
    await screen.findByText(/Change confirmed/);
    expect(writes()[0]?.body).toMatchObject({ policy: { categories: { platform: { max_age_seconds: 0 } } } });
  });

  it.each(["org", "team"] as const)("limits %s fields and requires explicit reload after a conflict", async (scope) => {
    policy.scope = scope + ":id";
    mount(<MfaPolicySection level={scope === "org" ? { scope, orgID: "id" } : { scope, teamID: "id" }} />);
    await screen.findByText(/from platform/);
    expect(screen.queryByLabelText("super_admin requirement")).toBeNull();
    expect(screen.queryByLabelText("Set primary sign-in here")).toBeNull();
    expect(screen.queryByText("Emergency class withdrawal")).toBeNull();
    expect(!!screen.queryByLabelText("org:member requirement")).toBe(scope === "org");
    reject = 409;
    select("team:owner minimum", "aal2");
    fireEvent.click(button("Review changes"));
    fireEvent.click(button("Acknowledge and save"));
    await screen.findByText(/Another change/);
    expect(screen.queryByText(/private details/)).toBeNull();
    expect(screen.queryByLabelText("team:owner minimum")).toBeNull();
    expect(writes()[0]?.path).toBe("/api/" + scope + "s/id/mfa/policy");
    policy.revision++;
    fireEvent.click(button("Reload latest"));
    await screen.findByText(/Revision 13/);
    expect((screen.getByLabelText("team:owner minimum") as HTMLSelectElement).value).toBe("");
    expect(writes()).toHaveLength(1);
  });

  it("discards the dialog and draft across a session change", async () => {
    const { show } = mount(platform);
    await screen.findByText(/from platform/);
    select("team:owner minimum", "aal2");
    fireEvent.click(button("Review changes"));
    auth.sessionLineage = "another";
    show(<MfaPolicySection level={{ scope: "platform" }} />);
    await screen.findByText(/from platform/);
    expect(screen.queryByRole("dialog")).toBeNull();
    expect((button("Review changes") as HTMLButtonElement).disabled).toBe(true);
    expect(writes()).toHaveLength(0);
  });

  it("guards the instant between review and dispatch independently of a rerender", async () => {
    mount(platform);
    await screen.findByText(/from platform/);
    select("team:owner minimum", "aal2");
    fireEvent.click(button("Review changes"));
    recordSessionIdentity({ account: actor.account, lineage: "another" });
    fireEvent.click(button("Acknowledge and save"));
    await screen.findByText(/session changed/);
    expect(writes()).toHaveLength(0);
  });
});

describe("emailed codes", () => {
  it("are allowed at the platform and explained while the server has not armed them", async () => {
    mount(platform);
    await screen.findByText(/from platform/);
    fireEvent.click(screen.getByText("Sign-in methods and algorithms"));
    expect(screen.getByText(/refused until the server arms it/)).toBeTruthy();
    fireEvent.click(screen.getByLabelText("Set second methods here"));
    fireEvent.click(screen.getByLabelText("Second methods · email_otp"));
    reject = 403;
    rejectCode = "email_otp_not_armed";
    fireEvent.click(button("Review changes"));
    fireEvent.click(button("Acknowledge and save"));
    await screen.findByText("Emailed codes cannot be allowed yet. The server allows them once the migration step mfa-idp-trust-armed is armed.");
    expect(writes()[0]?.body).toMatchObject({ revision: 12, policy: { methods: ["totp", "email_otp"] } });
  });

  it.each(["org", "team"] as const)("can only be refused at the %s level", async (scope) => {
    policy.scope = scope + ":id";
    const level = scope === "org" ? { scope, orgID: "id" } as const : { scope, teamID: "id" } as const;
    mount(<MfaPolicySection level={level} />);
    await screen.findByText(/from platform/);
    fireEvent.click(screen.getByText("Sign-in methods and algorithms"));
    fireEvent.click(screen.getByLabelText("Set second methods here"));
    expect(screen.queryByLabelText("Second methods · email_otp")).toBeNull();
    expect(screen.getByText(/can only be allowed by the platform/)).toBeTruthy();
    cleanup();
    policy = { ...policy, effective: { ...policy.effective, methods: ["totp", "email_otp"] } };
    mount(<MfaPolicySection level={level} />);
    await screen.findByText(/from platform/);
    fireEvent.click(screen.getByText("Sign-in methods and algorithms"));
    fireEvent.click(screen.getByLabelText("Set second methods here"));
    fireEvent.click(screen.getByLabelText("Second methods · email_otp"));
    expect(screen.getByLabelText("Second methods · email_otp")).toBeTruthy();
    fireEvent.click(button("Review changes"));
    fireEvent.click(button("Acknowledge and save"));
    await screen.findByText(/Change confirmed/);
    expect(writes()[0]?.body).toMatchObject({ revision: 12, policy: { methods: ["totp"] } });
  });
});

it("checks target, session and revision on reads", async () => {
  const { signal } = new AbortController();
  await expect(getPolicy({ scope: "team", teamID: "other" }, actor, signal)).rejects.toThrow("Unexpected policy");
  policy.revision = -1;
  await expect(getPolicy({ scope: "platform" }, actor, signal)).rejects.toThrow("Invalid revision");
  my.lineage = "other";
  await expect(getMyPolicy(actor, signal)).rejects.toThrow("Unexpected session");
});

it("offers no self-exemption and requires a reason, future date and separate revocation", async () => {
  const { show, container } = mount(<MfaExemption userID="admin" email="self@example.test" />);
  expect(calls).toHaveLength(0);
  show(<MfaExemption userID="other" email="member@example.test" />);
  await screen.findByText("No active exemption.");
  await expectNoViolationsStrict(container, "MFA exemption");
  const disabled = () => (button("Review exemption") as HTMLButtonElement).disabled;
  select("Expiry (local time)", "2020-01-01T01:00");
  select("Audit reason", "replacement");
  expect(disabled()).toBe(true);
  const local = aLiveExpiry().slice(0, 16);
  select("Expiry (local time)", local);
  select("Audit reason", " ");
  expect(disabled()).toBe(true);
  select("Audit reason", " replacement ");
  fireEvent.click(button("Review exemption"));
  fireEvent.click(button("Grant exemption"));
  await screen.findByText(/Exempt until/);
  expect(writes()[0]?.body).toEqual({ revision: 3, expires_at: new Date(local).toISOString(), reason: "replacement" });
  fireEvent.click(button("Revoke exemption"));
  fireEvent.click(button("Revoke now"));
  await screen.findByText("No active exemption.");
  expect(writes()[1]).toMatchObject({ method: "DELETE", path: "/api/admin/users/other/mfa/exemption?revision=4" });
});

function SetupGuidance() {
  const query = useMyPolicy();
  return <PolicyGuidance query={query} security />;
}

it.each([["SHA512", "SHA1"], ["SHA1", "SHA512"]])("names only %s when its enrollment transport differs", async (selected, other) => {
  my = { ...my, allowed_totp: [other, selected], require_pq_transport: false, totp_requires_pq: [selected] };
  mount(<SetupGuidance />);
  const notice = await screen.findByText(/verified post-quantum connection/);
  expect(notice.textContent).toContain(selected);
  expect(notice.textContent).not.toContain(other);
});

it("shows a single general transport requirement when every algorithm needs it", async () => {
  my = { ...my, allowed_totp: ["SHA512", "SHA1"], require_pq_transport: true, totp_requires_pq: ["SHA512", "SHA1"] };
  mount(<SetupGuidance />);
  const notice = await screen.findByText(/verified post-quantum connection/);
  expect(notice.textContent).toContain("Enrollment needs");
  expect(notice.textContent).not.toMatch(/SHA(1|512)/);
});

it("guides the correct session to security during grace and drops stale guidance on a root change", async () => {
  my.warnings = [{ scope: "team:t", deadline: aLiveExpiry(), minimum: "aal2" }];
  const { show } = mount(<MfaGuidance />);
  await screen.findByText(/Meet aal2 for team:t/);
  expect(screen.getByRole("link").getAttribute("href")).toBe("/studio/account?tab=security");
  auth.sessionLineage = "new";
  show(<MfaGuidance />);
  await waitFor(() => expect(screen.queryByText(/Meet aal2/)).toBeNull());
  await screen.findByText(/MFA status is unavailable/);
});
