import { useAuth } from "@/auth/AuthContext";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";

import GatewayConsole from "./GatewayConsole";

/**
 * GatewayPage is the console outside the administration of the platform, for who
 * has the gateway's role and is no super-admin.
 */
export default function GatewayPage() {
  const { user } = useAuth();
  useHeaderSlot({ left: <span className="text-sm font-semibold">LLM gateway</span> });
  return (
    <div className="h-full overflow-auto">
      <div className="mx-auto max-w-6xl p-3 sm:p-6">
        {user?.gateway_admin || user?.is_super_admin
          ? <GatewayConsole />
          : <p className="text-sm text-fg-muted">Only an administrator of the LLM gateway sees this page. What you may spend is in your account.</p>}
      </div>
    </div>
  );
}
