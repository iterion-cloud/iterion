# Activer ACP sur un runner

État du 20 décembre 2026 pour [#4516](https://github.com/iterion-cloud/iterion/issues/4516).
Lire le [contrat des tours ACP](acp-turns.md) avant l'activation. Les deux
modèles passent par `backend: claw`. La configuration par défaut ne lance
aucun invité. Le runner ne prend ni commande ni chemin d'adaptateur dans
le workflow ou le message de file.

## Préparer l'image Linux

Une même image contient le programme [iterion-acp-guest](../cmd/iterion-acp-guest/main.go),
Node et les deux paires qualifiées. Utiliser des distributions vérifiées et
des installations dédiées qui ne contiennent ni projet, ni profil personnel,
ni configuration locale. Le [script de construction](../scripts/build-acp-guest.sh)
copie les distributions et leurs dépendances dans un répertoire temporaire.
Il ne télécharge aucun paquet. Les installations npm doivent être autonomes,
sans liens vers un magasin externe. Précharger `node:26.15.1-trixie-slim`
sur le moteur Docker local et préparer quatre chemins absolus.

| Variable | Contenu attendu |
| --- | --- |
| `ITERION_ACP_CLAUDE_ADAPTER` | `dist/index.js` de Claude ACP 0.115.0, avec `package.json` et `node_modules/` à la racine du paquet |
| `ITERION_ACP_CLAUDE_CLI` | Exécutable autonome Claude Code 2.1.282 |
| `ITERION_ACP_CODEX_ADAPTER` | `node_modules/@agentclientprotocol/codex-acp/dist/index.js` de Codex ACP 2.16.1, dépendances installées à plat dans ce `node_modules/` dédié |
| `ITERION_ACP_CODEX_CLI` | Exécutable autonome Codex 0.178.0 |

```bash
devbox run -- task build:acp:guest
```

Conserver l'ID complet affiché. La cible construit une image locale, lui
donne une étiquette dérivée de cet ID et ne la publie pas. Pour Kubernetes,
l'opérateur doit disposer d'une image préchargée ou publiée selon sa
politique. Le digest du manifeste et l'ID Docker local sont distincts.
Le contrôle de versions au démarrage complète la vérification des
distributions et de l'image par l'opérateur.

## Choisir un placement

Ajouter **un seul** des groupes d'options ci-dessous à la commande
`iterion runner` du pool dédié. Tous les successeurs susceptibles de
recevoir ce run doivent offrir le même contrat.

```bash
# Docker local, ID complet fourni par la construction
--acp-docker-image "$IMAGE_ID" --acp-max-calls 6

# Kubernetes depuis un pod du runner, référence registre/dépôt@sha256:…
--acp-kubernetes-image "$IMAGE_REF" --acp-kubernetes-namespace acp-guests --acp-max-calls 6
```

Chaque décision ouvre un invité neuf. Le processus reçoit un répertoire
temporaire, une adresse de boucle locale pour la CLI et les instructions
de sa session. Le [pont](../internal/acpbridge) transporte le protocole et
le corps de l'appel d'inférence sur l'entrée et la sortie standard.
Le workspace des outils et les clés du fournisseur restent à l'extérieur.

- [Docker](../pkg/backend/acp/isolated/docker.go) exige le socket local
  `/var/run/docker.sock` et une image déjà présente sans volumes déclarés.
  L'invité utilise `--network=none`, un système de fichiers en lecture
  seule, un tmpfs pour `/tmp` et l'identité 65534. Réserver cet accès au
  lanceur de confiance.
- [Kubernetes](../pkg/backend/acp/isolated/kubernetes.go) exige un
  `kubectl` installé par l'opérateur, l'identité de service du runner
  dans le cluster et un namespace dédié distinct de celui du runner,
  de `default` et de `kube-*`. Le Job ne retente pas un tour. Son pod
  n'a ni jeton de compte de service monté, ni volume de travail partagé.
  Le lanceur contrôle le pod admis avant `exec -i`. Il demande la
  suppression du Job à la libération. En cas de perte du lanceur, la
  durée maximale du Job et son TTL bornent sa présence sous réserve du
  fonctionnement des contrôleurs ; le banc `kind-handoff` le vérifie
  après l'arrêt forcé d'un lanceur.

Dans le namespace des invités, appliquer le niveau `restricted` et une
unique `NetworkPolicy` avec `podSelector: {}`, `policyTypes: [Ingress, Egress]`
et aucune règle d'autorisation. Le lanceur vérifie cette forme avant
création et avant exécution. Vérifier séparément l'application effective
par le CNI, les chemins vers le nœud et les règles propres au cluster.
Les [politiques Kubernetes](https://kubernetes.io/docs/concepts/services-networking/network-policies/)
s'additionnent et le trafic avec le nœud local a un traitement particulier.
L'existence de la ressource ne prouve donc pas le confinement du placement.

Droits du compte de service du **runner** dans ce namespace uniquement,
en plus des droits qu'il possède déjà pour ses propres outils.

| Ressource | Verbes |
| --- | --- |
| `jobs.batch` | `create`, `get`, `delete` |
| `pods` | `get`, `list` |
| `pods/exec` | `get`, `create` |
| `networkpolicies.networking.k8s.io` | `list` |

### Avec le chart Helm

Le [chart](../charts/iterion/values.yaml) rend ce placement pour le runner
**partagé** sous `runner.acp`, désactivé par défaut :

```yaml
runner:
  acp:
    enabled: true
    kubernetes:
      image: registry.example/iterion/acp-guest@sha256:<64 hex>
      namespace: acp-guests
      createNamespace: true
    maxCalls: 6
```

- Le Deployment du runner reçoit les huit options `--acp-*` après
  `runner.args`. Les autres clés (`lifetime`, `requestBytes`,
  `responseBytes`, `frameBytes`, `controlTimeout`) reprennent les valeurs
  par défaut du tableau plus bas.
- Le compte de service du runner reçoit les verbes du tableau ci-dessus
  dans le namespace des invités seulement (Role et RoleBinding
  `<compte>-acp-guest`). Le chart refuse le compte `default` du namespace
  (`serviceAccount.create: false` sans `serviceAccount.name`, ou ce nom
  écrit en clair) : tout pod sans compte nommé recevrait ces verbes. Il
  refuse aussi un nom de compte qui n'est pas un sous-domaine DNS.
- `createNamespace: true` rend le namespace au niveau `restricted` et la
  seule `NetworkPolicy` `acp-guest-deny-all`. Sinon, l'opérateur les
  fournit avant le déploiement : le runner vérifie la politique dès son
  démarrage et s'arrête sans elle. Le chart ne prouve pas leur
  application par le CNI.
- Le rendu échoue sur ce que le runner refuserait au démarrage : image
  sans dépôt ou sans digest `sha256`, namespace qui n'est pas un label DNS
  ou qui désigne celui de la release, `default` ou `kube-*`, `maxCalls`,
  `requestBytes` ou `responseBytes` inférieur à 1, `frameBytes` négatif,
  valeur non entière (à partir de 2^53, passer par `--set`). Il échoue
  aussi sur `runner.enabled: false`, sur une option `--acp-*` déjà
  présente dans `runner.command` ou `runner.args`, sur un `--` dans
  `runner.args`, sur `runner.command` et `runner.args` tous deux vides
  (les options remplaceraient la sous-commande `runner`), sur un nom
  d'image ou de namespace qui n'est pas une chaîne et sur un booléen écrit
  en chaîne (`"false"` vaudrait vrai). Le runner valide lui-même les
  durées au démarrage.
- Repasser `enabled` ou `createNamespace` à `false` retire le namespace
  rendu par le chart, et avec lui les invités en cours.
- Les pools `runnerPools[]` ne reçoivent pas ces options : un run ACP
  routé vers un pool échoue sur une erreur de capacité typée. Un pool qui
  ne résout aucun sandbox ne monte pas le jeton du compte partagé. Un pool
  sandboxé le garde, et ces verbes avec, tant que les pools n'ont pas leur
  propre compte ([#2965](https://github.com/iterion-cloud/iterion/issues/2965)).
- Avec `networkPolicy.enabled`, la politique de la release ferme la sortie
  du runner : ajouter l'API server du cluster à
  `networkPolicy.egress.extraAllow`.
- Sans `runner.sandbox.enabled`, les runs s'exécutent dans le pod du
  runner et peuvent lire son jeton, donc ces verbes.

## Résoudre le financement et les limites

Le runner vérifie le run, la file, le bail et le locataire, puis lie
l'[hôte ACP](../pkg/backend/model/acp_funding.go) à cette invocation.
Le courtier résout le modèle après les surcharges et exige une clé API
admissible pour cette route. Un abonnement OAuth seul ne la finance pas.
Un prêt du pool reste soumis à sa politique habituelle. Le lanceur
revérifie l'identité, la clé et sa provenance à chaque décision. Il refuse
un environnement non fiable, une surcharge distincte de fournisseur et
les routes qui imposent un proxy de sortie. Aucun repli vers une clé
d'environnement ou une autre paire.

| Modèle du nœud | Fournisseur | Valeurs explicites d'effort |
| --- | --- | --- |
| `acp/claude-sonnet-4-6` | `anthropic` | `low`, `medium`, `high`, `max` |
| `acp/gpt-5.4` | `openai` | `none`, `low`, `medium`, `high`, `xhigh` |

L'[hôte](../pkg/backend/acp/host.go) reconstruit un seul POST à partir du
texte, des images intégrées et des limites du nœud. Il utilise directement
Messages ou Responses. Une fois la réponse complète obtenue, il comptabilise
le reçu avant de produire un flux local pour la CLI. Les outils restent sous
le contrôle de claw. Un refus peut avoir un coût. Une réponse incertaine
empêche toute répétition automatique. Les coûts calculés à partir des
jetons hors cache et du cache restent des estimations aux tarifs de base
([Anthropic](https://platform.claude.com/docs/en/about-claude/pricing),
[OpenAI](https://developers.openai.com/api/docs/models/gpt-5.4)).
Contrats particuliers, factures et quotas réels restent à rapprocher.

| Option | Par défaut | Portée |
| --- | --- | --- |
| `--acp-max-calls` | 0 | Valeur positive obligatoire à l'activation. Nombre de décisions du relais par invocation de `__claw-runner`, sous-agents compris. Le client en processus reste soumis aux budgets de claw. |
| `--acp-request-bytes` | 16 Mio | Corps de la requête native de la CLI |
| `--acp-response-bytes` | 16 Mio | Réponse du fournisseur |
| `--acp-frame-bytes` | 0 | Ligne ACP. Zéro choisit le maximum de 16 Mio et des deux limites précédentes. Le multiplexeur du runner conserve sa propre limite. |
| `--acp-control-timeout` | 30 s | Une opération de contrôle du placement. Zéro désactive ce délai. |
| `--acp-kubernetes-lifetime` | 15 min | Durée maximale d'un Job en secondes entières positives |

## Reproduire sans achat de jetons

Préparer un hôte Linux avec Devbox, Docker local, l'image des invités
étiquetée et `alpine:latest` déjà disponible. Renseigner
`ITERION_ACP_TEST_IMAGE` avec l'ID complet `sha256:…` obtenu plus haut.
Les témoins lancent les vraies CLI avec un transport fournisseur scripté
dans le processus du lanceur. Ils utilisent des clés de test inertes.

```bash
devbox run -- task test:clilive:acp:worker
devbox run -- task test:clilive:acp:worker-handoff
devbox run -- task test:clilive:acp:kind-handoff
```

- `worker` teste les deux modèles en processus, via le relais et à la
  [prise en charge par le runner](../pkg/runner/acp_clilive_test.go).
  Il vérifie la surcharge, l'effort, l'attribution réelle de la dépense,
  les contributions de skills et l'héritage MCP activé ou désactivé.
- `worker-handoff` utilise une réplique Mongo de test et JetStream
  (`ITERION_TEST_MONGO_URI`, `ITERION_TEST_NATS_URI`), avec un stockage
  d'objets de test partagé. Utiliser uniquement des services jetables.
- `kind-handoff` crée son [propre cluster local](../scripts/test-acp-kind.sh)
  et le détruit à la sortie. Il requiert aussi kind, kubectl et les images
  locales `kindest/node:v1.33.1`, `node:26.15.1-trixie-slim`, `mongo:8.0`,
  `nats:2.14.6-alpine` et `chrislusf/seaweedfs:4.48` au digest vérifié par
  le script. Il isole son contexte Kubernetes et installe ses propres
  services de test. Un témoin TCP vérifie successivement la connectivité,
  le blocage en sortie et en entrée, puis le retour de la connectivité entre
  pods. Le test vérifie les deux modes d'appel et le [transfert entre
  pods](../pkg/store/mongo/acp_kubernetes_clilive_test.go) après une pause
  humaine persistée. Deux lanceurs distincts utilisent Mongo, JetStream et
  un stockage compatible S3. Le second doit lire les données du premier
  depuis ce stockage, terminer avec une seule interaction et rapprocher
  les deux relevés de dépense. Un troisième lanceur est ensuite supprimé
  de force pendant deux décisions en vol. Ses invités doivent disparaître
  seuls à leur échéance et ses pods d'outils avec lui. Un quatrième doit
  refuser la relance de ces décisions.

Les résultats portent sur ce banc local. Ils ne qualifient ni un cluster
de production, ni l'acceptation des requêtes par les services commerciaux.
