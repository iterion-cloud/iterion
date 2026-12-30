// What a person reads when an identity provider that protects the account
// has to vouch for them first, or cannot.
export const LINK_PROOF_REQUIRED =
  "A trusted sign-in provider protects this account. Sign in with it again, then repeat this action.";
export const ADMIN_RESET_REQUIRED =
  "Only a sign-in provider protects this account, and it cannot confirm this action. " +
  "If your organization turned that sign-in off, ask its administrator to turn it back on. " +
  "Otherwise, ask an administrator to reset your account.";

/** The text of a refusal about a link's proof, undefined for any other code. */
export function linkProofRefusal(code: string | null | undefined): string | undefined {
  if (code === "link_proof_required") return LINK_PROOF_REQUIRED;
  if (code === "admin_reset_required") return ADMIN_RESET_REQUIRED;
}

/** Why the provider's answer gave no proof (?link_proof_error=). */
export function linkProofFailure(code: string, provider: string): string {
  switch (code) {
    case "proof_rejected":
      return `${provider} signed you in, but not in a way that confirms this account: use the account connected here, and a second factor if ${provider} offers one.`;
    case "provider_error":
      return `${provider} did not complete the sign-in. Try again, or contact its administrator.`;
    case "state_expired":
    case "agent_binding":
      return "This sign-in was started in another window or took too long. Start the action again.";
    case "disabled":
    case "unknown_provider":
      return `${provider} is turned off. Ask the administrator of your organization to turn it back on.`;
    default:
      return `Could not confirm the sign-in with ${provider}. Try again in a moment.`;
  }
}
