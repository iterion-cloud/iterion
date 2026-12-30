import { display } from "./mfaPolicyValues";
import type { Assurance, PolicyLevel, PolicySpec, PolicyView } from "@/api/mfaPolicy";
import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";

const levels: Record<Assurance, string> = {
  aal1: "AAL1", aal2: "AAL2", phishing_resistant: "Phishing-resistant",
};
const roles = [
  "super_admin", "org:owner", "org:admin", "org:member", "team:owner", "team:admin",
  "team:member", "team:viewer", "team:config_editor", "team:config_curator",
];
const categories = ["platform", "sign_in_config", "account_security", "credentials", "members", "org_settings"];
const classes = ["pq", "interim", "legacy", "classical_256", "eddsa"];
const signatures = [
  "ML-DSA-87", "ML-DSA-65", "ML-DSA-44", "ESP384", "ESP512", "ES384", "ES512",
  "PS256", "PS384", "PS512", "RS256", "RS384", "RS512", "ES256", "Ed25519", "ES256K", "ESP256", "EdDSA", "Ed448",
];
const allClasses = ["symmetric", "symmetric_legacy", ...classes];
const choices = {
  primaries: ["Primary sign-in", ["password", "link"]],
  methods: ["Second methods", ["totp", "recovery", "email_otp"]],
  totp_algorithms: ["Authenticator algorithms", ["SHA512", "SHA1"]],
  classes: ["Second-factor classes", allClasses],
  algorithms: ["Second-factor algorithms", ["SHA512", "SHA1", "HMAC-SHA384", ...signatures]],
  passwordless_classes: ["Passwordless classes", classes],
  passwordless_algorithms: ["Passwordless algorithms", signatures],
  broken: ["Broken classes", allClasses],
} as const;
type List = keyof typeof choices;
const timings = {
  grace_seconds: "Enrollment grace", floor_seconds: "Fresh proof age floor", remember_seconds: "Remembered device lifetime",
};
const riskRules = [
  "new_device", "new_network", "new_user_agent", "recent_failures",
  "clone_warning", "stale_strong_proof", "classical_transport",
];
const summaryClass = "cursor-pointer py-2 font-medium";
const rowClass = "grid items-center gap-2 border-t border-border-subtle py-2 sm:grid-cols-[minmax(0,1.3fr)_1fr_1fr]";
const hint = "text-xs text-fg-muted break-words";

function Resolved({ view, field, value }: { view: PolicyView; field: string; value: unknown }) {
  const source = view.sources?.[field]?.join(", ");
  return <p className={hint}>Effective {value == null ? "default" : display(value)}{" · from " + (source || "built-in defaults")}</p>;
}

function Minimum({ name, value, change }: {
  name: string; value?: Assurance; change: (value: Assurance | undefined) => void;
}) {
  return (
    <Select aria-label={name + " minimum"} value={value ?? ""}
      onChange={(e) => change((e.target.value || undefined) as Assurance | undefined)}>
      <option value="">Inherit minimum</option>
      {Object.entries(levels).map(([v, label]) => <option key={v} value={v}>{label}</option>)}
    </Select>
  );
}

function Seconds({ name, value, change, min = 0 }: {
  name: string; value?: number; change: (value: number | undefined) => void; min?: number;
}) {
  return <Input aria-label={name + " (seconds)"} type="number" min={min} step={1} placeholder="Inherit"
    value={value ?? ""} onChange={(e) => change(e.target.value === "" ? undefined : e.target.valueAsNumber)} />;
}

// Removing the last local value also removes its map entry. An empty
// allow-list, in contrast, is an explicit refusal of every option.
function replaceEntry<T extends object>(group: Record<string, T> | undefined, key: string, value: T) {
  const next = { ...group };
  if (Object.values(value).every((v) => v == null)) delete next[key];
  else next[key] = value;
  return Object.keys(next).length ? next : undefined;
}

interface Props {
  level: PolicyLevel;
  view: PolicyView;
  draft: PolicySpec;
  update: (next: PolicySpec) => void;
}

// Only the platform may allow emailed codes; an organization or a team can
// only refuse them again, so below the platform the option is listed only
// while it is inherited or kept here.
function offered(field: List, value: string, { level, view, draft }: Props) {
  if (field !== "methods" || value !== "email_otp" || level.scope === "platform") return true;
  return !!view.effective.methods?.includes(value) || !!draft.methods?.includes(value);
}

