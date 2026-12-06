import ChangeReviewDialog from "./ChangeReviewDialog";
import { listMyPools, listOrgPools, type KeyPool } from "@/api/pools";
import { useEffect, useState, type ReactNode } from "react";
import { Button, InlineBanner, Input, Select } from "@/components/ui";
import { useAuth } from "@/auth/AuthContext";
import {
  applyWorkspaceEdit,
  previewWorkspaceEdit,
  type WorkspaceConfiguration,
  type WorkspaceEditSnapshot,
  type WorkspaceProposal,
} from "@/api/botWorkspace";
import { errorMessage } from "@/lib/errorHints";
import type { BotWorkspaceContext } from "./context";

// Drafts stay in memory, keyed by actor and exact context. A context switch cannot
// rebind them; returning restores the original revision for conflict detection.
// Keep the unload warning while a retained draft outlives its mounted dialog.
export class RetainedDrafts<T> extends Map<string, T> {
  private readonly warn = (event: BeforeUnloadEvent) => {
    event.preventDefault();
    event.returnValue = "";
  };
  override set(key: string, value: T): this {
    if (!this.size) window.addEventListener("beforeunload", this.warn);
    return super.set(key, value);
  }
  override delete(key: string): boolean {
    const removed = super.delete(key);
    if (!this.size) window.removeEventListener("beforeunload", this.warn);
    return removed;
  }
}
const drafts = new RetainedDrafts<{
  observation: WorkspaceConfiguration;
  providers: string;
  base: WorkspaceEditSnapshot;
  vars: Record<string, string>;
  routing: Record<string, unknown> | null;
  pool: WorkspaceEditSnapshot["pool"];
}>();
const displayField = (name: string) =>
  (
    ({
      pool_id: "Pool",
      enabled: "Enabled",
      strategy: "Strategy",
      model: "Model",
      provider: "Provider",
      effort: "Reasoning effort",
      backend: "Harness",
      mode: "Mode",
      margin_pct: "Margin (%)",
    }) as Record<string, string>
  )[name] || name.replace(/_/g, " ");
const show = (v: unknown): ReactNode => {
  if (v === undefined || v === null) return "Inherit / not declared";
  if (v === "") return "Empty value";
  if (typeof v === "boolean") return v ? "Yes" : "No";
  if (Array.isArray(v))
    return v.map((item, index) => (
      <span key={index}>
        {index ? ", " : ""}
        {show(item)}
      </span>
    ));
  if (typeof v === "object") {
    const fields = Object.entries(v).filter(([, value]) => value !== undefined);
    if (!fields.length) return "No additional settings";
    return (
      <span className="block space-y-1">
        {fields.map(([name, value]) => (
          <span className="block" key={name}>
            <span className="text-fg-muted">{displayField(name)}: </span>
            {show(value)}
          </span>
        ))}
      </span>
    );
  }
  return String(v);
};
// Deployment dials and retired family pins are not the Cloud configuration UI.
// They survive untouched in the legacy declaration map; model changes use DB routing.
export const businessSetting = (name: string) =>
  !name.startsWith("ITERION_") && name !== "mono_family";
export const settingLabel = (name: string) =>
  (
    ({
      review_mode: "Review mode",
      review_tier: "Review depth",
      gate_enabled: "Merge gate",
      post_to_board: "Post to board",
    }) as Record<string, string>
  )[name] || name;

export function poolComparison(pool: unknown): Record<string, unknown> {
  if (!pool || typeof pool !== "object") return { "Pool policy": "Inherited" };
  const binding = pool as Record<string, unknown>;
  return Object.fromEntries(
    Object.entries({
      "Pool policy": binding.enabled === false ? "Disabled" : "Use a pool",
      Pool: binding.pool_id,
      Strategy: binding.strategy,
    }).filter(([, value]) => value !== undefined),
  );
}

