<!-- Audit + plan produits le 2026-08-09. Methode : 10 agents de cartographie (un par
     domaine), 4 critiques adversariales, 1 synthese. 233 constats, dont 37 bloquants.
     Les quatre accusations de rang 1 ont ete re-verifiees a la main dans le code avant
     publication — voir « Verifications manuelles » ci-dessous. -->

# UniHV — Audit final et plan de livraison (2026-08-09)

## Verifications manuelles des constats de rang 1

Ces quatre constats sont les plus graves du rapport (perte de donnees silencieuse et
sauvegardes non chiffrees). Ils ont ete recontroles ligne par ligne, independamment des
agents, avant d'etre retenus.

| # | Constat | Verdict | Preuve relue |
|---|---|---|---|
| 1 | **Le V2V jette le disque converti** | CONFIRME | `server/internal/migrate/migrate.go:199` : `convertedBytes, drainErr := io.Copy(io.Discard, pr)`. Le commentaire `:197-198` l'assume : *« in a real target this is uploaded to target storage; for the sim/import path we consume it to validate the pipeline »*. Seul le compteur d'octets survit, et il sert a dimensionner un disque vide (`:209`). |
| 2 | **Le restore de sauvegarde jette le disque telecharge** | CONFIRME | `server/internal/backup/backup.go:603` : `defer os.Remove(tmpPath)`. Le fichier converti est ecrit, `os.Stat` en lit la **taille** (`:610`), il est supprime, puis une VM est creee avec `VCPUs: 2, MemoryMB: 4096` **codes en dur** (`:634`) et des disques dimensionnes sur cette taille. La VM restauree est vide. |
| 3 | **Le chiffrement des sauvegardes est du code mort** | CONFIRME | `EncryptKey` n'est reference nulle part hors de `backup.go` : aucun appelant dans `server/internal/api/`. `req.EncryptKey` est donc toujours vide, `encrypted := len(encKey) > 0` (`:467`) toujours faux. Les qcow2 partent en clair vers S3 / Azure / NAS. |
| 4 | **KVM tronque les noms de volume a 8 caracteres** | CONFIRME | `server/internal/vprovider/kvm/live_libvirt.go:511` construit le nom du volume avec `sanitizeBridge(d.Name)`, dont la boucle s'arrete a `sb.Len() >= 8` (`:2412`). `web-server-prod-01` et `web-server-prod-02` demandent tous deux `webserve-vda.qcow2`. La fonction est de surcroit prevue pour des noms de bridge, pas de volume. |

---
# UniHV — Plan de livraison vers un produit fini

**Version du document** : 2026-08-09
**Base** : arbre de travail courant (131 fichiers modifiés vs HEAD `53ea58d`)
**Périmètre mesuré** : 71 026 lignes Go de production, 10 524 lignes de test Go (14,8 %), 41 673 lignes TS/TSX, 249 lignes de test UI (0,6 %).

