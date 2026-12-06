# Droits fins : preuves bots, clés et défauts globaux (#4156)

Branche `codex/fine-grained-authz`, worktree isolé. Le contrat et les limites
sont dans [l'étude](../cloud-authorization.md). Aucun déploiement effectué.

## Première tranche : revue des bots

Budget annoncé : environ 6 rounds, plafond 20 (21 fichiers au premier round).
Le plan a été relu par un agent de la même famille ; la revue inter-familles
requise n'était pas disponible et reste **non réalisée**. Les revues locales
ne remplacent pas le verdict du gate externe avant fusion.

| Round | Finding confirmé | Correction / témoin |
|---|---|---|
| 1 | HIGH : un auteur crée un alias du nom d'un bot appartenant à autrui | Refus canonique avant création + clé de nom unique mémoire/Mongo ; test d'UUID inchangé |
| 1 | MEDIUM : validation DSL lit les prompts d'un bot non partagé | Lecture sous `bot.source.read`, témoin négatif du destinataire et positif du propriétaire |
| 1 | MEDIUM : une snapshot mémoire partage les slices de l'ACL courante | Clone profond ; mutation du correctif fait échouer `TestMemoryAccessSnapshotIsDetached` |
| 1 | MEDIUM : un update mémoire déplace une ligne vers un tenant étranger | Identité de tenant immuable ; mutation du correctif fait échouer `TestMemoryContentCannotMoveAccess` |
| 2 | MEDIUM : le listing refuse un bénéficiaire hors hiérarchie avant de lire son grant | Admission par adhésion puis filtre de chaque objet ; un objet partagé apparaît, l'autre pas |
| 2 | MEDIUM : formulaire refusé au propriétaire membre par le rôle global | Projection serveur `source_readable`, priorité sur l'ancien rôle ; tests propriétaire, lecteur et éditeur sans partage |
| 4 | LOW : une assertion attend l'ancien refus ; deux cartes React partagent une clé | Message actualisé et clé de partage préfixée ; 37 tests UI ciblés repassés |

Le deuxième round n'a trouvé aucun high/critical résiduel. Le troisième round,
limité aux derniers correctifs, ne rapporte aucun finding nouveau : projections,
création guidée d'un membre, actions inconnues et normalisation des noms ont
été exécutés ; la suppression du workflow dangereux a été vérifiée sans
l'exécuter. Les corrections de
snapshot et de tenant ont été réintroduites individuellement par overlay :
chaque test échoue sur sa propre assertion, puis repasse avec le correctif.
La course mémoire de 32 créations de deux alias conserve une seule ligne.
Le quatrième round vérifie 96 combinaisons de la projection UI : le droit
explicite prévaut, un ancien serveur garde son contrôle par rôle, et son champ
`editable` historique ne devient pas une permission. Aucun high/critical.
Le gate studio a ensuite imposé les primitives Select/Checkbox et des noms
accessibles distincts pour les contrôles de chaque partage ; elles sont adoptées.
Le journal structuré est [ici](fine-grained-authz-4156.jsonl).

## Inventaire des contrôles

- Mutations de contenu : whole bundle, fichier, suppression de fichier,
  import, fork, création guidée et commit assistant repassent la décision
  sur la ligne courante ; supprimer tout le bot exige `bot.delete`.
- Lectures de contenu : route source, lecture composée de lancement, prompts
  de validation et producteurs de fragments consultent l'autorité courante.
- Lectures mémoire : Get, GetBySlug, ListByTenant, GetByVersion et
  GetVersionAtOrBefore rendent une ACL détachée ; Update conserve les droits.
- Projections : catalogue, fiche bot, setup et configuration du workspace
  emploient les droits de l'objet. Les rôles hors hiérarchie conservent leur
  shell dédié ; leur délégation est disponible via l'API.
- Les sources d'auteur et les sorties de runs ne sont pas la même frontière :
  les routes de runs gardent leurs permissions existantes. Les clés et la
  politique globale administrable ne sont pas implémentées dans ce lot.

## Qualification de la première tranche

- Tests ciblés Go d'ownership/ACL, accès indirects et CAS : exécutés.
- Mongo 8 réel en conteneur temporaire : conformance botsource et ACL passée.
- Studio complet (`task studio:check`) : lint et typecheck passés,
  623 fichiers / 4 963 tests passés. Les 37 tests ciblés de partage et de
  projection, puis les 45 contrôles d’accessibilité, ont aussi été exécutés.
- `go test -race ./pkg/authz ./pkg/botsource` : passé (tests Mongo conditionnels
  non activés dans cette commande ; leur exécution réelle est distincte).
- Routes : source refusée mais lancement par id accepté pour un membre ;
  source acceptée après transfert de propriété avec adhésions courantes.
- Projections catalogue/setup/workspace, révocation, listing filtré : passés.
- `task check` a été exécuté avec le délai du projet de 1 200 s par paquet.
  Génération, chart, format, vet, lint (0 issue) et deadcode sont passés.
  La suite Go globale n'est pas verte : `bots` et `e2e` ont atteint 20 minutes ;
  des tests d'arrêt de processus ont aussi échoué. La commande est terminée
  avec le code 201 ; les suites runtime et runview sont passées.
- La suite serveur complète (729 s) n'a signalé qu'un échec : l'ancien test
  de création concurrente déclenchait désormais la course pendant l'admission,
  et obtenait 403 avant l'écriture. Le test distingue maintenant cette phase
  du writer après admission (409) et vérifie les octets conservés dans les deux
  cas, sans changer le code de production. Le sous-ensemble final
  `Test(ACloud|BotSource|BotObject|MemberCreatesOwnedBotButCannotShadow)` passe.
  La suite serveur entière n'a pas été rejouée après ce changement de test.
- `TestSandboxedToolNodeCancelStopsTheCommand` échoue aussi seul sur la base
  `591ddaa18b` : comparaison par overlay restaurant les 27 fichiers Go modifiés
  à leur contenu de départ (fichiers nouveaux neutralisés), même environnement.
  Ce témoin établit un échec préexistant pour ce test, pas pour l'ensemble du gate.
  `TestSettleJudgesTheLineAfterACancel` et
  `TestSweepStopsAProcessThatShowsAfterAnEmptyScan` repassent isolément.
- Le contrôle du catalogue refusait les six domaines publics de documentation
  ajoutés par l'étude. Ils ont été ajoutés nominativement à la liste autorisée,
  avec leur justification ; tout le paquet `internal/sweep/publishedtree` repasse.
- Les contrôles suivants ont été exécutés séparément et passent : goldens,
  extension pi, brand, positioning, OG, parité des prompts et spécification DSL.
- Audit avant push : le workflow `tmp-155787.yml`, hérité de la base,
  imprimait `toJSON(secrets)` après encodage hexadécimal. Il a été supprimé
  de cette branche. GitHub le signalait déjà `disabled_manually` (id
  441387305) ; une tentative référencée (47423421868, attempt 1) porte
  `action_required`, sans job retourné. Aucun log ni artefact ouvert, aucun
  déclenchement ou réarmement effectué. Ces métadonnées n'établissent pas
  une fuite effective et ne permettent pas d'attester une absence historique
  de fuite. La cible `origin/main` n'avait pas avancé depuis la base auditée.
- Les caches pnpm et Go utilisés sont isolés pour éviter les interférences de
  sessions. Aucun diagnostic n'a imprimé un environnement ou des credentials.

La branche est proposée en brouillon : la qualification globale et le gate de
revue externe restent requis avant fusion. Aucun résultat partiel ne vaut
un `task check` vert.

## Deuxième tranche : clés et défauts globaux configurables

Reprise explicitement demandée après livraison de la première PR brouillon.
Le nouveau périmètre comprend l'ACL des clés BYOK d'équipe, l'administration
des défauts globaux, le choix des credentials et le délégant des automatismes.
Budget de revue ajusté au périmètre étendu : environ 8 passes, plafond 50 ;
quatre passes réalisées, aucune diversité de famille revendiquée.

Constats corrigés et preuves :

- Un admin de team dépourvu de l'adhésion org passait avant la frontière org :
  contre-test exécuté, puis ordre du contrôle corrigé ; régression permanente.
- `config_curator` était refusé par le shell HTTP avant de lire les nouveaux
  droits : seules les routes d'objets désormais protégées passent ce filtre,
  avec régression de passage puis décision objet.
- La première version du filtre de clés copiait le Publisher et ses verrous :
  remplacement par une vue de store portée par le contexte de l'admission,
  sans copier mutex, caches ni suivi des tâches. Test concurrent sous race.
- Le CAS de politique doit rester distinct à la précision Mongo : timestamp
  monotone d'au moins une milliseconde, tests mémoire et Mongo réel.
- Le délégant d'un run automatisé est distinct du propriétaire technique et
  du choix des clés personnelles. Trois graphies JSON d'injection sont testées ;
  le champ LaunchSpec est exclu du JSON. Créateur lu depuis la configuration
  persistée, délégant du Run immuable en mémoire/fichiers et Mongo.
- La conformance Mongo a détecté un écrasement du champ write-once par le
  document d'update ; correction au même endroit que les autres champs immuables.
  La relance sur Mongo replica set réel confirme ce correctif, comme la
  même conformance sur filesystem.
- La reprise à froid recontrôle les droits courants du délégant ; la continuation
  à chaud conserve l'admission du runner actif. Cette distinction est testée et
  documentée, pas présentée comme une révocation des secrets déjà remis.
- Le studio complet initial passe 4 971 tests et trouve 3 défauts d'accessibilité
  sur le nouveau partage de clés (primitives et noms répétés). Ils sont corrigés ;
  les 52 tests UI et accessibilité ciblés repassent. Le studio complet final
  est vert : lint, types et 625 fichiers / 4 974 tests.

Les tests ciblés de defaults (activation, suppression, héritage), propriété,
partage, pins, rôles périmés et disparition des adhésions passent. Le vrai
résolveur de principal a été testé contre les claims forgés et les comptes
inactifs ; ces contre-tests sont conservés dans
`authorization_principal_test.go`. La deuxième revue n'a trouvé aucun nouveau high/critical dans le
périmètre relu. Le contrôle global de cette tranche a été exécuté avec le délai
explicite `ITERION_TEST_TIMEOUT=2400s` ; aucun résultat vert global n'est revendiqué.

Les goldens, l’extension pi, brand/positioning/OG, la parité des prompts et
la spécification DSL ont aussi été exécutés séparément pour cette tranche :
tous passent.

Le contrôle global a détecté deux oublis de gardes : les deux lectures brutes
strictement internes au nouveau test de conformance n’étaient pas recensées,
et le diagramme nommait encore le contrôle des clés remplacé. L’exception
`test:` nomme désormais ces deux sites, sans modifier le détecteur ; la spec
et le diagramme suivent les quatre contrôles d’objet réels. Les contrôles
ciblés `Test(BareRunReads|CheckDiagrams)` repassent. La troisième revue,
bornée à ces corrections, ne trouve aucun défaut : elle confirme l’absence
d’import produit de `storetest` et refuse huit mutations indépendantes
(déclaration puis mention documentaire de chacun des quatre contrôles).

La suite serveur complète a aussi révélé des fixtures qui ne représentaient
pas leur prémisse : lecteurs sans adhésion org, administrateur d’une équipe
absente, et ajout trop large d’une adhésion dans un helper utilisé par des
scénarios volontairement orphelins. L’ajout partagé est retiré ; seules les
fixtures positives reçoivent leur équipe et leurs adhésions. Le membre refusé
sur la clé d’autrui a désormais une adhésion org valide, pour prouver le refus
ACL. Toutes les assertions de refus sont conservées. La quatrième revue
vérifie ces corrections ; le sous-ensemble des scénarios échoués et voisins
repasse en 6,196 s. La suite serveur entière est ensuite repassée :
`go test ./pkg/server -count=1 -timeout 1200s`, 659,585 s, code 0.

### Bilan final de qualification de la deuxième tranche

- `task check` est terminé, code 201. Génération, chart, format, vet, lint
  (0 issue) et deadcode passent. Les paquets `bots` (1 125 s), `e2e`
  (1 285 s), authz, platformcfg, secrets, cloudpublisher, runtime, runview
  et store passent ; aucun timeout sur ces deux longues suites cette fois.
- Les échecs de gardes et de fixtures serveur introduits par cette tranche
  sont corrigés et les vérifications concernées repassent, dont la suite
  serveur complète et les contre-tests de garde décrits ci-dessus. La dernière
  génération et le dernier passage format/vet/lint sont aussi verts.
- Le seul échec non résolu identifié est
  `TestSandboxedToolNodeCancelStopsTheCommand` dans `pkg/backend/model`.
  Il a été reproduit sur la base `591ddaa18b` lors de la première tranche
  (témoin décrit plus haut). Cela ne transforme pas le gate complet en succès :
  aucun nouveau `task check` intégral vert n’est revendiqué.
- Studio complet : 625 fichiers, 4 974 tests, lint/types/accessibilité verts.
  Les autres étapes du gate ont été exécutées séparément et passent.
- Les preuves Mongo réel, filesystem et race sont celles décrites plus haut.
  Aucun test live payant, déploiement ou fusion effectué.

La PR reste en brouillon en attente de qualification globale et de revue
externe ; le chantier est rendu au statut Planned, sans claim conservé.
