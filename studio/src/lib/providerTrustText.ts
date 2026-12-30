import { ApiError } from "@/api/client";
import { needsPlatformAdmin, type ProviderTrust } from "@/api/providerTrust";
import { errorMessage } from "./errorHints";
import { linkProofRefusal } from "./linkProofText";

export const families: Record<string, string> = {
  entra: "Microsoft Entra ID",
  okta: "Okta",
  generic: "Other",
};

/** What a family's required_amr may name. */
export function familyHint(family: string): string {
  switch (family) {
    case "entra": return "fido or hwk alone, or totp or hotp with pwd.";
    case "okta": return "phr or pop, with pwd.";
    case "generic": return "hwk, sc or pop, with pwd, pin or a biometric (fpt, face, iris).";
    default: return "This server does not know this provider type, so nothing counts.";
  }
}

/** One combination per line, its methods separated by spaces or commas. */
export function parseCombinations(text: string): string[][] {
  return text.split("\n").map((line) => line.split(/[\s,+]+/).filter(Boolean)).filter((set) => set.length > 0);
}

export function formatCombinations(sets: string[][]): string {
  return sets.map((set) => set.join(" ")).join("\n");
}

export function trustWarning(code: string, trust: ProviderTrust): string {
  const inert = /^required_amr_set_inert:(\d+)$/.exec(code);
  if (inert) {
    return `“${trust.required_amr[Number(inert[1])]?.join(" ") ?? code}” never counts for this provider type. Accepted: ${familyHint(trust.effective_family)}`;
  }
  switch (code) {
    case "no_sign_in_seen": return "Nobody has signed in through this provider with its current settings. Sign in once, then check this page again.";
    case "no_usable_amr_seen": return "The last sign-in did not count as a second factor: the provider named no method, or signed with a key the platform does not accept.";
    case "binding_not_https": return "Part of the path to this provider is not https. The operator of this server vouches for it.";
    case "plaintext_flag_inert": return "Part of the path to this provider is not https, and this server no longer accepts it. No sign-in counts; the accounts stay protected.";
    case "binding_voided": return "The provider had changed since it was last trusted. Its former trust ended, and this one starts now.";
    case "binding_rebound": return "The provider had changed. The settings made for its former configuration were cleared first.";
    default: return code;
  }
}

/** What the newest sign-in through the provider reported, in one sentence. */
export function reportedMethods(seen: NonNullable<ProviderTrust["amr_seen"]>): string {
  if (!seen.asserted) return "Its sign-ins do not say which methods were used.";
  return seen.usable
    ? "Its sign-ins say which methods were used."
    : "Its sign-ins say which methods were used, but the signing key or the path is not accepted.";
}

/** The text of a refused act on a provider. */
export function providerActError(error: unknown): string {
  if (needsPlatformAdmin(error)) {
    return "A platform administrator must make this change: members rest on this provider alone, or your own access here comes from an identity provider.";
  }
  const code = error instanceof ApiError ? error.errorCode : undefined;
  switch (code) {
    case "provider_changed": return "The provider or its members changed meanwhile. Check the current values, then submit again.";
    case "idp_trust_not_armed": return "This server does not accept this change yet. An operator first applies the migration step mfa-idp-trust-armed.";
    case "flag_needs_discovery": return "Could not read the provider's discovery document. Check the issuer URL, then try again.";
    case "flag_needs_jwks": return "The provider's discovery document names no signing keys (jwks_uri).";
    case "flag_needs_https": return "Every address of the provider must be https, redirects included.";
    case "flag_refused_provider": return "Sign-ins through Google and GitHub never stand for the second factor.";
    case "invalid_issuer_family": return "Unknown provider type.";
    case "trust_settings_invalid": return "These settings are not valid. Check the accepted methods.";
    case "use_trust_route": return "Change the provider's trust in its second factor settings.";
    case "step_up_required": return "This change needs a fresh sign-in, with a second factor when members rest on this provider. It was not made.";
  }
  return linkProofRefusal(code) ?? errorMessage(error);
}
