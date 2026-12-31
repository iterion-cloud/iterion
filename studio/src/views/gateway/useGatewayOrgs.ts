import { useQuery, type UseQueryResult } from "@tanstack/react-query";

import { useAuth } from "@/auth/AuthContext";
import { listAdminOrgs } from "@/api/adminRuns";
import type { OrgView } from "@/api/orgs";

export interface NamedOrg {
  id: string;
  name: string;
}

/**
 * useGatewayOrgs are the organizations its caller can name: all of them for a
 * super-admin, their own for an administrator of the gateway alone, who writes the
 * ID of any other. A super-admin whose list was not read is told, by query.
 */
export function useGatewayOrgs(): { orgs: NamedOrg[]; query: UseQueryResult<OrgView[]> } {
  const { user, orgs: mine } = useAuth();
  const query = useQuery({
    queryKey: ["admin-orgs", "gateway"],
    queryFn: listAdminOrgs,
    enabled: !!user?.is_super_admin,
  });
  const orgs = user?.is_super_admin
    ? (query.data ?? []).map((o) => ({ id: o.id, name: o.name }))
    : mine.map((o) => ({ id: o.org_id, name: o.org_name }));
  return { orgs, query };
}
