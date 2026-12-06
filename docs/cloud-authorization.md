# Droits fins sur iterion.cloud : modèle, étude et implémentation

Étude du 6 décembre 2026, [chantier #4156](https://github.com/SocialGouv/iterion/issues/4156).
Périmètre demandé : rôles par défaut cohérents, propriété des objets, droits
accordés par leur propriétaire à une personne ou à un rôle, puis extension aux
bots, dépôts, exécutions et clés. Cette page distingue la cible de la tranche
implémentée ; elle ne décrit pas un déploiement effectué.

## Le contrat lisible

**Droits effectifs = défauts du rôle + propriété + partages explicites**, à
l'intérieur des frontières d'identité, d'organisation, d'équipe et du credential.
Une autorisation sur un objet n'est jamais une adhésion à son équipe.

- Le **créateur** est une provenance immuable ; le **propriétaire** est une
  responsabilité transférable. Un transfert ne réécrit pas le créateur.
- Les **rôles** donnent des droits de base simples. Une action est nommée par
  son effet (`bot.update`), jamais par le nom d'un écran ou un seuil de rôle.
- Un **partage** ajoute des actions sur un objet précis à un utilisateur ou à
  un rôle de l'équipe. Un partage au rôle `viewer` vise ce rôle exactement,
  sans implicite de hiérarchie. Les administrateurs ont leur autorité propre.
- Les droits sont évalués à partir de la base courante. Le JWT authentifie ;
  il n'est pas une copie durable des partages.
- Une permission inconnue, un tenant différent ou une lecture d'autorité qui
  échoue ne donne aucun droit. Les restrictions de credential et les
  frontières de tenant précèdent les partages.

Une révocation empêche les requêtes suivantes après lecture de l'état courant.
Elle ne peut retirer des octets déjà remis ni annuler rétroactivement une
opération déjà admise. Une garantie plus forte requiert un protocole de fencing
sur l'opération entière ; ne pas appeler une simple lecture préalable
« révocation instantanée ».

## Défauts fournis pour les bots

Une définition partagée (`pkg/authz.BotPolicy`) porte la matrice. L'API de
partage la renvoie, et l'UI utilise son catalogue d'actions délégables.

| Situation | Métadonnées bot | Exécuter | Créer | Lire le programme | Modifier / supprimer | Partager / transférer |
|---|---|---|---|---|---|---|
| viewer | oui | non | non | sur partage | sur partage | non |
| member | oui | oui¹ | oui² | sur partage | sur partage | non |
| config_editor | oui | selon gate existant¹ | oui | sur ses objets / partage | sur ses objets / partage | sur ses objets |
| config_curator | aucun droit bot par défaut | non | non | sur partage explicite | sur partage explicite | sur ses objets |
| propriétaire encore membre | oui | selon gate existant¹ | selon rôle | oui | oui | oui |
| admin/owner de l'équipe, admin de l'org, super-admin | oui | selon admission¹ | oui | oui | oui | oui |

¹ Le launch gate existant reste l'autorité d'exécution : rang, budgets,
suspension et financement. Cette tranche ne permet pas de contourner ce gate
par une ACL. Les quotas sont une condition d'exécution, pas un rôle.

² Un membre ne peut créer un nom qui résout déjà vers un bot du catalogue ou
un override de plateforme : sinon il remplacerait le programme des
planifications existantes. La résolution canonique vérifie aussi les alias.
Un administrateur ou le rôle d'auteur `config_editor` conserve l'autorité
existante de créer un override d'équipe.

`bot.update` inclut la lecture du programme et des métadonnées ; `bot.delete`
inclut les métadonnées. `bot.share` reste au propriétaire et aux administrateurs,
non délégable dans cette tranche. On retire un partage pour le révoquer. Il n'y
a pas de refus individuel qui annulerait un droit de rôle : cela évite une
matrice illisible de priorité entre allow et deny. Les plafonds de sécurité
restent des frontières distinctes et ne sont pas annulables par le propriétaire.

Les défauts fournis par le code sont maintenant modifiables à chaud dans
**Administration → Droits par défaut**, pour `viewer`, `member`,
`config_editor` et `config_curator`. Les rôles administratifs restent une
voie de récupération protégée. Les rôles nommés personnalisés et les groupes
réutilisables restent des extensions futures.

## Ce qui existe et ce qui change

Avant cette tranche : `canEditBots` accordait l'édition de toute une équipe à
un admin ou `config_editor`, sans propriétaire par bot. `BotSource` possédait
déjà `CreatedBy`, un UUID, une version CAS, et un historique. Les sources sont
persistées dans Mongo ; le store mémoire sert les tests et le mode local.

La première verticale ajoute une propriété et des partages sur les **bots
créés dans le store d'équipe**. Elle n'ajoute pas une ACL au code du catalogue
baked, à un fichier du checkout, ni aux overrides globaux de plateforme.

- Création : le serveur fournit le créateur, le store en fait le propriétaire.
  Un champ propriétaire fourni dans un import de contenu ne peut le remplacer.
- Modification et restauration de contenu : les droits courants sont préservés.
  Une ancienne snapshot n'est jamais une preuve d'autorité actuelle.
- Partage ou transfert : écriture séparée, avec UUID et version obligatoires.
  La version du même objet avance ; un éditeur qui présentait l'ancien état
  reçoit un conflit, y compris si seul l'accès a changé.
- Suppression/recréation : nouvel UUID, nouveaux droits. Un slug n'est pas une
  identité d'autorisation.
- Départ de l'équipe : propriété et partage ne donnent plus accès. Dans cette
  tranche, les relations restent enregistrées et se réactivent si le même
  compte est réadmis. Un administrateur peut transférer l'objet ou enlever le
  partage pour rendre cette révocation durable ; l'UI montre l'ancien membre.
- Anciens bots sans propriétaire : leur ancien accès `config_editor` est
  conservé jusqu'à attribution explicite par un administrateur. Les nouveaux
  objets ne bénéficient pas de ce bypass. Aucun créateur historique n'est
  promu silencieusement propriétaire lors d'un simple chargement.

L'API `GET|PUT /api/teams/{id}/bot-sources/{slug}/access` est réservée au
propriétaire ou à l'administrateur. Le PUT présente `{id, version, access}`,
avec `access: {owner_id, grants: [{user_id | role, actions}]}`. Le propriétaire
et les bénéficiaires individuels doivent appartenir à l'équipe. L'API ne
modifie aucune adhésion ni aucun rôle. Une écriture est auditée avec l'UUID,
la version, le propriétaire et le nombre de partages, sans contenu de bot.

Dans le studio : page d'un bot d'équipe → **Propriété et partage du bot**.
Un conflit se résout en rechargeant et en réexaminant les droits, jamais par
une relance automatique qui écraserait une révocation concurrente.

## Patterns et outils étudiés

| Approche | Intérêt pour iterion | Limite à prendre en charge |
|---|---|---|
| RBAC : permissions regroupées en rôles | Défauts compréhensibles, administration d'équipe | Multiplier les rôles pour chaque objet produit une explosion combinatoire |
| ACL/ReBAC : propriétaire, membre, éditeur d'un objet | Propriété, partage utilisateur/groupe, hiérarchie org/team/objet | Cycle de vie des relations, listes autorisées et synchronisation avec les objets |
| ABAC : attributs du sujet, objet et contexte | Expiration, environnement, classe de données, condition d'approbation | Attributs fiables, erreurs explicables, coût des requêtes/listes |
| Capabilities atténuées | PAT, lien de partage, action déléguée à un bot | Portée, durée, audience et révocation ; le jeton ne dépasse pas son délégant |

Ces approches se combinent : RBAC pour les défauts, relations pour l'ownership
et les partages, attributs pour les contraintes. Aucun outil ne décide à notre
place si « utiliser une clé » autorise à la partager ou si quitter une équipe
supprime définitivement une relation de propriété.

| Outil | Apport vérifié | Arbitrage pour iterion |
|---|---|---|
| OpenFGA | Modèles de relations et rôles personnalisés ; choix de cohérence des requêtes | Bon candidat si les relations, groupes et partages transverses deviennent centraux ; gérer une projection cohérente depuis Mongo et le service supplémentaire. [Rôles](https://openfga.dev/docs/modeling/custom-roles), [cohérence](https://openfga.dev/docs/interacting/consistency) |
| SpiceDB | Graphe de permissions, snapshots et ZedTokens pour borner la fraîcheur d'une vérification | Candidat si le contrat exige une révision d'autorisation transportable ; il faut propager les tokens et traiter les doubles écritures. [Cohérence](https://authzed.com/docs/spicedb/concepts/consistency) |
| Cerbos | Règles par ressource, rôles dérivés à partir d'attributs et API de décision | Intéressant pour des politiques de contexte ; l'application reste responsable des faits et de leur fraîcheur. [Rôles dérivés](https://docs.cerbos.dev/cerbos/latest/policies/derived_roles.html), [API](https://docs.cerbos.dev/cerbos/latest/api/index.html) |
| Cedar | Langage spécialisé d'autorisation, deny implicite et forbid prioritaire | Intéressant pour des règles typées plus riches ; ne fournit pas à lui seul le stockage des objets, le cycle de vie ou le filtrage des listes. [Sémantique](https://docs.cedarpolicy.com/policies/syntax-policy.html) |
| OPA/Rego | Moteur général de politiques ; évaluation partielle pour produire des filtres | Pertinent si iterion unifie déjà plusieurs domaines de policy ; plus de langage et d'intégration pour une ACL additive simple. [Filtrage](https://www.openpolicyagent.org/docs/filtering) |
| Casbin | Bibliothèque d'autorisation Go et modèles RBAC/ABAC ; watchers pour synchroniser des enforcers | Intégration embarquée possible ; persistance, invalidation entre replicas et règles de délégation restent à définir. [Modèles](https://casbin.apache.org/docs/overview/), [watchers](https://casbin.apache.org/docs/watchers/) |

**Choix de cette tranche :** un évaluateur embarqué étroit, sans langage de
policy arbitraire, et les relations sur la même ligne Mongo que l'objet. La
mutation des droits et le contenu partagent ainsi une version ; pas de double
source de vérité ni de nouveau service à opérer pour cette première verticale.
`authz.Policy` reçoit les définitions de la famille de ressources : ajouter une
famille ne nécessite pas un switch de types dans l'évaluateur. Ce choix n'est
pas une décision de réimplémenter Zanzibar. Un graphe transitif, des groupes
imbriqués ou du partage inter-tenant imposeront un nouvel arbitrage outillé,
avec OpenFGA et SpiceDB en tête de la comparaison relationnelle.

## Deuxième tranche : clés et défauts administrables

Les **clés BYOK partagées d'équipe** utilisent le même modèle de propriété et
partage que les bots. Le créateur devient propriétaire ; une écriture du
contenu ou une rotation ne modifie pas cette relation. Les anciennes clés sans
propriétaire sont attribuables explicitement par un administrateur.

| Action | Défauts fournis | Propriétaire | Partage possible |
|---|---|---|---|
| `key.read` — métadonnées | viewer, member, config_editor | oui | oui |
| `key.create` | member, config_editor | sans objet | non |
| `key.use` | member | oui | oui |
| `key.update` — métadonnées et renouvellement | aucun | oui | oui |
| `key.delete` | aucun | oui | oui |
| `key.share` — partage et transfert | aucun | oui | non |

Aucune action `reveal` n'existe. Lire les métadonnées, utiliser, renouveler et
partager une clé ne rend jamais sa valeur ni son contenu chiffré par l'API.
Les clés personnelles, d'organisation et de plateforme conservent leurs
frontières propres ; on ne les transforme pas en clés d'équipe par un partage.
La désignation d'une clé par défaut pour l'équipe reste administrative, car
elle change le choix des runs et les défauts des autres clés.

`GET|PUT /api/teams/{id}/api-keys/{key_id}/access` expose le partage aux
propriétaires et administrateurs. Le PUT porte l'UUID et la version d'accès
lus, avec `{owner_id, grants}` ; une écriture périmée reçoit 409. Les mutations
et suppressions de clés vérifient également la version des droits admis.
Le studio propose **Access** sur les clés que l'utilisateur peut
administrer et projette les capacités par clé depuis le serveur.

Le contrôle `key.use` filtre les candidats avant leur sélection et leur
scellement pour un lancement ou une reprise à froid, y compris les clés imposées et
la restauration d'un candidat après refus de capacité. Les restrictions de bot,
de dépôt, de tenant et de financement continuent à s'appliquer. Les pools ne
peuvent pas présenter une clé ordinaire d'équipe comme un prêt personnel ou
un prêt de la plateforme. Une révocation ne détruit pas les bundles déjà scellés
pour un run en cours : le contrôle est celui d’une nouvelle admission/reprise à froid.
Une continuation à chaud réutilise le runner déjà financé et son bundle ; elle
ne constitue pas une nouvelle admission des clés et ne revalide pas cette ACL.

Les automatismes portent un délégant interne issu du `CreatedBy` de leur
configuration persistée. Cette identité sert uniquement au contrôle des clés
d'équipe, avec son compte et ses adhésions courants ; le propriétaire technique
du run et le choix des clés personnelles ne changent pas. Une ancienne
configuration sans délégant valide doit être recréée par un administrateur, pas
promue implicitement. Les lanes générées sans auteur humain restent refusées
pour les clés d’équipe ; les autres frontières de financement restent distinctes.
Les anciens runs automatiques sans délégant persistant n’en acquièrent pas lors
d’une reprise.

La famille Mongo `platform_settings/authorization` porte les défauts globaux.
`GET|PUT /api/admin/settings/authorization` est réservé au super-admin. Le PUT
remplace `overrides` sous contrôle `expected_updated_at`, sans retry automatique.
Le document distingue : rôle absent = hériter ; liste vide = aucun droit de rôle ;
liste renseignée = remplacer les défauts de ce rôle sur les familles gérées.
Cela ne retire jamais un droit de propriétaire ou un partage individuel.
Les implications de lecture sont les mêmes pour rôles et partages.

Les rôles configurables changent les actions de bots et de clés effectivement
raccordées. `bot.run` reste régi par son admission existante et n'est pas proposé
comme réglage ; `bot.share` et `key.share` restent au propriétaire et aux
administrateurs. Un override explicite de `config_editor` met fin au bypass
historique d'édition des bots sans propriétaire pour ce rôle. Les rôles hors
hiérarchie atteignent les API d'objets protégées mais gardent leur shell studio
spécialisé.

Chaque décision relit la politique, sans cache de succès périmé ; erreur de
lecture ou politique invalide = refus. Le stockage mémoire détache les maps et
slices. La version CAS avance au moins d'une milliseconde entre écritures,
y compris sur Mongo qui stocke les dates à cette précision.

## Extension du système

1. **Rôles réutilisables et gouvernance de politique.** Catalogue
   d'actions versionné, presets lisibles, overrides explicites validés et
   simulables ; zéro permission implicite lors de l'ajout d'une action.
   Un rôle ne peut déléguer des droits qu'il ne possède pas, sauf autorité
   d'administration explicitement définie. La politique globale est en DB ;
   étendre l’explication de décision, pas une seconde matrice dans le client.
2. **Autres clés et secrets.** Étendre la séparation `metadata.read`, `use`, `rotate`, `delete`,
   `share` et le transfert. Aucun `reveal` par défaut, même pour l'usage.
   Le financement, les ceilings du prêteur et les destinations autorisées
   restent des contraintes intersectées. Vérifier à la sélection/scellement
   de la clé, sur les tâches programmées et les reprises, pas seulement au
   CRUD. Garder la distinction entre clé personnelle, d'équipe, d'org et de
   plateforme. L'édition d'un bot financé peut modifier le programme qui
   reçoit la clé : cela exige une politique de code approuvé ou de capacités
   d'exécution, pas une promesse que l'ACL d'édition résout cette question.
3. **Runs, dépôts, approbations et acteurs techniques.** Actions distinctes
   pour consulter, lire logs/artifacts, lancer, arrêter, approuver et administrer.
   Contrôle des listes avant pagination, des recherches et exports, des WS/SSE
   à leur ouverture et à leur revalidation, et expiration des URLs signées.
   Ne pas confondre le propriétaire du bot avec celui de chaque run.
4. **Délégation robuste.** Récupération des objets orphelins, choix explicite
   de reprise de droits après réadmission, groupes, expiration et plafonds
   d'organisation. Ajouter les conditions seulement avec leurs faits fiables,
   leur équivalent Mongo/mémoire et les scénarios d'erreur.

La restriction de lecture du programme concerne les sources d'auteur. Les
surfaces de runs conservent leurs contrôles existants et peuvent exposer le
programme exécuté, les prompts rendus et les sorties aux lecteurs du run.
Cette tranche ne promet donc pas la confidentialité du programme après exécution.

Les clés BYOK d’équipe et les défauts globaux sont raccordés. Le lancement, les
secrets génériques et la gouvernance gardent aussi leurs contrôles existants.
Il reste à migrer les autres familles et les politiques de code approuvé
pour revendiquer un système de droits fins complet sur tout iterion.cloud.

## Qualification et rollout

Tester matrice, tenant/pin, révocation, délégation non transitive, conflits et
suppression/recréation sur mémoire **et Mongo réel**. Tester l'accès direct,
les imports, l'assistant, les dépendances et la projection UI ; les tests du
seul évaluateur ne prouvent pas le raccordement des routes.

Toutes les replicas du serveur doivent connaître l'ownership avant de confier
à des auteurs des objets supposés isolés : une ancienne replica donne encore
l'ancien droit global `config_editor`. Ne pas activer ce contrat pendant un
rollout mixte, ni revenir à un ancien serveur sans assumer cette perte
d'isolation. Le bilan de qualification du ticket distingue tests exécutés,
revue locale, gate global et absence de déploiement.

Les preuves et limites de qualification sont consignées dans le
[bilan de cette tranche](reviews/fine-grained-authz-4156.md).