export function fundingFields(
  routing: Record<string, unknown> | null | undefined,
  pool: unknown,
  roles: { selector: string; label: string }[] = [],
): Record<string, unknown> {
  const fields: Record<string, unknown> = poolComparison(pool);
  for (const [key, value] of Object.entries(routing ?? {})) {
    if (key === "sources") continue;
    if (key === "overrides" && Array.isArray(value)) {
      for (const [index, cell] of value.entries()) {
        const { selector, ...pins } = cell as Record<string, unknown>;
        const role = modelRoleLabel(String(selector), roles);
        const bot = String(selector).includes("/")
          ? String(selector).split("/")[0] + " · "
          : "";
        // Include position: multiple matching cells remain distinct and ordered.
        fields[`Model rule ${index + 1} · ${bot}${role}`] = pins;
      }
    } else {
      fields[
        (
          {
            providers: "Allowed providers",
            strict: "Strict routing",
          } as Record<string, string>
        )[key] || key.replace(/_/g, " ")
      ] = value;
    }
  }
  return fields;
}
export function ChangeList({
  before,
  after,
}: {
  before: Record<string, unknown>;
  after: Record<string, unknown>;
}) {
  const keys = [...new Set([...Object.keys(before), ...Object.keys(after)])]
    .sort()
    .filter((k) => JSON.stringify(before[k]) !== JSON.stringify(after[k]));
  return (
    <dl className="divide-y divide-border-subtle">
      {keys.map((k) => (
        <div key={k} className="py-3 text-sm">
          <dt className="font-medium break-all">{k}</dt>
          <dd className="mt-1 break-all">
            <span className="text-fg-muted">Before: </span>
            {show(before[k])}
          </dd>
          <dd className="mt-1 break-all">
            <span className="text-fg-muted">After: </span>
            {show(after[k])}
          </dd>
        </div>
      ))}
    </dl>
  );
}
export function useDraftUnload(dirty: boolean) {
  useEffect(() => {
    if (!dirty) return;
    const warn = (e: BeforeUnloadEvent) => {
      e.preventDefault();
      e.returnValue = "";
    };
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [dirty]);
}
export default function WorkspaceEditDialog({
  context,
  data,
  kind,
  onClose,
  onSaved,
}: {
  context: BotWorkspaceContext;
  data: WorkspaceConfiguration;
  kind: "variables" | "funding";
  onClose: () => void;
  onSaved: () => Promise<unknown>;
}) {
  const { user } = useAuth();
  const key = JSON.stringify([
    user?.id,
    context.team,
    context.bot,
    context.target,
    context.source || "webhook",
    kind,
  ]);
  return (
    <Editor
      key={key}
      draftKey={key}
      context={context}
      data={data}
      kind={kind}
      onClose={onClose}
      onSaved={onSaved}
    />
  );
}
function Editor({
  draftKey,
  context,
  data,
  kind,
  onClose,
  onSaved,
}: {
  draftKey: string;
  context: BotWorkspaceContext;
  data: WorkspaceConfiguration;
  kind: "variables" | "funding";
  onClose: () => void;
  onSaved: () => Promise<unknown>;
}) {
  const [draft, setDraft] = useState(
    () =>
      drafts.get(draftKey) ?? {
        observation: data,
        providers: Array.isArray(data.edit!.routing?.providers)
          ? data.edit!.routing.providers.join(", ")
          : "",
        base: data.edit!,
        vars: { ...data.edit!.launch_vars },
        routing: data.edit!.routing,
        pool: data.edit!.pool,
      },
  );
  const [name, setName] = useState("");
  const [preview, setPreview] = useState<WorkspaceConfiguration | null>(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [receipt, setReceipt] = useState<string | null>(null);
  const [ack, setAck] = useState(false);
  const before =
    kind === "variables"
      ? (draft.base.launch_vars ?? {})
      : { routing: draft.base.routing, pool: draft.base.pool };
  const after =
    kind === "variables"
      ? draft.vars
      : { routing: draft.routing, pool: draft.pool };
  const dirty = JSON.stringify(before) !== JSON.stringify(after);
  useDraftUnload(dirty && !receipt);
  const change = (next: typeof draft) => {
    setDraft(next);
    drafts.set(draftKey, next);
    setPreview(null);
    setAck(false);
    setErr(null);
  };
  const removed = Object.keys(draft.base.launch_vars ?? {}).filter(
    (k) => !(k in draft.vars),
  );
  const proposal: WorkspaceProposal =
    kind === "variables"
      ? { expected: draft.base.expected, launch_vars: draft.vars }
      : {
          expected: draft.base.expected,
          routing: draft.routing,
          pool: draft.pool,
        };
  const review = async () => {
    setBusy(true);
    setErr(null);
    try {
      setPreview(await previewWorkspaceEdit(context, proposal));
    } catch (e) {
      setErr(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  const apply = async () => {
    if (
      !preview ||
      busy ||
      (kind === "variables" && removed.length > 0 && !ack)
    )
      return;
    setBusy(true);
    setErr(null);
    try {
      const res = await applyWorkspaceEdit(
        context.team,
        context.target,
        proposal,
        kind === "variables" && removed.length > 0 && ack,
      );
      setReceipt(
        res.pending_approval
          ? `Awaiting organization approval. Nothing has been applied yet. Reference: ${res.approval_id ?? "pending"}.`
          : `Change applied to this installation. Future launches use the updated configuration.${res.warnings?.length ? ` ${res.warnings.join(" · ")}` : ""}`,
      );
      if (drafts.get(draftKey) === draft) drafts.delete(draftKey);
      setPreview(null);
      await onSaved();
    } catch (e) {
      setErr(errorMessage(e));
      setPreview(null);
    } finally {
      setBusy(false);
    }
  };
  const setProviders = (providers: string) => {
    const routing = { ...draft.routing };
    const values = providers
      .split(",")
      .map((p) => p.trim())
      .filter(Boolean);
    if (values.length) routing.providers = values;
    else delete routing.providers;
    change({
      ...draft,
      providers,
      routing: Object.keys(routing).length ? routing : null,
    });
  };
  const candidates = (c: WorkspaceConfiguration) =>
    c.funding?.candidates
      .filter((k) => k.selected)
      .map((k) => `${k.label} (${k.provider}, ${k.tier})`)
      .join(", ") ||
    c.funding_notice ||
    "No stored slot selected";
  return (
    <ChangeReviewDialog
      title={kind === "variables" ? "Edit overrides" : "Edit funding"}
      scope={
        <>
          Scope: <strong>all bots on this installation</strong> (
          {draft.base.bots.join(", ")}). Other repositories are unchanged.
          Existing schedules attached to it also inherit these settings.
        </>
      }
      busy={busy}
      dirty={dirty}
      reviewing={!!preview}
      canReview={
        kind !== "funding" ||
        draft.pool === null ||
        !!draft.pool.pool_id?.trim()
      }
      canApply={kind !== "variables" || removed.length === 0 || ack}
      error={err}
      receipt={receipt}
      onClose={onClose}
      onDiscard={() => drafts.delete(draftKey)}
      onReview={() => void review()}
      onBack={() => setPreview(null)}
      onApply={() => void apply()}
    >
      {preview ? (
        <>
          <h3 className="font-medium">Review changes</h3>
          <ChangeList
            before={
              kind === "funding"
                ? fundingFields(
                    draft.base.routing,
                    draft.base.pool,
                    data.model_roles,
                  )
                : before
            }
            after={
              kind === "funding"
                ? fundingFields(draft.routing, draft.pool, data.model_roles)
                : after
            }
          />
          {kind === "variables" && removed.length > 0 && (
            <label className="flex gap-2 text-sm">
              <input
                type="checkbox"
                checked={ack}
                onChange={(e) => setAck(e.target.checked)}
              />
              Remove these overrides and restore inheritance:{" "}
              {removed.join(", ")}
            </label>
          )}
          <details>
            <summary className="cursor-pointer text-sm">
              Expected configuration and funding
            </summary>
            <div className="mt-3 space-y-3 text-sm">
              <p>
                Conditional preview against current inherited defaults.
                Re-provisioning reads current bot definitions; delivery inputs
                and launch checks can still change the result.
              </p>
              <p>Funding before: {candidates(draft.observation)}</p>
              <p>Funding after: {candidates(preview)}</p>
              {preview.funding?.refusal && (
                <InlineBanner tone="warning">
                  {preview.funding.refusal.reason}
                </InlineBanner>
              )}
              {kind === "variables" && (
                <ChangeList
                  before={Object.fromEntries(
                    draft.observation.settings.map((s) => [s.name, s.value]),
                  )}
                  after={Object.fromEntries(
                    preview.settings.map((s) => [s.name, s.value]),
                  )}
                />
              )}
              {kind === "funding" && (
                <ChangeList
                  before={fundingFields(
                    draft.observation.routing,
                    draft.observation.pool,
                    data.model_roles,
                  )}
                  after={fundingFields(
                    preview.routing,
                    preview.pool,
                    data.model_roles,
                  )}
                />
              )}
            </div>
          </details>
          <p className="text-xs text-fg-muted">
            Apply uses the existing permission and approval checks. No run is
            launched and no key audience is expanded.
          </p>
        </>
      ) : (
        <fieldset disabled={busy} className="space-y-4">
          {kind === "variables" ? (
            <>
              <p className="text-sm text-fg-muted">
                An empty value is an explicit override. “Use inherited” removes
                only this installation’s override.
              </p>
              {[
                ...new Set([
                  ...draft.observation.settings.map((s) => s.name),
                  ...Object.keys(draft.vars),
                ]),
              ]
                .filter(businessSetting)
                .sort()
                .map((k) => (
                  <div key={k} className="space-y-1">
                    <label
                      className="block text-sm font-medium"
                      htmlFor={`var-${k}`}
                    >
                      {settingLabel(k)}
                    </label>
                    <div className="flex gap-2">
                      <Input
                        id={`var-${k}`}
                        value={draft.vars[k] ?? ""}
                        placeholder={
                          k in draft.vars ? "Empty value" : "Inherited"
                        }
                        onChange={(e) =>
                          change({
                            ...draft,
                            vars: { ...draft.vars, [k]: e.target.value },
                          })
                        }
                      />
                      <Button
                        variant="secondary"
                        disabled={!(k in draft.vars)}
                        onClick={() => {
                          const vars = { ...draft.vars };
                          delete vars[k];
                          change({ ...draft, vars });
                        }}
                      >
                        Use inherited
                      </Button>
                    </div>
                  </div>
                ))}
              <div className="flex gap-2">
                <Input
                  aria-label="New override name"
                  placeholder="New override name"
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                />
                <Button
                  variant="secondary"
                  disabled={
                    !name.trim() ||
                    !businessSetting(name.trim()) ||
                    name.trim() in draft.vars
                  }
                  onClick={() => {
                    change({
                      ...draft,
                      vars: { ...draft.vars, [name.trim()]: "" },
                    });
                    setName("");
                  }}
                >
                  Add override
                </Button>
              </div>
            </>
          ) : (
            <>
              <ModelRoleFields
                roles={data.model_roles ?? []}
                routing={draft.routing}
                onChange={(routing) => change({ ...draft, routing })}
              />
              <details>
                <summary className="cursor-pointer text-sm">
                  Provider restrictions
                </summary>
                <label className="mt-3 block space-y-1 text-sm">
                  Allowed providers
                  <Input
                    value={draft.providers}
                    placeholder="Inherit provider policy"
                    onChange={(e) => setProviders(e.target.value)}
                  />
                </label>
                <p className="text-xs text-fg-muted">
                  Comma-separated provider IDs. This changes routing
                  eligibility, not key access. Existing model overrides and pins
                  still apply.
                </p>
              </details>
              <PoolFields
                pool={draft.pool}
                onChange={(pool) => change({ ...draft, pool })}
              />
              <p className="text-xs text-fg-muted">
                Advanced model routing remains available in installation
                settings. These controls preserve all other routing fields.
              </p>
            </>
          )}
        </fieldset>
      )}
    </ChangeReviewDialog>
  );
}
export function PoolFields({
  pool,
  onChange,
}: {
  pool: WorkspaceEditSnapshot["pool"];
  onChange: (v: WorkspaceEditSnapshot["pool"]) => void;
}) {
  const mode =
    pool === null ? "inherit" : pool.enabled === false ? "disabled" : "attach";
  return (
    <div className="space-y-2">
      <label className="block space-y-1 text-sm">
        Shared funding pool
        <Select
          aria-label="Shared funding pool"
          value={mode}
          onChange={(e) =>
            onChange(
              e.target.value === "inherit"
                ? null
                : { ...pool, enabled: e.target.value !== "disabled" },
            )
          }
        >
          <option value="inherit">Inherit</option>
          <option value="attach">Use a pool</option>
          <option value="disabled">Disable at this scope</option>
        </Select>
      </label>
      {mode !== "inherit" && (
        <PoolPicker
          value={pool?.pool_id ?? ""}
          onChange={(pool_id) => onChange({ ...pool, pool_id })}
        />
      )}
      <p className="text-xs text-fg-muted">
        Only an existing pool whose owner or audience permits this scope can be
        used. No permission is added automatically.
      </p>
    </div>
  );
}

function PoolPicker({
  value,
  onChange,
}: {
  value: string;
  onChange: (value: string) => void;
}) {
  const { user, activeOrgID } = useAuth();
  const scope = JSON.stringify([user?.id, activeOrgID]);
  const [inventory, setInventory] = useState<{
    scope: string;
    pools: KeyPool[];
    unavailable: boolean;
  } | null>(null);
  useEffect(() => {
    let active = true;
    void Promise.allSettled([
      listMyPools(),
      ...(activeOrgID ? [listOrgPools(activeOrgID)] : []),
    ]).then((results) => {
      if (active)
        setInventory({
          scope,
          pools: results.flatMap((r) =>
            r.status === "fulfilled" ? r.value : [],
          ),
          unavailable: results.some((r) => r.status === "rejected"),
        });
    });
    return () => {
      active = false;
    };
  }, [scope, activeOrgID]);
  const pools = inventory?.scope === scope ? inventory.pools : [];
  return (
    <div className="space-y-2">
      <label className="block space-y-1 text-sm">
        Pool
        <Select
          aria-label="Pool"
          value={value}
          onChange={(e) => onChange(e.target.value)}
        >
          <option value="">Choose a pool</option>
          {value && !pools.some((p) => p.id === value) && (
            <option value={value}>{value}</option>
          )}
          {pools.map((p) => (
            <option key={p.id} value={p.id}>
              {p.name || p.id}
              {p.enabled ? "" : " · disabled"}
            </option>
          ))}
        </Select>
      </label>
      {inventory?.scope === scope && inventory.unavailable && (
        <p className="text-xs text-fg-muted">
          Some pools could not be listed. You can enter a known pool ID.
        </p>
      )}
      <details>
        <summary className="cursor-pointer text-xs">Enter a pool ID</summary>
        <label className="mt-2 block text-sm">
          Pool ID
          <Input value={value} onChange={(e) => onChange(e.target.value)} />
        </label>
      </details>
    </div>
  );
}

export function modelRoleLabel(
  selector: string,
  roles: { selector: string; label: string }[] = [],
) {
  const role = roles.find((r) => r.selector === selector);
  if (role) return role.label;
  const id = selector.slice(selector.lastIndexOf("/") + 1);
  if (id === "*") return "All roles";
  if (id.startsWith("supervisor:")) return "Supervisor";
  return id.replace(/_/g, " ");
}
function ModelRoleFields({
  roles,
  routing,
  onChange,
}: {
  roles: { selector: string; label: string }[];
  routing: Record<string, unknown> | null;
  onChange: (routing: Record<string, unknown>) => void;
}) {
  const rows = Array.isArray(routing?.overrides)
    ? (routing.overrides as Record<string, string>[])
    : [];
  const declared = (selector: string) => {
    const result: Record<string, string> = {};
    for (const row of rows.filter((r) => r.selector === selector)) {
      for (const [field, value] of Object.entries(row)) {
        if (value && !result[field]) result[field] = value;
      }
    }
    return result;
  };
  const change = (selector: string, field: string, value: string) => {
    // Change only this cell. A selector may legally span several entries;
    // preserve their other dimensions and their order relative to other rules.
    let found = false;
    const next = rows
      .map((row) => {
        if (row.selector !== selector) return row;
        const copy = { ...row };
        delete copy[field];
        if (!found && value) copy[field] = value;
        found = true;
        return copy;
      })
      .filter((row) =>
        Object.keys(row).some((key) => key !== "selector" && !!row[key]),
      );
    if (!found && value) next.push({ selector, [field]: value });
    onChange({ ...routing, overrides: next });
  };
  return (
    <section className="space-y-3">
      <h3 className="text-sm font-medium">Models by role</h3>
      <p className="text-xs text-fg-muted">
        Leave a field empty to inherit its routing policy. These choices are
        stored in the database for this installation.
      </p>
      {roles.length === 0 && (
        <p className="text-sm">
          Role inventory is unavailable. Existing model routing is preserved.
        </p>
      )}
      {roles.map((role) => {
        const row = declared(role.selector);
        const supervisor = role.selector.includes("/supervisor:");
        return (
          <details
            key={role.selector}
            className="border-b border-border-subtle py-2"
          >
            <summary className="cursor-pointer text-sm">
              {role.label} · {row?.model || "Inherited model"}
            </summary>
            <div className="mt-3 space-y-2">
              <label className="block text-sm">
                Model · {role.label}
                <Input
                  value={row?.model ?? ""}
                  placeholder="Inherit"
                  onChange={(e) =>
                    change(role.selector, "model", e.target.value)
                  }
                />
              </label>
              {!supervisor && (
                <>
                  <label className="block text-sm">
                    Provider · {role.label}
                    <Input
                      value={row?.provider ?? ""}
                      placeholder="Inherit"
                      onChange={(e) =>
                        change(role.selector, "provider", e.target.value)
                      }
                    />
                  </label>
                  <label className="block text-sm">
                    Reasoning effort · {role.label}
                    <Input
                      value={row?.effort ?? ""}
                      placeholder="Inherit"
                      onChange={(e) =>
                        change(role.selector, "effort", e.target.value)
                      }
                    />
                  </label>
                </>
              )}
            </div>
          </details>
        );
      })}
    </section>
  );
}
