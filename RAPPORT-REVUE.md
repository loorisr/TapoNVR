# Rapport de revue de code — TapoNVR

*Revue du 11/12/2026, commit `fe1ed0f` (branche `main`).*
*Intégration des corrections : 12/12/2026 — état détaillé en §6.*

## 1. Synthèse

Le code est globalement **solide et défensif** : les timeouts sont posés partout, la concurrence est bornée (sémaphores, files, pools), les chemins de fichiers sont confinés (`pathInsideDir`), le CSRF et l'échappement JSON/HTML sont soignés. Beaucoup de bugs passés sont documentés dans les commentaires et couverts par des tests.

État après intégration (12/12/2026) :

| Vérification | Résultat |
|---|---|
| `go vet ./src/` | OK, aucun avertissement |
| `go test -race ./src/` | OK (7,9 s) |
| Couverture | 48,2 % des instructions |
| Dépendances | Go 1.27.5 ; modules, images Docker et Actions vérifiés à jour |
| CI (`docker-publish.yml`) | lance toujours `go vet` et `go test -race` |

La revue avait trouvé **3 bugs à fort impact**, tous reproduits par un test :

1. Les notifications Tapo de **fin** d'événement (`IsPeople=false`, `IsVehicle=false`, `IsPet=false`) sont traitées comme de **nouvelles détections actives**.
2. `record.retention_by_type` ne permet **pas de garder un type plus longtemps** que `retention_days`, contrairement à ce que dit la doc : ces enregistrements sont supprimés.
3. Avec un **mot de passe vide**, l'UI et l'API sont **ouvertes**, alors que `config.example.yaml` affirme que le serveur refuse de démarrer.

Suivent 11 bugs d'impact moyen ou faible, puis des améliorations de robustesse, de performance, d'exploitation et de lisibilité.

### Tableau récapitulatif

