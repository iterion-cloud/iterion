import { useQuery } from "@tanstack/react-query";

import { deploymentTrustPath, listDeploymentProviders } from "@/api/providerTrust";
import { useAuth } from "@/auth/AuthContext";
import { CloudOnlyNotice } from "@/components/shared/CloudOnlyNotice";
import ProviderTrustPanel from "@/components/shared/ProviderTrustPanel";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";
import { Button } from "@/components/ui/Button";
import { EmptyState } from "@/components/ui/EmptyState";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Spinner } from "@/components/ui/Spinner";
import { useServerInfoStore } from "@/store/serverInfo";

import AdminNav from "./AdminNav";

// The identity providers this deployment is configured with, and whether
// their sign-ins stand for the second factor. Their addresses and clients
// come from the server's settings (ITERION_OIDC_*), never from here.
export default function IdentityProvidersPage() {
  const { user } = useAuth();
  const superAdmin = user?.is_super_admin ?? false;
  const serverInfo = useServerInfoStore((s) => s.info);
  const cloud = serverInfo?.mode === "cloud";
  useHeaderSlot({ left: <span className="text-sm font-semibold">Identity providers</span>, right: null });
  const providers = useQuery({
    queryKey: ["deployment-providers"], queryFn: ({ signal }) => listDeploymentProviders(signal),
    enabled: superAdmin && cloud, retry: false,
  });

  if (!superAdmin) return <p className="p-6 text-sm text-fg-muted">Super-admin only.</p>;
  return (
    <div className="h-full overflow-auto">
      <div className="mx-auto max-w-3xl space-y-4 p-3 sm:p-6">
        {serverInfo && !cloud ? <CloudOnlyNotice feature="Identity providers" /> : <>
          <AdminNav />
          <p className="text-sm text-fg-muted">
            These providers sign people in to the whole platform. Their addresses and clients are set in the server's configuration.
            An organization manages its own provider in its SSO settings.
          </p>
          {providers.isPending ? <Spinner /> : providers.isError ? (
            <InlineBanner layout="inline" tone="danger" action={<Button size="sm" onClick={() => void providers.refetch()}>Try again</Button>}>
              Could not read the identity providers.
            </InlineBanner>
          ) : providers.data.length === 0 ? <EmptyState message="No identity provider is configured on this server." /> : (
            <ul className="space-y-4">
              {providers.data.map(({ provider, display_name }) => (
                <li key={provider} className="space-y-2">
                  <h3 className="font-medium">{display_name || provider}</h3>
                  <ProviderTrustPanel path={deploymentTrustPath(provider)} name={display_name || provider} />
                </li>
              ))}
            </ul>
          )}
        </>}
      </div>
    </div>
  );
}
