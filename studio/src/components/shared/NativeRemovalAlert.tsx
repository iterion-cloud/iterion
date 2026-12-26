import { useEffect, useState } from "react";
import { REMOVAL_WARNING } from "@/api/actID";
import { Dialog } from "@/components/ui/Dialog";
import { onDesktopEvent } from "@/lib/desktopBridge";
import { DesktopEvent } from "@/lib/desktopEvents";

// Native renewals run outside the pane's request, including in the
// background. The main frame outlives that pane and its sign-in dialog.
export default function NativeRemovalAlert() {
  const [open, setOpen] = useState(false);
  useEffect(() => {
    let stop: (() => void) | undefined;
    let timer: ReturnType<typeof setTimeout>;
    function subscribe() {
      // The Wails origin is visible before runtime injection completes.
      if (!window.runtime) {
        timer = setTimeout(subscribe, 250);
        return;
      }
      stop = onDesktopEvent(DesktopEvent.CloudRemovalWarning, () => setOpen(true));
      window.runtime.EventsEmit(DesktopEvent.CloudRemovalCheck);
    }
    subscribe();
    return () => { clearTimeout(timer); stop?.(); };
  }, []);
  useEffect(() => {
    if (open) window.runtime?.EventsEmit(DesktopEvent.CloudRemovalSeen);
  }, [open]);
  if (!open) return null;
  return (
    <Dialog
      stack="confirm"
      open
      onOpenChange={setOpen}
      title={REMOVAL_WARNING.title}
    >
      <p>{REMOVAL_WARNING.detail}</p>
    </Dialog>
  );
}
