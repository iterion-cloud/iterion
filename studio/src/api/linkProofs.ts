import { request } from "./client";
import type { LinkProofNeed } from "./linkProofNeed";

// linkProofURL answers the provider's address that asks for the sign-in.
// next is the page of this app the browser returns to.
export async function linkProofURL(need: LinkProofNeed, next: string): Promise<string> {
  const { purpose, target, link_id, as_platform } = need;
  const answer = await request<{ authorize_url?: string }>("/me/mfa/link-proofs", {
    method: "POST", cache: "no-store", body: JSON.stringify({ purpose, target, link_id, as_platform, next }),
  });
  const url = new URL(answer.authorize_url ?? "");
  if (!["https:", "http:"].includes(url.protocol) || url.username || url.password) throw new Error("Unexpected address.");
  return url.href;
}

/** Leaves for the provider. The act that owes the proof is not run. */
export async function openLinkProof(need: LinkProofNeed, next: string) {
  window.location.assign(await linkProofURL(need, next));
}
