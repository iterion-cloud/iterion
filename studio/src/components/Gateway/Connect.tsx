import { useState, type ReactNode } from "react";

import { CopyButton } from "@/components/ui/CopyButton";
import { Tabs, type TabItem } from "@/components/ui/Tabs";
import type { GatewayCallable } from "@/api/llmGateway";

import { curlExample, OPENCODE_CONFIG, opencodeConfig, opencodeKey } from "./example";

type Tool = "opencode" | "other" | "curl";

const TOOLS: TabItem<Tool>[] = [
  { value: "opencode", label: "opencode" },
  { value: "other", label: "Other tools" },
  { value: "curl", label: "curl" },
];

/** Connect says how to put a key in a tool, with the models it may call. */
export function Connect({ baseURL, models }: { baseURL?: string; models: GatewayCallable[] }) {
  const [tool, setTool] = useState<Tool>("opencode");
  const first = models[0];
  if (!baseURL) {
    return <p className="text-sm text-fg-muted">The address of the gateway is not set on this iterion. Ask the person who runs it.</p>;
  }
  if (!first) {
    return <p className="text-sm text-fg-muted">No model can be called yet: none is on for this organization, or a budget leaves them all out. Ask who administers the gateway.</p>;
  }
  return (
    <Tabs
      items={TOOLS}
      value={tool}
      onValueChange={setTool}
      className="min-w-0 text-sm"
      listClassName="flex-wrap"
      panels={{
        opencode: (
          <ol className="list-decimal space-y-4 pl-5 pt-3">
            <Step says="Save the key, in a terminal: the command asks for it, and does not show it.">
              <Copied text={opencodeKey()} what="the command that saves the key" wrap />
            </Step>
            <Step
              says={
                <>
                  Put this in <Code>{OPENCODE_CONFIG}</Code>. If the file exists already, add <Code>llm-gateway</Code> to its{" "}
                  <Code>providers</Code>.
                </>
              }
            >
              <Copied text={opencodeConfig(baseURL, models)} what="the opencode configuration" />
            </Step>
            <Step says="Start opencode, version 2 or later. Its list of models has those of the LLM gateway." />
          </ol>
        ),
        other: (
          <div className="space-y-3 pt-3">
            <p className="text-fg-muted">Any tool that takes an OpenAI-compatible provider works, with these three values.</p>
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-fg-muted">Base URL:</span>
              <Code>{baseURL}</Code>
              <CopyButton value={baseURL} describes="the base URL" />
            </div>
            <p><span className="text-fg-muted">API key:</span> yours, as it was shown when it was created.</p>
            <div className="space-y-1">
              <p className="text-fg-muted">Model, by its exact name:</p>
              <ul className="space-y-1">
                {models.map((m) => (
                  <li key={m.name} className="flex flex-wrap items-center gap-x-2">
                    <Code>{m.name}</Code>
                    <CopyButton value={m.name} describes={m.name} />
                    <span className="text-xs text-fg-muted">
                      {m.window.toLocaleString("en-US")} tokens of context, {m.max_output.toLocaleString("en-US")} of output
                      {m.images ? ", reads images" : ""}
                    </span>
                  </li>
                ))}
              </ul>
            </div>
          </div>
        ),
        curl: <div className="pt-3"><Copied text={curlExample(baseURL, first.name)} what="the example" /></div>,
      }}
    />
  );
}

const Code = ({ children }: { children: string }) => <code className="font-mono text-xs [overflow-wrap:anywhere]">{children}</code>;

function Step({ says, children }: { says: ReactNode; children?: ReactNode }) {
  return (
    <li className="space-y-1 marker:text-fg-muted">
      <p>{says}</p>
      {children}
    </li>
  );
}

/** Copied is a text to copy whole. A command wraps; a file keeps its lines, and scrolls. */
function Copied({ text, what, wrap = false }: { text: string; what: string; wrap?: boolean }) {
  return (
    <div className="relative">
      <CopyButton className="absolute right-2 top-2 rounded bg-surface-0" value={text} describes={what} />
      <pre
        // It scrolls sideways: the keyboard has to reach it.
        tabIndex={0}
        aria-label={what}
        className={`max-h-80 overflow-auto rounded border border-border-subtle bg-surface-0 p-3 pr-14 font-mono text-xs ${wrap ? "whitespace-pre-wrap [overflow-wrap:anywhere]" : ""}`}
      >
        {text}
      </pre>
    </div>
  );
}
