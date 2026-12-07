import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { getAuthorization, putAuthorization, type AuthorizationView } from "@/api/authorization";
import { Button, Checkbox, FieldLabel, Select } from "@/components/ui";
import { errorMessage } from "@/lib/errorHints";
import { SettingsScaffold } from "./SettingsScaffold";

const labels: Record<string,string> = {
 "bot.read":"Bots : consulter les métadonnées", "bot.create":"Bots : créer", "bot.source.read":"Bots : lire le programme",
 "bot.update":"Bots : modifier (inclut la lecture)", "bot.delete":"Bots : supprimer",
 "key.read":"Clés : consulter les métadonnées", "key.create":"Clés : créer", "key.use":"Clés : utiliser", "key.update":"Clés : modifier / renouveler", "key.delete":"Clés : supprimer",
};
function inherited(view: AuthorizationView, role: string) {
 return view.defaults.flatMap(p => p.definitions.filter(d => view.configurable.includes(d.action) && d.roles?.includes(role)).map(d => d.action));
}
export default function AuthorizationPage() {
 const query = useQuery({queryKey:["admin-authorization"],queryFn:getAuthorization});
 const [view,setView] = useState<AuthorizationView | null>(null);
 const [draft,setDraft] = useState<Record<string,string[]>>({});
 const [role,setRole] = useState("member");
 const [busy,setBusy] = useState(false);
 const [error,setError] = useState<string | null>(null);
 // Do not reseed a dirty editor on a background refresh: its original CAS
 // revision is the one the operator is editing and must remain the save token.
 if (!view && query.data) {setView(query.data);setDraft(query.data.stored?.overrides ?? {});}
 const actions = view ? (draft[role] ?? inherited(view,role)) : [];
 const dirty = view && JSON.stringify(draft)!==JSON.stringify(view.stored?.overrides ?? {});
 async function save() {
  if (!view || busy) return;setBusy(true);setError(null);
  try {const next=await putAuthorization(draft,view.stored?.updated_at ?? "0001-01-01T00:00:00Z");setView(next);setDraft(next.stored?.overrides ?? {});}
  catch(e){setError(errorMessage(e));}finally{setBusy(false);}
 }
 async function reload() {
  setBusy(true);setError(null);
  try {const next=await getAuthorization();setView(next);setDraft(next.stored?.overrides ?? {});}
  catch(e){setError(errorMessage(e));}finally{setBusy(false);}
 }
 return <SettingsScaffold title="Droits par défaut" description="Droits du rôle + propriété + partages explicites. Ces défauts s’appliquent à toutes les équipes. Les administrateurs conservent leur autorité ; partager et transférer restent réservés au propriétaire et aux administrateurs." featureName="Droits par défaut" unavailableMessage="Configuration des droits indisponible." loaded={!!view} unavailable={false} error={query.error} fetching={query.isFetching} mutError={error} saveDisabled={!dirty || busy} saving={busy} onSave={() => void save()} footerLeft={<Button disabled={busy} onClick={() => void reload()}>Recharger</Button>}>
 {view && <fieldset disabled={busy} className="space-y-4">
  <FieldLabel htmlFor="authorization-role">Rôle de l’équipe</FieldLabel>
  <Select id="authorization-role" value={role} onChange={e=>setRole(e.target.value)}>{view.roles.map(r=><option key={r} value={r}>{r}</option>)}</Select>
  <p>{draft[role] ? "Défauts personnalisés" : "Défauts fournis par la plateforme"}</p>
  <div className="space-y-2">{view.configurable.map(action=><label key={action} className="flex items-center gap-2"><Checkbox checked={actions.includes(action)} onChange={e=>setDraft({...draft,[role]:e.target.checked?[...actions,action]:actions.filter(a=>a!==action)})}/>{labels[action] ?? action}</label>)}</div>
  <Button onClick={()=>{const next={...draft};delete next[role];setDraft(next);}}>Rétablir les défauts de ce rôle</Button>
  <p className="text-sm text-fg-muted">Décocher tous les droits retire les droits du rôle, sans annuler la propriété ni les partages. L’usage, la modification et la suppression incluent les lectures nécessaires ; aucun droit n’expose la valeur d’une clé. L’exécution des bots garde ses contrôles de lancement existants.</p>
 </fieldset>}
 </SettingsScaffold>;
}
