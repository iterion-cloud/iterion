import { needsPlatformAdmin } from "@/api/providerTrust";
import { useMaybeAuth } from "@/auth/AuthContext";
import type { Confirmer } from "./useConfirm";

// useProviderAct runs an act on an organization's identity provider. When
// only a platform administrator may make it and the person is one, it asks
// before acting again under that authority; it answers undefined when they
// decline. Any other refusal is thrown.
export function useProviderAct(confirm: Confirmer) {
  const superAdmin = useMaybeAuth()?.user?.is_super_admin ?? false;
  return async <T,>(act: (asPlatform: boolean) => Promise<T>): Promise<T | undefined> => {
    try {
      return await act(false);
    } catch (error) {
      if (!superAdmin || !needsPlatformAdmin(error)) throw error;
    }
    if (!await confirm({
      title: "Act as platform administrator?",
      message: "Your role in this organization is not enough for this change. As platform administrator you can still make it. " +
        "If it ends this provider's trust, members it alone protects are left with their password: ask them to add an authenticator first.",
      confirmLabel: "Act as platform administrator",
      confirmVariant: "danger",
    })) return undefined;
    return act(true);
  };
}
