import { useCallback, useEffect, useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";

import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { TableSkeleton } from "@/components/ui/Table";
import { GATEWAY_QUERY, type GatewayKey, type GatewayKeys } from "@/api/llmGateway";

import { ended } from "./budget";
import { ReadFailure } from "./ReadFailure";

interface Props {
  /** Names the list among the queries of the gateway. */
  name: string;
  read: (after?: string) => Promise<GatewayKeys>;
  /** The first page, for a list whose owner has read it already. */
  first?: GatewayKeys;
  empty: ReactNode;
  children: (keys: GatewayKey[]) => ReactNode;
}

/**
 * KeyPages reads the keys page by page. The ended ones wait behind a box: a team
 * that rotates its keys often has more of them than of the others.
 */
export function KeyPages(props: Props) {
  const [all, setAll] = useState(false);
  // A key that ends while it is on the screen stays there, with the form somebody
  // may have open on it. Kept for all the pages: a key goes from one to another.
  const [seen, setSeen] = useState<ReadonlySet<string>>(new Set());
  const see = useCallback((keys: GatewayKey[]) => {
    setSeen((was) => (keys.every((k) => was.has(k.id)) ? was : new Set([...was, ...keys.map((k) => k.id)])));
  }, []);
  return (
    <div className="space-y-2">
      <div className="flex justify-end">
        <Checkbox label="Show the revoked and expired ones" checked={all} onChange={(e) => setAll(e.target.checked)} />
      </div>
      <Page {...props} all={all} seen={seen} see={see} />
    </div>
  );
}

interface PageProps extends Props {
  all: boolean;
  after?: string;
  seen: ReadonlySet<string>;
  see: (keys: GatewayKey[]) => void;
}

function Page({ all, after, seen, see, ...props }: PageProps) {
  const { name, read, first, empty, children } = props;
  const [more, setMore] = useState(false);
  const query = useQuery({ queryKey: [GATEWAY_QUERY, name, after ?? ""], queryFn: () => read(after), enabled: !first });
  const page = first ?? query.data;
  useEffect(() => { if (page) see(page.keys.filter((k) => !ended(k))); }, [page, see]);
  const failure = !first && <ReadFailure what="The keys" query={query} />;
  if (!page) return failure || <TableSkeleton rows={2} cols={4} />;
  const shown = all ? page.keys : page.keys.filter((k) => !ended(k) || seen.has(k.id));
  return (
    <>
      {failure}
      {shown.length > 0 ? children(shown) : !after && !page.next && <p className="py-3 text-sm text-fg-muted">{empty}</p>}
      {page.next && (more
        ? <Page {...props} first={undefined} all={all} seen={seen} see={see} after={page.next} />
        : <Button size="sm" onClick={() => setMore(true)}>More keys</Button>)}
    </>
  );
}
