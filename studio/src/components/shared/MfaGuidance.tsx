import { Link, useLocation, useSearch } from "wouter";
import { ApiError } from "@/api/client";
import { type MyPolicy } from "@/api/mfaPolicy";
import { useAuth } from "@/auth/AuthContext";
import { useMyPolicy } from "@/hooks/useMyPolicy";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { formatDateTime } from "@/lib/format";
import { studioRoute } from "@/lib/scope";

const reasons: Record<NonNullable<MyPolicy["reason"]>, string> = {
  enrol: "Enroll an eligible authenticator to continue.",
  primary_untrusted: "This sign-in method is no longer trusted here. Sign in with an accepted method or contact an administrator.",
  no_method: "No available method meets the requirement. Ask an administrator to review the policy.",
  admin_reset: "Ask an administrator to reset your access before enrolling again.",
  proof_required: "Sign in again with an eligible proof to continue.",
};

export function PolicyGuidance({ query, security = false }: { query: ReturnType<typeof useMyPolicy>; security?: boolean }) {
  if (query.isError) {
    if (query.error instanceof ApiError && query.error.status === 404) return null;
    return (
      <InlineBanner layout={security ? "inline" : "sticky"} tone="warning">
        MFA status is unavailable.{" "}
        <button type="button" className="underline" onClick={() => void query.refetch()}>Check again</button>
      </InlineBanner>
    );
  }
  const policy = query.data;
  if (!policy) return null;
  const noSetup = policy.allowed_totp?.length === 0;
  const transport = security && policy.require_pq_transport;
  const transportByAlgorithm = security && !transport ? policy.totp_requires_pq : undefined;
  if (!policy.reason && !policy.warnings?.length && !transport && !transportByAlgorithm?.length && !(security && noSetup)) return null;
  return (
    <InlineBanner tone="warning" title="Sign-in requirements" layout={security ? "inline" : "sticky"}>
      <div className="max-h-40 overflow-auto">
        {policy.reason && <p>{reasons[policy.reason]}</p>}
        {policy.warnings?.map(({ scope, minimum, deadline }) => (
          <p key={[scope, minimum, deadline].join(":")}>
            Meet {minimum.replace(/_/g, " ")} for {scope} by <time dateTime={deadline}>{formatDateTime(deadline)}</time> to keep access.
          </p>
        ))}
        {security && noSetup && <p>Authenticator setup is unavailable under the current policy.</p>}
        {transport && <p>Enrollment needs a verified post-quantum connection. Ask your operator to check the connection if setup fails.</p>}
        {transportByAlgorithm?.map((algorithm) => (
          <p key={algorithm}>Enrollment with {algorithm} needs a verified post-quantum connection.</p>
        ))}
      </div>
      {!security && <Link className="font-medium underline" href={studioRoute("/account?tab=security")}>Review account security</Link>}
    </InlineBanner>
  );
}

export default function MfaGuidance() {
  const [location] = useLocation();
  const search = useSearch();
  const { user, sessionLineage } = useAuth();
  if (!user || !sessionLineage) return null;
  if (location === "/account" && new URLSearchParams(search).get("tab") === "security") return null;
  return <CurrentGuidance />;
}

function CurrentGuidance() {
  const query = useMyPolicy();
  return <PolicyGuidance query={query} />;
}
