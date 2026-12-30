import { useAuth } from "@/auth/AuthContext";
import { EmptyState } from "@/components/ui/EmptyState";
import { CloudOnlyNotice } from "@/components/shared/CloudOnlyNotice";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";
import { useServerInfoStore } from "@/store/serverInfo";
import GatewayConsole from "@/views/gateway/GatewayConsole";

import AdminNav from "./AdminNav";

/** GatewayAdminPage is the LLM gateway in the console of the super-admins. */
export default function GatewayAdminPage() {
  const { user } = useAuth();
  const info = useServerInfoStore((s) => s.info);
  useHeaderSlot({ left: <span className="text-sm font-semibold">LLM gateway</span> });
  if (!user?.is_super_admin) {
    return (
      <div className="p-6">
        <p className="text-sm text-fg-muted">Super-admin only.</p>
      </div>
    );
  }
  return (
    <div className="h-full overflow-auto">
      <div className="mx-auto max-w-6xl space-y-6 p-3 sm:p-6">
        {info && info.mode !== "cloud" ? (
          <CloudOnlyNotice feature="The LLM gateway" />
        ) : (
          <>
            <AdminNav />
            {info?.llm_gateway_enabled ? (
              <GatewayConsole />
            ) : info && (
              <EmptyState
                title="No LLM gateway"
                message="This iterion administers no LLM gateway: ITERION_LLM_GATEWAY_ADMIN_MONGO_URI is not set."
              />
            )}
          </>
        )}
      </div>
    </div>
  );
}
