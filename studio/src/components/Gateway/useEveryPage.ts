import { useEffect } from "react";
import { useInfiniteQuery } from "@tanstack/react-query";

import { GATEWAY_QUERY } from "@/api/llmGateway";

/**
 * useEveryPage reads a list to its end, a page after the other: a search and an order are
 * over all of it. What is read already is there meanwhile: the first page too, for who has it.
 */
export function useEveryPage<T extends { next?: string }>(
  name: string[],
  read: (after?: string) => Promise<T>,
  { first, enabled = true }: { first?: T; enabled?: boolean } = {},
) {
  const query = useInfiniteQuery({
    queryKey: [GATEWAY_QUERY, ...name],
    queryFn: ({ pageParam }) => read(pageParam || undefined),
    initialPageParam: "",
    getNextPageParam: (page) => page.next || undefined,
    initialData: first && { pages: [first], pageParams: [""] },
    enabled,
  });
  const { hasNextPage, isFetching, isError, fetchNextPage } = query;
  useEffect(() => { if (hasNextPage && !isFetching && !isError) void fetchNextPage(); }, [hasNextPage, isFetching, isError, fetchNextPage]);
  return query;
}

export type EveryPage<T extends { next?: string }> = ReturnType<typeof useEveryPage<T>>;
