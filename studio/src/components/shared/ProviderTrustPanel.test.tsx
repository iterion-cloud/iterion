// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { expectNoViolationsStrict, setupMatchMedia } from "@/__tests__/a11y/axeHelpers";
import { recordSessionIdentity } from "@/api/client";
import type { PolicySpec } from "@/api/mfaPolicy";
import { orgTrustPath, type ProviderTrust } from "@/api/providerTrust";
import ProviderTrustPanel from "./ProviderTrustPanel";

setupMatchMedia();
const auth = { user: { id: "admin", is_super_admin: false }, sessionLineage: "root", activeTeamID: "t" };
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => auth, useMaybeAuth: () => auth }));

const path = orgTrustPath("ox", "p");
let trust: ProviderTrust;
let policy: PolicySpec;
let answers: ((url: string, body: Record<string, unknown>) => Response)[];
const writes: { url: string; body: Record<string, unknown> }[] = [];

beforeEach(() => {
  auth.user.is_super_admin = false;
  recordSessionIdentity({ account: "admin", lineage: "root" });
  trust = {
    key: "org:ox/oidc-p", idp_satisfies_mfa: false, required_amr: [], issuer_family: "", effective_family: "generic",
    state: "off", refused: false, armed: true, revision: 4, epoch: 2, issuer: "https://idp.example", jwks_uri: "", warnings: [],
  };
  policy = {};
  answers = [];
  writes.length = 0;
  vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
    if ((init?.method ?? "GET") !== "GET") {
      const body = JSON.parse(init!.body as string);
      writes.push({ url, body });
      const answer = answers.shift();
      if (answer) return answer(url, body);
      if (url.includes("/mfa/policy")) {
        policy = body.policy;
        return Response.json({ done: true, act_id: new Headers(init!.headers).get("Idempotency-Key") });
      }
      const { if_revision, ...settings } = body;
      trust = { ...trust, ...settings, state: body.idp_satisfies_mfa ? "on" : "off", revision: if_revision + 1 };
      return Response.json(trust);
    }
    if (url.endsWith("/admin/mfa/policy")) {
      return Response.json({ scope: "platform", revision: 9, policy, effective: {}, sources: {}, armed: true });
    }
    return Response.json(trust);
  }));
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

async function open() {
  const view = render(
    <QueryClientProvider client={new QueryClient()}><ProviderTrustPanel path={path} name="Corp" /></QueryClientProvider>,
  );
  await screen.findByText("Second factor");
  return view;
}

const refusal = (status: number, body: object) => () => Response.json({ error: "server words", ...body }, { status });
const save = () => fireEvent.click(screen.getByRole("button", { name: "Save second factor settings" }));
const toggle = () => fireEvent.click(screen.getByLabelText("Trust Corp's second factor"));
const methods = (value: string) => fireEvent.change(screen.getByLabelText(/^Accepted methods/), { target: { value } });

it("saves the trust, its methods and the provider type at the revision it read", async () => {
  const { container } = await open();
  await expectNoViolationsStrict(container, "Provider trust");
  expect(screen.getByText("Not trusted")).toBeTruthy();
  toggle();
  expect(screen.getByText(/With no combination, no sign-in counts/)).toBeTruthy();
  methods("pwd hwk\n\n pin, sc ");
  fireEvent.change(screen.getByLabelText("Provider type"), { target: { value: "okta" } });
  save();
  await screen.findByText("Trusted");
  expect(writes).toEqual([{ url: "/api" + path, body: {
    idp_satisfies_mfa: true, required_amr: [["pwd", "hwk"], ["pin", "sc"]], issuer_family: "okta", if_revision: 4,
  } }]);
  expect(screen.getByText("Saved.")).toBeTruthy();
});

it("says what no longer counts, and what the provider reports", async () => {
  trust = { ...trust, state: "on", idp_satisfies_mfa: true, required_amr: [["pwd"], ["hwk", "pwd"]],
    warnings: ["required_amr_set_inert:0", "no_usable_amr_seen"], amr_seen: { at: "2026-12-30T10:00:00Z", asserted: true, usable: false } };
  await open();
  expect(screen.getByText(/“pwd” never counts/)).toBeTruthy();
  expect(screen.getByText(/did not count as a second factor/)).toBeTruthy();
  expect(screen.getByText(/signing key or the path is not accepted/)).toBeTruthy();
});

it("asks before it stops trusting a provider", async () => {
  trust = { ...trust, state: "on", idp_satisfies_mfa: true, required_amr: [["hwk", "pwd"]] };
  await open();
  toggle();
  save();
  const dialog = await screen.findByRole("dialog");
  expect(within(dialog).getByText(/left with their password/)).toBeTruthy();
  fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(writes).toEqual([]);
  save();
  fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Stop trusting it" }));
  await screen.findByText("Not trusted");
  expect(writes).toHaveLength(1);
});

const platformOnly = refusal(403, { error_code: "step_up_required", required_actor: "super_admin", reason: "leaves_unprotected" });

