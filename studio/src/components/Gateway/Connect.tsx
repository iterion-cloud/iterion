import { CopyButton } from "@/components/ui/CopyButton";

import { example } from "./example";

/** Connect says how to use a key: the address, the models, and a first call. */
export function Connect({ baseURL, offered }: { baseURL?: string; offered: string[] }) {
  const model = offered[0];
  return (
    <div className="space-y-3 text-sm">
      {baseURL ? (
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-fg-muted">Base URL, for any OpenAI-compatible client:</span>
          <code className="break-all font-mono text-xs">{baseURL}</code>
          <CopyButton value={baseURL} describes="the base URL" />
        </div>
      ) : (
        <p className="text-fg-muted">
          The address of the gateway is not set on this iterion. Ask the person who runs it.
        </p>
      )}
      {offered.length > 0 ? (
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-fg-muted">Models:</span>
          {offered.map((m) => <code key={m} className="rounded bg-surface-2 px-1.5 py-0.5 font-mono text-xs">{m}</code>)}
        </div>
      ) : (
        <p className="text-fg-muted">No model is offered to this organization yet.</p>
      )}
      {baseURL && model && (
        <div>
          <div className="flex items-center justify-between">
            <span className="text-fg-muted">A first call:</span>
            <CopyButton value={example(baseURL, model)} describes="the example" />
          </div>
          <pre
            // It scrolls sideways: the keyboard has to reach it.
            tabIndex={0}
            aria-label="Example of a first call"
            className="mt-1 overflow-x-auto rounded border border-border-subtle bg-surface-0 p-3 font-mono text-xs"
          >
            {example(baseURL, model)}
          </pre>
        </div>
      )}
    </div>
  );
}
