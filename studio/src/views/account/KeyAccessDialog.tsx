import { useEffect, useState } from "react";
import { getApiKeyAccess, putApiKeyAccess, updateApiKey, type ApiKeyAccess, type ApiKeyScope, type ApiKeyView } from "@/api/byok";
import type { ObjectGrant } from "@/api/botSources";
import { Button, Checkbox, Dialog, InlineBanner, Input, Select } from "@/components/ui";
import { errorMessage } from "@/lib/errorHints";

const roles = ["viewer", "member", "config_editor", "config_curator", "admin", "owner"];
const actionLabels: Record<string, string> = {
  "key.read": "View metadata", "key.use": "Use for runs", "key.update": "Edit and rotate", "key.delete": "Delete",
};
type CommonProps = { apiKey: ApiKeyView; onClose: () => void; onSaved: () => void };

export function KeyAccessDialog({ teamID, apiKey, onClose, onSaved }: CommonProps & { teamID: string }) {
  const [state, setState] = useState<ApiKeyAccess | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    let active = true;
    void getApiKeyAccess(teamID, apiKey.id).then(value => { if (active) setState(value); }).catch(err => { if (active) setError(errorMessage(err)); });
    return () => { active = false; };
  }, [teamID, apiKey.id]);
  const grants = state?.access.grants ?? [];
  const changeGrants = (next: ObjectGrant[]) => { if (state) setState({ ...state, access: { ...state.access, grants: next } }); };
  const changeGrant = (index: number, next: ObjectGrant) => changeGrants(grants.map((grant, i) => i === index ? next : grant));
  async function save() {
    if (!state || busy) return;
    setBusy(true); setError("");
    try { await putApiKeyAccess(teamID, apiKey.id, state); onSaved(); onClose(); }
    catch (err) { setError(errorMessage(err)); }
    finally { setBusy(false); }
  }
  async function reload() {
    setBusy(true); setError("");
    try { setState(await getApiKeyAccess(teamID, apiKey.id)); }
    catch (err) { setError(errorMessage(err)); }
    finally { setBusy(false); }
  }
  return <Dialog open onOpenChange={open => { if (!open && !busy) onClose(); }} title={`Access to ${apiKey.name}`} description="Ownership and sharing apply within this team. The credential value is never returned.">
    {error && <InlineBanner tone="danger">{error}</InlineBanner>}
    {!state && !error && <p role="status">Loading access…</p>}
    {state && <fieldset disabled={busy} className="space-y-4">
      <label className="flex flex-col gap-1">Owner
        <Select value={state.access.owner_id} onChange={event => setState({ ...state, access: { ...state.access, owner_id: event.target.value } })}>
          {!state.access.owner_id && <option value="">Legacy key — choose an owner</option>}
          {state.access.owner_id && !state.members.some(member => member.id === state.access.owner_id) && <option value={state.access.owner_id}>Former member ({state.access.owner_id})</option>}
          {state.members.map(member => <option key={member.id} value={member.id}>{member.name}</option>)}
        </Select>
      </label>
      <p className="text-sm text-fg-muted">Transferring ownership removes your owner rights. Administrators retain control. Sharing adds to the global role defaults; bot and repository restrictions still apply to runs.</p>
      {grants.map((grant, index) => <fieldset key={index} className="space-y-2 rounded border border-border-control p-3">
        <legend>Share {index + 1}</legend>
        <label>Recipient type <Select aria-label={`Recipient type for share ${index + 1}`} value={grant.role ? "role" : "user"} onChange={event => changeGrant(index, { actions: grant.actions, ...(event.target.value === "role" ? { role: "member" } : { user_id: state.members[0]?.id ?? "" }) })}>
          <option value="user">Person</option><option value="role">Team role</option>
        </Select></label>
        {grant.role ? <label>Role <Select aria-label={`Role for share ${index + 1}`} value={grant.role} onChange={event => changeGrant(index, { ...grant, role: event.target.value })}>{roles.map(role => <option key={role} value={role}>{role}</option>)}</Select></label>
          : <label>Person <Select aria-label={`Person for share ${index + 1}`} value={grant.user_id} onChange={event => changeGrant(index, { ...grant, user_id: event.target.value })}>
            {!state.members.some(member => member.id === grant.user_id) && <option value={grant.user_id}>Former member ({grant.user_id})</option>}
            {state.members.map(member => <option key={member.id} value={member.id}>{member.name}</option>)}
          </Select></label>}
        <div className="flex flex-wrap gap-3">{state.defaults.definitions.filter(definition => definition.grantable).map(definition => <label key={definition.action} className="flex items-center gap-1">
          <Checkbox aria-label={`${actionLabels[definition.action] ?? definition.action} for share ${index + 1}`} checked={grant.actions.includes(definition.action)} onChange={event => changeGrant(index, { ...grant, actions: event.target.checked ? [...grant.actions, definition.action] : grant.actions.filter(action => action !== definition.action) })} />{actionLabels[definition.action] ?? definition.action}
        </label>)}</div>
        <Button aria-label={`Remove share ${index + 1}`} onClick={() => changeGrants(grants.filter((_, i) => i !== index))}>Remove share</Button>
      </fieldset>)}
      <Button onClick={() => changeGrants([...grants, { role: "member", actions: ["key.use"] }])}>Add share</Button>
      <div className="flex gap-2"><Button onClick={() => void save()} disabled={!state.access.owner_id || grants.some(grant => grant.actions.length === 0)}>Save access</Button><Button variant="secondary" onClick={() => void reload()}>Reload access</Button></div>
    </fieldset>}
  </Dialog>;
}

