import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";

/**
 * Changed says that what a form edits is not what it opened with any more. over is
 * why nothing can be changed at all from now on.
 */
export function Changed({ what, over, onTake }: { what: string; over?: string; onTake: () => void }) {
  if (over) return <InlineBanner tone="danger" layout="inline">{over}</InlineBanner>;
  return (
    <InlineBanner tone="warning" layout="inline" action={<Button size="sm" onClick={onTake}>Start again from it</Button>}>
      This {what} changed while you were editing.
    </InlineBanner>
  );
}
