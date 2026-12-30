import type { PolicySpec, PolicyView } from "@/api/mfaPolicy";

export function display(value: unknown): string {
  if (value == null) return "inherit";
  if (Array.isArray(value)) return value.join(", ") || "none";
  if (typeof value === "number") return value + " s";
  if (typeof value === "boolean") return value ? "yes" : "no";
  if (typeof value === "object") {
    return Object.entries(value).filter(([, v]) => v != null)
      .map(([k, v]) => k.replace(/_/g, " ") + " " + display(v)).join(" · ") || "inherit";
  }
  return String(value);
}

function entries(policy: PolicySpec) {
  const values = new Map<string, string>();
  for (const [field, value] of Object.entries(policy)) {
    if (field === "roles" || field === "categories") {
      for (const [key, settings] of Object.entries(value ?? {})) {
        values.set(field + "." + key, display(settings));
      }
    } else if (field === "provider_classes") {
      for (const reopen of policy.provider_classes ?? []) {
        values.set(field + "." + reopen.key, display(reopen.classes));
      }
    } else {
      values.set(field, display(value));
    }
  }
  return values;
}

// Describe the actual local edit alongside the server's last resolved
// values. Only the server can determine the resulting effective policy.
export function describeChanges(view: PolicyView, draft: PolicySpec) {
  const before = entries(view.policy);
  const after = entries(draft);
  const effective = entries(view.effective);
  return [...new Set([...before.keys(), ...after.keys()])].flatMap((key) => {
    const unset = key.startsWith("provider_classes.") ? "none" : "inherit";
    const from = before.get(key) ?? unset;
    const to = after.get(key) ?? unset;
    return from === to ? [] : [{ key, from, to, current: effective.get(key) }];
  });
}
