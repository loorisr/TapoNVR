# Rapport de revue de code n° 2 — TapoNVR

*Revue du 23/12/2026, commit `2f75449`. Elle complète `RAPPORT-REVUE.md` et ne reprend pas ce qui y figure déjà.*

## 1. Synthèse

Le projet est en bon état : la compilation, `go vet ./src` et `go test -race ./src` passent. Cette revue relève **10 problèmes nouveaux** et quelques améliorations légères. **Tous sont corrigés depuis le 24/12/2026** (tests dans `src/review2_fixes_test.go` et `src/rtsp_server_test.go` ; C7 a été vérifié dans un navigateur). Les descriptions ci-dessous parlent du code d'avant ces corrections.

« Reproduit » signifie qu'un test, écrit hors du dépôt, a montré le problème. Aucun essai n'a été fait avec une vraie caméra.

| # | Sujet | Gravité | Vérification | État |
|---|---|---|---|---|
| C1 | Les longs enregistrements manuels perdent leur fin | Haute | Reproduit | ✅ |
| C2 | La purge ne suit pas au-delà de 500 détections par jour | Haute | Reproduit | ✅ |
| C3 | L'envoi vers MinIO échoue avec la configuration par défaut | Haute (MinIO) | Lecture du code de MinIO, puis essai réel | ✅ |
| C4 | La détection par PullPoint s'arrête sans prévenir | Haute (PullPoint) | Reproduit en partie | ✅ |
| C5 | Les messages ONVIF groupés sont mélangés | Moyenne | Reproduit | ✅ |
| C6 | YOLO et LLM restent éteints après réactivation | Moyenne | Reproduit (YOLO) | ✅ |
| C7 | Le PTZ ne marche pas en appui long sur mobile | Moyenne | Reproduit | ✅ |
| C8 | L'arrêt prend 8 s si un onglet de l'interface est ouvert | Moyenne | Reproduit | ✅ |
| C9 | La limite d'essais de mot de passe ne bloque pas une attaque | Moyenne | Reproduit | ✅ |
| C10 | Les alertes Pushover ont 6 s de retard si YOLO est en panne | Moyenne | Reproduit | ✅ |

## 2. Priorité haute

### C1 — Les longs enregistrements manuels perdent leur fin

**Où :** `src/records.go:1285` (`transmuxTsSegmentsToMp4`), `src/api.go:1147` (`stopManualRecord`).

**Problème.** La conversion en MP4 garde les images en RAM et ignore tout ce qui dépasse 512 Mo. Elle ne renvoie pas d'erreur : `stopManualRecord` supprime alors le fichier TS d'origine. La fin de la vidéo est perdue, alors qu'un enregistrement manuel peut durer 30 min.

**Constat.** Fichier de 900 Mo, soit 30 min à 4 Mb/s : 1073 images gardées sur 1800, soit environ 18 min.

**Correction.** Écrire les données dans un fichier temporaire au fil de la lecture, puis les relire image par image à l'écriture du MP4 (`GetPayload` est appelé pour chaque image). Cela règle aussi le point A5 (RAM). Au minimum : garder le `.ts` quand la conversion est tronquée.

### C2 — La purge ne suit pas au-delà de 500 détections par jour

**Où :** `src/records.go:3035` (`pruneOnce`), `src/records.go:3096` (`pruneByType`).

**Problème.** Un passage supprime au plus 500 lignes, et 200 par type ayant sa propre durée. Il n'a lieu qu'au démarrage, puis toutes les 24 h. Au-delà de ce rythme, le retard grandit sans fin et `retention_days` n'est plus respecté.

**Constat.** 1200 détections expirées : il en reste 700 après un passage.

**Correction.** Boucler par lots jusqu'à épuisement, avec une durée maximale, puis relancer rapidement s'il reste du travail.

### C3 — L'envoi vers MinIO échoue avec la configuration par défaut

**Où :** `src/config.go:595`, `src/storage.go:106`, `config.example.yaml:120`.

**Problème.** La classe de stockage par défaut est `ONEZONE_IA`, propre à AWS. MinIO n'accepte que `STANDARD` et `REDUCED_REDUNDANCY`, et répond sinon « Invalid storage class » (HTTP 400). Or `docker-compose.yml` propose MinIO. Laisser le champ vide ne suffit pas : le code remet `ONEZONE_IA`.

**Contournement.** `storage.s3.storage_class: STANDARD`.

**Correction.** Passer la valeur par défaut à `STANDARD`, ou ne pas envoyer de classe quand le champ est vide. Pour les utilisateurs d'AWS sans réglage explicite, cela change le tarif : à signaler dans le README.

### C4 — La détection par PullPoint s'arrête sans prévenir

**Où :** `src/onvif.go:659` (`onvifPullOnce`), `src/onvif.go:929` (`onvifEventLoop`).

**Problème.** Toute erreur contenant « fault » est lue comme « aucun événement ». Quand l'abonnement expire, la caméra répond justement par un « fault ». La boucle continue alors d'interroger un abonnement mort, sans log et sans se réabonner. Le mode webhook n'est pas concerné.

**Constat.** Face à un serveur simulé qui répond « subscription expired », `onvifPullOnce` renvoie `nil, nil`. Le reste vient de la lecture de la boucle.

**Correction.** Se réabonner après quelques « faults » de suite, et renouveler l'abonnement avant son expiration.

