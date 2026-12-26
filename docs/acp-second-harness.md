# Qualification du second harness ACP v2, Codex

Le 19 décembre 2026, sur Linux x86-64, le [banc Go](../pkg/backend/acp/codex_clilive_test.go)
a exécuté [codex-acp 2.16.1](https://github.com/agentclientprotocol/codex-acp/tree/39db6945183e308712631e1f2ecec94f2ce4139c)
avec le SDK ACP 2.15.0, Node 24.12.0 et le serveur applicatif de
[Codex 0.178.0](https://github.com/openai/codex/tree/rust-v0.178.0).
Le processus annonce v2, son nom et sa version. Le banc contrôle également
la version du CLI. Le fournisseur Responses local simule `gpt-5.4` et
`gpt-5.6-luna`. Les réponses et les usages sont imposés. Dépense modèle
réelle de **0 $**. Ces essais complètent [Claude](acp-client-qualification.md)
pour le [profil iterion-acp/1](acp-parity-profile.md).

## Observations

| Scénario | Résultat et borne de la preuve |
|---|---|
| P01–P04, Q01/Q02 | Le marqueur du système en mode `append` et le message utilisateur arrivent dans le champ `input` de la requête Responses. Une sélection de modèle absente des options est refusée. Le texte attendu est attribué au message acquitté après `end_turn` avec activité de fond vide. |
| P05–P06, Q04 | Avec un profil restreint et un répertoire vierge, le fournisseur ne voit aucun outil natif. Le contrôle réactive uniquement `tools.experimental_request_user_input.enabled` et voit `message_user.request_user_input`. Un appel `exec_command` imposé malgré la liste vide revient au fournisseur comme indisponible. Ce scénario ne qualifie ni l’intégralité des outils natifs ni le confinement système. |
| P09–P10, Q07 | Le contrôle sans titre génère une requête supplémentaire à `gpt-5.6-luna`. Après `session/set_title` avant la première insertion, chaque prompt texte simple utilise un seul appel. En revanche l’outil indisponible provoque un deuxième appel pour traiter le refus. Le nombre de prompts ne suffit donc pas à borner les appels au fournisseur. |
| P10, Q08 | Le fournisseur impose 11 tokens en entrée, dont 2 lus en cache, et 5 en sortie, dont 1 de raisonnement. Le détail de fin de tour rapporte 9 en entrée, 2 en cache, 5 en sortie, 1 de raisonnement et 16 au total. Le snapshot de contexte vaut 16, sans coût monétaire. Aucune facture ne se déduit de cette occupation. |
| P02/P09, Q07 | Le fournisseur maintient un flux ouvert. Après `session/cancel`, il observe la déconnexion et le client obtient `cancelled` avant de fermer son processus. |
| P13/P19, Q03/Q11 | Une reprise sans état rend `-32002` et l’identité de session. Le transfert du seul rollout par [sessionpack](../pkg/backend/sessionpack/archive.go) entre deux processus avec de nouveaux `HOME`, `CODEX_HOME`, `TMPDIR` et workspace restitue les deux messages et leurs identités. La même clé renvoie `ErrAlreadyInserted` avant et après transfert, sans nouvelle requête. Le tour suivant porte réellement la réponse précédente au fournisseur. |
| P05/P09/P10, Q04 | Le [test du dispatcher](../pkg/backend/acp/turn_clilive_test.go) utilise deux processus ACP successifs avec une requête autorisée chacun. Le second reçoit le résultat d’un outil exécuté une seule fois par iterion. |

Le [générateur de titres](https://github.com/agentclientprotocol/codex-acp/blob/39db6945183e308712631e1f2ecec94f2ce4139c/src/TitleGenerator.ts)
utilise un thread éphémère. Le test négocie `session.title` séparément
du schéma Preview épinglé. Le [réglage de la question native](https://github.com/openai/codex/blob/rust-v0.178.0/codex-rs/core/src/config/mod.rs#L2983-L2989)
est propre à Codex. Le profil de lancement complet est celui de
[`CodexProvider`](../pkg/backend/acp/profiles.go), partagé avec le banc.
Il régénère une configuration locale à chaque processus
et ne transmet aucun environnement personnel.

La reprise native éprouvée porte sur une session inactive, sur le même hôte.
Le test ne déplace ni demande d’autorisation en attente, ni sous-agent, ni
action en vol. La conservation d’une clé au cours de cet essai ne justifie
aucune resoumission automatique après perte d’état. Les garanties de reprise
cloud et de facturation réelle nécessitent leurs propres preuves.

## Reproduction

Depuis la racine du worktree, avec Devbox et un répertoire temporaire privé
sur Linux x86-64, installer le couple exact puis exécuter les seuls témoins
Codex.

```sh
dir=$(mktemp -d)
devbox run -- npm install --prefix "$dir" --ignore-scripts --no-audit --no-fund \
  @agentclientprotocol/codex-acp@2.16.1 @openai/codex@0.178.0 @agentclientprotocol/sdk@2.15.0
devbox run -- env \
  ITERION_ACP_CODEX_ADAPTER="$dir/node_modules/@agentclientprotocol/codex-acp/dist/index.js" \
  ITERION_ACP_CODEX_CLI="$dir/node_modules/@openai/codex-linux-x64/vendor/x86_64-unknown-linux-musl/bin/codex" \
  go test -mod=vendor -tags clilive -run '^TestCodexACP' -race -count=2 -v ./pkg/backend/acp
```
