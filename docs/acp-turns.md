# Tours ACP v2 dans claw

Suivi [#4516](https://github.com/iterion-cloud/iterion/issues/4516) sous
[#4149](https://github.com/iterion-cloud/iterion/issues/4149).
État au 19 décembre 2026 pour le [profil iterion-acp/1](acp-parity-profile.md).
Les tests utilisent des fournisseurs locaux scriptés. Dépense modèle de 0 $.

## Contrat et activation

Le moteur délègue à `ClawBackend`. Le client de génération
[TurnProvider](../pkg/backend/acp/turn.go) demande une décision par session
ACP v2. Claw garde la conversation de référence, y compris les résultats des
outils, le budget de tours, la correction de sortie et les interactions.
Le runner ouvre un processus vierge par décision. Un modèle conserve ainsi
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
spec.ACPProviders = []acp.TurnProvider{
    acp.ClaudeProvider(provision), // acp/claude-sonnet-4-6
    acp.CodexProvider(provision),  // acp/gpt-5.4
}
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
  fournisseur synthétique. Le registre ne transmet pas ces callbacks
  Go à un processus `__claw-runner` distinct. Une politique de financement
  scellée continue de refuser une route non reconnue.
- L'adaptateur annonce `session.title` et confirme `session/set_title` avant
  le premier prompt. Cette capacité est postérieure au schéma épinglé.
  Le modèle renvoie du texte JSON, soit `{"text":"…"}`, soit
  `{"calls":[{"name":"read_file","arguments":{"path":"README.md"}}]}`.
  Le fournisseur vérifie tous les noms et schémas de la décision avant
  d'émettre le premier appel. Les identifiants sont attribués côté client.
  Les appels passent ensuite par le dispatcher de claw. Cette convention
  de sortie est propre à iterion, distincte de MCP et du protocole ACP.
- Toute soumission d'issue indéterminée arrête les retries et le fallback.
  La fermeture est une seconde vérification de la décision après `Wait`.
  Un relevé récupéré après coupure conserve sa valeur. Sans relevé fiable,
  le compteur d'appels non renseignés signale l'incertitude.

## Preuves et limites

Les deux CLI réels ont exécuté [le scénario à deux tours](../pkg/backend/acp/turn_clilive_test.go).
Le premier demande un outil. Le second reçoit le résultat après exécution
unique. Le fournisseur contrôlé impose la réponse du modèle. La capacité
d'un modèle distant à respecter cette convention reste à mesurer.

Le tableau porte sur les deux profils dans le banc local. `adapted`
signifie que le mécanisme iterion indiqué a été exercé. `served` porte sur
le transport standard. Toute exigence non vérifiée reste `unknown`, même
si une autre partie de la même ligne a réussi. `unsupported` indique un
refus volontaire. Ces résultats ne valent pas admission en production.

| Contrat | Preuve et portée | Limite |
|---|---|---|
| P01 | `served` v2, identité des deux paires, corrélation des messages, fermeture du groupe de processus | `unknown` attestation de l'image déployée |
| P02 | `adapted` activité après écho, fond vide, réponse unique et stable jusqu'à la fermeture. [Régressions](../pkg/backend/acp/turn_regression_test.go) sur rétractation, trame ambiguë, appel tardif et coupure | `unknown` arrêt forcé du pod en vol |
| P03 | `adapted` instructions et deux [PNG](../pkg/backend/acp/image_clilive_test.go) réels par CLI, utilisateur et résultat d'outil, sans base64 dans le texte | `unsupported` URL distante. `unknown` priorité effective des instructions, autres formats sur les CLI |
| P04 | `adapted` modèle vérifié et [liaison par run](../pkg/runview/acp_test.go) | `unknown` cascade DB et financement par tenant. `unsupported` réglages de génération sans traduction |
| P05 | `adapted` outils offerts, [validation du lot](../pkg/backend/acp/decision_test.go) avant tout effet et absence d'outils natifs dans les deux requêtes | `unknown` couverture des outils MCP hérités |
| P06 | `adapted` refus avant effet et [approbation exacte](../pkg/runtime/acp_exact_approval_test.go) entre deux reprises concurrentes | `unsupported` exécution native par le harness |
| P07 | `adapted` [matérialisation tardive](../pkg/backend/model/acp_turn_test.go) d'un canari dans le dispatcher, contrôle des callbacks et des captures de tour | `unknown` toutes les projections des historiques persistés |
| P08 | `adapted` sortie structurée valide ou refus avec dépense, schéma et entiers exacts | `unknown` correction par modèle distant |
| P09 | `adapted` [appel unique](../pkg/backend/acp/gateway_test.go), concurrence et budget Codemode | `unknown` plafond monétaire effectif chez le fournisseur |
| P10 | `adapted` rapprochement du relevé par appel, appels inconnus, dépenses à la pause et après coupure | `unknown` facture réelle, tarifs de cache et fenêtres de forfait |
| P11 | `adapted` `ask_user` avec reprise sur un nouvel exécuteur et une seule question | `unknown` disparition physique du runner en cours d'interaction |
| P12 | `adapted` [question asynchrone et attente](../pkg/runtime/acp_async_ask_test.go), réponse non liée refusée, message opérateur tardif livré avant clôture | `unknown` livraison pendant une partition réseau |
| P13 | `adapted` [Reprise sur disque avec les deux CLI](../pkg/backend/acp/resume_clilive_test.go) et [reprise Mongo](../pkg/store/mongo/acp_resume_test.go) avec pair ACP simulé. Mongo 8.0.40 et JetStream 2.14.6 locaux, deux propriétaires, exclusion mutuelle du bail et espaces distincts. Reprise après libération explicite ou après expiration du bail. [Transfert Codex](acp-second-harness.md) inactif | `unknown` changement de pod en production |
| P14 | `adapted` [copie isolée des sessions claw en texte libre et sortie structurée](../pkg/backend/model/acp_subagent_test.go) | `unknown` fork natif ACP et handoff intégral |
| P15 | `adapted` sous-agents du dispatcher, filiation, annulation et réserves de 13 et 26 jetons | `unsupported` enfants natifs autonomes |
| P16 | `adapted` sous-appels Codemode via le même dispatcher et plafond du parent | `unknown` confinement en cluster |
| P17 | `adapted` répertoires et environnements de qualification vierges | `unknown` mémoire, skills et isolation complète par tenant |
| P18 | `unknown` réseau et mounts multi-tenant à vérifier dans le placement cible | Aucun déploiement activé |
| P19 | `adapted` refus typés et [pas de relance sur effet ambigu](../pkg/backend/model/ambiguous_recovery_test.go) | `unknown` classification complète des erreurs natives |
| P20 | `adapted` événements claw et compteurs de l'exécuteur indépendants du texte | `unknown` provenance du financeur et projections Studio |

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
Une lecture et une question arrivent dans le même lot. À la reprise, seul
le checkpoint peut fournir le premier contenu et la réponse humaine. Le
second fichier existe uniquement dans le nouvel espace de travail. Le test
exige une question, deux lectures et 39 jetons hors cache pour Claude ou
42 pour Codex.

La suite de conformité Mongo en CI inclut la reprise ACP dans son étape
à deux services. Dans le scénario de perte du propriétaire, le premier
client NATS se déconnecte sans libérer le bail après le checkpoint. Le
successeur reçoit `ErrLockHeld`, attend l'expiration puis acquiert le bail.
Les données binaires de ce témoin restent en mémoire. Ce test n'interrompt
ni un pod ni un appel au fournisseur en cours.

Le témoin Codex fournit 16 jetons bruts, dont 2 lus en cache. Claw rapporte
14 jetons hors cache par appel, soit 28 pour les deux tours. Le raisonnement
est inclus dans la sortie. Le prix de claw reste une estimation.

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
devbox run -- go test -mod=vendor -race -run 'TestACP|TestRunnerACP|TestBuildExecutor_ACP|TestAmbiguousEffect|TestClawBackend_NudgeRetryKeepsCompletedToolRound' ./pkg/backend/model ./pkg/runview ./pkg/runner ./pkg/runtime ./pkg/store/mongo
devbox run -- task test:clilive:acp
devbox run -- task test:clilive:acp:codex
```

La variante Mongo requiert `ITERION_TEST_MONGO_URI` vers une replica set
de test. La variante `mongo-jetstream` requiert aussi `ITERION_TEST_NATS_URI`
avec JetStream actif. Les deux dernières commandes exigent les chemins absolus indiqués
dans les dossiers Claude et Codex. Ces deux campagnes coûtent 0 $ et
n'utilisent aucun credential réel.