export function KeyEditDialog({ scope, apiKey, onClose, onSaved }: CommonProps & { scope: ApiKeyScope }) {
  const [name, setName] = useState(apiKey.name);
  const [secret, setSecret] = useState("");
  const [baseURL, setBaseURL] = useState(apiKey.base_url ?? "");
  const [bots, setBots] = useState((apiKey.bots ?? []).join("\n"));
  const [repos, setRepos] = useState((apiKey.repos ?? []).join("\n"));
  const [ceiling, setCeiling] = useState(apiKey.max_concurrent_runs ?? 0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  async function save(event: React.FormEvent) {
    event.preventDefault(); if (busy) return;
    setBusy(true); setError("");
    const audience = (text: string) => text.split(/\n|,/).map(value => value.trim()).filter(Boolean);
    try {
      const nextBots = audience(bots), nextRepos = audience(repos);
      await updateApiKey(scope, apiKey.id, {
        ...(name !== apiKey.name ? { name } : {}),
        ...(secret ? { secret } : {}),
        ...(baseURL !== (apiKey.base_url ?? "") ? { base_url: baseURL } : {}),
        ...(JSON.stringify(nextBots) !== JSON.stringify(apiKey.bots ?? []) ? { bots: nextBots } : {}),
        ...(JSON.stringify(nextRepos) !== JSON.stringify(apiKey.repos ?? []) ? { repos: nextRepos } : {}),
        ...(ceiling !== (apiKey.max_concurrent_runs ?? 0) ? { max_concurrent_runs: ceiling } : {}),
      });
      onSaved(); onClose();
    } catch (err) { setError(errorMessage(err)); }
    finally { setBusy(false); }
  }
  return <Dialog open onOpenChange={open => { if (!open && !busy) onClose(); }} title={`Edit ${apiKey.name}`} description="Leave the replacement credential empty to keep the current value.">
    <form onSubmit={event => void save(event)} className="space-y-3">
      {error && <InlineBanner tone="danger">{error}</InlineBanner>}
      <fieldset disabled={busy} className="space-y-3">
        <label className="flex flex-col gap-1">Name<Input value={name} onChange={event => setName(event.target.value)} autoComplete="off" required /></label>
        {apiKey.provider === "openai_compatible" && <label className="flex flex-col gap-1">Gateway URL<Input type="url" value={baseURL} onChange={event => setBaseURL(event.target.value)} autoComplete="off" required /></label>}
        <label className="flex flex-col gap-1">Replacement credential<Input type="password" value={secret} onChange={event => setSecret(event.target.value)} autoComplete="new-password" required={baseURL !== (apiKey.base_url ?? "")} /></label>
        <label className="flex flex-col gap-1">Allowed bots<textarea value={bots} onChange={event => setBots(event.target.value)} /></label>
        <label className="flex flex-col gap-1">Allowed repositories<textarea value={repos} onChange={event => setRepos(event.target.value)} /></label>
        <p className="text-xs text-fg-muted">One name per line. An empty audience allows every bot or repository. Sharing remains a separate requirement.</p>
        <label className="flex flex-col gap-1">Maximum concurrent runs (0 = unlimited)<Input type="number" min="0" value={ceiling} onChange={event => setCeiling(Number(event.target.value))} required /></label>
        <Button type="submit" disabled={!name.trim()}>Save key</Button>
      </fieldset>
    </form>
  </Dialog>;
}
