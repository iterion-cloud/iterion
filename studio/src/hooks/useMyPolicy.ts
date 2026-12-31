import { useQuery } from "@tanstack/react-query";
import { getMyPolicy } from "@/api/mfaPolicy";
import { useAuth } from "@/auth/AuthContext";

export function useMyPolicy() {
  const { user, sessionLineage, activeTeamID, mfaRestricted } = useAuth();
  const actor = { account: user?.id ?? "", lineage: sessionLineage ?? "", team: activeTeamID };
  return useQuery({
    queryKey: ["my-mfa-policy", actor, mfaRestricted === true],
    queryFn: ({ signal }) => getMyPolicy(actor, signal),
    enabled: !!actor.account && !!actor.lineage,
    gcTime: 0, retry: false, refetchInterval: 60_000,
  });
}