| # | Sujet | Gravité | Effort | État |
|---|---|---|---|---|
| B1 | ONVIF : `IsPeople/IsVehicle/IsPet=false` vu comme une détection active | **Haute** | Faible | ✅ |
| B2 | `retention_by_type` plus long que `retention_days` sans effet (perte de données) | **Haute** | Faible | ✅ |
| B3 | Mot de passe vide = API ouverte (la doc dit l'inverse) | **Haute** (sécurité) | Faible | ✅ |
| B4 | S3 : ligne marquée `uploaded` alors que des snapshots ont échoué | Moyenne | Faible | ✅ |
| B5 | Mode `event` : alerte, MQTT et UI retardés de `post_detection` secondes | Moyenne | Moyen | ✅ |
| B6 | Réglages de détection par caméra non persistés, d'où le piège `restart_required` | Moyenne | Moyen | ✅ |
| B7 | Anti-flood Pushover global : une alerte `motion` masque la promotion `person` ou une autre caméra | Moyenne | Faible | ✅ |
| B8 | `chmod 0750` appliqué à `data_dir` même pour `/` ou `/tmp` (on avertit mais on continue) | Moyenne | Faible | ✅ |
| B9 | Enregistrement manuel : coupure RTSP silencieuse, `.ts` orphelins à l'arrêt | Moyenne | Moyen | ✅ |
| B10 | Fichiers orphelins jamais récupérés, mais comptés dans `max_size_gb` | Faible à moyenne | Moyen | ✅ |
| B11 | Typage des topics ONVIF par sous-chaîne (`GeoLocation` donne `pet`…) | Faible | Faible | ✅ |
| B12 | `buffersStart` annonce « retrying » mais ne réessaie jamais | Faible | Faible | ✅ |
| B13 | `record.mode` non validé (une faute de frappe bascule en mode `event`) | Faible | Trivial | ✅ |
| B14 | Parsing MTAP16/24 dans l'ordre inverse | Très faible | Trivial | ✅ |

Légende : ✅ intégré · 🟡 partiel · ⬜ non intégré. Détail des changements en §6.

---

## 2. Bugs confirmés

### ✅ B1 — Les fins d'événement Tapo créent de fausses détections *(Haute)*

**Où :** `src/onvif.go:704` (`onvifEventActive`), en particulier les lignes 764 et 775.

**Problème.** Pour lire l'état d'un élément, le code cherche `state`, `active`, `motion` ou `alarm` dans le nom de l'élément `SimpleItem`. Or les caméras Tapo publient leurs détections intelligentes sous les noms `IsPeople`, `IsVehicle`, `IsPet` (et aussi `IsLineCross`, `IsBabyCry`…). Aucun de ces noms ne contient ces mots-clés. On retombe donc sur la règle de repli « topic reconnu ⇒ actif » (ligne 775), et la valeur `false` est ignorée.

**Reproduction** (test via `go test -overlay`, sans modifier le dépôt) :

```
tns1:RuleEngine/CellMotionDetector/Motion          IsMotion=false  -> type="motion" active=false   ✅
tns1:RuleEngine/PeopleDetector/People              IsPeople=false  -> type="person" active=true    ❌
tns1:RuleEngine/TPSmartEventDetector/TPSmartEvent  IsVehicle=false -> type="vehicle" active=true   ❌
tns1:RuleEngine/TPSmartEventDetector/TPSmartEvent  IsPet=false     -> type="pet" active=true       ❌
```

**Impact.**
- `setCamActive(camID, true)` est appelé à chaque **fin** d'événement. L'état « actif » reste bloqué jusqu'au prochain `IsMotion=false`. Pendant ce temps, `assembleClip` attend jusqu'à ses plafonds de sécurité (90 s, puis 120 s) et le mode snapshots continu (`count: -1`) continue de mitrailler.
- Si la fin arrive après la fenêtre de regroupement, un **nouveau groupe** est créé (clip, snapshots, YOLO, LLM).
- Si la personne est restée plus de `rearm_s` (60 s par défaut), le `IsPeople=false` réarme Pushover. On reçoit alors une **alerte « person detected » au moment où la personne part**.

**Correctif proposé.**
- Considérer comme élément d'état tout nom de la forme `Is*` (`strings.HasPrefix(lname, "is")`), en plus des mots-clés actuels.
- Plus robuste : ne lire l'état et le type que dans le bloc `<tt:Data>`, pas dans `<tt:Source>`. Aujourd'hui les jetons de source (`Rule`, `VideoSourceConfigurationToken`…) participent aussi au typage, ce qui fait par exemple qu'une règle nommée « People… » force le type `person`.
- Ajouter ces cas à `onvif` dans les tests.

### ✅ B2 — `retention_by_type` ne peut pas allonger la rétention *(Haute, perte de données)*

**Où :** `src/records.go:2848` (`pruneOnce` → `listOldDetections`) et `src/records.go:2883` (`pruneByType`).

**Problème.** La passe globale supprime **tous** les enregistrements non verrouillés plus vieux que `retention_days`, quel que soit leur type. La passe par type ne peut donc que raccourcir la rétention. Or `config.example.yaml` (lignes 61-71) et `config.go:87` disent l'inverse : « *person: 30 keeps person 30 days* », avec `retention_days: 7` dans le même fichier.

**Reproduction :** `retention_days: 7` avec `retention_by_type: {person: 30}`, et une détection `person` vieille de 10 jours. Après `pruneOnce`, la ligne est **supprimée** (fichiers et objets S3 compris). Le test existant `TestRetentionByTypeOverridesGlobal` ne couvre que le cas « plus court ».

**Correctif proposé.** Dans la passe globale, exclure les types qui ont leur propre fenêtre (`AND det_type NOT IN (…)`) et laisser `pruneByType` s'en charger, que la fenêtre soit plus courte ou plus longue. Faire de même pour les `onvif_events` si l'on veut la cohérence. Ajouter le test du cas « plus long ».

### ✅ B3 — Mot de passe vide : API ouverte, contrairement à la doc *(Haute, sécurité)*

**Où :** `src/api.go:290` (`authOK`), `src/main.go:105` et `config.example.yaml:31-35`.

**Problème.** `config.example.yaml` affirme : « *when password is empty and disabled is not true, the server refuses to start rather than silently exposing an open UI* ». Le code fait exactement l'inverse : il laisse passer toutes les requêtes et n'écrit qu'**un seul WARN** dans les logs. Le README dit aussi « Basic Auth is required on all API and web routes, unless `server.auth.disabled: true` ».

Une UI ouverte donne accès aux flux live, au PTZ, à la suppression de tous les enregistrements et aux interrupteurs.

**Correctif proposé.** Avec `password == ""` et `disabled: false`, **refuser de démarrer**, comme le promet la doc. Pour la rétrocompatibilité, on peut d'abord tolérer ce cas une version avec un message très visible. On peut aussi envisager de refuser `changeme` en dehors d'un mode « premier démarrage ».

Au passage, la doc parle d'un « *session cookie SameSite=Lax* » (`config.example.yaml:6`, `README.md:467`) alors qu'il n'y a aucun cookie, seulement du Basic auth. Il faut corriger ce passage.

### ✅ B4 — S3 : une ligne peut être marquée `uploaded` alors que des snapshots ont échoué *(Moyenne)*

**Où :** `src/records.go:2585-2615` (goroutine d'upload dans `collectDetectionWithID`), `src/records.go:1047` (`assembleClip`) et `src/records.go:2486-2490` (extras de la rafale).

**Problème.** En mode `buffer` :
- si l'upload du snapshot principal échoue, `allOK=false` n'est noté nulle part ;
- ensuite, `assembleClip` envoie le clip puis appelle `dbSetUploaded` **sans condition**.

La ligne passe alors à `uploaded=1` et `s3RetryLoop` ne la reprendra jamais : le snapshot manque définitivement côté S3. Pour les extras de la rafale, c'est pire : les échecs sont seulement logués, dans tous les modes.

**Correctif proposé.** Ne marquer `uploaded` qu'une fois tous les fichiers de la ligne confirmés. Le plus simple : `assembleClip` (et la fin de rafale) appellent `s3RetryOne(app, det)`, qui vérifie déjà l'ensemble, au lieu de `dbSetUploaded`. Sinon, ajouter une colonne `s3_failed` remise à zéro par la reprise.

### ✅ B5 — Mode `event` : notification retardée de toute la durée du clip *(Moyenne)*

**Où :** `src/records.go:2500` (appel `recordClipGo`), avant `dbInsertDetection` et avant `pushNotifyDetection` (ligne 2620).

**Problème.** En `record.mode: event`, `recordClipGo` bloque pendant `post_detection` secondes **avant** l'insertion de la ligne. Pushover, MQTT, la bannière SSE et YOLO partent donc avec ce retard (10 s par défaut, davantage si la valeur est plus grande). La goroutine occupe aussi un des 8 créneaux ONVIF de la caméra. Autres effets :
- le clip ne suit pas les extensions de groupe (durée fixe) ;
- `startedAt = now - pre_detection` est faux puisqu'il n'y a pas de pré-roll.

**Correctif proposé.**
- Insérer la ligne et notifier d'abord.
- Lancer `recordClipGo` en arrière-plan, comme `clipAssembleAsync`, avec `markClipPending` puis `dbSetClipPath` à la fin.
- Mettre `startedAt = now` en mode `event`.

### ✅ B6 — Réglages de détection par caméra perdus au redémarrage *(Moyenne)*

**Où :** `src/api_improvements.go:146-225` (`POST /api/cameras/{id}/detection`), utilisé par l'UI (`app.js:84`, `app.js:130`).

**Problème.** Les changements de `source`, `debounce_s` et `hold_s` ne vivent qu'en mémoire. Pour `source`, l'API répond `restart_required: true`. Mais un redémarrage recharge le YAML et **annule** le changement. Il ne peut donc jamais s'appliquer : c'est un piège pour l'utilisateur.

**Correctif proposé.**
- Persister ces réglages (table `camera_overrides` en SQLite) et les réappliquer au démarrage avant `rememberCamBootSources`.
- Mieux encore : démarrer et arrêter dynamiquement le lecteur RTSP et la boucle ONVIF de la caméra, ce qui supprimerait le besoin de redémarrer.

Le même problème touche les interrupteurs globaux (détection, enregistrement, S3, Pushover, YOLO, LLM). Ils reviennent à la valeur du YAML au redémarrage : un « Detection OFF » posé depuis Home Assistant est perdu après un `docker restart`.

### ✅ B7 — L'anti-flood Pushover global supprime des alertes importantes *(Moyenne)*

**Où :** `src/alerts.go:23` (`lastPushUnix` unique) et `src/alerts.go:514-545` (`pushPrepare`).

**Problème.** `min_interval_s` (30 s dans l'exemple, 60 s par défaut) est **partagé par toutes les caméras et tous les types**, et une alerte bridée est **abandonnée**, pas différée. Deux cas concrets :
- une alerte `motion` sur la caméra A part, puis la promotion `person` du **même** groupe arrive 10 s plus tard : elle est jetée ;
- une personne sur la caméra B dans les 30 à 60 s suivantes : jetée aussi.

L'alerte la plus utile est donc perdue au profit de la moins utile.

**Correctif proposé.**
- Brider par caméra et par type, ou au moins par caméra.
- Laisser passer une promotion vers un type plus spécifique (`detTypeRank` supérieur).
- Depuis l'ajout de `rearm_s`, `min_interval_s` pourrait aussi passer à 0 par défaut.

### ✅ B8 — `chmod 0750` sur un `data_dir` dangereux *(Moyenne)*

**Où :** `src/main.go:61` et `src/config.go:664-680` (`validateDataDirs`).

**Problème.** `validateDataDirs` repère `/`, `/tmp` et `/dev` comme dangereux, mais se contente d'un WARN (son commentaire dit « *rejects* »). Le démarrage applique ensuite `os.Chmod(data_dir, 0750)` sans condition. En bare-metal sous root avec `data_dir: /tmp`, le sticky bit et l'écriture pour tous disparaissent de `/tmp`, ce qui casse l'hôte. Le même `chmod` s'applique à n'importe quel répertoire partagé existant, par exemple un point de montage NAS.

**Correctif proposé.**
- Faire échouer `loadConfig` pour ces valeurs.
- N'appliquer le `chmod` que si le répertoire vient d'être créé, ou s'il appartient à l'UID courant et ne porte pas de sticky bit.

### ✅ B9 — Enregistrement manuel « toggle » fragile *(Moyenne)*

**Où :** `src/api.go:1152` (`manualRecordLoop`) et `src/main.go:208`.

**Problèmes.**
1. Si la connexion RTSP échoue au démarrage ou se coupe en cours de route, la boucle sort ou cesse d'écrire **sans que personne ne le sache**. L'UI affiche « ⏹ Stop » pendant 30 min, et l'arrêt renvoie au mieux un clip tronqué, au pire « no data recorded ».
2. L'arrêt par signal (`os.Exit(0)`) laisse le `.ts` en cours dans `data/manual/` sans ligne en base. Rien ne le nettoie ensuite, et il n'est pas compté par `max_size_gb`, qui ne parcourt que `detections/`.
3. Mineur : un bloc `if` vide reste dans le callback RTP (`api.go`, ainsi que `records.go:1300-1304`).

**Correctif proposé.**
- Ajouter une boucle de reconnexion, à la manière de `bufferRecorder`.
- Publier un état « erreur » consultable par `GET /api/cameras/record`.
- Finaliser les enregistrements manuels à l'arrêt (voir A1).
- Au démarrage, finaliser ou supprimer les `*.mp4.ts` orphelins.

### ✅ B10 — Fichiers orphelins jamais récupérés *(Faible à moyenne)*

**Où :** `src/records.go:2860` (le commentaire dit « *reclaimed next pass* »), `deleteDetectionFiles` et `recordingsSizeBytes`.

**Problème.** Toutes les purges partent des lignes de la base. Un fichier sans ligne n'est donc jamais supprimé. Cela arrive après un crash entre suppression en base et suppression du fichier, après une ligne supprimée pendant la rafale, ou avec un `.txt` de test. Pourtant ces fichiers **comptent** dans `max_size_gb`. Le disk guard peut alors répéter « still over threshold » en boucle sans rien pouvoir purger.

**Correctif proposé.** Ajouter une passe quotidienne de « réconciliation » :
- parcourir `detections/` et `manual/` ;
- supprimer tout fichier de plus de 24 h qui n'est référencé par aucune ligne (index des chemins en mémoire) ;
- corriger le commentaire.

### ✅ B11 — Typage des topics ONVIF par sous-chaîne *(Faible)*

**Où :** `src/onvif.go:671` (`onvifTopicType`).

**Problème.** `strings.Contains` sur des clés courtes produit des faux positifs, constatés par test :
- `tns1:Monitoring/GeoLocation` donne `pet` (contient « cat ») ;
- `…/Watchdog` donne `pet` (contient « dog ») ;
- `tns1:Device/BusyState` donne `vehicle` (contient « bus ») ;
- « encryption » contiendrait « cry » et donnerait `other`.

Un topic de supervision pourrait donc déclencher un enregistrement.

**Correctif proposé.** Découper le topic en segments (`/`, `:`) puis en mots (frontières CamelCase) et comparer **mot par mot**. Garder `cat`, `dog` et `bus` seulement en mot entier.

### ✅ B12 — `buffersStart` n'implémente pas le « retrying » annoncé *(Faible)*

**Où :** `src/records.go:378`.

**Problème.** Si `ensureDir(b.dir)` échoue, le log dit « *retrying* », le code attend 3 s puis passe à la caméra suivante. Cette caméra n'aura **jamais** de pré-roll avant le prochain redémarrage.

**Correctif proposé.** Déplacer la création du répertoire dans `bufferRecorder`, qui a déjà sa boucle de reconnexion, ou boucler jusqu'au succès.

### ✅ B13 — `record.mode` non validé *(Faible)*

**Où :** `src/config.go`. Seule la valeur par défaut est posée (ligne 568) ; partout ailleurs, le code teste `Mode != "buffer"`.

**Problème.** `mode: buffered` ou `mode: Buffer` bascule silencieusement en mode `event` : pas de pré-roll, et le comportement de B5 s'applique. Les clés inconnues sont rejetées, mais pas les valeurs inconnues.

**Correctif proposé.** Normaliser en minuscules, puis rejeter (ou ramener à `buffer` avec WARN) toute valeur autre que `buffer` ou `event`. On peut valider au passage `server.port` et `mqtt.port` (plage 1 à 65535).

### ✅ B14 — Paquets MTAP16/24 lus dans le mauvais ordre *(Très faible)*

**Où :** `src/detection_rtsp.go:850-864`.

**Problème.** La RFC 6184 donne l'ordre `[taille][DOND][TS offset][NAL]`. Le code lit `[taille][NAL][DOND][TS offset]`. Sans conséquence pratique, car MTAP n'est autorisé qu'en mode entrelacé et les Tapo ne l'utilisent pas.

**Correctif proposé.** Corriger l'ordre, ou supprimer ce cas avec un commentaire.

---

## 3. Améliorations recommandées

### ✅ A1 — Arrêt propre sur SIGTERM *(robustesse)*

`handleSignals` (`src/main.go:198-210`) appelle directement `os.Exit(0)`. Il n'y a ni `http.Server.Shutdown`, ni attente des assemblages de clips en cours, ni finalisation des enregistrements manuels. Un `docker compose down` ou une mise à jour en pleine détection perd le clip : la ligne reste sans vidéo.

**Proposition.** Remplacer par un contexte racine annulé au signal (`signal.NotifyContext`), puis :
1. `srv.Shutdown(ctx)` ;
2. arrêt des producteurs (ONVIF, RTSP) ;
3. `stopManualRecord` pour chaque caméra ;
4. attente bornée (environ 8 s, sous le délai de grâce Docker de 10 s) des `clipAssembleAsync` en cours ;
5. MQTT `offline`, go2rtc, fermeture de la base.

`stop_grace_period: 30s` dans `docker-compose.yml` laisserait une vraie marge.

### ✅ A2 — Logs : couleurs ANSI dans du JSON *(exploitation)*

`logIt` (`src/util.go:132`) entoure **toujours** chaque ligne JSON de séquences d'échappement ANSI. Dans `docker logs` ou Loki/Promtail, les lignes ne sont plus du JSON valide et les étapes `json` échouent.

**Proposition.** N'ajouter la couleur que si stdout est un terminal (`os.Stdout.Stat()` et `ModeCharDevice`), ou via une option `server.log_color`.

### ✅ A3 — Mots de passe caméras stockés en clair inutilement *(sécurité)*

La table `cameras` (`src/store.go:77`, `dbUpsertCam`) enregistre `rtsp_url`, `username` et `password` en clair. **Elle n'est jamais lue** nulle part dans le code. Les identifiants se retrouvent donc dans `db.sqlite` et dans toutes les sauvegardes de `data_dir` sans aucune utilité.

**Proposition.** Ne plus écrire ces colonnes (ou ne plus écrire la table du tout), puis vider les données existantes par une migration : `UPDATE cameras SET rtsp_url='', password=''`.

### ⬜ A4 — Performance de la liste des enregistrements *(UI et serveur)*

- L'UI n'utilise ni `limit`/`offset` ni `X-Total-Count`, alors que l'API les supporte (`app.js:1300`, `recQuery`). Au-delà des 500 derniers, les enregistrements ne sont accessibles qu'en filtrant par date.
- L'onglet Recordings **reconstruit tout le tableau toutes les 8 s** (`app.js:1986`).
- Côté serveur, chaque ligne de `detJSON` déclenche un `os.Stat` (`detectionClipURL`, `api.go:202`) et, pour les anciennes lignes, un `detectionSize` qui fait un `stat` sur chaque fichier. Pour 500 lignes, cela fait 500 à 2 000 appels système toutes les 8 s par onglet ouvert.

**Propositions.**
- Paginer dans l'UI (« Charger plus » ou défilement infini, avec affichage du total).
- Rafraîchir sur événement SSE plutôt que par minuterie, ou demander seulement le différentiel (`?since=<max started_at>`).
- Côté serveur, ne plus faire de `stat` par ligne : `clip_path` n'est renseigné qu'une fois le fichier écrit (et les rares cas de fichiers supprimés seraient traités par A9 / B10). Remplir `size_bytes` une fois pour toutes par une migration.

### 🟡 A5 — Mémoire de l'assemblage des clips *(RAM sur Pi)*

`transmuxTsSegmentsToMp4` (`src/records.go:1095`) charge **tout** le clip en RAM avant d'écrire, avec un plafond de 512 Mo. Avec `pinKeep` (jusqu'à environ 170 s) et 4 assemblages en parallèle, cela peut atteindre des centaines de Mo sur un Raspberry Pi.

**Propositions.**
- Écrire en MP4 fragmenté (`fmp4`) segment par segment, ou faire deux passes (index puis copie des payloads depuis les `.ts`).
- Dans `recordClipGo` (`src/records.go:1363`), le total d'octets est recalculé en parcourant **tous** les échantillons à chaque paquet, ce qui est quadratique. Un simple compteur suffit.
- Écrire les MP4 de façon atomique (fichier `.tmp` puis `os.Rename`) et vérifier l'erreur de `fout.Close()`, aujourd'hui ignorée (lignes 1239 et 1453). Un disque plein produit actuellement un MP4 tronqué considéré comme valide.

### ✅ A6 — Table `onvif_events` *(croissance)*

- Avec `retention_days: 0`, les événements bruts ne sont **jamais** purgés (`records.go:2868` n'est atteint que si la rétention est positive). En détection RTSP, un objet immobile génère un événement toutes les `debounce_s` secondes, soit environ 8 600 lignes par jour et par caméra, même avec `record.rearm_s`.
- `/api/onvif_events` est plafonné à 1 000 lignes, sans pagination.

**Proposition.** Ajouter une rétention dédiée aux événements (`server.events_retention_days`, 30 jours par défaut, active même si `retention_days: 0`) et paginer l'API.

### 🟡 A7 — Intégration Home Assistant *(fonctionnel)*

La découverte MQTT (`mqttPublishHassDiscovery`) ne publie que des interrupteurs globaux, et sans `availability_topic`, alors que `…/status` online/offline existe déjà.

**Propositions, à forte valeur pour un utilisateur HA :**
- ajouter `availability_topic` à toutes les entités ;
- un `binary_sensor` par caméra et par type (`motion`, `person`, `vehicle`, `pet`) alimenté par `camIsActive` ou les événements ;
- une entité `image` ou `camera` avec le dernier snapshot de chaque caméra ;
- un `sensor` « dernière détection » avec résumé LLM et label YOLO en attributs.

### ✅ A8 — WebRTC derrière Docker *(fonctionnel)*

La configuration go2rtc générée fixe `webrtc.listen: :8555` en dur (`src/stream.go:76`) et ne propose pas `webrtc.candidates`. En réseau Docker bridge, go2rtc annonce l'IP du conteneur (172.x), injoignable depuis le LAN. WebRTC échoue alors et `video-rtc.js` se rabat silencieusement sur MSE, avec une latence plus élevée.

**Proposition.** Ajouter `stream.webrtc_port` et `stream.webrtc_candidates` (par exemple `["192.168.1.10:8555"]`), et documenter ce point dans le README.

### ✅ A9 — Disk guard et répertoire `manual/`

`max_size_gb` ne parcourt que `data_dir/detections`. Le comportement est documenté, mais les clips manuels (jusqu'à 30 min chacun) peuvent faire dépasser largement le budget sans être comptés. Les lignes correspondantes sont bien purgées par ancienneté ; c'est seulement le calcul du budget qui les ignore.

**Proposition.** Inclure `manual/` dans `recordingsSizeBytes` et dans `pruneEmptyDirs`.

### ✅ A10 — SQLite : appliquer les pragmas à chaque connexion

`busy_timeout` et `synchronous` sont posés une seule fois par `Exec` (`src/store.go:69`). Ces pragmas ne valent que pour la connexion courante. Si `database/sql` recrée la connexion (après un `ErrBadConn`, par exemple), ils sont perdus et des `SQLITE_BUSY` peuvent réapparaître.

**Proposition.** Les passer dans le DSN de modernc : `file:db.sqlite?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)`.

### 🟡 A11 — Qualité du code et maintenabilité

- **Recherche de caméra dupliquée.** La boucle `for i := range app.cfg.Cameras { if fmt.Sprintf("cam%d", i) == id …` est copiée au moins 8 fois dans `api.go` et `api_improvements.go`, alors que `cameraByID` existe déjà dans `records.go`. Il suffit de l'utiliser partout.
- **Branches mortes.**
  - `handleDetections` : les deux branches de `if label != "" || hasVision` (`api.go:1453`) appellent la même fonction avec les mêmes paramètres.
  - `csrfOK` : les deux derniers `if` renvoient `true`, exactement comme le `return true` final.
  - Il reste des blocs `if` vides dans les callbacks RTP.
  - `resolveGo2rtc` contient `if strings.Contains(bin, "/") { return bin }; return bin`.
- **Construction JSON à la main.** Elle est omniprésente (`detJSON`, `handleSystemStatus`…) : correcte grâce à `jsonString`, mais verbeuse et fragile. Introduire progressivement des structs avec `encoding/json` pour les nouvelles routes réduirait les risques.
- **Routage.** Le routeur est une longue chaîne de `HasPrefix`/`HasSuffix`. Go 1.22+ accepte des motifs (`mux.HandleFunc("DELETE /api/detections/{id}", …)`), ce qui supprimerait le découpage manuel avec `strings.Split` et les vérifications « bad path ».
- **Fichiers trop gros.** `records.go` (3 100 lignes) et `api.go` (2 900 lignes) gagneraient à être découpés : `buffer.go`, `clip.go`, `snapshot.go`, `prune.go`, `manual.go`, `api_media.go`, `api_status.go`.
- **Couverture (48 %).** Les chemins critiques non testés sont `onvifEventActive` avec les éléments `Is*`, la purge par type plus longue, et le marquage S3 en mode `buffer`.

### 🟡 A12 — Petits points

- **`/api/system/status`.** À chaque appel (toutes les 5 s quand l'onglet est ouvert), le serveur lance plusieurs `COUNT(*)` et `AVG` sur des colonnes sans index (`vision_count>0`, `onvif_events`). Un cache de 10 à 30 s, comme pour les sondes réseau, suffirait.
- **YOLO sur placeholder.** `queueVisionForDetection` envoie aussi à YOLO l'image « NO SIGNAL » quand toutes les sources ont échoué, ce qui gaspille un appel.
- **`serveStatic`.** Le type MIME par défaut est `text/html` pour toute extension inconnue (`.ico`, `.webmanifest`, `.woff2`). `mime.TypeByExtension` serait plus juste.
- **Arguments CLI.** `--config=path` n'est pas accepté, seul `--config path` fonctionne. Le paquet `flag` gérerait les deux et ajouterait `--version`.
- **`buffersStart`.** Le chemin `/dev/shm/taponvr/buffer` est commun à toutes les instances, et `os.RemoveAll` au démarrage effacerait le buffer d'une seconde instance sur le même hôte. Inclure le port ou un hash de `data_dir` dans le chemin éviterait ce cas.

---

## 4. Pistes vérifiées et écartées

Pour éviter de faux positifs, ces hypothèses ont été testées et **ne sont pas** des bugs :

- **`ReadTimeout: 60s` du serveur HTTP qui couperait SSE ou WebSocket.** Testé avec Go 1.27.4 : le contexte SSE n'est pas annulé et la connexion WebSocket détournée par le reverse proxy survit au-delà du délai.
- **Conservation des NALU RTP après le callback** (`recordClipGo`, `tsSegmentWriter.sps`). gortsplib v5 alloue un nouveau `Payload` par trame entrelacée (`pkg/base/interleaved_frame.go:40`) ; les garder est sûr.
- **Ordre des `defer` dans `manualRecordLoop`.** Le writer est fermé avant le client RTSP, mais `tsSegmentWriter` est protégé par un mutex et ignore les écritures après `close()`. Pas de course.

---

## 5. Plan d'action suggéré

> **État au 12/12/2026 :** ce plan a été exécuté pour l'essentiel. Voir §6 pour le détail et les points restants.

1. **Immédiat** (correctifs courts, fort impact) : B1, B2, B3, puis B13. Ajouter un test de non-régression pour chacun.
2. **Court terme :** B4, B7, B8, A2, A3.
3. **Moyen terme :** B5, B6 (persistance des réglages), B9 avec A1 (arrêt propre), B10 (réconciliation des fichiers).
4. **Évolutions :** A4 (pagination et performance UI), A5 (transmux en flux), A7 (entités HA), A8 (WebRTC dans Docker), A11 (découpage et routage Go 1.22).

---

## 6. Intégration des corrections (12/12/2026)

Tous les bugs confirmés **B1 à B14** sont corrigés. Des tests de non-régression ont été ajoutés dans `src/review_report_test.go` (ONVIF, rétention longue, auth, S3, persistance, Pushover, orphelins, rétention des événements, WebRTC, nettoyage manuel) et le test MTAP16 existant a été mis à jour.

### 6.1 Bugs B1–B14

| # | État | Intégration |
|---|---|---|
| B1 | ✅ | `onvifEventActive` ne lit plus que `<tt:Data>` et reconnaît tout état `Is*` (`IsPeople`, `IsVehicle`, `IsPet`…) ; les items de `<tt:Source>` ne typent plus l'événement. Tests : fins d'événement, source ignorée. |
| B2 | ✅ | La passe globale utilise `listOldDetectionsExcluding` : les types présents dans `retention_by_type` ne sont plus supprimés par `retention_days`. `pruneByType` applique la fenêtre courte **ou longue**. Test 7 j global + person 30 j. |
| B3 | ✅ | `loadConfig` refuse `password: ""` sans `server.auth.disabled: true`. Les commentaires, `config.example.yaml` et le README ne parlent plus d'un cookie de session inexistant. |
| B4 | ✅ | `assembleClip` et la fin de rafale appellent `s3RetryOne` (snapshot + extras + clip) au lieu de `dbSetUploaded` ; `dbResetUploaded` remet la ligne en attente sur échec. Plus de ligne marquée « uploaded » avec un fichier manquant. |
| B5 | ✅ | La ligne est insérée et les notifications (Pushover/MQTT/SSE/YOLO) partent avant l'enregistrement. `recordEventClipAsync` capture le clip en arrière-plan (`clip_pending`, `dbSetClipPath`, taille, republication MQTT, S3) et `startedAt=now` en mode event. Limite connue : la durée du clip reste `post_detection` fixe, elle ne suit pas les extensions de groupe. |
| B6 | ✅ | Tables `camera_overrides` et `runtime_state` ; `applyStoredCameraOverrides` s'exécute avant `rememberCamBootSources` ; les interrupteurs globaux (détection, enregistrement, S3, snapshots, Pushover, vision, LLM) survivent au redémarrage. Le démarrage/arrêt dynamique des lecteurs n'a pas été fait : un changement de `source` affiche encore `restart_required`, mais le réglage est désormais conservé et appliqué au redémarrage. |
| B7 | ✅ | `pushLastByKey` (caméra + type) remplace le throttle global. Une promotion `person` n'est plus jetée à cause d'une alerte `motion`, et une caméra ne bloque plus les autres. |
| B8 | ✅ | `validateDataDirs` renvoie une erreur pour `/`, `/tmp` et `/dev` ; le `chmod 0750` n'est appliqué qu'à un répertoire créé par l'app ou appartenant à l'UID courant sans sticky bit. |
| B9 | ✅ | `manualRecordOnce` reconnecte le RTSP et réouvre le TS en append ; l'état d'erreur est exposé par `GET /api/cameras/record` et affiché en ⚠ dans l'UI ; `stopAllManualRecords` finalise les enregistrements au SIGTERM ; les `.mp4.ts` orphelins sont supprimés au démarrage. |
| B10 | ✅ | `reconcileOrphans` (boot + passe quotidienne) supprime les fichiers non référencés de plus de 24 h sous `detections/` et `manual/` ; `recordingsSizeBytes` inclut `manual/`. |
| B11 | ✅ | Topic découpé en mots (séparateurs + frontières CamelCase) et paires de mots ; plus de `Contains` sur `cat`/`dog`/`bus`/`cry`. |
| B12 | ✅ | `ensureDir` est déplacé dans `bufferRecorder`, qui boucle jusqu'au succès au lieu d'abandonner la caméra. |
| B13 | ✅ | `record.mode` est normalisé et validé (`buffer`/`event`, faute de frappe → `buffer` avec WARN) ; `server.port` et `mqtt.port` sont validés. |
| B14 | ✅ | MTAP16/24 lit `[taille][DON][TS offset][NAL]` (RFC 6184) ; le test MTAP16 a été corrigé en conséquence. |

### 6.2 Améliorations A1–A12

| # | État | Intégration / reste à faire |
|---|---|---|
| A1 | ✅ | `signal.NotifyContext`, `srv.Shutdown` borné à 8 s, finalisation des enregistrements manuels, attente bornée des assemblages de clips, MQTT `offline`, arrêt go2rtc et fermeture SQLite ; `stop_grace_period: 30s` dans Compose. |
| A2 | ✅ | Couleurs ANSI uniquement si stdout est un terminal et si `NO_COLOR` est absent. |
| A3 | ✅ | `dbUpsertCam` n'écrit plus `rtsp_url`, `username` ni `password` ; migration de purge des anciennes valeurs. |
| A4 | ⬜ | Non intégré : pagination/chargement incrémental dans l'UI, rafraîchissement SSE ou différentiel, et suppression des `stat` par ligne côté serveur. |
| A5 | 🟡 | Écriture MP4 atomique (`.tmp` + `os.Rename`, erreur de `Close` vérifiée) et compteur d'octets linéaire dans `recordClipGo`. Le transmux fMP4 en flux n'a pas été fait : le plafond RAM de 512 Mo reste. |
| A6 | ✅ | `server.events_retention_days` (30 j par défaut, `0` = infini), purge indépendante de `retention_days`, pagination `limit`/`offset` de `/api/onvif_events`. |
| A7 | 🟡 | `availability_topic` ajouté aux entités MQTT Home Assistant. Les binary_sensors par caméra/type, l'entité image/caméra et le sensor « dernière détection » restent à faire. |
| A8 | ✅ | `stream.webrtc_port` et `stream.webrtc_candidates` sont générés dans la configuration go2rtc ; `config.example.yaml` et README documentés. |
| A9 | ✅ | `manual/` est inclus dans `recordingsSizeBytes`, le disk guard et `pruneEmptyDirs`. |
| A10 | ✅ | `busy_timeout`, `journal_mode=WAL` et `synchronous=NORMAL` sont passés dans le DSN SQLite, donc appliqués à chaque connexion. |
| A11 | 🟡 | `cameraByID` utilisé dans les routes caméra ; branches mortes supprimées (détections, CSRF, callbacks RTP, `resolveGo2rtc`). Le découpage de `records.go`/`api.go`, le routage Go 1.22 et la conversion massive à `encoding/json` restent à faire. |
| A12 | 🟡 | `mime.TypeByExtension`, arguments `--config=path`/`--version`, chemin de buffer tmpfs unique (port + hash de `data_dir`) et YOLO non lancé sur l'image placeholder. Le cache de `/api/system/status` reste à faire. |

### 6.3 Dépendances

- Go : directive `1.27.0` → **`1.27.5`**.
- Modules Go : `mp4ff` 0.65.0, `go-mp4` 1.8.0, `go-strftime` 1.2.1, `pion/rtcp` 1.2.21, `pion/transport/v5` 5.1.7, `xxh3` 1.2.0, `x/crypto` 0.61.0, `x/net` 0.65.0, `x/sys` 0.51.0, `x/text` 0.45.0, `modernc/libc` 1.83.1, `modernc/memory` 1.13.2. Les dépendances directes étaient déjà aux dernières versions.
- Docker/CI vérifiés avec `scripts/update-deps.sh` : `golang:1-alpine` (Go 1.27.5), `alpine:3.25`, syntaxe Dockerfile 1.29, go2rtc v1.10.0, `distroless/static:nonroot`, Actions checkout v7 / setup-go v7 / build-push v7 / login v4 / metadata v6 / setup-buildx v4.

### 6.4 Validation et reste à faire

| Vérification | Résultat |
|---|---|
| `go build ./src` | OK |
| `go vet ./src/` | OK |
| `go test -race ./src/` | OK (7,9 s) |
| Couverture | 48,2 % |
| `scripts/update-deps.sh` | OK |

Le reste est non bloquant : A4 (pagination/performance UI), A5 (transmux fMP4), A7 (entités HA détaillées), A11 (découpage des gros fichiers, routage Go 1.22) et A12 (cache des statistiques). Le mode `event` conserve également un clip de durée fixe `post_detection`.

### 6.5 Contre-revue de l'intégration

Une relecture des corrections a trouvé puis corrigé ces défauts :

| Sujet | Défaut de l'intégration | Correction |
|---|---|---|
| B14 MTAP | Le DONB de 16 bits de l'en-tête MTAP (RFC 6184 §5.7.2) était ignoré, donc les unités restaient mal lues. | Lecture des unités à partir de l'octet 3 ; test MTAP16 avec un vrai DONB. |
| B6 interrupteurs | La valeur en base l'emportait toujours : modifier `config.yaml` puis redémarrer n'avait plus d'effet, et `vision`/`llm` pouvaient se rallumer avec `enabled: false`. | La valeur YAML de référence est enregistrée avec la valeur d'exécution. Un YAML modifié depuis l'emporte, et un interrupteur principal à `false` force l'arrêt. |
| B6 caméras | Les overrides étaient indexés par `camN` : un YAML réordonné ou modifié les appliquait à la mauvaise caméra, ou les gardait pour toujours. | Une signature YAML (nom, source, debounce, hold) est stockée ; l'override est ignoré si elle a changé. |
| B10 orphelins | Les chemins étaient comparés en entier : un `data_dir` écrit autrement (`./data` ou `/app/data`) aurait supprimé toute l'archive au bout de 24 h. | Comparaison sur le chemin relatif à `data_dir`. Aucune suppression si aucun chemin de la base ne correspond au disque. |
| B4/B5 S3 | En mode `event`, la ligne était toujours remise à `uploaded=0`. La rafale de snapshots renvoyait aussi le clip complet. | Le clip est envoyé seulement par son producteur ; la rafale n'envoie que ses snapshots. |
| B1 ONVIF | Avec `{IsPeople=false, IsVehicle=true}`, l'événement était lu « inactif / person ». Le typage par mot entier perdait aussi les pluriels (`Animals`, `Vehicles`…). | Un item `true` décide l'état et le type ; les pluriels sont ajoutés. |

Ces cas sont couverts par de nouveaux tests dans `src/review_report_test.go`.