function Options(props: Props & { field: List }) {
  const { field, draft, view, update, level } = props;
  const [label, all] = choices[field];
  const values = all.filter((v) => offered(field, v, props));
  const local = draft[field];
  const set = (next?: string[]) => update({ ...draft, [field]: next });
  return (
    <fieldset className="space-y-2 border-t border-border-subtle py-2">
      <legend className="pr-2 text-xs font-medium">{label}</legend>
      <Resolved field={field} view={view} value={view.effective[field]} />
      <Checkbox checked={local != null} label={"Set " + label.toLowerCase() + " here"}
        onChange={(e) => set(e.target.checked ? [...(view.effective[field] ?? [])] : undefined)} />
      {local != null && <>
        <div className="grid gap-2 pl-4 text-xs sm:grid-cols-3">
          {values.map((v) => (
            <Checkbox key={v} label={v} aria-label={label + " · " + v} checked={local.includes(v)}
              onChange={(e) => set(e.target.checked ? [...local, v] : local.filter((item) => item !== v))} />
          ))}
        </div>
        {!local.length && <p className={hint}>{field === "broken" ? "No class marked broken." : "None allowed."}</p>}
      </>}
      {field === "methods" && <p className={hint}>
        {level.scope === "platform"
          ? "email_otp: a code emailed to the account address, it counts only toward an AAL1 requirement of an organization or team, never at the platform. Allowing it is refused until the server arms it (migration step mfa-idp-trust-armed)."
          : "email_otp can only be allowed by the platform. Here it can only be refused; inherit again to restore it."}
      </p>}
    </fieldset>
  );
}

