import { useCallback, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";

import { GATEWAY_QUERY, gatewayFailure, type GatewayFailure } from "@/api/llmGateway";

export interface GatewayWrite {
  busy: boolean;
  failure: GatewayFailure | null;
  /** run makes one write and returns its answer, undefined when it failed. */
  run: <T>(write: () => Promise<T>) => Promise<T | undefined>;
  clear: () => void;
}

/**
 * useGatewayWrite runs the writes of one form or one list. Whatever a write
 * answered, the page reads the gateway again: a refusal often says that what is on
 * the screen is old, and a lost answer that it may be.
 */
export function useGatewayWrite(): GatewayWrite {
  const queryClient = useQueryClient();
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<GatewayFailure | null>(null);
  const run = useCallback(
    async <T,>(write: () => Promise<T>): Promise<T | undefined> => {
      setBusy(true);
      setFailure(null);
      const reread = () => queryClient.invalidateQueries({ queryKey: [GATEWAY_QUERY] });
      try {
        const made = await write();
        void reread();
        return made;
      } catch (e) {
        // The failure speaks of what is on the screen: it waits for it.
        await reread();
        setFailure(gatewayFailure(e));
        return undefined;
      } finally {
        setBusy(false);
      }
    },
    [queryClient],
  );
  const clear = useCallback(() => setFailure(null), []);
  return { busy, failure, run, clear };
}