it("tells an administrator who must make the change", async () => {
  await open();
  toggle();
  answers = [platformOnly];
  save();
  expect(await screen.findByText(/A platform administrator must make this change/)).toBeTruthy();
  expect(writes).toHaveLength(1);
  expect(screen.queryByText(/server words/)).toBeNull();
});

it.each([
  ["whose own access comes from a provider", { error_code: "step_up_required", required_actor: "super_admin", reason: "tainted_grant" }, /your own access to this organization comes from an identity provider/],
  ["who administers through this very provider", { error_code: "administered_through_provider" }, /through this very provider/],
])("sends an administrator %s to someone else, with no offer that changes nothing", async (_, body, text) => {
  auth.user.is_super_admin = true;
  await open();
  toggle();
  answers = [refusal(403, body)];
  save();
  expect(await screen.findByText(text)).toBeTruthy();
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(screen.queryByText(/server words/)).toBeNull();
  expect(writes).toHaveLength(1);
});

it("offers a platform administrator that authority, and acts under it only once accepted", async () => {
  auth.user.is_super_admin = true;
  await open();
  toggle();
  answers = [platformOnly, platformOnly];
  save();
  fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(writes.map(({ url }) => url)).toEqual(["/api" + path]);
  save();
  fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Act as platform administrator" }));
  await screen.findByText("Trusted");
  expect(writes.map(({ url }) => url)).toEqual(["/api" + path, "/api" + path, "/api" + path + "?as_platform=1"]);
});

it("keeps the reason of a refusal over the values that replaced the form", async () => {
  // A platform administrator is asked nothing: their authority would not lift this refusal.
  auth.user.is_super_admin = true;
  await open();
  toggle();
  answers = [() => {
    trust = { ...trust, revision: 7, issuer_family: "entra", effective_family: "entra" };
    return Response.json({ error: "server words", error_code: "provider_changed" }, { status: 409 });
  }];
  save();
  await waitFor(() => expect(screen.getByLabelText<HTMLSelectElement>("Provider type").value).toBe("entra"));
  expect(screen.getByText(/changed meanwhile/)).toBeTruthy();
  expect(screen.getByLabelText<HTMLInputElement>("Trust Corp's second factor").checked).toBe(false);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(writes).toHaveLength(1);
});

it.each([
  ["a provider that never counts", { refused: true }, /never stand for the second factor/],
  ["a server that does not accept the change yet", { armed: false }, /mfa-idp-trust-armed/],
])("offers no change on %s", async (_, state, text) => {
  trust = { ...trust, ...state };
  await open();
  expect(screen.getByText(text)).toBeTruthy();
  const button = screen.queryByRole<HTMLButtonElement>("button", { name: "Save second factor settings" });
  expect(button === null || button.matches(":disabled")).toBe(true);
});

it("lets an unarmed server take the trust away", async () => {
  trust = { ...trust, armed: false, state: "on", idp_satisfies_mfa: true };
  await open();
  expect(screen.getByRole("button", { name: "Save second factor settings" }).matches(":disabled")).toBe(false);
});

it("sends a platform administrator whose access comes from a provider to another for its signing keys", async () => {
  auth.user.is_super_admin = true;
  await open();
  const section = screen.getByText("Signing keys accepted from this provider").closest("details")!;
  section.open = true;
  fireEvent(section, new Event("toggle"));
  fireEvent.click(await screen.findByLabelText<HTMLInputElement>(/^RSA keys below 3072/));
  answers = [refusal(403, { error_code: "step_up_required", required_actor: "super_admin", reason: "tainted_grant" })];
  fireEvent.click(screen.getByRole("button", { name: "Save accepted keys" }));
  fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Save" }));
  expect(await screen.findByText(/Someone else must make this change/)).toBeTruthy();
  expect(writes).toHaveLength(1);
});

it("accepts a weaker signing key for this provider's configuration alone", async () => {
  const other = { key: "platform:sso", issuer: "https://sso.example", epoch: 1, classes: ["legacy"] };
  policy = { grace_seconds: 60, provider_classes: [other, { key: trust.key, issuer: trust.issuer, epoch: 1, classes: ["eddsa"] }] };
  auth.user.is_super_admin = true;
  await open();
  const section = screen.getByText("Signing keys accepted from this provider").closest("details")!;
  section.open = true;
  fireEvent(section, new Event("toggle"));
  // The entry of a former configuration counts for nothing here.
  const legacy = await screen.findByLabelText<HTMLInputElement>(/^RSA keys below 3072/);
  expect([legacy.checked, screen.getByLabelText<HTMLInputElement>(/^Ed25519/).checked]).toEqual([false, false]);
  fireEvent.click(legacy);
  fireEvent.click(screen.getByRole("button", { name: "Save accepted keys" }));
  fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Save" }));
  await waitFor(() => expect(writes).toHaveLength(1));
  expect(writes[0]).toEqual({ url: "/api/admin/mfa/policy", body: { revision: 9, policy: {
    grace_seconds: 60, provider_classes: [other, { key: trust.key, issuer: trust.issuer, epoch: 2, classes: ["legacy"] }],
  } } });
});

it("shows the signing keys to a platform administrator alone", async () => {
  await open();
  expect(screen.queryByText("Signing keys accepted from this provider")).toBeNull();
});