export function MfaPolicyFields(props: Props) {
  const { level, view, draft, update } = props;
  const platform = level.scope === "platform";
  const applicable = roles.filter((role) => platform || role.startsWith("team:") ||
    (level.scope === "org" && role.startsWith("org:")));
  return <>
    {!platform && <details>
      <summary className={summaryClass}>Platform settings</summary>
      {(["primaries", "mode", "grace_seconds", "floor_seconds", "broken"] as const).map((field) => (
        <div key={field} className="border-t border-border-subtle py-1">
          <span>{field.replace(/_/g, " ")}</span>
          <Resolved view={view} field={field} value={view.effective[field]} />
        </div>
      ))}
    </details>}
    <details open>
      <summary className={summaryClass}>Role requirements</summary>
      {applicable.map((role) => {
        const local = draft.roles?.[role];
        const change = (patch: { required?: boolean; minimum?: Assurance }) =>
          update({ ...draft, roles: replaceEntry(draft.roles, role, { ...local, ...patch }) });
        return <div key={role} className={rowClass}>
          <div>
            <p>{role}</p>
            <Resolved field={"roles." + role} view={view} value={view.effective.roles?.[role]} />
          </div>
          <Select aria-label={role + " requirement"} value={String(local?.required ?? "")}
            onChange={(e) => change({ required: e.target.value === "" ? undefined : e.target.value === "true" })}>
            <option value="">Inherit requirement</option>
            <option value="true">Required</option>
            <option value="false">Optional</option>
          </Select>
          <Minimum name={role} value={local?.minimum} change={(minimum) => change({ minimum })} />
        </div>;
      })}
    </details>
    <details>
      <summary className={summaryClass}>Sign-in methods and algorithms</summary>
      <p className={hint}>
        An empty selection accepts nothing. Every applicable class must be allowed.
        Algorithm settings cannot enable methods this server does not support.
      </p>
      {(Object.keys(choices) as List[]).filter((field) => field !== "broken" && (field !== "primaries" || platform))
        .map((field) => <Options key={field} field={field} {...props} />)}
      <label className="block space-y-1">
        Require post-quantum transport for enrollment
        <Select value={String(draft.require_pq_transport ?? "")} onChange={(e) => update({
          ...draft, require_pq_transport: e.target.value === "" ? undefined : e.target.value === "true",
        })}>
          <option value="">Inherit</option><option value="true">Required</option>
          {platform && <option value="false">Optional</option>}
        </Select>
      </label>
      <Resolved field="require_pq_transport" view={view} value={view.effective.require_pq_transport} />
    </details>
    <details>
      <summary className={summaryClass}>Challenge and enrollment timing</summary>
      {platform && <>
        <label>Challenge mode
          <Select value={draft.mode ?? ""} onChange={(e) => update({ ...draft, mode: (e.target.value || undefined) as PolicySpec["mode"] })}>
            <option value="">Inherit</option><option value="every_login">Every login</option><option value="on_risk">On risk signals</option>
          </Select>
        </label>
        <Resolved field="mode" view={view} value={view.effective.mode} />
        <p className={hint}>On risk signals skips the held-factor challenge only when the primary proof counts at the account level and no configured risk rule matched. It applies only where every level of the landing scope leaves enrolment optional.</p>
      </>}
      <fieldset className="space-y-2 border-t border-border-subtle py-2">
        <legend className="pr-2 text-xs font-medium">Risk rules under on_risk</legend>
        <Resolved field="risk_rules" view={view} value={view.effective.risk_rules} />
        <Checkbox checked={draft.risk_rules != null} label="Set risk rules here"
          onChange={(e) => update({ ...draft, risk_rules: e.target.checked ? [...(view.effective.risk_rules ?? [])] : undefined })} />
        {draft.risk_rules != null && <div className="grid gap-2 pl-4 text-xs sm:grid-cols-2">
          {riskRules.map((rule) => (
            <Checkbox key={rule} label={rule} aria-label={"Risk rules · " + rule}
              checked={draft.risk_rules!.includes(rule)}
              onChange={(e) => update({
                ...draft,
                risk_rules: e.target.checked ? [...draft.risk_rules!, rule] : draft.risk_rules!.filter((item) => item !== rule),
              })} />
          ))}
        </div>}
        <p className={hint}>Below the platform a level can only add a rule the platform removed; removing one is a platform relaxation.</p>
      </fieldset>
      <p className={hint}>Enter seconds or leave blank to inherit. A remembered device only clears risk signals; it is never a proof.</p>
      {(Object.keys(timings) as (keyof typeof timings)[]).filter((key) => platform || key === "remember_seconds")
        .map((key) => <div key={key} className={rowClass}>
          <span>{timings[key]}</span>
          <Seconds name={timings[key]} value={draft[key]} change={(v) => update({ ...draft, [key]: v })} />
          <Resolved field={key} view={view} value={view.effective[key]} />
        </div>)}
    </details>
    <details>
      <summary className={summaryClass}>Fresh proof by action</summary>
      <p className={hint}>Minimum assurance and maximum age in seconds. Leave blank to inherit.
        {platform && " Zero removes the age limit."} Some actions already require fresh proof.
        Configuring a category does not activate new checks.
      </p>
      {categories.map((category) => {
        const local = draft.categories?.[category];
        const change = (patch: { minimum?: Assurance; max_age_seconds?: number }) =>
          update({ ...draft, categories: replaceEntry(draft.categories, category, { ...local, ...patch }) });
        return <div key={category} className={rowClass}>
          <div>
            <p>{category}</p>
            <Resolved field={"categories." + category} view={view} value={view.effective.categories?.[category]} />
          </div>
          <Minimum name={category} value={local?.minimum} change={(minimum) => change({ minimum })} />
          <Seconds name={category + " maximum age"} value={local?.max_age_seconds} min={platform ? 0 : 1}
            change={(max_age_seconds) => change({ max_age_seconds })} />
        </div>;
      })}
    </details>
    {platform && !!draft.provider_classes?.length && <details open>
      <summary className={summaryClass}>Weaker signing keys accepted from identity providers</summary>
      <p className={hint}>Add one in the provider's own second factor settings.</p>
      <ul>
        {draft.provider_classes.map((reopen) => (
          <li key={reopen.key + reopen.issuer + reopen.epoch} className="flex flex-wrap items-center justify-between gap-2 border-t border-border-subtle py-2">
            <span className="break-all">{reopen.key} · {reopen.issuer} · {reopen.classes.join(", ")}</span>
            <Button size="sm" type="button" aria-label={"Stop accepting weaker keys from " + reopen.key} onClick={() => {
              const rest = draft.provider_classes!.filter((other) => other !== reopen);
              update({ ...draft, provider_classes: rest.length ? rest : undefined });
            }}>Remove</Button>
          </li>
        ))}
      </ul>
    </details>}
    {platform && <details>
      <summary className={summaryClass}>Emergency class withdrawal</summary>
      <p className={hint}>
        Marking a class broken stops it counting immediately, even during a hold.
        Accounts may lose access. Check offline recovery before continuing.
        Save class changes separately from other settings.
      </p>
      <Options field="broken" {...props} />
    </details>}
  </>;
}
