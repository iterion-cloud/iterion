import { CheckCircledIcon, CircleIcon } from "@radix-ui/react-icons";

import { Button } from "@/components/ui/Button";
import { Card } from "@/components/ui/Card";

import type { Step } from "./setupSteps";

/** Setup is what is left to do before a first call passes. It goes once all is done. */
export function Setup({ steps, onModels }: { steps: Step[]; onModels: () => void }) {
  const left = steps.filter((s) => !s.done);
  if (left.length === 0) return null;
  return (
    <Card role="region" aria-label="Before the first call" className="space-y-2">
      <h3 className="text-sm font-medium">Before the first call: {steps.length - left.length} of {steps.length} done</h3>
      <ol className="space-y-2">
        {steps.map((s) => (
          <li key={s.what} className="flex items-start gap-2 text-sm">
            <span className={`mt-0.5 shrink-0 ${s.done ? "text-success-fg" : "text-fg-subtle"}`} aria-hidden="true">
              {s.done ? <CheckCircledIcon /> : <CircleIcon />}
            </span>
            <div className="min-w-0">
              <span className={s.done ? "text-fg-muted" : "font-medium"}>{s.what}</span>
              <span className="sr-only">{s.done ? ": done" : ": to do"}</span>
              {!s.done && <p className="break-words text-xs text-fg-muted">{s.how}</p>}
            </div>
            {!s.done && s.on === "models" && (
              <Button size="sm" className="ml-auto" aria-label={`${s.what}: open the models and providers`} onClick={onModels}>Open</Button>
            )}
          </li>
        ))}
      </ol>
    </Card>
  );
}
