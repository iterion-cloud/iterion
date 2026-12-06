import { useEffect, useState } from "react";
import { getBotAccess, putBotAccess, type BotAccess, type ObjectGrant } from "@/api/botSources";
import { ApiError } from "@/api/client";
import { Button, Card, Checkbox, InlineBanner, Select } from "@/components/ui";
import { errorMessage } from "@/lib/errorHints";

const roles = ["viewer", "member", "config_editor", "config_curator", "admin", "owner"];
const labels: Record<string, string> = {
  "bot.source.read": "Lire le programme", "bot.read": "Consulter les métadonnées",
  "bot.update": "Modifier le bot", "bot.delete": "Supprimer le bot",
};

// The response is the authority for which actions can be shared. The editor
// keeps the version it read and never retries a conflict with fresher rights.
export function AccessCard({ teamID, slug }: { teamID: string; slug: string }) {
  const [state, setState] = useState<BotAccess | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [saved, setSaved] = useState(false);
  const [denied, setDenied] = useState(false);
  useEffect(() => {
    let active = true;
    void getBotAccess(teamID, slug).then(value => { if (active) setState(value); }).catch(err => {
      if (!active) return;
      if (err instanceof ApiError && [403, 404].includes(err.status)) setDenied(true);
      else setError(errorMessage(err));
    });
    return () => { active = false; };
  }, [teamID, slug]);
  if (denied) return null;
  if (!state) return error ? <InlineBanner tone="danger">{error}</InlineBanner> : null;
  const grants = state.access.grants ?? [];
  const changeGrants = (next: ObjectGrant[]) => { setSaved(false); setState({ ...state, access: { ...state.access, grants: next } }); };
  const changeGrant = (index: number, next: ObjectGrant) => changeGrants(grants.map((g, i) => i === index ? next : g));
  async function save() {
    if (!state || busy) return;
    setBusy(true); setError(""); setSaved(false);
    try { setState(await putBotAccess(teamID, slug, state)); setSaved(true); }
    catch (err) { setError(errorMessage(err)); }
    finally { setBusy(false); }
  }
  async function reload() {
    setBusy(true); setError(""); setSaved(false);
    try { setState(await getBotAccess(teamID, slug)); }
    catch (err) { setError(errorMessage(err)); }
    finally { setBusy(false); }
  }
  return <Card className="space-y-4 p-4">
    <h2 className="font-semibold">Propriété et partage du bot</h2>
    <p className="text-sm text-fg-muted">Les membres peuvent exécuter ce bot. Son propriétaire peut le modifier et le partager ; les administrateurs de l’équipe conservent leur autorité. Lire le programme est un droit distinct.</p>
    <fieldset disabled={busy} className="space-y-3">
      <label className="flex flex-col gap-1">Propriétaire
        <Select value={state.access.owner_id} onChange={e => { setSaved(false); setState({ ...state, access: { ...state.access, owner_id: e.target.value } }); }}>
          {!state.access.owner_id && <option value="">Ancien bot sans propriétaire — choisir un membre</option>}
          {state.access.owner_id && !state.members.some(m => m.id === state.access.owner_id) && <option value={state.access.owner_id}>Ancien membre ({state.access.owner_id})</option>}
          {state.members.map(member => <option key={member.id} value={member.id}>{member.name}</option>)}
        </Select>
      </label>
      <p className="text-sm text-fg-muted">Transférer la propriété retire vos droits de propriétaire. Les partages restent limités aux membres actuels de cette équipe.</p>
      {grants.map((grant, index) => <fieldset key={index} className="space-y-2 rounded border border-border-control p-3">
        <legend>Partage {index + 1}</legend>
        <label>Destinataire <Select aria-label={`Destinataire du partage ${index + 1}`} value={grant.role ? "role" : "user"} onChange={e => changeGrant(index, { actions: grant.actions, ...(e.target.value === "role" ? { role: "member" } : { user_id: state.members[0]?.id ?? "" }) })}>
          <option value="user">Une personne</option><option value="role">Un rôle de l’équipe</option>
        </Select></label>
        {grant.role ? <label>Rôle <Select aria-label={`Rôle du partage ${index + 1}`} value={grant.role} onChange={e => changeGrant(index, { ...grant, role: e.target.value })}>{roles.map(role => <option key={role} value={role}>{role}</option>)}</Select></label>
          : <label>Personne <Select aria-label={`Personne du partage ${index + 1}`} value={grant.user_id} onChange={e => changeGrant(index, { ...grant, user_id: e.target.value })}>
            {!state.members.some(m => m.id === grant.user_id) && <option value={grant.user_id}>Ancien membre ({grant.user_id})</option>}
            {state.members.map(member => <option key={member.id} value={member.id}>{member.name}</option>)}
          </Select></label>}
        <div className="flex flex-wrap gap-3">{state.defaults.definitions.filter(d => d.grantable).map(d => <label key={d.action} className="flex items-center gap-1">
          <Checkbox checked={grant.actions.includes(d.action)} onChange={e => changeGrant(index, { ...grant, actions: e.target.checked ? [...grant.actions, d.action] : grant.actions.filter(a => a !== d.action) })} />{labels[d.action] ?? d.action}
        </label>)}</div>
        <Button aria-label={`Retirer ce partage ${index + 1}`} onClick={() => changeGrants(grants.filter((_, i) => i !== index))}>Retirer ce partage</Button>
      </fieldset>)}
      <Button onClick={() => changeGrants([...grants, { role: "member", actions: ["bot.source.read"] }])}>Ajouter un partage</Button>
      <div className="flex gap-2"><Button onClick={() => void save()} disabled={!state.access.owner_id || grants.some(g => g.actions.length === 0)}>Enregistrer les droits</Button><Button onClick={() => void reload()}>Recharger</Button></div>
    </fieldset>
    {error && <InlineBanner tone="danger">{error}</InlineBanner>}
    {saved && <p role="status">Droits enregistrés.</p>}
  </Card>;
}
