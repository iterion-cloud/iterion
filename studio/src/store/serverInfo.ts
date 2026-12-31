import { errorMessage } from "@/lib/errorHints";
import { create } from "zustand";

import { announceActLifetime } from "@/api/credentialAct";
import { getServerInfo } from "@/api/runs";
import type { ServerInfo } from "@/api/types";

interface ServerInfoState {
  info: ServerInfo | null;
  loading: boolean;
  error: string | null;
  refresh: () => Promise<void>;
}

export const useServerInfoStore = create<ServerInfoState>((set) => ({
  info: null,
  loading: false,
  error: null,
  refresh: async () => {
    set({ loading: true, error: null });
    try {
      publishServerInfo(await getServerInfo());
    } catch (e) {
      set({
        loading: false,
        error: errorMessage(e),
      });
    }
  },
}));

// Both the initial store load and the auth probe can teach this page a
// shorter receipt lifetime. They can finish in either order on different
// replicas. A failed request makes no announcement.
export function publishServerInfo(info: ServerInfo) {
  announceActLifetime(info.credential_act_ttl_ms, useServerInfoStore.getState().info !== null);
  useServerInfoStore.setState({ info, loading: false, error: null });
}

export function initializeServerInfo() {
  void useServerInfoStore.getState().refresh();
}
