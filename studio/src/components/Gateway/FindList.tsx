import { useState, type ReactNode } from "react";

import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";

import { matches, type Order } from "./find";

/** A list this short is read at a glance. */
const FEW = 5;
/** How many rows are drawn at once. */
const STEP = 50;

interface Props<T> {
  /** What the rows are, in the names of the fields: "keys". */
  what: string;
  rows: T[];
  id: (row: T) => string;
  /** The texts a search looks in. */
  texts: (row: T) => Array<string | undefined>;
  /** The first one is the order of a page that nobody touched. */
  orders: Array<Order<T>>;
  /** The rows that wait behind a box, and what the box says. */
  aside?: { is: (row: T) => boolean; label: string };
  /** What to say of a list without a row. */
  empty?: ReactNode;
  /** What a row shows, in a line that wraps. */
  children: (row: T) => ReactNode;
}

/** FindList is a list with what it takes to find a row in it, once it is long. */
export function FindList<T>({ what, rows, id, texts, orders, aside, empty, children }: Props<T>) {
  const [text, setText] = useState("");
  const [order, setOrder] = useState(0);
  const [most, setMost] = useState(STEP);
  const [all, setAll] = useState(false);
  // The row somebody is in, by its buttons or by a form that it opened: whatever is read
  // meanwhile, it stays, and the form with it.
  const [held, setHeld] = useState<string | null>(null);
  const find = (typed: string) => { setHeld(null); setText(typed); };

  const compare = orders[order]?.compare;
  const kept = rows.filter((r) => all || !aside?.is(r) || id(r) === held);
  const found = kept
    .filter((r) => matches(text, texts(r)) || id(r) === held)
    .sort((a, b) => compare?.(a, b) || id(a).localeCompare(id(b)));
  const put = aside ? rows.filter(aside.is).length : 0;
  return (
    <>
      {(kept.length > FEW || text !== "") && (
        <div className="flex flex-wrap items-center gap-2">
          <div className="min-w-0 basis-52 grow sm:max-w-xs">
            <Input
              type="search"
              autoComplete="off"
              aria-label={`Search the ${what}`}
              placeholder={`Search the ${what}…`}
              value={text}
              onChange={(e) => find(e.target.value)}
            />
          </div>
          <Select
            fit
            aria-label={`Order of the ${what}`}
            value={order}
            onChange={(e) => { setHeld(null); setOrder(Number(e.target.value)); }}
          >
            {orders.map((o, i) => <option key={o.label} value={i}>{o.label}</option>)}
          </Select>
          <span role="status" className="text-xs text-fg-muted">
            {text === "" ? `${kept.length} ${what}` : `${found.length} of ${kept.length} ${what}`}
          </span>
        </div>
      )}
      {kept.length === 0 && text === "" && empty && <p className="py-3 text-sm text-fg-muted">{empty}</p>}
      {found.length === 0 && text !== "" && (
        <p className="flex flex-wrap items-center gap-2 py-3 text-sm text-fg-muted">
          Nothing matches “{text}”.
          <Button size="sm" onClick={() => find("")}>Clear the search</Button>
        </p>
      )}
      <ul className="divide-y divide-border-subtle">
        {found.filter((r, i) => i < most || id(r) === held).map((r) => (
          <li key={id(r)} className="flex flex-wrap items-start gap-x-6 gap-y-3 py-3" onFocus={() => setHeld(id(r))}>
            {children(r)}
          </li>
        ))}
      </ul>
      {found.length > most && (
        <Button size="sm" onClick={() => setMost(most + STEP)}>
          Show {Math.min(STEP, found.length - most)} more
        </Button>
      )}
      {aside && put > 0 && <Checkbox label={`${aside.label} (${put})`} checked={all} onChange={(e) => setAll(e.target.checked)} />}
    </>
  );
}
