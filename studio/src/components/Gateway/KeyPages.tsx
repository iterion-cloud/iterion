import type { ReactNode } from "react";

import { TableSkeleton } from "@/components/ui/Table";
import type { GatewayKey, GatewayKeys } from "@/api/llmGateway";

import { ReadFailure } from "./ReadFailure";
import type { EveryPage } from "./useEveryPage";

interface Props {
  query: EveryPage<GatewayKeys>;
  /** The keys, for a list whose owner has read them all already. */
  known?: GatewayKey[];
  /** Shows the keys that are read, which are not all of them while more is true. */
  children: (keys: GatewayKey[], more: boolean) => ReactNode;
}

/** KeyPages shows the keys as they come. */
export function KeyPages({ query, known, children }: Props) {
  if (known) return children(known, false);
  const keys = query.data?.pages.flatMap((p) => p.keys);
  const more = query.hasNextPage;
  return (
    <>
      <ReadFailure what="The keys" query={query} />
      {keys ? children(keys, more) : !query.isError && <TableSkeleton rows={2} cols={4} />}
      {more && !query.isError && <p className="text-xs text-fg-muted">Reading the other keys…</p>}
    </>
  );
}
