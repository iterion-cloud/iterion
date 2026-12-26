import { useAuth } from "@/auth/AuthContext";
import { CloudOnlyNotice } from "@/components/shared/CloudOnlyNotice";
import MfaPolicySection from "@/components/shared/MfaPolicySection";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";
import { useServerInfoStore } from "@/store/serverInfo";

import AdminNav from "../AdminNav";

export default function MfaPolicyPage() {
  const { user } = useAuth();
  const serverInfo = useServerInfoStore((s) => s.info);
  useHeaderSlot({ left: <span className="text-sm font-semibold">MFA policy</span>, right: null });

  if (!user?.is_super_admin) return <p className="p-6 text-sm text-fg-muted">Super-admin only.</p>;
  return (
    <div className="h-full overflow-auto">
      <div className="max-w-3xl mx-auto p-3 sm:p-6 space-y-4">
        {serverInfo && serverInfo.mode !== "cloud"
          ? <CloudOnlyNotice feature="MFA policy" />
          : <><AdminNav /><MfaPolicySection level={{ scope: "platform" }} /></>}
      </div>
    </div>
  );
}
