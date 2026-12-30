import type { components } from "./schema";

// A link's proof: an account that only trusted identity providers protect
// signs in at them again before an act its password must not do alone. The
// server keeps the proof beside the session; the act is started again.
export type LinkProofNeed = Pick<components["schemas"]["OwedLinkProof"],
  "purpose" | "target" | "link_id" | "provider" | "by" | "as_platform">;

export function isLinkProofNeed(value: unknown): value is LinkProofNeed {
  const need = value as Partial<LinkProofNeed> | null;
  return !!need && [need.purpose, need.target, need.link_id, need.provider, need.by].every((v) => typeof v === "string" && !!v);
}
