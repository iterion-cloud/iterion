import { useLayoutEffect, useRef } from "react";

/**
 * useFocusBack gives the focus back to what had it before a dialog opened, and returns
 * the handler of its close. Radix gives it to the dialog's own trigger, and to nothing
 * when the dialog has none: a keyboard would start again from the top of the page.
 */
export function useFocusBack(open: boolean, onClose?: (event: Event) => void): (event: Event) => void {
  const before = useRef<Element | null>(null);
  // Radix draws what is in the dialog after this: a field that takes the focus by itself
  // has not yet.
  useLayoutEffect(() => { if (open) before.current = document.activeElement; }, [open]);
  return (event) => {
    onClose?.(event);
    const back = before.current;
    if (event.defaultPrevented || !(back instanceof HTMLElement) || back === document.body) return;
    event.preventDefault();
    back.focus();
  };
}
