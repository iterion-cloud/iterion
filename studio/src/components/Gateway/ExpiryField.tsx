import { useId } from "react";

import { FieldLabel } from "@/components/ui/FieldLabel";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";

import { isDay, type Expiry } from "./expiry";

export function ExpiryField({ value, onChange }: { value: Expiry; onChange: (e: Expiry) => void }) {
  const id = useId();
  const chosen = value === "" || /^\d+$/.test(value) ? value : "on";
  return (
    <div className="space-y-2">
      <FieldLabel htmlFor={id}>Stops working</FieldLabel>
      <Select id={id} size="md" value={chosen} onChange={(e) => onChange(e.target.value)}>
        <option value="">Never</option>
        <option value="30">In 30 days</option>
        <option value="90">In 90 days</option>
        <option value="365">In a year</option>
        <option value="on">After a day…</option>
      </Select>
      {chosen === "on" && (
        <Input
          size="md"
          type="date"
          aria-label="Last day it works"
          value={isDay(value) ? value : ""}
          onChange={(e) => onChange(e.target.value || "on")}
        />
      )}
    </div>
  );
}
