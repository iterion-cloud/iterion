import { useId } from "react";

// Tiny label/input wrapper shared by the webhook dialogs. Kept narrow on
// purpose — full FieldLabel/Input pairings are imported directly where
// the form needs more layout control.
export function Field({
  label,
  children,
  inline,
}: {
  label: string;
  children: React.ReactNode;
  inline?: boolean;
}) {
  return (
    <label className={inline ? "flex items-center gap-2 text-xs" : "block text-xs space-y-1"}>
      <span className="text-fg-muted">{label}</span>
      <div className={inline ? "" : "block"}>{children}</div>
    </label>
  );
}

// A labelled group of several controls — radios, a checkbox and its list.
// A <label> names ONE control: wrapping several (each with a <label> of its
// own) nests labels and leaves the group nameless, so the group is a
// radiogroup or a group named by its caption, and each control keeps its own
// name.
export function FieldGroup({
  label,
  role = "group",
  children,
}: {
  label: string;
  role?: "group" | "radiogroup";
  children: React.ReactNode;
}) {
  const id = useId();
  return (
    <div role={role} aria-labelledby={id} className="block text-xs space-y-1">
      <span id={id} className="text-fg-muted">
        {label}
      </span>
      <div className="block">{children}</div>
    </div>
  );
}