## 3. Priorité moyenne

### C5 — Les messages ONVIF groupés sont mélangés

**Où :** `src/onvif.go:756` (`onvifEventActive`).

**Problème.** Une réponse peut contenir jusqu'à 32 messages. La fonction garde le dernier sujet, mélange toutes les données, et un seul « vrai » l'emporte. De plus, une réponse vide marque la caméra inactive alors qu'un mouvement est en cours.

**Constat.** « Personne = vrai » puis « mouvement = faux » donne « mouvement actif ». « Mouvement = vrai » puis « mouvement = faux » donne « actif ».

**Correction.** Traiter chaque `NotificationMessage` séparément, dans l'ordre, et ignorer les réponses vides.

### C6 — YOLO et LLM restent éteints après réactivation

**Où :** `src/main.go:158` et `src/main.go:163`.

**Problème.** Avec `enabled: false`, le démarrage enregistre OFF en base sans mettre à jour la valeur YAML de référence. Au retour à `enabled: true`, cet OFF passe pour un choix de l'utilisateur.

**Constat.** Démarrages successifs avec `vision.enabled` à `true`, `false`, puis `true` : l'état final est `false`. Le code du LLM est identique.

**Correction.** Éteindre sans enregistrer en base quand le YAML désactive la fonction.

### C7 — Le PTZ ne marche pas en appui long sur mobile

**Où :** `webui/dist/app.js:180` (`makePtzPad`).

**Problème.** Les boutons n'écoutent que la souris. Sur un écran tactile, le navigateur n'émet ces événements qu'au relâchement du doigt.

**Constat.** Appui tactile de 1,5 s : `move` et `stop` partent ensemble à 1,51 s. À la souris, `move` part tout de suite et `stop` au relâchement.

**Correction.** Utiliser `pointerdown`, `pointerup` et `pointercancel`, avec `touch-action: none` sur les boutons.

### C8 — L'arrêt prend 8 s si un onglet de l'interface est ouvert

**Où :** `src/api.go:408`, `src/events.go:99` (`handleEvents`).

**Problème.** `srv.Shutdown` attend la fin du flux d'événements, qui ne se ferme pas de lui-même. Les enregistrements en cours ne sont finalisés qu'ensuite. Avec `docker run`, Docker tue le conteneur après 10 s par défaut ; `docker-compose.yml` laisse 30 s.

**Constat.** 4 ms sans client, 8006 ms avec un seul client.

**Correction.** Fermer les flux d'événements dès le début de l'arrêt (`RegisterOnShutdown`).

### C9 — La limite d'essais de mot de passe ne bloque pas une attaque

**Où :** `src/api.go:306` (`authOK`).

**Problème.** Le mot de passe est vérifié avant la limite. Une adresse IP bloquée peut donc continuer à essayer : le bon mot de passe est accepté.

**Constat.** Après 15 mauvais essais (les 5 derniers en 429), le bon mot de passe renvoie 200.

**Choix à faire.** Vérifier la limite d'abord bloque l'attaque, mais peut aussi bloquer des utilisateurs légitimes derrière un même proxy. Dans tous les cas, un mot de passe long reste la meilleure protection.

### C10 — Les alertes Pushover ont 6 s de retard si YOLO est en panne

**Où :** `src/alerts.go:371` (`visionResultsForPush`).

**Problème.** En mode `snapshot_pick: best`, une analyse en échec ne prévient pas la boucle qui attend les résultats. L'alerte attend donc tout le délai prévu, tant que la mise en pause de YOLO n'est pas active.

**Constat.** API YOLO injoignable : 6 s d'attente pour 0 résultat, alors que l'échec est immédiat.

**Correction.** Envoyer aussi un résultat vide en cas d'échec.

## 4. Améliorations légères

Toutes sont faites.

- **« Delete ALL »** supprimait aussi les enregistrements verrouillés, sans le dire. Il les garde, et indique combien.
- **Tampon vidéo :** si go2rtc était absent au démarrage, il restait branché directement sur la caméra. Il repasse par go2rtc dès que celui-ci répond.
- **Mode `event` :** une erreur d'extraction du DTS était ignorée, ce qui faussait les temps du clip (0,4 s au lieu de 3 s dans le test). Les images illisibles sont écartées et signalées dans le log.
- **Réglage par caméra :** une ancienne source de détection abandonnée pouvait revenir après un simple changement de `debounce_s`.
- **Qualité du code :** `golangci-lint` signalait 71 points. Il n'en reste aucun avec les réglages de `.golangci.yml`.
- **Interface :** les textes mélangeaient français et anglais. Tout est en anglais.

## 5. Corrigé en plus

- **Direct visible depuis un autre site :** une page web ouverte dans le même navigateur pouvait se connecter au WebSocket du direct avec le mot de passe mémorisé. Ces connexions sont refusées.
- **Envoi S3 :** un envoi de plus de 5 min était abandonné puis repris sans fin, et l'arrêt d'un enregistrement manuel attendait son envoi.
- **Liste des enregistrements :** seuls les 500 derniers étaient accessibles. Elle est paginée, et un événement ouvre aussi les plus anciens.
- **Version :** l'image connaît sa version (`--version`, log de démarrage, onglet Status).
- **CI :** les tests tournent aussi sur les pull requests, avec un essai du véritable encodeur.
- **`update-deps.sh`** signale les nouvelles versions de ffmpeg et de x264.
