# Droits fins : preuves de la première verticale (#4156)

Branche `codex/fine-grained-authz`, worktree isolé. Le contrat et les limites
sont dans [l'étude](../cloud-authorization.md). Aucun déploiement effectué.

## Revue locale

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

## Qualification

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
