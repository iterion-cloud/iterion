import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { gatewayFailure } from "@/api/llmGateway";

/**
 * ReadFailure says that the gateway was not read, and that what is still on the
 * screen may be old: after a write, it may show what was there before.
 */
export function ReadFailure({
  what,
  query,
}: {
  /** What was not read, at the start of a sentence. */
  what: string;
  query: { isError: boolean; error: unknown; data: unknown; refetch: () => unknown };
}) {
  if (!query.isError) return null;
  return (
    <InlineBanner
      tone={query.data ? "warning" : "danger"}
      layout="inline"
      action={<Button size="sm" onClick={() => void query.refetch()}>Try again</Button>}
    >
      {what} could not be read. {query.data ? "What you see may be old." : gatewayFailure(query.error, "read").text}
    </InlineBanner>
  );
}