> **État d'avancement → [§ 4bis, Journal d'avancement](#4bis-journal-davancement).** Le constat et le plan ci-dessous sont figés au 2026-08-09 ; l'état, lui, vit dans le journal, qui se met à jour dans le même commit que le code. Dernière mise à jour : **2026-08-10 — V0 et V1 closes, V2 non démarrée (≈ 8 % de la charge).**
>
> Règle du journal : **une case n'est cochée que contre une preuve nommée.** Une case cochée sans preuve est exactement le constat n° 35 de cet audit, reproduit sur le document qui le dénonce.

---

## 1. Où en est le produit

### Échelle de maturité utilisée

| Niveau | Signification |
|---|---|
| **N0** | Squelette : l'interface existe, l'implémentation est simulée ou vide |
| **N1** | Démo : marche sur le simulateur, ment ou échoue sur un hôte réel |
| **N2** | Fonctionnel partiel : le chemin nominal marche sur hôte réel, les chemins d'erreur mentent |
| **N3** | Fiable : chemins d'erreur honnêtes, testé, mais surfaces manquantes |
| **N4** | Production : complet, testé, documenté, exploitable |

### État par domaine

| Domaine | Avancement | Niveau | Ce qui manque en une phrase |
|---|---|---|---|
| **Agent Hyper-V sortant (RPC/gateway)** | ~60 % | **N2** | La surface RPC est bonne ; la session n'a ni renouvellement de certificat, ni logs, ni redémarrage automatique. |
| **Provider Hyper-V COM (`live_windows*.go`)** | ~55 % | **N1** | Quatre écritures ne peuvent pas échouer, aucun `Msvm_ConcreteJob` n'est jamais interrogé, les métriques VM interrogent quatre classes WMI inexistantes. |
| **Provider Hyper-V WinRM (`live_winrm*.go`)** | ~50 % | **N1** | Inventaire filtré sur une propriété localisée, 1 disque / 1 NIC par VM, mémoire = maximum dynamique, cluster mono-nœud. |
| **ESXi / vSphere** | ~55 % | **N1** | Lectures et vMotion réels ; `CreateVM`/`Clone`/`Reconfigure`/`Delete`/`Snapshot` traversent un seam sans erreur ; pas de console, pas d'EventManager, pas de keepalive de session. |
| **KVM / libvirt** | ~70 % | **N2** | Le plus complet et le seul dont l'arrêt est vérifié ; mais le clone pointe sur le qcow2 source, les noms de volume collisionnent à 8 caractères, le transport distant ignore les credentials. |
| **Xen / XAPI** | ~40 % | **N1** | Trois seams honnêtes (power/reset/migrate) ; tout le reste du chemin d'écriture fabrique le succès et zéro test ne couvre une écriture live. |
| **Clusters / HA / DRS / placement** | ~35 % | **N1** | `VM.ClusterID` n'est peuplé que par Xen, donc `Placement` est toujours vide ; aucune détection de nœud mort, donc pas de HA constructible. |
| **API HTTP / authz / RBAC** | ~70 % | **N2** | Squelette excellent ; TOTP non appliqué par défaut, aucun rate limiting, audit sans cible sur tout le domaine VM. |
| **Persistance / migrations** | ~60 % | **N2** | Cœur SQLite solide ; Postgres sélectionnable et non démarrable, multi-tenant = colonnes mortes, aucune table `tasks`, aucun checksum de migration. |
| **UI React** | ~65 % | **N2** | Architecture de gating saine ; aucune vue liste ne distingue « échec » de « vide », 4 boutons hot-plug sans gate, ~247/260 champs sans nom accessible. |
| **Moteurs transverses (V2V, backup, réplication)** | ~25 % | **N0/N1** | Les trois partagent un pipeline qui **jette le disque converti** ; le différenciateur n° 1 du produit ne déplace aucune donnée. |
| **FinOps / Insights / Alarmes** | ~55 % | **N1** | Les moteurs sont corrects et testés ; leurs entrées sont des zéros et des maxima de 1 To, donc les chiffres publiés sont réfutables en 30 secondes. |
| **Réseau physique (SNMP/OVS/HAProxy)** | inconnu | **N1** | 1 862 lignes qui écrivent des VLAN sur des switchs de production, **zéro test**. |
| **SSO (LDAP/OIDC)** | inconnu | **N1** | 696 lignes qui décident qui est administrateur, **zéro test**. |
| **`hvconnect`** | ~70 % | **N1** | 126 lignes, **zéro test**, et c'est le point unique où un credential enregistré devient un provider vivant — il perd silencieusement ceux de KVM. |
| **Conteneurs / Swarm / K8s** | non audité | **?** | 6 905 lignes jamais passées en revue ; `kube.Stats` retourne `ErrUnsupported` inconditionnellement. |
| **Opérabilité (déploiement, obs., upgrade)** | ~30 % | **N1** | Aucun runbook UniHV, aucune image publiée, `/healthz` toujours 200, aucune métrique, sauvegarde documentée qui brique les agents. |

### Peut-on le montrer à un client aujourd'hui ?

**Non.** On peut le *démontrer* sur un scénario scripté (lister, allumer, éteindre, ouvrir une console Hyper-V native, créer un réseau privé). On ne peut pas le laisser entre les mains d'un client : une migration V2V, un restore de sauvegarde et un failover de réplication renvoient tous les trois « succès » en produisant une VM vide, et le certificat de l'agent chez le seul client réel expire à date fixe sans aucun code de renouvellement.

---

## 2. Ce qui ment encore

Classement par dommage causé à l'opérateur, pas par difficulté de correction. La règle cardinale du dépôt — *une méthode qui fabrique un succès est pire qu'une qui retourne `ErrUnsupported`* — est violée aux 35 endroits ci-dessous.

### Rang 1 — Perte de données silencieuse

| # | Mensonge | Preuve |
|---|---|---|
| **1** | **V2V jette le disque converti.** Le flux converti part dans `io.Discard` ; seul le compteur d'octets survit et sert à dimensionner un disque vide. | `server/internal/migrate/migrate.go:197` — `convertedBytes, drainErr := io.Copy(io.Discard, pr)`, commentaire à `:195-196` : *« in a real target this is uploaded to target storage »*. UI : `ui/src/views/Migration.tsx:349` affiche « Migration complete ». |
| **2** | **Le restore de sauvegarde jette le disque téléchargé.** L'artefact est téléchargé, déchiffré, converti dans un fichier temporaire, `os.Stat` en lit la **taille**, puis `defer os.Remove` le supprime et une VM vide est créée. | `server/internal/backup/backup.go:599-641` — `defer os.Remove(tmpPath)` (`:604`), `st, _ := os.Stat(tmpPath)` (`:611`), `tgt.CreateVM(ctx, spec)` (`:639`) avec `VCPUs: 2, MemoryMB: 4096` en dur (`:634`). |
| **3** | **La réplication DR produit des réplicas vides.** Chaque cycle délègue à `mig.Run` (mensonge n° 1) et marque la police `StatusIdle` avec un RPO frais. `Failover` allume ce réplica. | `server/internal/replication/replication.go:265-271`, `:317-318`. |
| **4** | **Le chiffrement des sauvegardes est du code inatteignable.** `encKey` est toujours `nil` : aucun appelant hors tests ne fournit de clé. Tous les qcow2 partent en clair vers S3/Azure/NAS. | `backup.go:376` ; `grep EncryptKey\|SetEncryptionKey` hors `backup.go` et hors tests → **zéro résultat** ; `api/backups_vm.go:136` construit la requête sans clé. Le commentaire `backup.go:744` invoque un réglage `settings` qui n'existe pas. |
| **5** | **Aucune empreinte sur les sauvegardes.** Un upload tronqué est enregistré « complet » et découvert inutilisable pendant l'incident. | `grep -niE "sha256\|checksum\|digest" server/internal/backup/*.go` → 1 seul résultat, un commentaire sur l'en-tête de chiffrement (`backup.go:881`). La bibliothèque ISO du même dépôt calcule bien un SHA-256 (`api/iso_library.go:77`). |
| **6** | **`Clone` produit une VM vide sur ESXi, Xen et Hyper-V, et une copie qui pointe sur le qcow2 source sur KVM.** | `esxi/esxi.go:534-563` → `createVM` sans `CloneVM_Task` ; `xen/xen.go:563-594` → `VM.create` sans disque ; `hyperv/provider.go:698-729` → `DefineSystem(settings, nil, nil)` ; `kvm/kvm.go:660,677-678` + `live_libvirt.go:500` (`if dk.Source != "" { continue }`) + `:2976` (MAC source réémise). `CapClone` est allumé partout. |
| **7** | **`DeleteDisks` est accepté, persisté, affiché et honoré par aucun provider.** | `kvm/kvm.go:505-526` (jamais lu), `xen/xen.go:436-466`, `esxi/esxi.go:410-438`. UI : `ui/src/views/useVMActions.tsx:996`. Sur ESXi le bug est inversé : `Destroy_Task` supprime les disques même quand la case est décochée. |
| **8** | **KVM tronque les noms de volume à 8 caractères alphanumériques et réutilise silencieusement un volume existant.** `web-server-prod-01` et `-02` demandent tous deux `webserve-vda.qcow2`. | `kvm/live_libvirt.go:511` + `sanitizeBridge` (`:2406-2420`, `sb.Len() >= 8`) + réutilisation à `:1815-1820`. |
| **9** | **`Retain` n'est appliqué par rien.** Validé, persisté, affiché ; sa seule occurrence dans le moteur est un commentaire qui affirme qu'un autre composant s'en charge. | `replication/replication.go:60`, commentaire `:277` ; `grep Retain` dans le moteur → aucune logique. Chaque cycle laisse une VM de plus (288/jour à RPO 5 min). |
| **10** | **Chaque cycle de réplication laisse un snapshot sur la VM de production source, pour toujours.** | `replication/replication.go:262-272` crée `unihv-repl-<unix>` ; `grep DeleteSnapshot` dans le paquet → rien. Le moteur de backup, lui, nettoie (`backup.go:386,503-509`). |

### Rang 2 — Succès fabriqué sur une écriture

| # | Mensonge | Preuve |
|---|---|---|
| **11** | **Seams sans retour d'erreur** : `createVM`, `destroyVM`, `createSnapshot` ne peuvent pas signaler un refus, et l'appelant produit `TaskSucceeded`. | Hyper-V : `hyperv/provider.go:96-97,106` + `:487,566,670` ; ESXi : `esxi/esxi.go:304,436,508` ; Xen : `xen/xen.go:332,465,537`. COM jette explicitement le code retour : `live_windows.go:1751-1753` (`rv := int(res.Val); _ = rv`). |
| **12** | **`ReturnValue 4096` accepté comme « terminé » sans jamais interroger le job.** `grep Msvm_ConcreteJob` dans `live_windows.go` → **uniquement des commentaires**. | `live_windows.go:1907` (`setStateErr`), `:1951`, `:1753`, `:1828`, `:2283`, `:2375`, `:2677`. Côté WinRM, `Wait-CimJob` existe mais est enfermé dans le littéral de `createVMScript` (`live_winrm.go:813`) et n'est utilisé sur aucun des quatre autres sites (`:890,:909,:953,:975`). |
| **13** | **`ReconfigureVM` mute une structure jetée et retourne succès** sur ESXi et Xen. | `esxi/esxi.go:440-487` (le backend reconstruit l'objet à chaque `getVM`, `live_vsphere.go:275-282`) ; `xen/xen.go:468-516`. `ReconfigureVM_Task` / `VM.set_VCPUs_max` n'apparaissent nulle part. Le commentaire `live_vsphere.go:19` liste pourtant `object.VirtualMachine.Reconfigure` dans « API surface used ». |
| **14** | **« Shut Down Guest » est une coupure brutale sur Hyper-V ET ESXi.** | Hyper-V : `requestedStateFor` → `RequestedState 3` (`live_windows.go:1869-1881`) = *Turn Off* ; `grep ShutdownComponent\|InitiateShutdown` → 0. ESXi : `esxi.go:332-336` → `vm.PowerOff` (`live_vsphere.go:495`) ; `grep ShutdownGuest` dans `esxi/` → 0. L'UI affiche deux entrées distinctes qui appellent le même `onPower(vm,"stop")` (`ui/src/components/VMActions.tsx:409-411`, `:510-511`). |
| **15** | **`Task.EntityID` désigne un objet inexistant** pour `CreateVM`, `Clone` et `Snapshot` (compteur local `vm-1`), et `migrate.go:210-214` le consomme puis allume cet identifiant. | `hyperv/provider.go:450,488,710,661` ; `esxi/esxi.go:272,305` ; `xen/xen.go:297,332`. Le test ESXi contourne le problème par recherche sur le nom (`live_vsphere_test.go:179-194`). |
| **16** | **Xen : toute la surface d'écriture live fabrique.** `VM.clone`/`VM.copy` n'existent nulle part ; `CreateVM` n'émet ni `VDI.create`, ni `VBD.create`, ni `VIF.create` ; `DeleteVM` ignore le refus de `VM.destroy`. | `xen/live_xapi.go:355-384,393-397,511-515` ; `grep "VM.clone"` → uniquement des commentaires (`xen.go:574`, `live_xapi.go:23`). |

### Rang 3 — Mesure fabriquée présentée comme relevé

| # | Mensonge | Preuve |
|---|---|---|
| **17** | **Les métriques VM Hyper-V COM interrogent quatre classes WMI inexistantes et publient des zéros comme relevés.** C'est le chemin que l'agent exécute chez le client. | `live_windows_metrics.go:93,111,121,134` — `Win32_PerfFormattedData_HyperV_HyperV_*`. La forme correcte est utilisée 50 lignes plus bas (`:186`, `..._HvStats_HyperVHypervisorLogicalProcessor`). `perfQuery` retourne `nil` sur échec (`:248-258`) et `series.Samples = append(...)` s'exécute inconditionnellement (`:155`), sans le garde `cpuMeasured` que possède le chemin hôte (`:209`, commentaire : *« An error is honest; a zero is not »*). |
| **18** | **Les lectures d'alarme retournent `0` marqué comme donnée réelle.** Une alarme « mémoire > 90 % » ne se déclenche donc jamais ; une alarme « < 10 % » se déclenche partout. | `alarms/alarms.go:607-620` (`metricValue` retourne `0` par défaut) + `:563,:588` (`hasData = true` inconditionnel). `dsReading` (`:592-604`) fait pourtant correctement la distinction. |
| **19** | **FinOps facture à partir de champs vides ou faux.** WinRM lit `Msvm_MemorySettingData.Limit` (le maximum dynamique, 1 048 576 Mo par défaut) ⇒ ~2 665 $/mois/VM ; KVM et Xen renvoient `CapacityGB = 0` ⇒ stockage à 0 $. Les conteneurs sont tous facturés 1 vCPU / 0,5 Gio. | `hyperv/live_winrm.go:757` ; `kvm/live_libvirt.go:2660-2685` ; `xen/xapi.go:188-206` ; `finops/engine.go:200-215`. |
| **20** | **`vm.no_backup` se déclenche sur 100 % des VM en marche**, y compris celles couvertes par une police de sauvegarde UniHV : la règle cherche des labels qu'aucun provider ne pose jamais. | `insights/insights.go:120-127,167` ; `grep '"backup"\|io.castor.backup'` dans `vprovider/` → 0 résultat hors tests. |
| **21** | **`vm.reclaim_candidate` présente l'âge de la VM comme sa durée d'arrêt**, et est structurellement mort sur KVM et Xen (`CreatedAt` jamais peuplé). | `insights/insights.go:194-207` ; `kvm/live_libvirt.go:339-346` ; `xen/live_records.go:14-70`. |
| **22** | **`BytesTransferred` de la réplication = capacité provisionnée du réplica**, donc 500 Go pour un disque thin de 8 Go utilisés, et 0 sur KVM. | `replication/replication.go:311-313,324-342` (le commentaire l'assume : *« so RPO dashboards have a figure »*). |
| **23** | **`HAEnabled: true` en dur sur tout cluster Hyper-V**, ce qui rend la règle `cluster.ha_disabled` structurellement inatteignable sur la plateforme la plus concernée. | `hyperv/live_windows.go:758`, `live_winrm.go:450` ; consommé par `insights/insights.go:232`. |
| **24** | **`cluster.single_host` émet un critique permanent sur les clusters multi-nœuds** parce que WinRM ne rapporte qu'un nœud. | `insights/insights.go:225-237` + `hyperv/live_winrm.go:500`. |

### Rang 4 — Inventaire fabriqué ou silencieux

| # | Mensonge | Preuve |
|---|---|---|
| **25** | **Un échec de lecture d'inventaire devient une liste vide avec un HTTP 200.** Session XAPI expirée, credential révoqué et pool vide sont indistinguables. | Xen `live_xapi.go:281-296,231-243,307-318,320-331` ; KVM `live_libvirt.go:264-268,417-421,459-463` ; Hyper-V `live_windows.go:254-265` (doc : *« live backend errors surface as empty inventory »*), `live_winrm.go:385-393`. `inventory/inventory.go:177-183` ne marque `degraded` que sur erreur non nulle — donc jamais. |
| **26** | **WinRM : 1 disque et 1 NIC par VM, capacité absente, format `VHDX` en dur, `Connected: true` en dur, mémoire = maximum, processeurs logiques du seul socket 0.** | `live_winrm.go:748-749,757,735,738,1018-1028`. |
| **27** | **Xen : `Accessible: true` en dur sur tout SR, `HostIDs` = liste de chaînes vides, `VLAN: 0` en dur, `Attached: true` en dur sur tout VIF.** | `xen/live_records.go:144,147-149,154-163,63-68`. |
| **28** | **ESXi : tout réseau est un « portgroup » en VLAN 0** ; les DVPG sont retournés mais rétrogradés par le down-cast de govmomi. | `esxi/live_convert.go:169-176`. |
| **29** | **`VM.Raw` est une carte de neuf clés dont la première est `"__class": "Msvm_ComputerSystem"`**, assemblée depuis la structure déjà normalisée. | `hyperv/provider.go:388-402` ; `hypervagent/provider.go:227-238`. |
| **30** | **Statut VLAN « active » en dur** alors que l'OID de statut est écrit 20 lignes plus bas dans le même fichier. | `network/switch_snmp.go:119` vs `:136` ; idem `network/ovs.go:145`. |

### Rang 5 — Surface annoncée sans code derrière

| # | Mensonge | Preuve |
|---|---|---|
| **31** | **Multi-tenant** : catalogue de permissions, colonnes, middleware complet, page UI — et `grep -rn "internal/tenant" server/` renvoie **un commentaire** (`authz/rbac.go:78`). La page `Tenants.tsx` appelle des routes inexistantes. | Vérifié ce jour. |
| **32** | **Postgres** sélectionnable (`config.go:162`), documenté dans compose (`docker-compose.unihv.yml:67-68`), et non démarrable : `0017_network_devices.sql:35` déclare `secret_enc BLOB` dans un fichier portable, `seed.go:174,233` utilise `INSERT OR IGNORE`, et **5 fichiers sur 30** du store appellent `rebind()` (`db.go`, `hyperv_agents.go`, `iso_library.go`, `migrate.go`, `tenant.go`). |
| **33** | **Permissions sans route** : `vm.export`, `docker.container.pause`, `docker.container.unpause`, `tenant.*`. `mustChangePassword` collecté, persisté, affiché, appliqué par rien. | `api/permissions.go:131` + `store/seed.go:132` ; `api/auth.go:58,68`. |
| **34** | **UI** : trois boutons « Test connection » appellent des routes qui n'existent pas, trois vues sont gardées par des permissions qui n'existent pas côté serveur, `Boot order` et `TPM` sont inventés sous la phrase *« reported by the hypervisor »*. | `ContainerEndpoints.tsx:125`, `NetworkDevices.tsx:401`, `StorageEnterprise.tsx:427` ; `ContainerEndpoints.tsx:89`, `NetworkDevices.tsx:135`, `StorageEnterprise.tsx:127` ; `useVMActions.tsx:1793,1797,1801`. |
| **35** | **Documentation** : `docs/guides/CONFIGURATION-CLUSTERS.md:184-187,138,291-293,339` décrit six capacités inexistantes ; `docs/COMPETITIVE-GAP-ANALYSIS.md:68,70,77,82,88` note « ✅ livré » cinq lignes qui sont les bloquants 1 à 6 ; `VM-FEATURE-GAPS.md:175,177,146,183,187` note « manquant P0 » cinq fonctionnalités déjà construites. |

---

## 3. Bloquants

Ce qui rend le produit non livrable à un tiers. Chacun a une conséquence client, pas seulement une dette.

### B1 — Le pipeline de données ne déplace aucune donnée
`migrate.go:197`, `backup.go:604-641`, `replication.go:265-271`.
**Conséquence** : V2V, restore et DR renvoient tous « succès » en produisant une VM vide. Un failover est un événement de perte totale, découvert pendant le sinistre.

### B2 — Le certificat de l'agent expire à date fixe, sans code de renouvellement
`config/config.go:173` (TTL 30 j), `agentgateway/manager.go:96` (signature), `gateway.go:289` (refus à l'expiration). `store/hyperv_agents.go` n'a aucune requête qui met à jour `cert_fingerprint`/`cert_expires_at`. Le seul chemin d'émission est `Manager.Enroll` (`manager.go:80`), qui alloue un **nouvel** `agent_id` (`manager.go:67`) — orphelinant les scopes RBAC (`api/vm.go:131-135`), les polices de backup (`0008_vm_backups.sql:23,43`) et de réplication (`0006_replication.sql:15`).
**Conséquence** : l'hôte du client passe hors ligne à une date connue d'avance, et le ré-enrôlement casse toutes les polices qui le référencent.

### B3 — L'authentification à deux facteurs n'est pas appliquée
`api/auth.go:196-200` : `mintSession(..., AMRPassword)` puis `setAuthCookies` **avant** l'étape TOTP ; `:202-208` retourne `requiresTotp: true` alors que le cookie est déjà valide. `authz/middleware.go:316-338` court-circuite sauf si `SettingTOTPRequiredForMut` est vrai, et `store/seed.go:188` l'amorce à `"false"`.
**Conséquence** : un attaquant qui ne connaît que le mot de passe ignore l'invite TOTP et pilote l'API complète. Aggravant : `/auth/totp/verify` n'a **aucun** throttle (`auth.go:264-302`, pas de `RecordLoginFailure`) et `authz.ErrRateLimited` a zéro site d'appel dans tout le dépôt.

### B4 — `POST /vm/bulk` contourne l'élévation de privilège
`api/router.go:116` — `pr.With(az.AuditWrap("vm.bulk")).Post("/vm/bulk", s.VMBulk)`, sans `az.RequireAAL`, alors que toutes les routes VM unitaires en ont un (`vm_routes.go:50-78`). Actions atteignables : power sur toute opération, snapshot, delete avec `Force` (`bulk.go:128-135`).

### B5 — CI ne compile jamais le binaire qui tourne chez le client
`.github/workflows/ci.yml:34,77,127` — tous les jobs sont `ubuntu-latest`. 6 523 lignes `//go:build windows` ne sont ni compilées, ni vettées, ni lintées, dont l'intégralité de `server/cmd/hyperv-agent/main_windows.go` (1 961 lignes, 24 handlers RPC) et `live_windows.go` (2 948 lignes). C'est la cause mécanique des bloquants 11, 12, 17.

### B6 — La suite de conformité, seul critère d'acceptation déclaré, ne teste que des simulateurs
`conformance/conformance.go:1-6` affirme que chaque provider l'appelle « avec une fabrique câblée sur son simulateur (libvirt test://, vcsim, mock WMI, mock XAPI) » et que le passage à 100 % est le *DoD auto-vérifiable*. Vérifié ce jour : les quatre fabriques construisent le sim nu (`esxi_conformance_test.go:19`, `hyperv_conformance_test.go:20`, `kvm_conformance_test.go:17`, `xen_conformance_test.go:17`). Le paquet `vprovider/sim` (721 lignes), substrat de ces quatre suites **et** des 45 tests d'API (`api_test.go:62`), n'a lui-même **aucun test**.

### B7 — `/healthz` retourne 200 même avec une base morte
`api/auth.go:76-82` — `completed, _ := s.store.BootstrapCompleted(...)` jette l'erreur puis écrit `StatusOK` inconditionnellement. C'est l'endpoint du `HEALTHCHECK` du conteneur (`Dockerfile:143-144`). Aucun `/readyz`, aucun ping SQL.

### B8 — Aucune ressource porteuse de credentials ne peut être modifiée, et rien ne se reconnecte
`store/hypervisors.go` n'a pas de `UpdateHypervisorConn` ; les routes sont `Get`/`Post`/`Post /test`/`Delete` (`api/hvconnections.go:211-220`). Idem pour endpoints conteneurs, backends de stockage, stockage entreprise, équipements réseau, canaux d'alarme, polices de réplication et de backup. Le serveur entier n'a que **deux** tickers (`api/ws.go:284`, `cmd/castor/main.go:338`) : `LoadHypervisorConnections` (`main.go:261`) est un one-shot.
**Conséquence** : faire tourner un mot de passe vCenter impose delete + re-create, ce qui orpheline RBAC, backups et DR ; et redémarrer vCenter impose de redémarrer UniHV.

### B9 — Aucun modèle de tâches asynchrone
`vp.Task` existe (`vprovider/task.go:22-34`) avec `Progress` et `TaskCancelled` ; aucune table `tasks`, aucune route `/tasks`, `TaskTracker` (`task.go:47-114`) est une map sans éviction et sans lecteur. Toutes les mutations bloquent la requête HTTP : `CreateVM` 3 min (`vm_mutations.go:45`), `Clone` **60 s** (`:115`), `Snapshot` 120 s (`:163`), `Migrate` 120 s (`:193`).
**Conséquence** : un clone vSphere de 200 Go (10–40 min) expire dans le navigateur pendant que l'hyperviseur continue, et aucune surface ne montrera jamais le résultat à l'opérateur.

### B10 — Les artefacts de sauvegarde partent en clair, sans empreinte
Voir mensonges 4 et 5. Un client soumis à HDS, PCI DSS ou NIS2 ne peut pas déployer ceci.

### B11 — Le backend NFS/SMB écrit dans le conteneur, pas sur le NAS
`storage/san.go:83-94` retourne un `localBackend` sur `/var/lib/libvirt/storage/<pool>` — un chemin qui existe **sur l'hôte hyperviseur**, pas dans le conteneur (`read_only: true` dans le compose). `sanBackend.Test` (`:40`) définit et démarre réellement le pool via libvirt, donc « Test connection » passe.
**Conséquence** : le backend est proposé comme cible de sauvegarde VM et aucun octet n'atteint le NAS.

### B12 — V2V et backup écrivent des images disque entières dans un tmpfs en RAM
`docker-compose.unihv.yml:103-104` monte `tmpfs: - /tmp` **sans `size=`** (défaut Docker : 50 % de la RAM hôte). `migrate/convert.go:68,80-90` y copie la source puis y écrit la sortie (2× la taille du disque en RAM) ; idem `backup.go:448,599,952`. `grep Statfs\|Avail` dans `server/internal` → 0 : aucun contrôle d'espace libre.

### B13 — Aucun runbook UniHV, aucune image publiée, sauvegarde documentée fausse
`docs/runbooks/install.md:22` clone `github.com/gtek-it/castor`, `:28` démarre le mauvais compose, décrit `/data/castor.db` alors que `docker-compose.unihv.yml:61` fixe `/data/unihv.db`. La procédure de sauvegarde (`:158-183`) copie un seul fichier et omet `/data/agent-pki` (`compose:78`, CA privée recréée à vide si absente — `agentgateway/pki.go:38-47`) et `/data/iso-library` (`main.go:244-248`).
**Conséquence** : un restore selon la documentation brique tous les agents Hyper-V enrôlés.

### B14 — L'UI ne peut pas afficher une erreur de liste
`ui/src/components/DataTable.tsx` n'a pas de prop `error` ; `:92-99` affiche `EmptyState` pour tout cas à zéro ligne. 25 vues gèrent `isLoading` et aucune ne gère `isError`. Un 405 sur `VMVolumes` (`api/vm_ext.go:102-105`, exactement le cas de l'agent Hyper-V) s'affiche « No volumes ».

### B15 — Quatre boutons de hot-plug sans gate, qui font 405 sur ESXi et Xen
`ui/src/views/useVMActions.tsx:1464,1546,1704,1731` — `<ActionButton>` nus dans un tiroir ouvert sur `reconfigure`, alors que les routes exigent `CapHotPlug` (`vm_routes.go:118-125`), que ni ESXi (`esxi.go:28`) ni Xen (`xen.go:30`) n'annoncent.

---

## 4. Plan de livraison

### Principe d'ordonnancement

1. **On ne corrige rien qu'on ne puisse prouver.** V0 d'abord, sans exception.
2. **On convertit les mensonges en refus honnêtes avant de construire la vraie fonctionnalité.** Un `ErrUnsupported` livré aujourd'hui vaut mieux qu'un succès fabriqué livré aujourd'hui et corrigé dans six mois.
3. **On élargit les seams avant de remplir les implémentations.** Tant que `createVM(vm)` ne retourne pas d'erreur, aucune correction de provider n'est vérifiable.

### Estimation globale, honnêtement

| | |
|---|---|
| **Charge totale** | ~52 à 70 semaines-développeur |
| **Mono-développeur** | 13 à 17 mois calendaires |
| **3 développeurs, parallélisme réel** | 7 à 9 mois calendaires |
| **Jalon « démontrable sans mentir »** | fin V2, ~8 à 10 semaines mono-dev |
| **Jalon « livrable à un client pilote »** | fin V6, ~7 à 9 mois mono-dev |

Ce n'est pas une estimation pessimiste. Les vagues V4 et V7 représentent à elles seules la moitié de la charge, et V4 est du développement neuf : le seam d'import de disque n'existe pour aucun provider sauf KVM partiellement (`kvm/live_libvirt.go:1952-1954`).

---

## 4bis. Journal d'avancement

**Ce journal est la seule source d'état du plan. Il se met à jour dans le même commit que le code qu'il décrit.**

Le constat n° 35 de cet audit reproche à trois documents d'afficher « ✅ livré » sur des lignes qui sont en réalité des bloquants. Ce journal existe pour ne pas reproduire ce défaut, et il n'a le droit d'exister qu'à une condition : **une case n'est cochée que contre une preuve nommée**. D'où trois états, jamais deux :

| Marque | Signification |
|---|---|
| **✅ prouvé** | un test ou un gate CI échoue si la propriété disparaît — la preuve est nommée |
| **◑ fait, non prouvé** | le code est écrit et compile, mais seule une relecture l'atteste. À convertir en ✅ ou à démentir |
| **✖ non fait** | y compris « partiellement fait » : un livrable à moitié câblé compte comme non fait |

### État par vague

| Vague | Charge | État | Preuve / reste |
|---|---|---|---|
| **V0** Filet de vérification | M | **✅ 6/6** | 1 critère d'acceptation non prouvé (couverture par fichier) |
| **V1** Arrêt de l'hémorragie | M | **✅ 11/11** | 3 critères non prouvés — exigent l'hôte réel |
| V2 Échéances dures et sécurité | L | ✖ | contient les **deux échéances à date fixe** (B2) |
| V3 Élargissement des seams | L | ✖ | |
| V4 Pipeline de données réel | XL | ✖ | |
| V5 Modèle de tâches asynchrone | L | ✖ | |
| V6 Cycle de vie des connexions | M/L | ✖ | |
| V7 Complétude par provider | XL | ✖ | |
| V8 Surfaces manquantes | L | ✖ | |
| V9 Clusters, HA, DRS | L | ✖ | |
| V10 UI | L | ✖ | |
| V11 Structurel et opérabilité | L | ✖ | |

**~5 semaines-développeur sur 52 à 70 (≈ 8 %).** Jalon « démontrable sans mentir » = fin V2. Jalon « livrable à un client pilote » = fin V6.

### V0, item par item — commit `c897a8c`, complété le 2026-08-10

| # | État | Preuve |
|---|---|---|
| 1 | ✅ | `.github/workflows/ci.yml:310` job `go-windows-cross` : `GOOS=windows` build + vet, `_test.go` inclus. Une erreur de type dans `main_windows.go` rougit CI. `:354` `go-windows-native` est gaté par label, la solution de repli que le plan prévoyait |
| 2 | ✅ | quatre `*live_conformance_test.go`, plus le run ESXi sous matrice live : `TestESXiLiveConformance_VCSim_LiveCaps` (`esxi/live_conformance_test.go:69`) construit le provider via `startVCSimWithCaps(t, …, LiveCaps)` (`:71`), ce qui exécute enfin la surface d'extension vSphere |
| 3 | ✅ | `CreateVMMaterializesDisksAndNICs` (`conformance.go:330`) relit la VM et compte disques, NIC, vCPU et mémoire ; `DeleteDisksIsHonoured` (`:393`) vérifie **les deux sens**, ce qui attrape l'inversion ESXi où `Destroy_Task` supprime les disques case décochée ; `Clone` (`:509`) exige un backing indépendant et un id de disque distinct |
| 4 | ✅ | `RunNoFabricatedSuccess` (`conformance.go:791`), câblé sur les quatre providers |
| 5 | ✅ | `RunCapabilityReachability` (`conformance.go:1013`) |
| 6 | ✅ | `RequireLiveEnv` / `RequireKnownGaps` + `.github/workflows/integration.yml` |

**Reste ouvert en V0** — ✖ le critère « `go test -cover` publie une couverture non nulle pour `live_vsphere_{storage,network,failover,placement}.go` ». La couverture Go est **par paquet**, pas par fichier ; rien ne l'atteste aujourd'hui. Soit on écrit le gate qui la calcule par fichier, soit on retire le critère.

### V1, item par item — commit `c897a8c` + ce commit

| # | État | Preuve, ou ce qui manque |
|---|---|---|
| 1 | ✅ | `migrate.Run` refuse avant toute création ; `io.Discard` a disparu du paquet |
| 2 | ✅ | `backup.Restore` refuse avant `CreateVM` — `backup_test.go:493` |
| 3 | ✅ | moteur + store + formulaire + avertissement ; le snapshot de cohérence est supprimé par un `defer` posé dès sa création (`replication.go:541-543`, fonction `dropSnapshot` `:645`), donc sur succès, échec **et** panique ; `Retain` **retiré du contrat** (UI, store, moteur), la clé JSON restant déclarée une release en compatibilité et toute valeur non nulle refusée en la nommant (`api/replication.go:40,60`) |
| 4 | ✅ | `resolveEncryptionKey` en tête de `BackupNow` (`backup.go:476`) |
| 5 | ✅ | `CapClone` retiré des matrices **live** : Hyper-V `provider.go:300` (`caps &^= vp.CapClone`), ESXi `live_vsphere.go:91` et Xen `live_xapi.go:76` (`LiveCaps = FullCaps &^ vp.CapClone \| …`). Il reste dans `FullCaps`, la matrice du simulateur, qui lui le sait cloner. `CapEvents` retiré du WinRM (`live_winrm.go:121`) |
| 6 | ◑ | drapeaux `measured` sur le chemin VM (`live_windows_metrics.go:106` déclaration, `:196` la garde qui transforme une classe muette en erreur). Les quatre noms de classe restent **non relevés sur hôte réel** → V2 item 10. Le commentaire de l'agent nomme désormais la forme exacte que le code interroge — `_HyperV_HyperV_`, doublé (`main_windows.go:970-983`) — au lieu d'une forme simple qui n'existe nulle part dans le code |
| 7 | ✅ | `metricValue → (float64, bool)` ; une mesure perdue **ne peut ni lever ni résoudre** une alarme — `TestEngineTick_LostMeasurementHoldsAlarm` |
| 8 | ✅ | `api/insights.go:insightsEvidence` construit le `ProtectionIndex` depuis `ListVMBackupPolicies` **et** `ListReplicationPolicies` ; **l'un des deux en échec ⇒ index nil**, donc règle muette et `insights.protection_unevaluated`, jamais « non protégée » |
| 9 | ✅ | catalogue + seed + `TestEveryCatalogPermissionIsEnforced` : un test échoue si une permission n'a aucune route |
| 10 | ✅ | `useVMActions.tsx:14,184,1834-1838` — Linked clone, Boot order, TPM retirés |
| 11 | ✅ | les trois documents re-dérivés depuis le code, plus `ARCHITECTURE-GLOBALE.md` et `plan/02-vsphere-parity-matrix.md` corrigés dans ce commit |

**Restes ouverts de V1, tous routés :**

| Reste | Pourquoi non clos | Routé vers |
|---|---|---|
| `cluster.single_host` est muet pour **tous** les providers | l'attestation « mon `ListClusters` énumère tous les nœuds » est un fait que seul le transport connaît, et aucun provider ne l'expose. Coder une liste de providers en dur dans l'API serait cette couche affirmant ce qu'elle ne peut pas observer | V3 / V7 |
| `state.warnings` n'atteint la vue liste que par un `title=` sur une icône de 13 px | le bandeau lisible est dans le tiroir Historique | V10 |
| `retain` encore déclaré dans `api/replication.go:40` | compatibilité des navigateurs sur un bundle en cache ; supprimable après une release | V11 |

### Ce qui a réellement été exécuté (2026-08-10)

Aucun toolchain Go n'est installé sur le poste : tout passe par `golang:1.25.11-alpine` en conteneur, comme `build.ps1` le prévoit. Une revue faite « à la lecture » n'est pas une vérification, et le distinguo est la raison d'être de la colonne ◑.

| Gate | Résultat |
|---|---|
| `go build ./...` | ✅ |
| `GOOS=windows go build ./server/cmd/hyperv-agent` | ✅ |
| `go vet ./server/...` | ✅ |
| `GOOS=windows go vet ./server/...` | ✅ |
| `go test ./server/...` | ✅ **24 paquets, 0 échec** |
| `gofmt -l` sur les paquets touchés | ✅ vide |
| `tsc -b` | ✅ |
| `eslint . --ext .ts,.tsx` | ✅ 0 erreur (32 avertissements préexistants) |
| `vitest run` | ✅ 27/27 |

Non exécuté, et donc non coché : tout ce qui exige un hôte hyperviseur réel (tableau ci-dessous), et les jobs `integration.yml`, qui demandent `qemu-img` et libvirtd.

### Critères d'acceptation qui exigent l'hôte réel

Ils ne sont **pas** cochables depuis un poste de développement, et ne le seront pas tant que l'hôte `hv` (10.102.0.12) n'aura pas été instrumenté :

| Critère | Vague |
|---|---|
| V2V vers un provider sans seam d'import ⇒ 422 **et aucune VM créée** (`Get-VM` / `govc ls` / `virsh list`) | V1.1 |
| 10 cycles de réplication ⇒ `Get-VMSnapshot` ne montre aucun `unihv-repl-*` | V1.3 |
| relevé de `Get-CimClass -Namespace root\cimv2 -ClassName Win32_PerfFormattedData_*HyperV*` | V1.6 / V2.10 |

---

### V0 — Filet de vérification
**Objectif** : rendre les corrections suivantes mécaniquement prouvables. Aucune autre vague ne démarre avant.

**Fichiers** : `.github/workflows/ci.yml`, `.github/workflows/release.yml`, les quatre `*_conformance_test.go` de provider, `vprovider/conformance/conformance.go`, nouveaux `*_live_conformance_test.go`.

**Effort** : **M** (2–3 semaines)

**Contenu**
1. Job `runs-on: windows-latest` : `go build ./...`, `go vet ./...`, `go test ./...`. À défaut immédiat : `GOOS=windows go vet ./...` + `go build ./server/cmd/hyperv-agent` sur le runner Linux.
2. Brancher la suite de conformité existante sur les harnais live existants : ESXi → vcsim (`live_vsphere_test.go:26-46`), Xen → le serveur `httptest` XAPI (`live_xapi_test.go:408`), KVM → `test:///default`, Hyper-V → la fixture WMI enregistrée. Ajouter les variantes `WithCaps(LiveCaps)` pour que les ~700 lignes d'extension ESXi s'exécutent enfin.
3. Durcir la conformité là où elle est aveugle : après `CreateVM` avec disques et NIC, relire la VM et vérifier les comptes ; après `DeleteVM(DeleteDisks:true)`, vérifier que les volumes ont disparu ; réécrire le sous-test `Clone` (`conformance.go:299-318`) pour relire le clone et exiger un backing indépendant et une MAC distincte.
4. Test générique « aucun succès sur échec » par provider : un backend dont chaque écriture retourne `ErrConflict`, assertion qu'aucune opération ne retourne `TaskSucceeded` (généralisation de `kvm/power_reset_test.go:105-124`).
5. Test générique « bit de capacité ⇒ implémentation atteignable » : pour chaque bit annoncé, l'interface est satisfaite et la méthode ne retourne pas `ErrUnsupported` sur un backend câblé.
6. Rendre les skips bruyants : `realexport_test.go:20`, `realconv_test.go:23`, `migrate_test.go:113`, `live_vsphere_test.go:268` doivent **échouer** dans un job déclaré les couvrir, et un job opt-in garantit `qemu-img` et libvirt.

**Débloque** : toute vérification ultérieure. C'est la vague la plus rentable du plan.

**Critères d'acceptation**
- Introduire une erreur de type dans `main_windows.go` fait rougir CI.
- Les quatre suites de conformité live échouent **aujourd'hui** sur `ReconfigureVM` (assertion déjà écrite à `conformance.go:243`), sur `Clone` et sur `DeleteDisks`. Ces échecs sont la preuve que le filet fonctionne ; ils deviennent le backlog de V3 et V7.
- `go test ./server/... -cover` publie une couverture non nulle pour `live_vsphere_storage.go`, `live_vsphere_network.go`, `live_vsphere_failover.go`, `live_vsphere_placement.go`.

---

### V1 — Arrêt de l'hémorragie *(parallélisable avec V0)*
**Objectif** : convertir chaque mensonge non réparable immédiatement en refus honnête. Diffs courts, effet immédiat sur la règle cardinale.

**Fichiers** : `migrate/migrate.go`, `replication/replication.go`, `backup/backup.go`, `hyperv/provider.go`, `hyperv/live_windows.go`, `hyperv/live_windows_metrics.go`, `esxi/esxi.go`, `xen/xen.go`, `kvm/kvm.go`, `alarms/alarms.go`, `insights/insights.go`, `api/permissions.go`, `store/seed.go`, `ui/src/views/useVMActions.tsx`, `ui/src/views/Migration.tsx`, `ui/src/views/Replication.tsx`, `docs/guides/CONFIGURATION-CLUSTERS.md`, `docs/COMPETITIVE-GAP-ANALYSIS.md`, `docs/VM-FEATURE-GAPS.md`.

**Effort** : **M** (2–3 semaines)

**Contenu**
1. `migrate.Run` : erreur dure quand le provider cible n'a pas de seam d'import, **avant** toute création de VM. Supprimer `io.Discard`.
2. `backup.Restore` : erreur dure au même point.
3. `replication` : refuser `OK` quand aucun octet n'a été transféré ; `Failover` refuse un réplica sans données ; ajouter le `defer` de suppression du snapshot source (≈10 lignes, empêche l'épuisement du datastore de production dès aujourd'hui) ; retirer `Retain` de l'UI et de l'API jusqu'à application.
4. `backup` : refuser de démarrer quand aucune clé de chiffrement n'est configurée, plutôt que de retomber silencieusement en clair.
5. Retirer `CapClone` de `liveHonestCaps` (Hyper-V `provider.go:265-277`), de `LiveCaps` ESXi et Xen ; `Clone` retourne `ErrUnsupported` sur backend live, à l'image de `MigrateVM` (`provider.go:765-770`). Retirer `CapEvents` du `liveFullCaps` WinRM.
6. `live_windows_metrics.go` : ajouter le drapeau `measured` sur le chemin VM (miroir de `hostMetrics:206-209`) ; corriger les quatre noms de classe une fois la liste réelle relevée sur l'hôte (voir V2, preuve n° 1). Corriger les commentaires `provider.go:904-907` et `main_windows.go:971-975` qui affirment le contraire.
7. `alarms/metricValue` retourne `(float64, bool)` ; `vmReading`/`hostReading` propagent (`alarms.go:563,588`).
8. `insights` : `vm.no_backup` interroge `vm_backup_policies` et `replication_policies` ; `vm.reclaim_candidate` cesse d'affirmer une durée d'arrêt ; `cluster.single_host` se tait quand le transport ne sait pas énumérer les pairs.
9. Retirer `vm.export`, `docker.container.pause/unpause`, `tenant.*` du catalogue et du seed tant qu'aucune route n'existe. Ajouter le test qui échoue si une entrée du catalogue n'est référencée par aucun `RequirePermission`.
10. UI : retirer la case « Linked clone » ; relibeller « Also remove anonymous volumes » ; supprimer `Boot order` et `TPM` inventés (`useVMActions.tsx:1793-1801`) ; retirer la phrase « Boot order is reported by the hypervisor ».
11. Re-dériver les trois documents ligne par ligne depuis le code, chaque ligne portant son `fichier:ligne`.

**Débloque** : la possibilité de montrer le produit sans mentir. Aucune dépendance technique.

**Critères d'acceptation**
- Une V2V vers un provider sans seam d'import retourne 422 avec un message nommant le provider, et **aucune VM n'est créée** sur la cible (vérifié par `Get-VM`/`govc ls`/`virsh list`).
- 10 cycles de réplication sur l'hôte réel : `Get-VMSnapshot` ne montre aucun `unihv-repl-*` à la fin.
- Un backup lancé sans clé configurée échoue avec un message nommant le réglage manquant.
- Le bouton Clone est grisé sur les quatre providers live, avec la raison affichée.
- Un test échoue si une permission du catalogue n'a aucune route.

---

### V2 — Échéances dures et sécurité
**Objectif** : les deux choses qui cassent une installation existante à date fixe, plus le trou d'authentification.

**Fichiers** : `agentgateway/{manager,gateway,pki}.go`, `store/hyperv_agents.go`, `cmd/hyperv-agent/main_windows.go`, `api/auth.go`, `api/router.go`, `api/hyperv_agents.go`, `authz/middleware.go`, `authz/errors.go`, nouveau middleware de rate limiting, `api/console.go`, `store/seed.go`, `authz/stepup_test.go`.

**Effort** : **L** (5–7 semaines)

**Contenu**
1. **Renouvellement de certificat agent** : RPC `cert.renew` sur la session mTLS établie, ou endpoint `/agent/renew` authentifié en mTLS. L'`agent_id` est **conservé** ; `store/hyperv_agents.go` gagne un `UPDATE` atomique de `cert_fingerprint`/`cert_expires_at`. Fenêtre de renouvellement configurable.
2. **Rotation du certificat serveur de la gateway** : `tls.Config.GetCertificate` lisant un keypair rafraîchi périodiquement (aujourd'hui `ensurePKI` n'est appelé qu'une fois, `manager.go:47` ← `main.go:206`, et `ListenAndServeTLS` lit les fichiers au démarrage).
3. **Logs et résilience de l'agent** : événements structurés vers le journal Windows (source `UniHVHyperVAgent`) pour start, hello, chaque connect/disconnect avec sa cause, expiration proche, chaque refus RPC. `runAgent` réessaie l'init Hyper-V avec backoff au lieu de retourner. `installService` pose `DelayedAutoStart`, dépendance `vmms`, `SetRecoveryActions(restart)`. Le backoff se réinitialise après une session stable et prend ±20 % de jitter (`main_windows.go:390-405`).
4. **Révocation effective** : `Gateway.Revoke` annule et déenregistre la session vivante ; l'agent cesse de réessayer après un 401 nommant la révocation.
5. **TOTP appliqué** : `Login` n'émet plus de session authentifiée quand `u.TOTPEnabled` — il émet un ticket pré-auth que seul `/auth/totp/verify` accepte. **Inverser** `authz/stepup_test.go:24-28`, qui épingle aujourd'hui le comportement défaillant comme correct.
6. **Rate limiting** : token bucket par IP et par principal, `429` avec `authz.ErrRateLimited` (zéro site d'appel aujourd'hui) sur `/auth/*`, bucket plus large sur `/api/v1/*`. Les échecs TOTP incrémentent le même compteur que le mot de passe.
7. `az.RequireAAL` sur `/vm/bulk` (`router.go:116`) ; `AuditWrap("vm.console.open")` + `StepUpRequired` + revérification de session sur la WS console (`vm_routes.go:87-88`, `console.go:217-397`).
8. `NotFound` JSON sur le sous-routeur `/api/v1` (`router.go:126`).
9. `/healthz` fait un `SELECT 1` réel et retourne 503 avec la liste des dépendances en échec.
10. **Relevé sur l'hôte réel** : exécuter `Get-CimClass -Namespace root\cimv2 -ClassName Win32_PerfFormattedData_*HyperV*` et figer les noms réels dans `live_windows_metrics.go` (finalise V1.6).

**Débloque** : la continuité de service chez le client existant ; la conformité minimale pour un pilote.

**Critères d'acceptation**
- `UNIHV_AGENT_CERT_TTL=15m`, agent attaché 45 min : reste `connected`, l'empreinte dans `hyperv_agents` change ≥ 3 fois, l'`id` ne change pas, zéro 401 dans les logs.
- Arrêter le service `vmms` puis redémarrer l'hôte de référence : l'agent se reconnecte seul en < 5 min, la cause est lisible dans l'Observateur d'événements.
- `DELETE /api/v1/hyperv/agents/{id}` sur un agent connecté : socket fermé en < 5 s, provider déenregistré, RPC suivant en 503.
- Utilisateur TOTP-enrôlé, connexion mot de passe seul : `POST .../power/stop` et `GET /users` renvoient tous deux 403 `aal_required`, avec `SettingTOTPRequiredForMut` laissé à `"false"`.
- 20 codes TOTP faux : la 6ᵉ réponse est 403 `account_locked` ou 429, jamais 401.
- `GET /api/v1/nope` renvoie 404 `application/json`.
- `chmod 000 /data/unihv.db` : `/healthz` renvoie 503 et le conteneur passe `unhealthy` en < 45 s.
- Une VM en marche sur l'hôte de référence retourne un CPU% conforme au Gestionnaire Hyper-V à quelques points ; un backend dont `perfQuery` ne rend rien produit une **erreur**, pas un échantillon à zéro.

---

### V3 — Élargissement des seams
**Objectif** : rendre toute écriture capable d'échouer. Précondition structurelle de V4 et V7.

**Fichiers** : `hyperv/provider.go`, `hyperv/live_windows.go`, `hyperv/live_winrm.go`, `esxi/esxi.go`, `esxi/live_vsphere.go`, `xen/xen.go`, `xen/live_xapi.go`, `kvm/kvm.go`, `kvm/live_libvirt.go`, `vprovider/vprovider.go`.

**Effort** : **L** (6–8 semaines)

**Contenu**
1. Les méthodes de seam `createVM`, `destroyVM`, `createSnapshot`, `setCurrentSnapshot`, `setPower` retournent `error` sur les quatre providers ; les appelants remplacent `finishTask` par une variante qui produit `TaskFailed` porteur du message. Supprimer `lastErr`/`setErr` de `live_winrm.go:290-301` (dont la doc admet n'être lue nulle part).
2. Les méthodes d'inventaire retournent `([]T, error)` ; un échec de transport devient un 502/503 avec le message, jamais un 200 vide. Câbler Xen, KVM (`listPools`/`listNets`/`listNodes`), Hyper-V COM et WinRM sur le mécanisme `setInventoryError` que seul `ListVMs` KVM consulte aujourd'hui (`kvm.go:280-284`).
3. **Polling de job** : COM résout le `Msvm_ConcreteJob` via `ExecMethod_` out-params — le mécanisme que `vhdReader.maxSizeBytes` utilise déjà avec succès (`live_windows.go:2591`) — et attend `JobState >= 7`, échec sur tout autre que 10, avec `ErrorSummaryDescription`. WinRM : hisser `Wait-CimJob` (`live_winrm.go:813`) hors du littéral `createVMScript` et l'appliquer aux quatre sites `:890,:909,:953,:975`.
4. **Contexte de l'appelant** partout : ESXi (17 sites `context.Background()`), Xen (`callSession` `live_xapi.go:201-203`).
5. **`Task.EntityID` réel** : `createVM`/`createSnapshot` retournent l'identifiant assigné par l'hyperviseur (résolution bornée à la manière de `waitSwitchPresent`, `live_windows.go:2417-2430`).
6. Corriger les deux appels COM snapshot qui passent un `SWbemObject` là où WMI exige un `__PATH` (`live_windows.go:2059,2085`) — le fichier documente pourtant la règle deux fois (`:1815-1817`, `:512-516`).
7. Sortir les boucles d'attente du bloc `withCOM` (`live_windows.go:1830,2382,2682`) qui tiennent le mutex unique jusqu'à 60 s et affament les frames console.
8. **Renouvellement de session** : ESXi `session/keepalive` + `healthy()` qui retente au lieu de se verrouiller (`live_vsphere.go:131-141`) ; Xen re-login sur `SESSION_INVALID` avec un retry de l'appel d'origine.

**Débloque** : V4, V7, V9. Rien de sérieux ne peut être corrigé dans les providers avant.

**Critères d'acceptation**
- Suite « aucun succès sur échec » de V0.4 verte sur les quatre providers.
- Sur l'hôte réel : démarrer une VM dont la mémoire de démarrage dépasse la RAM libre ⇒ la tâche échoue avec la phrase de Hyper-V, pas `TaskSucceeded`.
- Tuer `libvirtd` en session ⇒ `ListVMs` retourne une erreur remontée en 503 avec le message libvirt, pas un 200 vide.
- `POST /vms/{id}/snapshot` sur l'hôte réel : `Get-VMSnapshot` montre le checkpoint avec le nom demandé.
- Lancer une création de VHDX pendant une session console ⇒ les timestamps de frames restent réguliers.
- Laisser vCenter inactif 45 min puis power-cycler une VM depuis l'UI ⇒ succès.

---

### V4 — Le pipeline de données réel *(dépend de V3)*
**Objectif** : que V2V, restore et réplication déplacent réellement les octets. C'est le plus gros morceau de produit manquant du dépôt.

**Fichiers** : nouveau `vprovider/import.go` (seam `ImportProvider`), `kvm/live_libvirt.go`, `esxi/live_vsphere_import.go` (nouveau), `xen/live_xapi_import.go` (nouveau), `cmd/hyperv-agent/main_windows.go` (+ handler `vm.import`), `agentgateway/gateway.go` (allowlist), `hypervagent/provider.go`, `migrate/migrate.go`, `backup/backup.go`, `replication/replication.go`, `storage/san.go`, `docker-compose.unihv.yml`, `Dockerfile`.

**Effort** : **XL** (10–14 semaines)

**Contenu**
1. Définir `vprovider.ImportProvider` : `ImportDisk(ctx, spec, io.Reader) (volumeRef, error)` + `CapImportDisk`. Implémentations :
   - **KVM** : `StorageVolCreateXML` + `StorageVolUpload` (le mécanisme miroir de `downloadVolumeRPC`, `live_libvirt.go:1693-1709`).
   - **ESXi** : import OVF via `HttpNfcLease`, ou PUT datastore.
   - **Xen** : `/import_raw_vdi` (et corriger `UploadISO` qui vise `/import` avec `sr_ref`, `live_xapi_storage.go:218-228`).
   - **Hyper-V agent** : RPC `vm.import` côté agent qui écrit le VHDX sur l'hôte puis `Add-VMHardDiskDrive`.
2. `mapToTargetSpec` (`migrate.go:355-384`) dérive vCPU, mémoire, capacité **réelle** par disque, firmware et une `NICSpec` par NIC source, depuis un `src.GetVM` réel. Supprimer les littéraux `2`, `4096`, `20`. Toute caractéristique indéterminable fait échouer la migration.
3. Idem pour `backup.Restore` (`backup.go:632-641`) depuis le manifeste.
4. Export multi-disque : soit tous les disques sont streamés (conteneur type tar/OVF), soit erreur dure quand `diskCount > 1` (`hyperv/live_windows.go:2892-2939`, `backup.go:491-499`).
5. SHA-256 calculé en flux (tee) à l'upload, stocké dans `DiskArtifact`, vérifié au restore avant import.
6. Clé de chiffrement de sauvegarde : nouvelle ligne `settings` scellée sous `CASTOR_SECRET_KEY`, exposée dans l'UI Settings, câblée dans `api/backups_vm.go:136`.
7. Réplication : rafraîchir le réplica existant au lieu d'en créer un nouveau ; appliquer `Retain` (élagage du plus ancien) ; `BytesTransferred` = compteur réel du copieur ; failback.
8. `storage/san.go` : streamer via `StorageVolUpload`/`Download`, ou refuser clairement quand le chemin cible du pool n'est pas local.
9. Espace de travail : `UNIHV_WORK_DIR` sur `/data` par défaut, contrôle `Statfs` avant démarrage de tout job, `tmpfs` du compose borné par `size=`.

**Débloque** : le différenciateur commercial n° 1, la DR, la restauration. Rien d'autre dans le plan n'a de valeur si ces trois-là produisent des VM vides.

**Critères d'acceptation**
- **V2V** : migrer une VM Linux 2 disques de l'hôte KVM vers l'hôte Hyper-V ; la démarrer sur la cible ; s'y connecter en SSH ; un fichier sentinelle écrit sur la source **avant** la migration est présent. `Get-VM | Select ProcessorCount, MemoryStartup` correspond exactement à la source ; `Get-VHD` liste 2 disques aux tailles source.
- **Restore** : sauvegarder une VM contenant une sentinelle, supprimer la VM, restaurer, démarrer, lire la sentinelle.
- **Intégrité** : corrompre un octet de l'objet dans le bucket ⇒ le restore refuse en nommant le mismatch d'empreinte. Un upload tronqué est enregistré `FAILED`.
- **Chiffrement** : les 8 premiers octets de l'objet valent `UNIHBK1\n`, `manifest.json` porte `"encrypted":true`, le magic qcow2 `QFI\xfb` est absent.
- **Réplication** : police à 60 s pendant 10 min avec `Retain=2` ⇒ exactement 2 réplicas sur la cible. Failover, écriture dans le réplica, failback ⇒ la modification est sur la source d'origine.
- **NAS** : configurer un backend NFS, lancer un backup, faire un `ls` **depuis le NAS** et trouver l'artefact ; `docker exec unihv ls /var/lib/libvirt/storage` est vide.
- **Espace** : sauvegarder une VM dont le disque dépasse la RAM hôte ⇒ succès, `free -m` sur l'hôte inchangé ; réduire le volume ⇒ échec immédiat « insufficient free space: need X, have Y ».
- Un test échoue si `io.Discard` réapparaît dans `migrate/`.

---

### V5 — Modèle de tâches asynchrone *(dépend de V3, parallélisable avec V4)*
**Objectif** : qu'une opération de 40 minutes soit possible et observable.

**Fichiers** : nouvelle migration `00NN_tasks.sql`, `store/tasks.go`, `vprovider/task.go`, `api/vm_mutations.go`, `api/tasks.go`, `api/router.go`, `migrate/`, `backup/`, `replication/`, `ui/src/components/RecentTasksBar.tsx`, `ui/src/lib/api.ts`.

**Effort** : **L** (4–5 semaines)

**Contenu**
Table `tasks` (id, kind, provider_id, entity_id, state, progress, message, error, actor, started_at, updated_at, finished_at) ; un worker propriétaire des mutations provider ; `GET /tasks`, `GET /tasks/{id}`, `POST /tasks/{id}/cancel` ; les routes de mutation retournent `202` + id de tâche. Les trois trackers en mémoire (V2V, backup, réplication) sont repliés dessus. `TaskTracker` évince les tâches terminales. `RecentTasksBar` cesse de lire l'audit (`:47-51`) et son filtre `running` cesse de retourner `false` en dur (`:60`).

**Débloque** : toute opération sur une VM de taille réelle ; V10 (UI).

**Critères d'acceptation**
- Cloner une VM de 200 Go depuis l'UI, fermer le navigateur, redémarrer le conteneur, rouvrir : la tâche est toujours listée avec une progression qui avance, et se termine avec succès.
- Une tâche interrompue par un redémarrage serveur est marquée `failed` avec une raison, jamais laissée `running`.
- 10 000 tâches terminées : la map en mémoire reste bornée.

---

### V6 — Cycle de vie des connexions *(parallélisable avec V4/V5)*
**Objectif** : que le produit soit exploitable une semaine d'affilée.

**Fichiers** : `store/hypervisors.go`, `store/storage_backends.go`, `provider/container_endpoint.go`, `api/hvconnections.go`, `api/container_endpoints.go`, `api/storage_backends.go`, `api/storage_enterprise.go`, `api/network_physical.go`, `api/alarms.go`, `api/replication.go`, `api/backups_vm.go`, `cmd/castor/main.go`, nouvelle migration (clés étrangères).

**Effort** : **M/L** (3–4 semaines)

**Contenu**
1. `PUT /{id}` sur les huit ressources porteuses de credentials, préservant le secret scellé sauf si un nouveau est fourni, reconstruisant le provider vivant **sous le même id**. `PATCH .../enabled`.
2. Goroutine superviseur : re-health-check périodique de chaque provider/endpoint enregistré, reconstruction avec backoff, déenregistrement des fantômes, `POST /vm/connections/{id}/reconnect`.
3. Clés étrangères réelles entre `replication_policies` / `vm_backups` / `vm_backup_policies` / `resource_pools` / `iso_replicas` et les connexions (SQLite applique `foreign_keys=ON`, `db.go:66`). Suppression d'une connexion : refus 409 listant les dépendances, ou cascade explicite.
4. Un échec de déchiffrement de secret est signalé comme tel, pas dégradé en credential vide (`api/hvconnections.go:171-179` et 5 autres sites).

**Critères d'acceptation**
- Faire tourner le mot de passe vCenter depuis l'UI : la police de sauvegarde attachée s'exécute au tick suivant, et le binding RBAC host-scopé de l'opérateur donne toujours accès — sans toucher la base.
- Redémarrer l'appliance vCenter (ou `systemctl restart libvirtd`) : l'UI repasse `connected` en < 2 min avec une ligne de log nommant la reprise, sans redémarrer le conteneur.
- Redémarrer avec une mauvaise `CASTOR_SECRET_KEY` : le statut de connexion indique « credential stocké non déchiffrable — la clé ne correspond pas », et un WARNING nommant le nombre de secrets illisibles apparaît au démarrage.

---

### V7 — Complétude par provider *(dépend de V3 ; les quatre sous-chantiers sont parallélisables entre eux)*
**Objectif** : que chaque bit de capacité annoncé corresponde à du code qui marche.

**Effort total** : **XL** (12–16 semaines réparties)

#### V7-A — Hyper-V (COM + WinRM + agent) — **L**, 5–6 semaines
`createVM` COM construit les `ResourceSettings` (mémoire, processeurs) puis `AddResourceSettings` par VHDX et par NIC synthétique, avec polling et rollback ; `Clone` réel via Export/Import ; `DeleteSnapshot` (absent de tous les builds) ; `PowerStop` gracieux via `Msvm_ShutdownComponent.InitiateShutdown` avec opération forcée séparée ; suppression du filtre `Caption='Virtual Machine'` localisé (`live_winrm.go:743,874,899,916,943,960`) ; WinRM : tous les disques et NIC avec tailles réelles, `VirtualQuantity` au lieu de `Limit`, énumération `MSCluster_Node`, VLAN et type de switch réels, somme des sockets ; CSV et partages SMB dans `listStorage` ; suppression de `csvOrDefault` (`provider.go:1029-1034`) ; `ClusterID` peuplé ; arbre de snapshots complet ; cache console WinRM.

#### V7-B — ESXi / vSphere — **L**, 4–5 semaines
`CloneVM_Task` réel ; `CreateVM` avec `DeviceChange` (disques + NIC + contrôleur SCSI) et refus explicite de TPM/SecureBoot/CloudInit ; `ReconfigureVM_Task` ; `Destroy_Task` vs `UnregisterVM` selon `DeleteDisks` ; `Quiesce` transmis ; `ClusterID` par jointure host→cluster (`live_convert.go:117-119` la connaît déjà) ; DVPG et VLAN réels ; `EventManager` (`CreateCollectorForEvents`) ; identité de volume = chemin datastore complet + `FileManager.DeleteDatastoreFile` pour les ISO ; `Config.Template` et vCLS → `Protected` ; `DeleteSnapshot` ; `EnterMaintenanceMode_Task` ; `NoPermission` → 403 ; mutex et abort sur `exportLeaseReader` ; suppression du snapshot éphémère `unihv-export`.

#### V7-C — Xen / XAPI — **L**, 4–5 semaines
`VM.clone`/`VM.copy` ; `VDI.create`+`VBD.create`+`VIF.create` sur `CreateVM` ; setters réels sur `ReconfigureVM` (ou retrait de `CapReconfigureVM`) ; `VM.destroy` propagé + `DeleteDisks` ; `VM.checkpoint`/`snapshot_with_quiesce` ; arbre de snapshots via `snapshot_of`/`parent` ; `DeleteSnapshot` ; enregistrements VBD/VDI/VIF réels ; `PBD.currently_attached` pour `Accessible` ; VLAN via `pool.create_VLAN` et lecture PIF ; `UploadISO` vers `/import_raw_vdi` ; `VM_guest_metrics` ; escalade `hard_shutdown` conditionnée au code de faute ; exclusion de dom0 ; mapping des codes XAPI manquants.

#### V7-D — KVM / libvirt — **M/L**, 3–4 semaines
Clone indépendant (`StorageVolCreateXMLFrom` ou backing file pour `Linked`, MAC omise) ; nom de volume complet + suffixe d'unicité + conflit sur volume préexistant ; `DeleteDisks` réel ; `CapBytes` rempli via `StorageVolGetInfo`/`DomainGetBlockInfo` ; credentials distants (`ConnectToURI` + dialers TLS/SSH déjà vendorés) câblés depuis `hvconnect/factory.go:44` ; `passwd` sur `<graphics>` ; `xorriso` dans l'image + staging des ISO cloud-init via `StorageVolUpload` ; MHz hôte réel au lieu de la constante 2000 ; migration cross-host atteignable (mapping host→URI libvirtd) ; nettoyage des artefacts sur création échouée ; `video` non-cirrus ; maintenance persistée.

**Critères d'acceptation communs** : la suite de conformité live de V0 passe à 100 % sur les quatre providers, y compris les assertions durcies (comptes de disques/NIC après création, indépendance du clone, disparition des volumes sur `DeleteDisks`). Les preuves manuelles par provider sont listées en §6.

---

### V8 — Surfaces manquantes *(parallélisable avec V7)*
**Objectif** : ce qu'un utilisateur venant de vCenter, Proxmox ou XO ouvre le premier jour.

**Effort** : **L** (6–8 semaines)

**Contenu**
1. **Console ESXi et Xen** — le manque le plus visible : les deux produits cités comme cibles de remplacement n'ont aucune console. ESXi : `object.VirtualMachine.AcquireTicket("webmks")` ; Xen : URI `/console?ref=`. `internal/guac/` proxifie déjà VNC/RDP. **M**, 2–3 semaines.
2. **Métriques d'hôte hyperviseur** : `hostMetrics` est implémenté sur les quatre providers et n'a **aucune route**. Ajouter `GET /vm/providers/{pid}/hosts/{hostID}/metrics`. **S**.
3. **Rétention de métriques** : anneau borné côté serveur par entité, pour que `MetricWindow.Since` sélectionne réellement des échantillons (débloque FinOps rightsizing, aujourd'hui structurellement mort). **M**.
4. **Guest info** sur ESXi/Xen/Hyper-V (ESXi récupère déjà la propriété `guest` et la jette, `live_vsphere.go:258-259`). **M**.
5. **Templates VM** sur les quatre providers + bibliothèque de contenu VM (images cloud avec empreintes), distincte du catalogue de conteneurs. **M/L**.
6. **Import OVA/OVF et export VM téléchargeable** (`vm.export` est une permission sans route). **L**.
7. **Événements hyperviseur routés** : `StreamEvents` n'a aucun consommateur en production ; ajouter une route et une timeline, et renommer la carte « Events » du détail VM qui interroge en réalité l'audit (`VirtualMachineDetail.tsx:933`). **M**.

**Critères d'acceptation** : ouvrir une console sur un invité ESXi réel et un invité XCP-ng réel et y taper ; tracer le CPU de l'hôte Hyper-V réel et le réconcilier avec le Gestionnaire des tâches ; demander une fenêtre de 15 min après 15 min d'uptime et obtenir plusieurs échantillons à timestamps croissants ; importer une OVA et démarrer la VM.

---

### V9 — Clusters, HA, DRS *(dépend de V7 pour `ClusterID`)*
**Objectif** : que le domaine cluster délivre autre chose que des lectures.

**Effort** : **L** (5–7 semaines)

**Contenu**
`VM.ClusterID` peuplé sur les quatre providers (fait en V7) ; garde de frontière de cluster réellement active dans `pickFailoverTarget` (`esxi.go:951-953`, aujourd'hui code mort) + `ResourcePool` dans le relocate ; mode maintenance sur ESXi (`EnterMaintenanceMode_Task`), Xen (`host.disable`+`host.evacuate`), Hyper-V (`Suspend-ClusterNode -Drain`), avec `CapMaintenance` annoncé seulement quand câblé, et persistance de l'état ; route `NodeState` (implémentée par les cinq providers, aucune route) ; émission de `EventHostStateChanged` (émis par zéro provider aujourd'hui) + watchdog serveur + politique de redémarrage = HA réelle ; déduplication des clusters entre providers agent ; pré-vol de compatibilité avant migrate/failover ; tables `cluster_policies` et `cluster_node_events`.

**Critères d'acceptation**
- Sur un cluster de 2 nœuds : `GET .../topology` retourne une `Placement` avec une entrée par VM ; `?cluster={cid}` retourne exactement ces VM ; l'écran Clusters affiche le vrai compte.
- Test unitaire : `pickFailoverTarget` ne retourne jamais un hôte d'un autre cluster, et retourne `("",false)` quand le cluster de la VM n'a pas d'autre hôte sain.
- Tuer un nœud d'un cluster de labo de 2 nœuds : la VM redémarre ailleurs dans un délai borné et configuré, la décision est dans l'audit.
- Entrer en maintenance avec évacuation laisse le nœud à zéro VM en marche, vérifié depuis l'outil natif (`esxcli`/`xe`/`Get-ClusterNode`).

---

### V10 — UI *(les items 1–3 peuvent démarrer immédiatement ; les autres dépendent de V7/V8)*
**Objectif** : que l'interface ne mente pas et soit utilisable au clavier.

**Effort** : **L** (6–8 semaines)

**Contenu**
1. `DataTable` prend une prop `error` et affiche un panneau distinct (message, `requestId`, bouton Retry) ; les 25 vues la passent ; script de lint CI interdisant `isLoading` sans branche d'erreur. **M**.
2. `<CapabilityGate>` sur les quatre boutons de hot-plug (`useVMActions.tsx:1464,1546,1704,1731`). **S**.
3. `FieldWrap` génère un id via `useId()` et l'applique à `htmlFor` et au contrôle ; `eslint-plugin-jsx-a11y` avec `label-has-associated-control` en erreur ; lignes de tableau et en-têtes de tri focalisables et activables au clavier avec `aria-sort` ; raisons de désactivation exposées via `aria-describedby` et non `title` sur un span ; `Modal` réutilise le piège de focus de `Drawer`. **M**.
4. Écran Hôtes hyperviseur (la tuile du dashboard pointe aujourd'hui sur la liste des hôtes Docker) ; affichage des capacités par provider/agent avec version d'agent vs minimum serveur ; UI Failover et panneau de recommandations DRS ; sélecteurs d'hôte/stockage à la place des champs texte libres pour la migration ; gating par capacité au lieu de `kind === "hyperv"` dans l'assistant de création ; erreurs persistantes avec historique et copie du `requestId` ; entrées de navigation pour les trois vues inatteignables ; réconciliation des trois permissions UI inexistantes et des trois routes « Test » inexistantes ; Ctrl+Alt+Del sur le chemin Guacamole. **L**.

**Critères d'acceptation**
- Test vitest : monter `VirtualMachines` avec la requête rejetée par `ApiError(405)` ⇒ le message d'erreur est rendu et « No virtual machines match » ne l'est pas.
- Test de couverture de gates : rendre chaque surface d'action avec un jeu de capacités vide ⇒ **tout** contrôle mutant est désactivé avec une raison non vide. Supprimer temporairement un `<CapabilityGate>` fait rougir la suite.
- `npm run lint` propre avec `jsx-a11y`.
- Parcours clavier complet : ouvrir une VM, trier par RAM, déclencher une action, sans souris.

---

### V11 — Décisions structurelles et opérabilité *(parallélisable dès V2)*
**Objectif** : un tiers peut installer, sauvegarder, mettre à jour et superviser.

**Effort** : **L** (5–7 semaines)

**Contenu**
1. **Décider et exécuter, pas laisser en l'état** :
   - **Postgres** : soit tout le store passe par `rebind()` (25 fichiers sur 30 à traiter), `0017` gagne un suffixe de dialecte, `seed.go` abandonne `INSERT OR IGNORE`, et la suite complète tourne contre un vrai Postgres en CI ; soit `store.Connect` **refuse** `postgres` avec une erreur explicite et l'option disparaît du compose et de `config.go`.
   - **Multi-tenant** : soit le middleware est monté, les routes `/tenants` existent, `CreateBinding` accepte `scopeType: "tenant"` et chaque liste filtre ; soit le vocabulaire disparaît du catalogue et la page UI est retirée. Entre les deux il n'y a rien d'honnête.
   - **Redis** : câblé à un consommateur réel avec mode dégradé documenté, ou supprimé de `config.go`, du compose et de `cache/redis.go`.
2. Runbook `docs/runbooks/unihv-install.md` : prérequis, génération des secrets, `--env-file` obligatoire, terminaison TLS, upgrade, rollback, sauvegarde/restauration couvrant **tout** `/data`.
3. Images UniHV publiées et versionnées ; `VERSION`/`COMMIT` via `git describe` (aujourd'hui littéraux `unihv`/`compose`, `docker-compose.unihv.yml:43-45`) ; agent signé Authenticode avec SHA-256 publié ; section Upgrade dans le runbook agent, et correction de ses deux critères impossibles (`hyperv-agent-mtls.md:60,67`).
4. Observabilité : `/metrics` Prometheus (`http_requests_total`, `http_request_duration_seconds`, `agent_rpc_duration_seconds`, `agent_sessions_connected`, `db_query_duration_seconds`, `build_info`) et une ligne de log JSON par requête portant le `request_id` existant. Aujourd'hui : 14 lignes de log pour tout le backend, aucune métrique.
5. Rétention : purge de `audit_log` sur le tick GC horaire existant, `GET /audit/export` NDJSON, quota total sur la bibliothèque ISO, appel de `DeleteExpiredHyperVAgentEnrollments` (fonction morte, `store/hyperv_agents.go:179-186`).
6. Checksums de migration + fixture de base pré-upgrade par version publiée ; `Migrate` refuse de démarrer si un corps de migration appliquée a changé.
7. `build.ps1` cible le compose UniHV avec `--env-file` ; TLS par défaut (bind `127.0.0.1:8080` + proxy, `CASTOR_TRUST_PROXY` câblé) ; limites `mem_limit`/`cpus`/`pids_limit` ; `env.example` exhaustif avec un script CI qui le diffe contre `config.Load` ; retrait du bind-mount `C:/Users/yleon/.kube` en dur ; suppression du fichier `]*"` de 0 octet à la racine.
8. `TouchHyperVAgent` au plus une fois par intervalle de heartbeat au lieu d'une fois par frame (`gateway.go:462`, ~10 UPDATE/s par console ouverte sur une base à `MaxOpenConns(1)`).

**Critères d'acceptation**
- Quelqu'un qui n'a jamais lu le dépôt suit le runbook sur une VM vierge et atteint une console fonctionnelle **plus** un agent `connected`. Chaque écart qu'il a dû inventer est enregistré comme bug de documentation.
- Sauvegarder, `docker compose down -v`, restaurer : l'agent précédemment enrôlé se reconnecte **sans ré-enrôlement**, chaque ligne d'`iso_artifacts` a son fichier, les credentials scellés se déchiffrent.
- `docker exec unihv castor version` affiche le `git describe` réel ; `Get-AuthenticodeSignature` sur l'exe agent retourne `Valid`.
- `curl localhost:8080/metrics | grep -c '^http_requests_total'` non nul ; `docker logs unihv | jq .` parse chaque ligne.
- Console ouverte 60 s : ≤ 3 `UPDATE` sur `hyperv_agents` (au lieu de ~600).

---

### Récapitulatif des dépendances et du parallélisme

```
V0 ─┬─────────────────────────────────────────────────────────────────►
    │  (filet de vérification — bloque tout le reste)
V1 ─┘  (honnêteté — parallèle avec V0)
        │
        ▼
       V2 ──────────────────────────────────────────────────────────►
        │  (échéances dures + sécurité)          V11 ────────────────►
        ▼                                         (opérabilité, dès V2)
       V3 ──────────────────────────────────────────────────────────►
        │  (élargissement des seams)
        ├──────────► V4 (pipeline de données) ───────────────────────►
        ├──────────► V5 (tâches async) ─────────────────────────────►
        ├──────────► V6 (cycle de vie connexions) ──────────────────►
        └──────────► V7 (A/B/C/D en parallèle) ──┬──► V9 (clusters/HA)
                     V8 (surfaces manquantes) ───┴──► V10 (UI)
```

**Peuvent tourner en parallèle** : V0∥V1 ; V4∥V5∥V6∥V7∥V8 une fois V3 terminée ; V7-A∥V7-B∥V7-C∥V7-D entre elles ; V11 en continu à partir de V2.
**Strictement séquentiel** : V0 → tout ; V3 → V4/V7 ; V7 → V9.

---

## 5. Définition de terminé

Une capacité compte comme terminée quand **les cinq** conditions sont vraies. Quatre sur cinq = non terminé.

| # | Condition |
|---|---|
| **1** | **Implémentation réelle** : la méthode appelle l'API native de l'hyperviseur et vérifie sa post-condition (relire l'objet, ou attendre le job jusqu'à un état terminal). Aucun chemin ne peut retourner `TaskSucceeded` pour un travail refusé. |
| **2** | **Bit de capacité honnête** : le bit n'est allumé que sur les builds où le transport existe. Un bit sans code atteignable est une régression, détectée par le test « bit ⇒ implémentation » de V0.5. |
| **3** | **UI** : l'affordance est gardée par ce bit et par la permission serveur exacte ; désactivée, elle affiche la raison de façon accessible ; l'échec s'affiche comme une erreur nommant la cause, jamais comme un état vide. |
| **4** | **Chemin d'erreur** : le refus de l'hyperviseur atteint l'opérateur avec sa propre phrase, mappé sur un statut HTTP correct (404 introuvable, 409 conflit, 422 spec invalide, 403 permission, 405 non supporté, 503 indisponible), et une entrée d'audit nomme la cible (`TargetType`/`TargetID`). |
| **5** | **Preuve** : soit un test automatique qui échoue si on annule la correction, soit une procédure manuelle écrite contre un hôte réel avec la commande native de vérification et son résultat attendu. Une preuve non reproductible ne compte pas. |

### Application aux capacités principales

| Capacité | Ce que « terminé » signifie concrètement |
|---|---|
| **PowerStart/Stop/Reset/Suspend** | Job interrogé jusqu'à état terminal ; « Shut Down Guest » et « Power Off » sont deux opérations distinctes ; preuve : événement 1074 sans 6008 pour la première, 6008 pour la seconde sur l'invité W2022 de référence. |
| **CreateVM** | vCPU, mémoire, chaque disque (à sa taille) et chaque NIC (sur le bon switch) présents ; `EntityID` = identifiant assigné par l'hyperviseur ; échec en cours de route ⇒ aucun orphelin. Preuve : `Get-VM`/`Get-VHD` ou `virsh dumpxml` ou `govc vm.info` correspondent exactement à la spec. |
| **Clone** | Backing indépendant, MAC distincte, les deux VM démarrent simultanément et voient chacune son propre système de fichiers. Preuve : sentinelle écrite dans le clone, mtime/contenu de l'image source inchangés. |
| **DeleteVM** | `DeleteDisks=true` supprime chaque volume possédé ; `false` les conserve. Preuve : `virsh vol-list` / listing datastore avant/après. |
| **Snapshot** | Nom, mémoire et quiesce honorés ou refusés explicitement ; l'arbre porte `ParentID`, `IsCurrent`, `HasMemory` ; `DeleteSnapshot` existe. Preuve : trois checkpoints, suppression du médian, chaîne re-parentée. |
| **Migrate** | Cible validée dans le même cluster, datastores et port groups vérifiés avant lancement ; un refus est un 422 nommant l'élément manquant. Preuve : migration réelle entre deux hôtes, `uptime` de l'invité préservé. |
| **Metrics** | Une fenêtre de 15 min retourne plusieurs échantillons à timestamps croissants ; aucun échantillon n'est produit quand aucun compteur n'a répondu. Preuve : CPU% conforme à l'outil natif à quelques points. |
| **Console** | Frappe clavier et souris parviennent à l'invité ; Ctrl+Alt+Del disponible sur les deux chemins ; la session se ferme quand la session UniHV est révoquée. Preuve : ouvrir, taper, révoquer, constater la fermeture. |
| **Backup/Restore** | L'artefact porte un SHA-256 vérifié, est chiffré, et le restore produit une VM qui démarre avec les données. Preuve : sentinelle, corruption d'un octet ⇒ refus. |
| **Réplication/Failover** | Le réplica contient les données, `Retain` est appliqué, le snapshot source est nettoyé, le failback fonctionne. Preuve : cycle complet failover/écriture/failback. |
| **V2V** | La VM cible démarre avec les données et les caractéristiques de la source. Preuve : SSH dans l'invité migré, lecture de la sentinelle. |
| **Cluster/HA** | `Placement` non vide, `?cluster=` filtre, un nœud mort provoque un redémarrage ailleurs. Preuve : nœud tué sur un cluster de labo. |
| **Maintenance** | Le drapeau natif de l'hyperviseur est posé, le nœud est à zéro VM en marche, l'état survit à un redémarrage du conteneur. Preuve : `esxcli`/`xe`/`Get-ClusterNode`. |

---

## 6. Architecture de test

### État mesuré

14,8 % de couverture Go, 0,6 % côté UI — mais le problème n'est pas la taille, c'est la **visée**. Quatre suites de conformité et 45 tests d'API pointent tous sur `vprovider/sim` (721 lignes), un paquet qui n'a lui-même aucun test. Deux tests **épinglent** le comportement défaillant (`authz/stepup_test.go:24-28`, `esxi/live_vsphere_test.go:196-204`), et un test de 66 lignes certifie du code que la production ne peut jamais atteindre (`backup_test.go:449-515`).

### Le minimum, par ordre de levier

**1. Rediriger la conformité existante sur les harnais live existants.** (V0.2)
L'assertion `conformance.go:243` — `ReconfigureVM did not apply VCPUs: got %d want 4` — est écrite et ne vise rien. Branchée sur vcsim, elle fait échouer ESXi immédiatement. C'est la correction la plus rentable du dépôt.

**2. Compiler Windows en CI.** (V0.1)
6 523 lignes typechecked pour la première fois, dont l'intégralité du binaire client.

**3. Deux tests génériques anti-fabrication.** (V0.4, V0.5)
- Backend dont chaque écriture échoue ⇒ aucune opération ne retourne `TaskSucceeded`.
- Chaque bit annoncé a une implémentation atteignable.
Ces deux-là auraient attrapé `CapClone`, `CapReconfigureVM`, `CapEvents`, `CapSnapshot`-sans-`DeleteSnapshot` et `CapStorageWrite` Xen.

**4. Corriger les deux tests qui bloquent les corrections.** (V2.5, V7-B)
Inverser `stepup_test.go:24-28`. Remplacer `live_vsphere_test.go:196-204` par un aller-retour `GetVM` et supprimer le contournement par nom à `:179-194`.

**5. Suite de sécurité.** (V2)
Connexion TOTP-enrôlée incapable de muter avant vérification ; N codes faux ⇒ verrouillage ; `/vm/bulk` ⇒ `aal_required` ; `GET /api/v1/nope` ⇒ 404 JSON ; les lignes d'audit portent `TargetType`/`TargetID` ; révocation d'agent ⇒ session tombée en < 1 s.

**6. Matrice de persistance.** (V11.1)
Paramétrer `newTestStore` par dialecte et exécuter store + api contre un vrai conteneur Postgres — ou refuser `postgres`. Checksums de migration et fixture pré-upgrade par version.

**7. Tests UI qui peuvent attraper un gate manquant.** (V10)
Test de couverture de gates (supprimer un `<CapabilityGate>` doit faire rougir) ; les 25 helpers de `rbac.ts` couverts (4 le sont aujourd'hui) ; `jsx-a11y` en CI.

**8. Couvrir les paquets à zéro test qui écrivent en production.** (V11)
`network/` 1 862 lignes (VLAN sur switchs de production, client SNMP fait main), `auth/` 696 lignes (décide qui est admin), `hvconnect/` 126 lignes (point unique credential→provider), `vprovider/sim/` 721 lignes (substrat de toute la suite). Fixtures de fil enregistrées : golden OVSDB transact, PDU SNMP, serveur LDAP de test, discovery+token OIDC.

**9. Rendre les skips bruyants.** (V0.6)
`realexport_test.go:20`, `realconv_test.go:23`, `migrate_test.go:113`, `live_vsphere_test.go:268` ne doivent plus disparaître silencieusement. Le cas `migrate_test.go:113` est particulièrement dangereux : le skip est **inversé**, donc CI (sans `qemu-img`) valide la branche « qemu-img absent » alors que l'image livrée (`Dockerfile:107` installe `qemu-utils`) prend toujours l'autre.

### Ce qui ne peut être prouvé que contre un hôte réel

Ces points sont dans le transport que le simulateur remplace ; aucune fixture ne les couvre.

**Hôte Hyper-V du client (W2022, 2 vCPU, agent)**
| Preuve | Procédure |
|---|---|
| Noms de classes de compteurs | `Get-CimClass -Namespace root\cimv2 -ClassName Win32_PerfFormattedData_*HyperV*` ⇒ figer la liste réelle ; CPU% d'une VM conforme au Gestionnaire Hyper-V à quelques points |
| Polling de job | Démarrer une VM avec une mémoire de démarrage > RAM libre ⇒ erreur portant `ErrorSummaryDescription` |
| Arrêt gracieux vs brutal | Événement invité 1074 sans 6008 / 6008 présent |
| `CreateVM` complet | `Get-VM \| Select ProcessorCount, MemoryStartup` + `Get-VHD` conformes à la spec |
| Filtre non localisé | Passer l'hôte en français, redémarrer VMMS, `ListVMs` retourne toujours les VM |
| Renouvellement de certificat | `UNIHV_AGENT_CERT_TTL=15m`, 45 min attaché, empreinte changée ≥ 3 fois, id inchangé |
| Résilience de service | Arrêter `vmms`, redémarrer l'hôte ⇒ reconnexion seule < 5 min, cause dans l'Observateur |
| Version d'agent | La table Connections affiche le `git describe` du binaire installé (aujourd'hui 0.7.0 alors que la source déclare 0.8.0 — **la vague console n'est déployée nulle part**) |

**vCenter réel** (le reste passe sur vcsim)
Expiration de session : laisser inactif 45 min puis power-cycler depuis l'UI. `NoPermission` : compte lecture seule ⇒ 403 nommant le privilège.

**Pool XCP-ng réel**
`xe-toolstack-restart` sur le master ⇒ reprise de l'inventaire en un cycle. `xe pbd-unplug` ⇒ SR inaccessible. Réseau VLAN 100 joignable uniquement sur son segment. Débit : `iperf` dans un invité ⇒ le graphe bouge (sinon l'hypothèse « champs dépréciés » est confirmée et le chemin RRD devient obligatoire). Les **noms de méthodes** d'écriture (`VM.clone` et jamais `VM.create`) se testent en CI sur fixture.

**Hôte libvirt (WSL)**
Indépendance du clone (`virsh dumpxml`, sentinelle, mtime source). Collision 8 caractères (`web-server-prod-01`/`-02` ⇒ deux volumes). `DeleteDisks` (`ls /var/lib/libvirt/images` avant/après). `qemu+ssh://` et `tls://` atteignant Healthy. cloud-init **depuis le conteneur** (prouve `xorriso` + `StorageVolUpload`). `virsh schedinfo` pour les MHz réels.

**Cluster de labo 2 nœuds** (à monter — n'existe pas aujourd'hui)
Maintenance avec évacuation, HA sur nœud tué, migration cross-host, `NodeState` d'un pair, topologie à 2 nœuds sur WinRM. C'est un prérequis matériel de V9 et il doit être budgété.

---

## 7. Registre de risques

| # | Risque | Impact | Mitigation |
|---|---|---|---|
| **R1** | **L'hôte de référence est saturé (2 vCPU ; `vmwp` consomme ~77 % d'un cœur rien qu'en capture de vignettes).** Toute mesure de latence ou de débit y est bruitée, et une console ouverte pendant un test fausse les résultats. | Preuves de performance non concluantes ; risque de « corriger » un problème de dimensionnement. | Séparer les preuves de **correction** (mesurables sur hôte saturé : la VM a-t-elle 2 disques ? le job a-t-il été interrogé ?) des preuves de **performance** (à réaliser sur un hôte dédié ≥ 4 vCPU). Ne jamais mesurer de latence console pendant une autre opération. Budgéter un second hôte Hyper-V pour V7-A et V9. |
| **R2** | **Développeur unique, déploiement unique.** L'environnement de test est la machine du développeur ; la seule installation client est en production. | Une régression atteint le client sans étape intermédiaire ; le bus factor est 1. | V0 avant tout : CI est le seul remplaçant possible du second développeur. Publier des images versionnées (V11) pour qu'un rollback existe. Documenter le runbook (V11) pendant que la connaissance est fraîche, pas à la fin. Interdire tout déploiement direct depuis l'arbre de travail : uniquement des images taguées. |
| **R3** | **L'arbre de travail diverge de `HEAD` de 131 fichiers / +2 956 lignes**, et six migrations SQL sont supprimées en local. | Un `git checkout` ou un merge perd des semaines ; l'état réel n'est reproductible par personne d'autre. | Committer par vague, jamais en un bloc. Traiter les migrations supprimées comme un incident à résoudre **avant** V0 : soit elles sont remplacées par des variantes à suffixe de dialecte, soit elles sont restaurées. Un dépôt dont le schéma n'est pas reconstructible depuis `main` ne peut pas être livré. |
| **R4** | **V4 est un développement neuf, pas une correction.** Le seam d'import de disque n'existe pour aucun provider (partiellement pour KVM, `live_libvirt.go:1952-1954`). L'estimation 10–14 semaines a une grande variance : `HttpNfcLease` et l'écriture VHDX côté agent sont des chantiers à part entière. | Le différenciateur principal glisse de plusieurs mois. | Découper V4 par provider et livrer dans l'ordre KVM → Xen → ESXi → Hyper-V (difficulté croissante). Chaque provider sans seam **refuse** explicitement (fait en V1), donc la valeur est livrable par incréments sans jamais mentir. |
| **R5** | **La correction TOTP casse un test existant** (`authz/stepup_test.go:24-28`) et le développeur qui la fait conclura peut-être que sa correction est fausse. | La faille de sécurité reste ouverte. | Inverser ce test **dans le même commit** que la correction, avec un commentaire qui cite ce document. |
| **R6** | **Deux domaines n'ont jamais été audités** : conteneurs/Swarm/K8s (6 905 lignes) et `provider/registry.go`. Il peut s'y trouver des bloquants du même rang que ceux listés ici. | Le plan est sous-dimensionné d'une quantité inconnue. | Onzième passe d'audit sur `provider/` + `cache/` + `compose/`, avec la même discipline mensonge/manquant/fragile, **avant** de figer le budget de V10 et V11. Ne pas promettre le « single pane VM + conteneurs » tant que cette passe n'a pas eu lieu. |
| **R7** | **Trois paquets qui écrivent en production ont zéro test** : `network/` (VLAN sur switchs), `auth/` (qui est admin), `hvconnect/` (credentials). Un client SNMP fait main non testé qui provisionne des VLAN sur un cœur de réseau est le plus grand rayon d'explosion du dépôt. | Coupure réseau chez un client. | Désactiver l'écriture réseau physique (bit de capacité éteint) jusqu'à couverture par fixtures. C'est une décision à prendre maintenant, pas après le premier incident. |
| **R8** | **La documentation dirige le travail.** Trois documents notent « livré » ce qui est bloquant et « manquant P0 » ce qui est construit. | Un sprint entier gaspillé à reconstruire ce qui existe, pendant que le pipeline de données reste vide. | V1.11 : re-dériver les trois documents depuis le code, chaque ligne portant son `fichier:ligne`. Vérification CI que chaque symbole Go nommé dans les guides existe. |
| **R9** | **Le mono-connexion SQLite** (`db.go:108`) sérialise toute lecture derrière toute écriture, et le modèle de tâches (V5) va y ajouter du trafic. | Dégradation de latence au moment où le produit devient utilisable. | Mesurer avant de changer : soak de 5 min avec 20 clients concurrents. Si la p99 est acceptable, garder et **remplacer le commentaire justificatif par la mesure**. Sinon, handle de lecture séparé. |
| **R10** | **Aucun cluster de labo n'existe.** V9 et une partie de V7-A ne sont pas prouvables sans deux nœuds. | Le domaine cluster reste à N1 quoi qu'on code. | Budgéter deux VM Windows Server en cluster de basculement (imbriqué acceptable) et un second hôte libvirt, avant le démarrage de V7. |
| **R11** | **L'agent déployé (0.7.0) n'est pas celui du dépôt (0.8.0).** La vague console est committée et tourne nulle part, et rien ne compare la version déclarée à un minimum serveur. | On croit tester ce qui tourne chez le client ; ce n'est pas le cas. | Faire du contrôle de version d'agent une sortie de V2 : stamp `-ldflags`, signature, minimum serveur, alerte de skew dans l'UI. Redéployer l'agent avant toute campagne de preuve sur hôte réel. |

---

## 8. Ce qu'il ne faut pas casser

Ces éléments sont vérifiés bons. Toute vague qui les dégrade est une régression, pas un compromis.

### Architecture
- **Le pattern de seam avec erreur dure quand live-mais-non-câblé** (ESXi `powerBackend`/`migrateBackend`/`resetBackend`/`failoverBackend`/`placementBackend`, Hyper-V `liveHonestCaps` à `provider.go:265`). C'est le modèle que V3 généralise ; ne pas l'abandonner en cours de route.
- **La dérivation stricte des capacités depuis les tokens hello de l'agent** (`hypervagent/provider.go:102-135`) : chaque bit est conditionné par `gateway.HasCapability`. Modèle à reproduire partout.
- **L'allowlist de la gateway** (`agentgateway/gateway.go:537-553`) : 15 méthodes, chacune annotée avec son token de garde. Correspondance à trois couches propre.
- **Les trois voies de dispatch de l'agent** (`main_windows.go:630-760`) : files bornées, message de refus nommant la voie saturée et précisant que la requête n'a **pas** été tentée.
- **Le squelette API** : une enveloppe d'erreur, un point de contrôle RBAC, chaîne fixe `AuditWrap → AAL → RequirePermission` sur ~200 routes, RBAC « on ne donne que ce qu'on détient », intersection des scopes de token, CSRF + Origin sur les mutations cookie.
- **Le gating d'extension côté API** (`vm_ext.go`, 15 sites) qui vérifie interface **et** bit avant dispatch. V2 doit l'étendre au cœur, pas le contourner.
- **Le mapper d'erreur VM** (`api/vm.go:32-59`) avec ses tests, qui préserve la phrase du provider et mappe l'agent indisponible en 503.

### Implémentations
- **KVM `guestShutdown`** (`live_libvirt.go:1005-1039` + `waitDomainStopped:1044-1056`) : escalade agent → ACPI → shutdown → destroy et **confirme** l'état terminal. Le seul provider du dépôt qui ne peut pas rapporter un arrêt qui n'a pas eu lieu. Modèle de référence.
- **Les handlers de checkpoint de l'agent** (`main_windows.go:1521,1554,1587) : relecture de `Get-VMSnapshot` par id, assertion de `ParentSnapshotId`, assertion de disparition. C'est le modèle que le reste du build COM doit copier.
- **`QemuImgConverter`** (`migrate/convert.go:48-101`) : passthrough uniquement en même format et justifié sur place ; refus sur format inconnu *« rather than emit a misnamed, unbootable disk »* ; refus si `qemu-img` absent ; sortie de `CombinedOutput` propagée. Le standard que le reste du pipeline doit atteindre.
- **La vague console Hyper-V native** : préfixe 4 octets big-endian (`console_pixels.go:18-31`), `png.BestSpeed` avec écriture directe de `Pix`, un seul memcpy `SafeArrayAccessData` (`live_windows_console.go:849-889`), clamp sur `Msvm_VideoHead` (`:787-797`), COM in-process (`main_windows.go:840-870`), cache console avec TTL (`live_windows_console.go:126-452`).
- **L'honnêteté de `ExportVM`** : erreur dure sur hyperv (`provider.go:806-810`), hypervagent (`:674-676`), kvm (`kvm.go:809-819`) ; flux réels sur esxi/xen.
- **Le dé-aliasing de `power_reset`** sur les quatre providers, verrouillé par tests.
- **KVM : métriques réelles** (zéro échantillon pour un domaine arrêté, CPU% dérivé de deux lectures `cpuTime`), hot-plug, redimensionnement, QoS, migration de stockage, agent invité, écriture réseau — tous des RPC libvirt authentiques. Secure Boot épingle le template OVMF MS-keys avec un chemin nvram par VM non tronqué et émet le SMM requis.
- **ESXi** : power réel avec `WaitForResult` et `mapVimErr`, vMotion réelle (y compris storage vMotion), export OVF via `HttpNfcLease`, métriques `PerformanceManager`, recommandations DRS.
- **Xen** : liveness d'hôte lisant `host_metrics.live` et rapportant `NodeUnknown` plutôt que de deviner.
- **L'inventaire COM enrichi** : `MaxInternalSize` VHDX via out-params `ExecMethod_`, jointure NIC→switch, dérivation du type de switch, OS/IP invité via KVP, états `MSCluster_Node`.
- **Le conteneur** : base slim dérivée de distroless, uid 65532 non-root, rootfs en lecture seule, `cap_drop ALL`, `no-new-privileges`, images épinglées, rotation des logs, arrêt gracieux.
- **Le cœur SQLite** : SQL paramétré partout (~205 sites, aucune injection trouvée), secrets scellés AES-256-GCM dans 9 tables et jamais en clair, discipline `json:"-"`, tokens d'API stockés en hash avec filtrage SQL d'expiration/révocation, bootstrap transactionnel en un coup, audit paginé par keyset, gating de dialecte des migrations (`migrate.go:46-60`).
- **UI** : l'architecture de gating (`CapabilityGate`, les ~25 helpers `gateVM*`), le `Drawer` avec piège de focus, restauration de focus et focus initial (`Drawer.tsx:74-107`) — que `Modal` doit copier, pas l'inverse.

### Tests
- **`kvm/power_reset_test.go`** : le patron de référence. `migratorBackend` (`:94-101`) embarque le sim et n'ajoute **que** l'interface qui force la branche live, puis vérifie que le modèle n'a **pas** bougé sur refus (`:118-120`).
- **Les tests anti-placeholder dédiés** : `hyperv/export_live_internal_test.go:32`, `kvm/export_live_test.go:55`, `xen/live_export_test.go:88`, `esxi/live_vsphere_test.go:249-252`. Ils ont attrapé ce que le sous-test `ExportVM` de la conformité (`conformance.go:417-437`, qui ne vérifie que `len(data) != 0`) ne pouvait pas voir.
- **`hyperv/console_pixels_test.go:42`** : épingle un fait de fil **mesuré** avec l'historique de l'échec en commentaire, et refuse les tampons trop longs comme trop courts au lieu de rogner.
- **`hypervagent/provider_test.go:82`** : épingle la matrice complète token → capacité, pour qu'un bit sans code casse le build au lieu de griser un bouton.
- **`authz/`** : 30 tests sur la crypto, le matching de scope, les TTL glissant et absolu, la garde d'auto-protection.
- **`api_test.go:193-202`** : CSRF réellement testé.
- **`api/vm_error_mapping_test.go`** : préservation du texte du provider, 503 sur agent indisponible, non classifié reste en 500.

---

### Note finale sur l'échelle

Le produit n'est pas « presque fini avec quelques bugs ». Il a un squelette solide — l'architecture de capacités, le seam provider, la chaîne RBAC, le conteneur, le cœur SQLite, la console native Hyper-V — et une couche fonctionnelle dont les trois différenciateurs commerciaux ne déplacent aucun octet. La distance jusqu'à un produit livrable à un tiers est de **13 à 17 mois pour un développeur seul**, dont environ la moitié dans deux vagues (V4 pipeline de données, V7 complétude providers) qui sont du développement neuf, pas de la correction.

La bonne nouvelle est que la première étape est courte et décisive : **V0 + V1, six à huit semaines**, produisent un système qui ne ment plus et dont chaque correction ultérieure est mécaniquement vérifiable. C'est la seule séquence qui rend le reste du plan tenable.
