import { errorMessage } from "@/lib/errorHints";
import { create } from "zustand";

import { fetchBackendDetect, type BackendDetectReport } from "@/api/backends";

interface BackendDetectState {
  report: BackendDetectReport | null;
  loading: boolean;
  error: string | null;
  // refresh re-probes the host for credentials. `force: true` invalidates
  // the server-side 30s cache so the result reflects the host state right
  // now (used after the user signs into Codex CLI, exports an env var,
  // etc.). The initial mount call passes force: false so we benefit from
  // the cache on page navigation.
  refresh: (force?: boolean) => Promise<void>;
}

let generation = 0;

export const useBackendDetectStore = create<BackendDetectState>((set) => ({
  report: null,
  loading: false,
  error: null,
  refresh: async (force = false) => {
    const current = ++generation;
    set({ loading: true, error: null });
    try {
      const report = await fetchBackendDetect({ force });
      if (current === generation) set({ report, loading: false });
    } catch (e) {
      if (current !== generation) return;
      set({
        loading: false,
        error: errorMessage(e),
      });
    }
  },
}));

// initializeBackendDetect kicks off the first probe. Called once from App
// at mount time. We deliberately do NOT poll on focus — the server caches
// 30s and the user rarely changes credentials mid-session. They get a
// manual refresh from Settings → Backends.
export function initializeBackendDetect() {
  void useBackendDetectStore.getState().refresh();
  return () => {
    generation++;
    useBackendDetectStore.setState({ report: null, error: null, loading: false });
  };
}
