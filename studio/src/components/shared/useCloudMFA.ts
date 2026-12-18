import { useEffect, useRef, useState } from "react";

import { desktop, type CloudMFAPrompt, type CloudSignIn } from "@/lib/desktopBridge";

// A modal can close while password sign-in, the browser SSO exchange or code
// verification is in flight. Late responses belong only to that attempt.
export function useCloudMFA(connection: string | null) {
  const [prompt, setPrompt] = useState<CloudMFAPrompt | null>(null);
  const flow = useRef<{ id: string | null; attempt: number }>({ id: null, attempt: 0 });
  const [scope, setScope] = useState(connection);
  if (scope !== connection) {
    setScope(connection);
    setPrompt(null);
  }

  useEffect(() => {
    const state = flow.current;
    return () => {
      state.attempt++;
      if (state.id) void desktop.cancelCloudMFA(state.id).catch(() => {});
      state.id = null;
    };
  }, [connection]);

  const signIn = async (request: Promise<CloudSignIn>) => {
    const current = ++flow.current.attempt;
    const result = await request;
    if (flow.current.attempt !== current) {
      if (result.challenge) void desktop.cancelCloudMFA(result.challenge.id).catch(() => {});
      return false;
    }
    if (!result.challenge) return !!(result.project || result.user);
    flow.current.id = result.challenge.id;
    setPrompt(result.challenge);
    return false;
  };

  const finish = (cancel = false) => {
    if (!prompt || flow.current.id !== prompt.id) return false;
    if (cancel) void desktop.cancelCloudMFA(prompt.id).catch(() => {});
    flow.current.id = null;
    setPrompt(null);
    return true;
  };

  const advance = (challenge: CloudMFAPrompt) => {
    if (!prompt || flow.current.id !== prompt.id) {
      void desktop.cancelCloudMFA(challenge.id).catch(() => {});
      return;
    }
    flow.current.id = challenge.id;
    setPrompt(challenge);
  };

  return { prompt, signIn, finish, advance };
}
