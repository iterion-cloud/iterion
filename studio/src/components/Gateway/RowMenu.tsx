import { useRef } from "react";
import { DotsHorizontalIcon } from "@radix-ui/react-icons";

import { DropdownMenu, DropdownMenuItem, DropdownMenuSeparator } from "@/components/ui/DropdownMenu";
import { IconButton } from "@/components/ui/IconButton";

export interface RowAction {
  label: string;
  onSelect: () => void;
  disabled?: boolean;
  /** Set apart from the others, for what cannot be undone. */
  apart?: boolean;
}

/** RowMenu are the actions of a row that are not worth a button each. */
export function RowMenu({ who, actions }: { who: string; actions: RowAction[] }) {
  const button = useRef<HTMLButtonElement>(null);
  // An action waits until the focus is back on the button: the form it opens gives the
  // focus back to what had it, and an item of the menu is gone by then.
  const chosen = useRef<(() => void) | null>(null);
  return (
    <DropdownMenu
      align="end"
      trigger={<IconButton ref={button} size="sm" label={`More actions on ${who}`}><DotsHorizontalIcon /></IconButton>}
      onCloseAutoFocus={(e) => {
        e.preventDefault();
        button.current?.focus();
        chosen.current?.();
        chosen.current = null;
      }}
    >
      {actions.map((a) => [
        a.apart && <DropdownMenuSeparator key={`before ${a.label}`} />,
        <DropdownMenuItem key={a.label} disabled={a.disabled} onSelect={() => { chosen.current = a.onSelect; }}>{a.label}</DropdownMenuItem>,
      ])}
    </DropdownMenu>
  );
}
