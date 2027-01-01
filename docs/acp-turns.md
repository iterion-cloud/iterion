# Tours ACP v2 dans claw

Suivi [#4516](https://github.com/iterion-cloud/iterion/issues/4516) sous
[#4149](https://github.com/iterion-cloud/iterion/issues/4149).
État au 21 décembre 2026 pour le [profil iterion-acp/1](acp-parity-profile.md).
Les tests utilisent des fournisseurs locaux scriptés. Dépense modèle de 0 $.

## Contrat et activation

Le moteur délègue à `ClawBackend`. Le client de génération
[TurnProvider](../pkg/backend/acp/turn.go) demande une décision par session
ACP v2. Claw garde la conversation de référence, y compris les résultats des
outils, le budget de tours, la correction de sortie et les interactions.
Le lanceur ouvre un processus vierge par décision. Un modèle conserve ainsi
le contexte que le moteur a persisté, sans restauration implicite de réglages
ou de permissions du processus précédent. L'état interne natif reste distinct.

Exemple de nœud pour un hôte ayant lié précisément le modèle demandé.

```yaml
agent review:
  backend: claw
  model: "acp/claude-sonnet-4-6"
  system: instructions
  user: request
  tools: [read_file]
  tool_max_steps: 4
  interaction: human
```

L'hôte peut injecter ses `ACPProviders` dans
[runview.ExecutorSpec](../pkg/runview/executor.go) à la création et à la
reprise. Le [runner cloud](../pkg/runner/loop.go) accepte un résolveur
optionnel `Config.ACPProvidersFor`. Avant de le consulter pour une route ACP,
il vérifie la concordance du locataire entre le bail, le contexte de stockage,
le message et le document du run. Seuls les identifiants du locataire et
du run sont transmis. [Les tests](../pkg/runner/acp_test.go) vérifient la
reconstruction du registre sur le successeur. Le registre consulte le
résolveur une seule fois, à la première demande ACP. Une panne de résolution
laisse les workflows sans ACP opérationnels.
Le registre appartient au run. Chaque entrée nomme un seul modèle
et la paire nom/version de l'adaptateur. Une entrée absente renvoie
`ErrCapabilityUnsupported`. La CLI et le déploiement standard ne fournissent
encore aucune entrée qualifiée. Le DSL ne fournit ni binaire ni environnement.

Les [profils](../pkg/backend/acp/profiles.go) sont utilisables depuis un
runner qui fournit `provision` de type `acp.Provision`. Ce callback est
propre au run, à son tenant et à son placement.

```go
claude := acp.ClaudeProvider(provision) // acp/claude-sonnet-4-6
codex := acp.CodexProvider(provision)   // acp/gpt-5.4
// Exemple de plafond par invocation du runner isolé.
claude.RelayMaxCalls, codex.RelayMaxCalls = 6, 6
spec.ACPProviders = []acp.TurnProvider{claude, codex}
```

- Le runner atteste la paire et fournit des répertoires neufs ainsi
  qu'une passerelle privée sur loopback. `Sandbox.Start` installe la
  configuration Codex, sert `Program.Handler` à cette adresse et lance
  `Program.Command` dans le confinement autorisé. Il doit interrompre et
  attendre les traitements à la fermeture. `Release` libère le placement.
  `StartStdio` seul ne garantit pas cette isolation.
- La [passerelle](../pkg/backend/acp/gateway.go) refuse les appels avant
  négociation et après décision. Un seul POST d'inférence peut atteindre
  `Infer`, y compris si plusieurs requêtes arrivent en même temps. Le modèle
  doit correspondre. Les outils natifs et serveurs MCP sont refusés. Seuls
  le contenu et les limites du runner sont transmis au callback. Le plafond
  du corps HTTP vaut 16 Mio par défaut, réglable via `Sandbox.MaxRequestBytes`.
- `Infer` doit imposer les limites et la route déjà résolue, émettre la
  réponse en streaming de la paire, puis retourner `ModelReply` avec le
  texte final et les compteurs fiables. La passerelle compare ce texte
  octet pour octet à la décision ACP et les compteurs aux valeurs déclarées
  par le harness. Si la sortie dépasse le plafond du nœud, le refus
  conserve les jetons facturés et empêche l'exécution des outils proposés.
  Ce contrôle après réception ne peut pas empêcher une dépense déjà engagée.
  En cas d'incertitude, aucun outil n'est libéré.
  Ce callback reste une intégration de l'hôte. Les tests injectent un
  fournisseur synthétique. Ces callbacks restent sur le lanceur. Une
  politique de financement scellée continue de refuser une route non reconnue.
- L'adaptateur annonce `session.title` et confirme `session/set_title` avant
  le premier prompt. Cette capacité est postérieure au schéma épinglé.
  Le modèle renvoie du texte JSON, soit `{"text":"…"}`, soit
  `{"calls":[{"name":"read_file","arguments":{"path":"README.md"}}]}`.
  Le fournisseur vérifie tous les noms et schémas de la décision avant
  d'émettre le premier appel. Les identifiants sont attribués côté client.
  Les appels passent ensuite par le dispatcher de claw. Cette convention
  de sortie est propre à iterion, distincte de MCP et du protocole ACP.
- Un statut HTTP d'erreur (400 et plus) du fournisseur est une issue connue :
  rien n'a été généré. Le tour s'arrête sans attendre les relances de la CLI
  et rend le [refus typé](../pkg/backend/acp/vendor_reply.go) d'un fournisseur
  direct : la boucle de claw relance un refus passager, après le délai que le
  fournisseur demande (une minute au plus), et compacte une conversation trop
  longue. Une redirection, une réponse perdue ou un agent qui a agi de
  lui-même laissent l'issue indéterminée.
- Toute soumission d'issue indéterminée arrête les retries et le fallback.
  La fermeture est une seconde vérification de la décision après `Wait`.
  Un relevé récupéré après coupure conserve sa valeur. Sans relevé fiable,
  le compteur d'appels non renseignés signale l'incertitude.

## Exécution dans un conteneur

Pour une tâche sandboxée, le [lanceur](../pkg/backend/model/model_relay.go)
exige un `RelayMaxCalls` positif. Zéro désactive le relais. Ce plafond
couvre les requêtes du nœud et de ses sous-agents dans une invocation de
`__claw-runner`. Une nouvelle invocation a sa propre allocation. Le budget
du run et `tool_max_steps` restent distincts. Le plafond ne s'applique
pas au client en processus. Une surcharge de fournisseur, un espace de
travail non fiable ou un proxy de sortie interdisent ce placement.

Le lanceur annonce `model_relay_v1` avant la tâche. Le runner lie son
registre à un seul modèle, y compris pour ses enfants. Le [multiplexeur
NDJSON](../pkg/backend/delegate/multiplexer.go) sérialise chaque
`model_request` avec les opérations d'outils et d'approbation. Il corrèle
chaque `model_reply` par numéro de demande. La limite existante de 4 Mio
par ligne s'applique à l'enveloppe entière. Les [deux extrémités](../pkg/backend/acp/relay.go)
vérifient le modèle et la décision. Le lanceur vérifie le plafond de sortie,
l'effort et, si fourni, le filtre du run sur les champs JSON décodés.
Aucun environnement de fournisseur n'est transmis par le relais.
D'un refus du fournisseur, le runner lit s'il peut rappeler, après quel délai,
ou que la conversation est trop longue, jamais les mots : le lanceur les garde
et rend la cause au run. Chaque rappel compte dans le plafond. La passe de mise
en forme, faite une seule fois, se termine sur son refus comme en processus. Un
résultat est refusé si le fournisseur n'a répondu à aucun appel du runner.
L'isolation des montages, des autres variables du conteneur et de la
paire de CLI reste à la charge de l'hôte.

Claw garde le placement de chaque outil. La lecture de fichier se fait
dans le conteneur. Un outil placé côté lanceur conserve son contrôle
d'approbation. Les reçus du lanceur font foi pour la dépense, même si
le runner s'arrête après une lecture. Une issue incertaine d'outil ou
d'inférence interrompt la suite des demandes et empêche le rejeu automatique.

Une erreur transitoire après un tour d'outil terminé ne rejoue pas ce tour.
L'invocation ACP garde en mémoire la dernière conversation complète de ses
tentatives dans le processus, et le lanceur rejoue la capture miroir de
l'hôte vers un conteneur neuf. Quand un outil a réellement exécuté un effet
et qu'aucun historique rejouable ne subsiste, le repli et la relance
s'arrêtent sans requalifier l'erreur du fournisseur : une fenêtre de
forfait, une limite de débit ou une authentification refusée gardent leur
classe dans l'erreur rendue par le délégué.

### Perte du lanceur avant le checkpoint

Dans le moteur, le [premier appel ACP](../pkg/backend/acp/turn.go) d'une
invocation réserve un [effet](../pkg/runtime/model_effect.go) sur le run
après négociation et avant d'ouvrir l'inférence. Chaque tour revérifie le
droit d'exécution obtenu au démarrage ou à la reprise. La réservation
couvre aussi les outils et les sous-agents du nœud. Un nouvel appel dans
une autre branche dispose de sa propre réservation. Le stockage sur
[disque](../pkg/store/model_effect.go) et [Mongo](../pkg/store/mongo/model_effect.go)
acquitte cette réservation dans la même écriture que le successeur, la
sélection durable du routeur ou la pause qui conserve la conversation.
Un reçu comptable seul ne suffit pas.

Un refus du fournisseur [rend la réservation](../pkg/runtime/model_effect.go)
quand il vaut pour tous les appels du nœud : le run finit avec la cause du
refus et [se reprend](../pkg/runtime/acp_vendor_refusal_test.go) une fois
celui-ci levé, comme avec un fournisseur direct. Un seul appel servi, ou la
réponse à une pause, garde la réservation : un outil a pu agir, et le run finit
en `AMBIGUOUS_EFFECT` plutôt que de rejouer le nœud, et aucune route de
`fallbacks:` ne le reprend de son prompt. Il en va de même quand le refus d'une
branche en arrête une autre en plein appel.

Une réponse à une pause du délégué peut déclencher un outil approuvé
avant le premier prompt. La prise en charge de la pause réserve donc la
nouvelle invocation dans la même écriture. Si un transfert de reprise
conserve déjà la question et la réponse pendant la préparation, la
réservation intervient juste avant de relancer le délégué. Les écritures
des checkpoints, y compris celles qui précèdent le premier appel ACP,
restent liées au propriétaire de leur exécution. Une branche peut encore
enregistrer sa progression pendant la pause d’une autre branche si elle
conserve la même interaction et le droit d’écriture issu de cette pause.
Le [test de réponse tardive](../pkg/runtime/acp_late_test.go) fait
terminer le workflow par un second propriétaire avant de libérer
l’écriture du premier ou de lui restituer la réponse du stockage.
Le [test de pause](../pkg/runtime/acp_quota_handoff_test.go) interrompt
le lanceur après l’enregistrement de la question. La reprise conserve la
conversation même quand le lanceur n’a pas reçu la confirmation.

Le [test de perte du lanceur](../pkg/store/mongo/acp_crash_test.go) arrête
le processus pendant l'inférence, juste après une écriture d'outil ou après
les deux reçus, avant le checkpoint. Sur disque et après expiration du bail
JetStream, le propriétaire suivant constate `AMBIGUOUS_EFFECT`. La file
écarte la livraison et le moteur refuse la reprise, y compris avec `--force`,
qui peut provenir d'une demande antérieure. Le test utilise un pair ACP
simulé. Les [tests du curseur](../pkg/runtime/acp_effect_test.go) couvrent
aussi une réponse de stockage perdue après validation et deux branches
simultanées. Une exécution dotée d'un curseur ne peut pas redémarrer à
l'entrée via `Run`. La reprise lit le successeur sauvegardé. Une branche
sans continuation interrompt également une jonction `best_effort`.

Cette protection privilégie l'arrêt en cas de doute. Une interruption
entre la réservation et l'envoi, ou la pause d'une branche pendant
l'appel d'une autre, peut aussi bloquer la reprise. Il faut alors vérifier
les effets et la facture avant toute nouvelle exécution. Il n'existe pas
encore de résolution automatique de l'effet ni de récupération d'un reçu
perdu. Tous les propriétaires susceptibles de reprendre le run doivent
connaître ce protocole. Les clients autonomes hors moteur ne disposent
d'aucun checkpoint.

## Preuves et limites

Les deux CLI réels ont exécuté [le scénario à deux tours](../pkg/backend/acp/turn_clilive_test.go).
Le premier demande un outil. Le second reçoit le résultat après exécution
unique. Le fournisseur contrôlé impose la réponse du modèle. La capacité
d'un modèle distant à respecter cette convention reste à mesurer.

Le [test Docker](../pkg/backend/acp/runner_clilive_test.go) exécute les
deux paires côté lanceur. Le processus `__claw-runner` est seul dans un
conteneur sans réseau en lecture seule, avec son binaire et le fichier
témoin montés. Les deux CLI reçoivent le contenu une seule fois. Le
[test de coupure](../cmd/iterion/claw_runner_acp_crossing_test.go)
réexécute le runner avec un pair ACP simulé. Il vérifie en modes legacy
et exact l'arrêt après lecture, l'écriture d'issue incertaine, les plafonds
de zéro et un appel et les jetons connus à chaque sortie.

Le tableau porte sur les deux profils dans le banc local. `adapted`
signifie que le mécanisme iterion indiqué a été exercé. `served` porte sur
le transport standard. Toute exigence non vérifiée reste `unknown`, même
si une autre partie de la même ligne a réussi. `unsupported` indique un
refus volontaire. Ces résultats ne valent pas admission en production.

| Contrat | Preuve et portée | Limite |
|---|---|---|
| P01 | `served` v2, identité des deux paires, corrélation des messages, fermeture du groupe de processus | `unknown` attestation de l'image déployée |
| P02 | `adapted` activité après écho, fond vide, réponse unique et stable jusqu'à la fermeture. [Régressions](../pkg/backend/acp/turn_regression_test.go) sur rétractation, trame ambiguë, appel tardif et coupure ; [arrêt forcé du pod lanceur](../scripts/test-acp-kind.sh) pendant deux décisions en vol sur le cluster kind jetable : invités orphelins retirés uniquement par leur durée maximale et leur TTL, pods d'outils emportés avec leur lanceur, [successeur](../pkg/store/mongo/acp_kubernetes_clilive_test.go) qui refuse la relance de l'effet ambigu | `unknown` arrêt forcé en production |
| P03 | `adapted` [place des instructions](../pkg/backend/acp/instructions_clilive_test.go) dans la requête native des deux CLI. Claude ouvre la session en mode `override`, que son adaptateur annonce : le canal système ne porte que l'en-tête de facturation, la ligne d'identité du SDK et le prompt système du nœud suivi de la consigne de tour, sans le prompt de base de Claude Code ; un adaptateur qui n'annonce plus `override` est [refusé](../pkg/backend/acp/config_test.go) avant `session/new`, sans repli sur `append`. Codex, dont `append` est le seul mode, les reçoit dans un item `developer` placé après son propre prompt de base et avant tout item `user`. Le prompt utilisateur reste dans le rôle utilisateur du tour. Une [vérification de lancement](../internal/acpbridge/ambient.go), dans l'invité et avant la CLI, couvre HOME, le cwd de session, les répertoires gérés de `/etc` et, pour Codex, CODEX_HOME et les répertoires au-dessus du cwd ; chaque écart y est [refusé, typé](../internal/acpbridge/ambient_test.go), sans démarrer la CLI ni émettre de requête. Elle ne regarde ni CLAUDE_CONFIG_DIR ni XDG_* : le profil pose l'environnement complet de la CLI, sans eux, et un CLAUDE_CONFIG_DIR peuplé n'atteint pas la requête sous les drapeaux livrés (`settingSources: []`, `CLAUDE_CODE_DISABLE_AUTO_MEMORY`). Côté Claude, elle exige un HOME et un cwd de session vides ; au-delà, chaque source ambiante plantée reste absente de la requête : aucun canari de CLAUDE.md ou CLAUDE.local.md (home, projet, dépôt ancêtre), de règles, de styles de sortie ou de réglages utilisateur et projet, ni branche, commit ou fichier du dépôt (`settingSources: []` et mode `override`), ni mémoire automatique du projet (`CLAUDE_CODE_DISABLE_AUTO_MEMORY`) ; les skills, agents et commandes plantés restent absents ; un chemin cité dans le prompt n'est pas lu par la CLI (`CLAUDE_CODE_DISABLE_ATTACHMENTS`). Côté Codex, elle exige que HOME ne contienne que CODEX_HOME, CODEX_HOME que le `config.toml` d'iterion, que le cwd de session, égal au cwd du processus, soit vide, et que chaque répertoire au-dessus, lexical ou résolu, puisse être listé et ne contienne ni `.codex`, ni `.agents`, ni entrée `AGENTS*` ; Codex lit les `AGENTS*` de CODEX_HOME et les skills de ces emplacements quelle que soit sa configuration, les `AGENTS*` du cwd et au-dessus selon elle. Au-delà de cette vérification, la configuration seule exclut les fichiers d'agent du dépôt et du cwd, même dans un cwd de confiance (`project_doc_max_bytes = 0`), la couche de projet du cwd et son serveur MCP (cwd `untrusted`), la liste des skills (`include_instructions = false`) et les skills embarqués ; un skill nommé par `$nom` reste injecté, ce que seule la vérification empêche. Couches gérées de `/etc` refusées au lancement, avant la CLI, y compris par lien symbolique : `/etc/codex` non vide, couche que Codex applique au-dessus des réglages de session, et `/etc/claude-code` non vide, par prudence. Deux images réelles par CLI et par format, utilisateur et résultat d'outil, sans base64 dans le texte, [transmises octet pour octet](../pkg/backend/acp/image_clilive_test.go) sous les seuils de rééchantillonnage : PNG, JPEG, GIF et WebP sur Claude, PNG, JPEG et WebP sur Codex. Au-delà, mesuré, une image fixe que la CLI sait décoder est admise et rééchantillonnée : Claude ramène le plus grand côté à 2000 px, en gardant JPEG et WebP et en écrivant PNG et GIF en PNG, et réencode en JPEG une image de plus de 512 000 octets décodés, quelle que soit sa taille en pixels (512 000 octets transmis inchangés, 512 001 réencodés, à pixels constants) ; Codex ramène l'image à 2048 px de grand côté et à 2 500 tuiles de 32×32 px, une tuile entamée comptant entière (1600×1600 et 1632×1568 transmis inchangés, 1600×1601 et 1601×1599 réduits), en gardant JPEG et WebP et en écrivant PNG et GIF en PNG, dont la taille peut croître (41 Ko pour 3000×3000 px → environ 4,6 Mo) ; la limite de taille de requête porte sur la requête de la CLI, après rééchantillonnage. Une image que la CLI ne sait pas traiter parvient au fournisseur sous forme de note texte à la place du bloc image : la passerelle compte les blocs image de la requête native et [refuse, typée](../pkg/backend/acp/image_clilive_test.go), avant tout appel fournisseur, une requête dont le compte diffère du nombre de pièces jointes ou qui porte cette note ; c'est le cas sur Claude d'une image indécodable au-delà de 2000 px et d'une image de plus de 16383×16383 px, sa limite de décodage (16383×16383 réduite, 16383×16384 et 16384×16384 remplacées par la note), que le profil refuse déjà avant lancement, et sur Codex d'une image indécodable, même sous ses seuils. Claude transmet inchangée une image indécodable de 2000 px de grand côté au plus, y compris au-delà de 512 000 octets. Claude n'enregistre pas l'image jointe et ne cite aucun chemin où la stocker (`CLAUDE_CODE_SKIP_PROMPT_HISTORY`) | `unsupported` [URL distante ; GIF sur Codex, que Codex 0.178.0 réécrit en PNG même sous ses seuils ; image de plus de 16383×16383 px sur Claude ; image animée au-delà des seuils de rééchantillonnage de la CLI](../pkg/backend/acp/image_test.go), que celle-ci aplatit en une image fixe : sur Claude, plus de 512 000 octets décodés ou plus de 2000 px de grand côté ; sur Codex, plus de 2048 px de grand côté ou plus de 2 500 tuiles de 32×32 px ; refusées avant lancement. Compte comme animé un APNG dont l'acTL annonce un nombre d'images autre qu'un, ou une image unique qui n'est pas l'image par défaut, et un GIF d'au moins deux images ou dont les blocs n'atteignent pas la fin du fichier ; un APNG ou un GIF d'une seule image est une image fixe. Un WebP dont l'en-tête VP8X porte le drapeau d'animation compte comme animé quelles que soient ses images, refus prudent : sans image, ou quand ses images ne couvrent pas le canevas et que Claude le transmettrait inchangé. Résidus : prompt de base de Codex, que son seul mode `append` conserve (claw n'en a pas) ; rappels d'environnement, de modèle et de date de Claude, celui d'environnement portant le chemin du cwd, la plateforme, le shell, la version de l'OS et le fait que le cwd soit ou non un dépôt git ; note de redimensionnement de Claude pour une image réduite, qui porte ses dimensions d'origine et affichées ; `environment_context` de Codex, qui porte le fuseau horaire de `/etc/localtime` ; couches gérées de `/etc` refusées au lancement. `unknown` obéissance d'un modèle réel aux instructions iterion, face au prompt de base chez Codex ; effet de `/etc/claude-code` sur la CLI Claude, non exécuté |
| P04 | `adapted` modèle vérifié, [liaison par run](../pkg/runview/acp_test.go), modèle unique dans le conteneur, et financement par tenant résolu après surcharges (clé, pool, effort) : [hôte](../pkg/backend/model/acp_funding_test.go), [aperçu](../pkg/server/cloudpublisher/acp_funding_test.go), [pools](../pkg/server/cloudpublisher/acp_pool_test.go) | `unknown` qualification en production. `unsupported` réglages de génération sans traduction |
| P05 | `adapted` outils offerts, [validation du lot](../pkg/backend/acp/decision_test.go) avant tout effet et absence d'outils natifs dans les deux requêtes, lecture en conteneur. [Héritage MCP](../pkg/backend/model/revi_converse_mcp_test.go) vérifié avec un pair ACP simulé et un serveur HTTP local, [avec les deux CLI](../pkg/runner/acp_clilive_test.go) en Docker, et [dans un pod lanceur d'un cluster kind](../pkg/runner/acp_mcp_kind_clilive_test.go) avec un pair simulé. Dans ce dernier essai, `executeRun` du runner prend un run dont le nœud claw est en bac à sable, dans un autre pod. Comme sur un pod runner, aucun plugin n'est installé et l'environnement active un plugin intégré, `repo-falcon` ; un serveur d'essai tient lieu de son binaire, que l'image runner livrée n'embarque pas. Son outil est offert au nœud qui hérite et s'exécute une fois dans le pod lanceur. Il manque au nœud en `inherit: false`, pour lequel le serveur ne démarre jamais : ce nœud finit normalement, et une décision qui nomme l'outil arrête le run sous `AMBIGUOUS_EFFECT`. Le lanceur ne lance jamais la commande du `.mcp.json` du dépôt, et l'événement `mcp_server_degraded` enregistre ce refus | `unknown` héritage MCP avec les CLI réelles entre pods, par la file et sur un dépôt cloné, et en production |
| P06 | `adapted` refus avant effet et [approbation exacte](../pkg/runtime/acp_exact_approval_test.go) entre deux reprises concurrentes | `unsupported` exécution native par le harness |
| P07 | `adapted` [matérialisation tardive](../pkg/backend/model/acp_turn_test.go) d'un canari dans le dispatcher, contrôle des callbacks, des captures de tour et du JSON échappé sur le relais ; [Q05](../pkg/runner/acp_q05_projection_test.go) sur le store fichier, chaque livraison passant par `executeRun` du runner : canari aléatoire, secret de tenant scellé dans le bundle du run et rescellé pour la reprise, absent de chaque trame lue par le pair ACP, de tout fichier du store et du répertoire de travail du runner, du journal du runner, des routes GET de run de l'API Studio et de la socket de run, à la pause, après une reprise à froid et au second passage ; exécutions autorisées prouvées par empreinte, appels refusés prouvés par le texte du refus et l'absence de leur effet ; [run en échec et mémoire](../pkg/runner/acp_failed_run_secret_test.go) : après l'échec d'une commande qui imprime la valeur, l'enregistrement du run, son journal, les routes de l'API Studio, les rapports et le disque du runner ne la portent pas, ni les notes que l'agent ACP a gardées par un outil de fichier, une commande ou l'outil de mémoire, dans son MEMORY.md et dans l'espace de son nœud, relues par le run suivant avec le marqueur | `unknown` disposition de run v8, placement isolé et production, secret porté par une variable de lancement. Hors canari, par contrat claw : effets écrits dans le workspace et valeurs rendues par un outil de lecture brut sans placeholder dans son appel |
| P08 | `adapted` sortie structurée valide ou refus avec dépense, schéma et entiers exacts, et correction bornée d'un appel structuré mal formé par une seule nouvelle tentative au même effort abaissé, les deux tentatives comptées ([réponse](../pkg/backend/model/acp_turn_test.go), [Q06](../pkg/backend/model/acp_witness_test.go)) | `unknown` correction par modèle distant |
| P09 | `adapted` [appel unique](../pkg/backend/acp/gateway_test.go), concurrence, budget Codemode et plafond de requêtes par invocation isolée | `unknown` plafond monétaire effectif chez le fournisseur |
| P10 | `adapted` rapprochement du relevé par appel, appels inconnus, dépenses à la pause et après coupure du runner, vérification des prix estimés aux checkpoints et coût avec lectures en cache ([règlement](../pkg/backend/model/acp_settlement_test.go), [relais](../pkg/backend/model/model_relay_meter_test.go), [runner](../pkg/runner/acp_meter_test.go), [instantané cumulé et session neuve](../pkg/backend/acp/cost_witness_test.go), [fork de run](../pkg/runview/acp_fork_test.go)) | `unknown` facture réelle et fenêtres de forfait |
| P11 | `adapted` `ask_user` avec reprise sur un nouvel exécuteur et une seule question ; [handoff Kubernetes](../pkg/store/mongo/acp_kubernetes_clilive_test.go) après suppression du pod lanceur, le checkpoint Mongo portant seul la question | `unknown` en production |
| P12 | `adapted` [question asynchrone et attente](../pkg/runtime/acp_async_ask_test.go), réponse non liée refusée, message opérateur tardif livré avant clôture ; [panne du store au drain de fin de tour](../pkg/store/mongo/acp_inbox_partition_test.go) injectée au store fichier (lecture en échec, écriture de livraison perdue, ou appliquée puis en erreur) : la réponse ciblée sur le nœud est livrée une fois avant le résultat, ou, quand la panne dure plus que la fenêtre de reprise du drain (`ITERION_INBOX_FINAL_DRAIN_WINDOW`, 2 min par défaut), elle reste `queued`, le résultat n'est pas publié et le run finit `failed_resumable` sous `AMBIGUOUS_EFFECT` ; sur le tronc, un arrêt pendant ce drain (annulation, interruption, échéance) est enregistré comme cet arrêt. Une réponse délivrée à un pas puis portée par un appel suivant est acquittée quelle que soit la sortie du nœud (borne de pas, réponse finale, résultat structuré tiré du dernier pas, passe de récupération) ; [un message opérateur porté par un appel terminé avant la pause sur une question](../pkg/runtime/p12_pause_inbox_ack_test.go), humaine ou asynchrone, est acquitté avant la sauvegarde de la conversation, avec un unique événement `user_message_consumed` quand le store écrit cet événement (store fichier, reprise du run et message présent une seule fois dans la conversation) ; un acquittement refusé par le store laisse la pause une pause, et [une annulation qui suit l'appel porteur](../pkg/backend/model/inbox_exit_ack_test.go) acquitte quand même la ligne. [Un appel porteur qui échoue puis est relancé par claw](../pkg/backend/model/inbox_retry_test.go) présente de nouveau le message, une seule fois, quel que soit l'historique d'où part la relance (prompt seul, branche, conversation reprise ou continuée, dernier tour d'outils ACP, rappel d'outils, passe de récupération) et même si une requête refusée pour sa taille l'a fait replier dans un résumé, et la ligne n'est acquittée qu'une fois portée par un appel terminé ; une réponse que le modèle avait laissée dans son raisonnement avant la livraison du message ne devient pas la sortie du nœud ; [le runner du bac à sable](../cmd/iterion/claw_runner_inbox_test.go) fait de même. Mêmes cas de panne sur Mongo par coupure TCP entre le runner et le replica set local, la coupure portant sur l'écriture de livraison ou durant toute la fenêtre, et écriture de livraison validée puis signalée en échec ; chaque garde vue rougir sous mutation sur un replica set Mongo 8.0 local. [Un nœud claw d'une branche parallèle](../pkg/runtime/p12_branch_inbox_test.go) lit la boîte pendant son tour : message ciblé sur un nœud `fan_out_all` livré à ce nœud seul et acquitté, message de run attribué à un seul draineur concurrent, conversation d'une instance `fan_out_each` échouée non réinjectée dans la suivante, et panne de lecture au drain final refusée sous `AMBIGUOUS_EFFECT` sans publier la réponse provisoire. Si les identités du run ou du nœud divergent, [la récupération d'action vérifiée](../pkg/backend/model/inbox_execution_identity_test.go) continue sans boîte : les messages restent en file et le journal signale `inbox_unbound` si le store accepte l'événement. [Un nœud claw exécuté dans le bac à sable](../pkg/store/mongo/inbox_sandbox_clilive_test.go) lit la boîte pendant son tour par le canal de son runner, qui n'atteint pas le store ([ADR-195](adr/195-the-launcher-relays-the-operator-inbox-to-sandboxed-claw.md)) : moteur public et runner réel, dans un conteneur Docker et dans un pod [d'un cluster kind jetable](../scripts/test-inbox-kind.sh) par l'exec natif de Kubernetes, stores fichier et Mongo ; le message arrivé pendant la réponse provisoire est porté par un seul appel puis acquitté, y compris quand le run est annulé pendant l'outil qui suit, [même si un autre processus enregistre l'annulation avant l'arrêt du nœud](../pkg/store/storetest/inbox_owner.go), et il reste `queued` avec `inbox_unbound` face à un runner antérieur au relais. [Deux nœuds qui lisent la même ligne, puis un autre lanceur qui reprend le run](../pkg/store/mongo/inbox_relay_owner_test.go) juste avant l'écriture de livraison, d'acquittement ou de solde après un arrêt, sur les deux stores : une seule livraison, et l'écriture tardive du lanceur remplacé ne change rien. | `unknown` partition en production, exec natif d'un cluster de production. Reprise refusée après une panne plus longue que la fenêtre : la réservation d'effet du modèle reste ouverte, la réponse reste en file sans voie de livraison. La fenêtre ne borne pas tout : sur Mongo une écriture déjà en cours de validation la dépasse d'environ deux fois le délai de sélection de serveur du client si la connexion est coupée, et jusqu'à l'horizon de 120 s des transactions du pilote si sa préoccupation d'écriture échoue (majorité perdue, wtimeout) sans `timeoutMS` côté client ; sur le store fichier le verrou d'écriture du run peut la dépasser de 10 s ; la relecture qui solde une écriture de livraison en échec dure jusqu'à 10 s hors de la fenêtre et retarde d'autant un arrêt du nœud. Un arrêt au milieu d'un nœud laisse ouverte la réservation d'effet du modèle : toute reprise de ce nœud est refusée sous `AMBIGUOUS_EFFECT` avant un appel modèle, donc aucune tentative de relivraison n'existe. Une ligne dont l'écriture de livraison a pu aboutir et dont la relecture a échoué reste `delivered` sans être remise au modèle, et n'est pas relivrée. Une future reprise au milieu du nœud doit, dans le même changement, marquer `delivered` à l'envoi de la requête qui porte le message, conserver ses identifiants dans la conversation durable et ne réinjecter que ceux que cette conversation ne contient pas. L'acquittement d'une sortie de boucle sur erreur d'outil (pause sur une question, effet ambigu, annulation) est tenté une seule fois, hors annulation du nœud et borné à 10 s : s'il échoue, la ligne reste `delivered`, ou `consumed` sans événement si l'écriture a abouti malgré l'erreur, et la reprise ne le retente pas ; il peut retarder cette sortie de 10 s, et une annulation qui arrive pendant ce délai l'emporte sur la pause, comme toute annulation arrivée avant l'enregistrement de la pause. Une transition vers `consumed` écrite dont l'événement `user_message_consumed` n'a pu s'écrire reste sans événement. Aucun drain après le dernier appel du modèle d'un nœud (`tool_max_steps` atteint), texte comme sortie structurée : une réponse arrivée pendant ce dernier appel, ou pendant la passe structurée qui suit, reste `queued` et le résultat est publié. Un message de run (`NodeID == ""`) va au premier nœud claw qui draine ; entre branches concurrentes, ce destinataire dépend de l'ordonnancement. Un message ciblé sur un nœud `fan_out_each` va à la première instance qui draine. Après une écriture de livraison incertaine pendant qu'un autre draineur agit en parallèle, le message peut être présenté deux fois, limite acceptée par l'opérateur. Dans le bac à sable, un message remis au runner dont le canal est coupé avant la fin de l'appel qui le porte reste `delivered` ; un arrêt du nœud attend jusqu'à 12 s le solde d'un message déjà remis ; le dernier drain attend jusqu'à 22 s au-delà de sa fenêtre la réponse d'une demande déjà envoyée ; un message dont la livraison met plus de 30 s à se valider pendant le tour reste `delivered` si aucun drain ne suit (le lanceur le journalise) ; un runner qui n'annonce pas le relais dans la fenêtre de démarrage (`ITERION_INBOX_STARTUP_WINDOW`, 5 s par défaut) travaille sans boîte, et un message ciblé sur son nœud reste `queued`. Une nouvelle exécution du nœud (nouvelle tentative de l'exécuteur ou récupération du moteur, une fois les relances de claw épuisées) ne garde pas trace des messages remis à la précédente : [dans une branche, ou si le nœud reprend une conversation](../pkg/backend/model/inbox_retry_test.go), ils sont absents de ses appels ; un message porté par un appel terminé reste `consumed`, les autres restent `delivered` |
| P13 | `adapted` [Reprise sur disque avec les deux CLI](../pkg/backend/acp/resume_clilive_test.go) et [reprise Mongo](../pkg/store/mongo/acp_resume_test.go) avec pair ACP simulé. Mongo 8.0.40 et JetStream 2.14.6 locaux, deux propriétaires, exclusion mutuelle du bail et espaces distincts. Reprise après libération explicite ou après expiration du bail, y compris [entre deux conteneurs avec les deux CLI](../pkg/store/mongo/acp_resume_clilive_test.go) et [entre deux pods de lancement](../pkg/store/mongo/acp_kubernetes_clilive_test.go) sur le cluster kind jetable de `test:clilive:acp:kind-handoff`. [Transfert Codex](acp-second-harness.md) inactif | `unknown` changement de pod en production |
| P14 | `adapted` [copie isolée des sessions claw en texte libre et sortie structurée](../pkg/backend/model/acp_subagent_test.go) ; [fork de run](../pkg/runview/acp_fork_test.go) d'un nœud `acp/` par `runview.Service.Fork`, puis reprise de l'enfant par l'exécuteur de `BuildExecutor` sur le store fichier, et pour le premier de ces forks sur un vrai Mongo, sous une équipe, avec le pair en mémoire : au fork ancré sur le premier tour d'outils, la première décision de l'enfant reçoit les mêmes messages que la décision du parent au point de fork, sans résumé ni tour ultérieur, sous le même choix d'outil ; au fork ancré sur le dernier tour d'outils, l'enfant répond d'emblée, sans outil, et finit, comme au fork ancré sur un tour dont l'outil a tourné en échec (lecture d'un fichier absent), sur `acp/claude-opus-5-5` comme sur un modèle natif ; l'enfant ne réexécute aucun outil du parent, n'hérite d'aucun effet en attente, porte `ForkedFrom` et laisse l'enregistrement du parent inchangé ; sa facture ne compte que ses propres appels, au coût connu pour un modèle tarifé, inconnu et distinct de zéro pour un modèle sans tarif (cas fork de Q08). Claw [envoie comme requête suivante](../pkg/backend/model/claw_fork_replay_test.go) le tour d'outils clos qu'épingle un fork, avec les mêmes messages, la conversation finissant sur ce tour, ses appels puis leurs résultats. L'enfant est libéré de l'appel d'outil forcé dès que la conversation épinglée porte un tour d'outils clos, comme l'était l'invocation qui l'a capturée, quels qu'en soient les résultats, erreurs comprises (choix d'outil libre, aucune consigne ajoutée au dernier message) ; seule divergence, sur une route qui exige l'outil par consigne (modèle à réflexion permanente, ou choix d'outil forcé que la grammaire de la passerelle refuse), un parent dont aucun appel n'a lancé d'outil (outil inconnu) restait tenu d'en exécuter un et voyait sa réponse refusée, quand l'enfant, le transcript ne distinguant pas cet appel d'un outil lancé en échec, répond d'emblée. Claw refuse toute autre conversation sans appel en attente : celle d'une pause, celle de la passe de récupération de schéma, qui finit sur le rappel de tour final (rejouée, elle lancerait une boucle d'outils là où le parent n'avait que sa sortie structurée), et celle que l'appariement des outils de la requête modifierait. Le budget d'outils de l'enfant est un `tool_max_steps` neuf compté depuis le point de fork, non le reste du parent. Sans capture de session, la relance de schéma de l'enfant reprend la conversation épinglée et sa réponse, outils coupés, sans les tours qu'il a exécutés depuis. Un fork ancré sur un tour final, dont le dernier tour que `Service.Fork` prend quand aucun n'est nommé, est refusé quand ce tour a produit du texte (la conversation finit sur la réponse du modèle) ; sans texte, il est jugé sur sa conversation : rejoué juste après un tour d'outils, dont il porte alors l'instantané, refusé sur le prompt seul ou après un message d'opérateur. `unsupported` fork d'un nœud qui détient l'outil `command`, refusé : un fork ne porte pas la restriction `allowed-tools` qu'une commande de workspace a pu poser avant le point de fork (#1717), les checkpoints de tour n'enregistrant pas le `CommandScope`. La [reprise de l'enfant](../pkg/runview/acp_fork_test.go) est refusée avant toute décision. Un refus de rejeu, quel qu'il soit (conversation refusée, nœud `command`, nœud `session: persist`), [tient](../pkg/runview/acp_fork_refusal_test.go) : il sort sous le code déterministe `RESUME_INVALID`, la spécification de reprise étant en cause, en processus comme à travers le runner du bac à sable ([passage typé](../cmd/iterion/claw_runner_fork_refusal_test.go)), et l'enfant finit `failed_resumable` sans aucune décision. Rien ne le relance de soi-même : aucune recette ne le retente dans le run (la première exécution a consommé la conversation épinglée, une relance exécuterait le nœud depuis son prompt), ni le `--auto-resume` du CLI ni la redistribution du runner cloud ne le reprennent, et un nœud à `fallbacks:` ne parcourt pas sa chaîne, chaque route recevant la même conversation épinglée ou aucune. Le refus libère la conversation épinglée : le checkpoint d'échec de l'enfant refusé ne la porte plus, et une reprise manuelle, au choix de l'opérateur, ré-exécute le nœud depuis son prompt et refait les effets du parent antérieurs au point de fork ([témoin](../pkg/runview/acp_fork_refusal_test.go)). Le remède que lit l'opérateur dit ce qui est refusé, par la sorte que porte le refus : un autre tour du nœud pour une conversation refusée, aucun tour pour un nœud `command` ou `session: persist` ; il accompagne l'erreur du run, `run_failed`, `run_retry_skipped` du runner cloud et l'indice du Studio ([remède](../pkg/runtime/recovery/fork_replay_refusal_test.go)). Le lanceur ne croit la sorte relayée par le runner que sur une tâche qui portait l'épinglage d'un fork, conversation sans appel en attente, et que pour une sorte que lève le backend. Une pause claw annulée, ou garée après que sa reprise l'a réclamée, garde sa conversation et son appel en attente sans plus porter l'interaction : la reprise sur échec qui suit ne confie pas cette conversation à claw sans son appel ([épinglage](../pkg/runtime/resume_pause_pin_test.go)), et le nœud repart de son prompt et redemande dès la première reprise, `ask_user`, approbation `permission: ask` et nœud `session: persist` compris ([pause perdue](../pkg/runview/acp_pause_failure_resume_test.go)). Résiduels connus : un échec ordinaire de l'enfant, qui n'est pas un refus, peut encore ré-exécuter le nœud depuis son prompt dans la même exécution, par le parcours des `fallbacks:`, dont la route de repli reçoit le prompt seul et refait l'écriture du parent antérieure au point de fork ([témoin](../pkg/runview/acp_fork_refusal_test.go)), et par la relance dans le run qui renvoie le prompt ; une reprise depuis le checkpoint d'échec rejoue au contraire le point de fork ([témoin](../pkg/runview/acp_fork_refusal_test.go)). Un refus levé à la construction d'une route de repli, `session: persist` derrière un premier élément d'un autre backend, arrête la chaîne comme un refus à l'exécution ([témoin](../pkg/backend/model/fork_refusal_chain_test.go)). Voie de levée : porter `CommandScope.Snapshot()` de chaque checkpoint de tour d'outils jusque dans `cp.BackendCommandNarrowing` de l'enfant, que claw rejoue déjà sous la restriction. `unsupported` fork natif ACP (`session/fork`) sur la route, par choix : chaque décision ouvre une session neuve dont le prompt porte toute la conversation claw ([décision](../pkg/backend/acp/turn.go)), claw possède l'historique et un fork natif l'enverrait deux fois ; les décisions de l'enfant n'envoient au pair que `session/new` et ses suites. `unsupported` fork d'un nœud `session: persist` : la tâche de l'enfant est refusée à sa construction, la reprise persistée exigeant exactement un appel en attente ([garde](../pkg/backend/model/session.go)) | `unknown` `session/fork` des adaptateurs épinglés, conversation trop grande résumée au passage du bac à sable, isolation de l'espace de travail (sans `worktree`, l'enfant reprend le répertoire du parent et le scratch de sa famille de runs) et production |
| P15 | `adapted` sous-agents du dispatcher, filiation, annulation et réserves de 13 et 26 jetons | `unsupported` enfants natifs autonomes |
| P16 | `adapted` sous-appels Codemode via le même dispatcher et plafond du parent ; [isolation réseau et nettoyage](../scripts/test-acp-kind.sh) vérifiés sur le cluster kind jetable | `unknown` confinement en production |
| P17 | `adapted` répertoires et environnements de qualification vierges ; deux tenants d'un même runner reçoivent des lanceurs et réponses distincts, le résolveur n'étant appelé que pour le couple tenant/run admis ([deux tenants](../pkg/runner/acp_test.go)) ; [isolation guarantee](../pkg/runner/run_workspace_test.go) : chaque run sans dépôt travaille dans un dossier à lui, vide au départ, qui ne contient que ses propres skills et disparaît avec lui, et son bot retrouve sa mémoire d'un run à l'autre ; les agents [écrivent sur le tableau de leur équipe](../pkg/runner/board_agent_test.go), que le run suivant de l'équipe retrouve ; ce qu'un run garde sur le runner hors de son espace de travail (coffre des outils de masquage, mode plan, état des CLI, jetons MCP) est [dans un dossier à lui](../pkg/runner/run_state_test.go), qui disparaît quand le run est fini ; sur le store Mongo, la mémoire d'un agent `acp/` (blocs `memory:` de chaque visibilité, `MEMORY.md` d'`auto_memory:`) est [celle de son équipe](../pkg/runner/memory_agent_mongo_test.go), que l'agent d'une autre équipe ne voit ni n'écrase, et un bot [retrouve la sienne](../pkg/runner/memory_agent_test.go) à chaque clone du même dépôt ; celle d'un nœud en bac à sable [reste chez le lanceur](../cmd/iterion/claw_runner_memory_test.go), que son runner appelle | `unknown` en production |
| P18 | `adapted` [runner local sans réseau](../internal/acprunnertest/isolated_runner.go), montages en lecture seule, et [témoin réseau](../pkg/backend/acp/isolated/kubernetes_clilive_test.go) entre pods du cluster kind : sortie et entrée bloquées dans le namespace invité, identité 65534, aucun jeton de compte de service ni volume partagé ; [rendu Helm](../charts/iterion/acp_test.go) du namespace invité, des seuls verbes du runner et des refus de configuration | `unknown` isolation multi-tenant dans le placement de production |
| P19 | `adapted` refus typés, dont le [refus HTTP du fournisseur](../pkg/backend/model/acp_vendor_refusal_test.go) relancé ou rendu avec sa cause, en processus comme [depuis un conteneur](../cmd/iterion/claw_runner_vendor_refusal_test.go), et [run repris](../pkg/runtime/acp_vendor_refusal_test.go) quand le fournisseur a refusé tous les appels du nœud, et [pas de relance sur effet ambigu](../pkg/backend/model/ambiguous_recovery_test.go), y compris après perte du lanceur avant checkpoint sur disque et Mongo ; [progression d'outil ACP](../pkg/backend/model/acp_retry_progress_test.go) conservée entre relances et arrêt sans requalification de la classe fournisseur ([classification](../pkg/backend/model/acp_runtime_classification_test.go)) | `unknown` erreurs natives hors statut HTTP : panne en cours de réponse, erreurs propres aux CLI ; un refus qui suit un appel servi finit le run en `AMBIGUOUS_EFFECT`, là où un fournisseur direct rejoue le nœud |
| P20 | `adapted` événements claw et compteurs de l'exécuteur indépendants du texte ; provenance du financeur (clé de run ou partagée) portée par les événements et le règlement ([métrage](../pkg/runner/acp_meter_test.go), [financement](../pkg/backend/model/acp_funding_test.go)) ; le rapport de coût Studio groupe les modèles `acp/` épinglés sous le fournisseur que leur paire dépense et l'aperçu d'événement montre canal, emplacement et empreinte abrégée de clé lorsque l'API les sert ([rapport](../studio/src/hooks/useRunReport.test.ts), [aperçu](../studio/src/components/Runs/eventLog/eventModel.test.ts)) ; sur le flux d'événements et l'en-tête qu'émet un run ACP réel des deux paires épinglées (bundle scellé, clé de run et clé partagée, `acp.Host` avec le [pair en mémoire](../internal/acptest/pinned.go) ; [fixtures tenues à l'émission, horloges et ids normalisés](../pkg/runner/acp_studio_fixture_test.go)), Studio compte coût et jetons une seule fois, montre coût, jetons et modèle `acp/` dans le détail du nœud, groupe le rapport sous le fournisseur dépensé, montre canal, emplacement et empreinte abrégée sur chaque événement d'étape et de délégation dans la vue de l'opérateur local ou d'un super-admin (l'API retire l'empreinte aux autres, [portée](../pkg/server/credential_descriptors_test.go)), la puce « ran on » `claw · acp/<modèle>`, et sur le canevas l'id fil seul, identique à celui de la route directe, la route `acp/` restant dans l'infobulle ([projections](../studio/src/components/Runs/acpRunProjections.test.tsx)) ; l'API des capacités d'effort répond, pour une paire `acp/` sous `backend: claw`, la matrice de son profil, sans défaut, et garde la réponse du registre pour `claude_code` ([capacités](../pkg/server/effort_acp_test.go)) ; la dépense d'un run ACP [arrive aux agrégats du cloud](../pkg/runner/acp_spend_ledger_test.go) : registre par clé (palier de l'équipe, de l'organisation, de la plateforme ou d'un prêt), compteurs de l'équipe et de l'organisation, statistiques de runs ; un repli d'une paire sur l'autre facture chaque clé pour ses seuls appels (tranches `folded_spend`) et l'en-tête nomme la route qui a servi. Comme pour tout backend, les statistiques de runs n'additionnent que les nœuds finis : la dépense d'un nœud en échec n'y figure pas, les registres la portent | `unknown` puces d'en-tête `fp` et « paid by » (empreintes et paliers posés par le publieur cloud, absents d'un run du runner) |

À la pause et à la fin, Q05 lit tout fichier du store, chaque route GET
de `/api/routes` dont un segment de chemin est `runs` (les routes d'un run
sous tout préfixe et les collections de runs) et la socket de run. Celle-ci
est ouverte avec rejeu de l'historique et abonnement au journal, et chaque
trame est lue jusqu'à l'instantané, tous les événements stockés et tout le
journal. Une route de run dont un paramètre ne peut être rempli, ou une
autre socket sous `/api/ws/` dont un segment de chemin est `runs`, fait
échouer le test ; une socket sans segment `runs` n'est pas contrôlée. Les routes de
fichiers, de diff, de commits, de navigateur et de shell servent l'effet
lui-même et ne sont pas lues, ni `/api/admin/runs`, en échec sur ce banc
pour une cause extérieure au témoin. Une route absente de `/api/routes`,
ou qui sert un run sans segment `runs`, échappe au balayage. À la fin, Q05
lit aussi chaque trame que le pair ACP a reçue (initialize, session/new
avec le prompt système, qui nomme le secret et porte son placeholder,
titre, prompt, fermeture), le répertoire de travail du runner, hors
fichiers de preuve lus pour leur contenu exact, et le journal du runner.
`iterion report` est lu aussi, mais il ne rend que le résumé des artefacts
et l'erreur du run, qu'aucune variante ne produit : cette lecture ne peut
pas échouer.

Le tour qui suspend le run lit avec `read_file` un fichier nommé par six
fois le placeholder, ce qui est autorisé. Sous forme de placeholder ce nom
est valide (126 octets) ; matérialisé, il dépasse la limite de 255 octets
d'un composant de chemin. La lecture échoue donc avec « file name too
long » seulement si elle a reçu la valeur, et le témoin exige que l'erreur
que reçoit le pair porte ce texte et les six placeholders. Une lecture sous
`denied/` et une écriture du fichier `denied-proof` sont refusées : le pair
reçoit le texte exact du refus, et `denied-proof` n'existe pas.

Les mutations de Q05 montrent deux couches. Si l'exécuteur ne remet plus
les valeurs en placeholder, ou si un outil de lecture brut garde son
résultat alors que son appel portait le placeholder, le canari atteint les
requêtes du pair, la conversation du checkpoint, les sessions persistées,
la route du run et l'instantané de sa socket dans les deux variantes, et
quand la sonde réussit, les sorties du checkpoint, l'interaction et les
artefacts : cette remise seule les protège. Si seul un résultat en erreur
n'est plus remis en placeholder, l'erreur de lecture porte le canari
jusqu'aux requêtes du pair, à la conversation du checkpoint, aux sessions
persistées, à la route du run et à l'instantané. Les événements,
les tours, les blobs d'outils et run.log restent propres sous ces
mutations. Si le refus laisse passer l'appel, ou si la politique n'atteint
plus la tâche, les appels refusés s'exécutent et `denied-proof` est écrit.
Dans la variante en échec, la sortie de la commande n'entre pas dans la
conversation, et le run se termine sans échec : l'enregistrement d'échec du
run n'est pas exercé. Le [jumeau Mongo](../pkg/store/mongo/acp_q05_projection_test.go)
rejoue le scénario sur le store Mongo, chaque document et chaque blob lus ;
il passe contre un replica set réel, et rougit dans les deux variantes
quand l'exécuteur ne remet plus les valeurs en placeholder.

Dans le test MCP, le même appel est proposé au nœud de `revi-converse`
avec et sans sa directive `mcp: inherit: false`. Le serveur du plugin
reçoit un appel dans la variante qui hérite de son outil. Dans la version
livrée, l’outil reste absent du catalogue envoyé au pair ACP et la
décision est rejetée avant tout appel au serveur.

Le test de reprise asynchrone vérifie 26 jetons au checkpoint et 52 à la
fin pour quatre tours de 13 jetons. L'approbation d'un outil en attente
passe par le même contrôle de capacité que les autres reprises. Le test
confronte deux moteurs au même checkpoint et vérifie l'effet unique.
Avec une seconde approbation, les checkpoints portent respectivement 13
et 26 jetons. Le run terminé en rapporte 52. Le test de relance après
[une erreur 502](../pkg/backend/model/claw_nudge_replay_test.go) vérifie
que le résultat d'un outil déjà exécuté est présent une fois dans la
requête suivante, sans répétition de son effet.
Une perte de relevé chez un sous-agent interrompt aussi son parent, y
compris dans un programme Codemode.

Les essais sur disque lancent chaque CLI dans trois processus successifs.
Ils passent en processus et avec deux conteneurs distincts pour le runner.
Le workflow de test laisse le sandbox à l'hôte. Une déclaration explicite
`sandbox: none` empêcherait l'adoption du conteneur partagé et ferait lire
le fichier sur l'hôte.
Une lecture et une question arrivent dans le même lot. À la reprise, seul
le checkpoint peut fournir le premier contenu et la réponse humaine. Le
second fichier existe uniquement dans le nouvel espace de travail. Le test
exige une question, deux lectures et 39 jetons hors cache pour Claude ou
42 pour Codex.

La suite de conformité Mongo en CI inclut la reprise ACP dans son étape
à deux services. Dans le scénario de perte du propriétaire, le premier
client NATS se déconnecte sans libérer le bail après le checkpoint. Le
successeur reçoit `ErrLockHeld`, attend l'expiration puis acquiert le bail.
La variante Docker ajoute un conteneur neuf par invocation. Le premier
lit `brief` et pose une question. Le second ne peut lire que `decision`.
Le scénario `TestACPIsolatedCLIHandoff` utilise successivement les deux
paires épinglées. Le [fournisseur local](../internal/acptest/cli.go)
répond à la requête native de chaque CLI après contrôle du transcript.
Le banc vérifie les identifiants des appels et des résultats, une seule
interaction et quatre libérations de processus. Les checkpoints rapportent
26 puis 52 jetons hors cache pour Claude et 28 puis 56 pour Codex.
Le coût estimé tient compte de la lecture en cache. Les données binaires
du run restent dans un stockage partagé en mémoire. Ce test n'interrompt
ni un pod ni un appel au fournisseur en cours.

Le témoin Codex fournit 16 jetons bruts, dont 2 lus en cache. Claw rapporte
14 jetons hors cache par appel, soit 28 pour les deux tours. Le raisonnement
est inclus dans la sortie. Le prix de claw reste une estimation.

Le banc kind interrompt, lui, un pod et un appel en cours. Un lanceur
retient la réponse du fournisseur pour les deux paires, réservation armée,
puis le banc supprime le pod du lanceur sans délai de grâce. Les deux Jobs
invités restent en place et disparaissent chacun au plus tôt à son
échéance, par sa durée maximale et son TTL nul. Les pods d'outils,
possédés par le lanceur, disparaissent avec lui. Un nouveau pod prend le
bail JetStream expiré, trouve la réservation et classe le run en effet
ambigu. Une reprise, forcée ou non, est refusée comme effet ambigu et la
réservation reste en place. Quatre mutations font échouer ce témoin : la
garde de relance retirée, le TTL retiré, les deux durées maximales
retirées, l'identité du lanceur ignorée par les pods d'outils.

## Appels auxiliaires de Claude

Le [banc #4151](../pkg/backend/acp/claude_auxiliary_clilive_test.go) reprend
[la paire Claude épinglée](acp-client-qualification.md) en répondant à
chaque requête avec le modèle réellement demandé et des compteurs distincts.

| Essai | Observation |
|---|---|
| Titre automatique, `maxTurns=1` | Sonnet 10/3 et Haiku 20/5. L'usage du tour décrit Sonnet, le détail `_meta.quota.model_usage` distingue les deux. Coût synthétique de 120 microdollars. |
| Budget de 90 microdollars | Les deux requêtes passent, puis le tour se termine en erreur. La limite native est vérifiée après la dépense. |
| Titre explicite, même budget | Un seul appel Sonnet, 75 microdollars. Un budget de 50 microdollars provoque l'erreur après cet appel. |
| Réponse Haiku suspendue | `idle` peut précéder la fin du titre. Le premier relevé ne suffit pas pour clore la facture. |
| Annulation avant réponse | Les connexions HTTP en attente sont interrompues. L'absence de coût déclaré ne prouve pas une facture nulle. |

Les [essais Codex](acp-second-harness.md) montrent également un appel
auxiliaire sans titre et une seconde inférence possible après refus d'outil.

## Reproduire

```sh
devbox run -- go test -mod=vendor -race ./pkg/backend/acp
devbox run -- go test -mod=vendor -race -run 'TestACP|TestModelRelay|TestClawRunnerACP|TestRunnerACP|TestBuildExecutor_ACP|TestAmbiguousEffect|TestClawBackend_NudgeRetryKeepsCompletedToolRound' ./cmd/iterion ./pkg/backend/delegate ./pkg/backend/model ./pkg/runview ./pkg/runner ./pkg/runtime ./pkg/store/mongo
devbox run -- task test:clilive:acp
devbox run -- task test:clilive:acp:codex
devbox run -- task test:clilive:acp:runner
devbox run -- task test:clilive:acp:worker
devbox run -- task test:clilive:acp:worker-handoff
devbox run -- task test:clilive:acp:kind-handoff
devbox run -- task test:clilive:acp:mcp-kind
devbox run -- task test:clilive:inbox:docker
devbox run -- task test:clilive:inbox:kind
```

Les essais `worker`, `worker-handoff` et `kind-handoff` utilisent l'image
invité construite par `task build:acp:guest` et décrite dans [le guide du
runner](acp-runner.md) ; `worker-handoff` exige une réplique Mongo et
JetStream jetables (`ITERION_TEST_MONGO_URI`, `ITERION_TEST_NATS_URI`),
`kind-handoff` crée et détruit son propre cluster kind.

Les essais `inbox` relaient la boîte opérateur à un runner claw réel dont le
modèle est scripté. Ils demandent l'image locale `mongo:8.0` ; `inbox:docker`
n'essaie le store Mongo que si `ITERION_TEST_MONGO_URI` le nomme, et
`inbox:kind` demande aussi kind, kubectl et `kindest/node:v1.33.1`, puis crée
et détruit son propre cluster. Les cas de versions mixtes demandent un binaire
statique antérieur au relais, nommé par `ITERION_SANDBOX_INBOX_OLD_RUNNER`.

`acp:mcp-kind` demande les mêmes outils et images que `inbox:kind`, sans
autre réglage.

Les commandes `test:clilive` utilisent les chemins absolus indiqués dans
les dossiers Claude et Codex. La dernière exige les deux paires, le socket
Docker local `/var/run/docker.sock` et l'image `alpine:latest` déjà
présente. Elle construit le binaire Linux, vérifie les deux CLI et reprend
un checkpoint sur disque pour chacun dans un conteneur neuf.

Pour l'essai combiné, configurer aussi [les deux services de
test](agents/engine/exact-qualification-lane.md) via
`ITERION_TEST_MONGO_URI` pour le replica set Mongo et
`ITERION_TEST_NATS_URI` avec JetStream actif. La commande exige ces deux
variables et les deux paires. Elle exécute la reprise avec un pair simulé
puis avec les deux CLI face à un modèle local scripté. Dépense modèle de 0 $.

```sh
devbox run -- go test -mod=vendor -race -count=1 -run '^TestACPCrashBeforeCheckpoint$' -v ./pkg/store/mongo
devbox run -- task test:clilive:acp:handoff
```
