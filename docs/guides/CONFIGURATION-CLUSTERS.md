# Configuration des clusters (HA / DRS / failover / maintenance) — UniHV

> **Ré-dérivé depuis le code le 2026-08-09** (plan V1 item 11). Chaque affirmation porte
> son `fichier:ligne`. La révision précédente de ce guide décrivait **six capacités qui
> n'existent dans aucun provider** : le failover Xen, le failover Hyper-V, le failover KVM,
> le mode maintenance ESXi, le mode maintenance Xen, le mode maintenance Hyper-V — plus une
> section « les alarmes déclenchent le failover » sans une seule ligne de code derrière.
> Un guide qui décrit une capacité inexistante coûte exactement autant qu'un bit de
> capacité mensonger : l'opérateur planifie une exploitation sur une fonction qui répondra
> **405**.
>
> Code : `server/internal/vprovider/{types,extended}.go` ·
> API : `server/internal/api/{vm_routes,vm_failover,maintenance,router}.go`.

---

## 0. Résumé exécutable — qui peut quoi

C'est la seule table à lire avant de planifier une exploitation.

| Capacité | KVM | Hyper-V | ESXi | Xen | Preuve |
|---|:-:|:-:|:-:|:-:|---|
| Lire les clusters (`GetClusterTopology`, `NodeState`) | ✅ | ✅ | ✅ | ✅ | `CapClusterTopology` + `CapNodeState` sur les 4 matrices |
| `VM.ClusterID` **utilisable** | ⚠️ constante | ❌ vide | ❌ vide | ✅ ref de pool réelle | KVM pose la constante `"kvm-logical-cluster"` sur **toute** VM (`kvm/kvm.go:215`, `kvm/libvirt.go:236`) — elle ne distingue rien. ESXi ne le pose que sur les **hôtes** (`esxi/live_convert.go:118`, `convertVM` ne le touche pas) ; Hyper-V idem (`live_windows.go:707`). Seul Xen pose une ref native (`xen/xen.go:137`, `xapi.go:174`) |
| **Failover** (`FailoverVM`) | ❌ **405** | ❌ **405** | ✅ | ❌ **405** | `esxi/esxi.go:956` est la **seule** implémentation de `FailoverVM` du dépôt |
| **Placement DRS** (lecture) | ❌ **405** | ❌ **405** | ✅ | ❌ **405** | `esxi/esxi.go:1038` est la **seule** implémentation de `PlacementRecommendations` |
| **Mode maintenance** (`EnterMaintenance`) | ✅ | ❌ **405** | ❌ **405** | ❌ **405** | `kvm/kvm_maintenance.go:47,118` est la **seule** implémentation ; `CapMaintenance` n'apparaît que dans `kvm/kvm.go:43` |
| Migration intra-plateforme | ❌ **refus** | ❌ **refus** | ✅ | ✅ | KVM : pas de mapping host→URI libvirtd (`kvm/kvm.go:838`) · Hyper-V : pas de `migrateBackend` (`hyperv/provider.go:810`) |
| HA automatique (redémarrage sur nœud mort) | ❌ | ❌ | ❌ | ❌ | **aucun provider n'émet `EventHostStateChanged`**, il n'y a ni watchdog ni politique de redémarrage |

> **Conséquence directe** : UniHV **pilote** la HA de la plateforme quand elle existe
> (vSphere HA, HA XenServer, MSCluster), il ne la **remplace pas** et ne la **déclenche
> pas** automatiquement. La seule bascule déclenchable depuis UniHV est
> `POST …/vms/{id}/failover` **sur ESXi**, et elle est manuelle.

---

## 1. Le concept de cluster

UniHV normalise chaque cluster natif en une entité unique
(`vprovider/types.go::Cluster`) :

```go
type Cluster struct {
    ID         string         // id natif (vSphere "domain-cNN", ref pool Xen, nom MSCluster)
    Name       string
    Kind       HypervisorKind // kvm | hyperv | vmware | xen
    ProviderID string
    HostIDs    []string       // nœuds membres
    HAEnabled  bool           // HA actif côté hyperviseur ?
    DRSEnabled bool           // ordonnanceur de placement natif actif ?
}
```

### D'où viennent réellement `HAEnabled` et `DRSEnabled`

| Plateforme | `HAEnabled` | `DRSEnabled` | Fiabilité |
|---|---|---|---|
| **ESXi** | `configuration.dasConfig.enabled` (`esxi/live_convert.go:144-145`) | `configuration.drsConfig.enabled` (`:147-148`) | **Réel** — lu sur le fil vSphere |
| **Xen** | `pool.ha_enabled` (`xen/live_records.go:129`) | — (pas d'équivalent XAPI) | **Réel** |
| **Hyper-V** | **codé en dur à `true`** (`hyperv/live_windows.go:765`, `live_winrm.go:464`) | — | ⚠️ **Fabriqué.** Le commentaire dit *« a failover cluster provides HA by definition »*, ce qui est faux : un cluster MSCluster peut avoir des groupes sans surveillance. Conséquence mesurable : la règle `cluster.ha_disabled` (`insights/insights.go:234`) est **structurellement inatteignable** sur la plateforme la plus concernée |
| **KVM** | — | — | libvirt n'a pas de cluster natif ; voir §6 |

### Ce que la topologie ne dit pas

`Topology` et `NodeState` sont lus à la demande et ne sont **pas** persistés. Il n'existe
aucune détection de nœud mort côté serveur : `EventHostStateChanged` est déclaré dans le
contrat et **émis par zéro provider**. Toute la §10 (« flux HA type ») décrit donc une
**procédure opérateur**, pas une automatisation.

---

## 2. Modèle de capabilities (pré-flight)

Les opérations cluster sont gated par la `CapabilityMatrix` (`vprovider/extended.go`) :
l'UI grise l'action **avant** le clic, et l'API répond `405` si le bit manque ou si
l'interface optionnelle n'est pas satisfaite.

| Bit | Token wire | Interface Go | Opération | Implémenté par |
|---|---|---|---|---|
| `CapClusterTopology` | `cluster_topology` | (cœur) | `GetClusterTopology` | 4/4 |
| `CapNodeState` | `node_state` | (cœur) | `NodeState` | 4/4 |
| `CapFailover` | `failover` | `FailoverProvider` | `FailoverVM` | **ESXi live seul** |
| `CapDRSPlacement` | `drs_placement` | `PlacementProvider` | `PlacementRecommendations` | **ESXi live seul** |
| `CapMaintenance` | `maintenance` | `MaintenanceProvider` | `EnterMaintenance` / `ExitMaintenance` | **KVM seul** |

Le double contrôle est réel et vérifiable : `api/vm_failover.go:28-29` type-asserte
`FailoverProvider` **et** vérifie `CapFailover`, `api/maintenance.go:27-30` fait de même
pour `MaintenanceProvider` + `CapMaintenance`.

### Matrice live ESXi — valeur exacte

```go
// esxi/live_vsphere.go:91
const LiveCaps = (FullCaps &^ vp.CapClone) | vp.CapStorageWrite | vp.CapNetworkWrite |
    vp.CapFailover | vp.CapDRSPlacement
```

> ⚠️ **`CapClone` a été retiré le 2026-08-09.** Il n'existe aucun `CloneVM_Task` dans le
> paquet : `Provider.Clone` copiait la structure Go et la passait à `createVM`
> (`CreateVM_Task` pour une machine **neuve**), donc un « clone » sur un vCenter réel
> produisait une VM **vide**, rapportée en tâche réussie, et démarrée si `PowerOn` était
> coché. `Clone` hard-erreure désormais sur le backend live (`esxi/esxi.go:564`).
> Le bouton Clone est grisé avec sa raison. Idem sur Xen (`xen/live_xapi.go:76`,
> `xen/xen.go:588`) et Hyper-V (`hyperv/provider.go:289-300,745`).
> **Seul KVM clone réellement** (`kvm/live_libvirt.go:576`).

Le backend **sim** ESXi garde `FullCaps` nu : il n'annonce ni `CapFailover` ni
`CapDRSPlacement`, donc ces routes répondent `405` tant que la connexion n'est pas
`connected`.

---

## 3. ESXi / vSphere — HA + DRS + failover

C'est la seule plateforme où le domaine cluster est exploitable de bout en bout.

### Pré-requis côté vCenter

1. Un **datacenter** + un **cluster** vSphere ;
2. les hosts ESXi ajoutés au cluster ;
3. **vSphere HA** : *Configure → vSphere Availability → Edit → Turn On vSphere HA* ;
4. **vSphere DRS** : *Configure → vSphere DRS → Edit → Turn On* (Fully Automated recommandé) ;
5. réseau **vMotion** configuré (obligatoire pour un failover à chaud).

### Lecture

Le backend govmomi interroge `ClusterComputeResource` via `property.Collector` :
`HAEnabled` ← `configuration.dasConfig.enabled`, `DRSEnabled` ←
`configuration.drsConfig.enabled` (`esxi/live_convert.go:144-148`), `HostIDs` ← `host[]`,
et la topologie ← `HostSystem.runtime.connectionState` / `inMaintenanceMode`.

### Endpoints

```bash
# Clusters du provider
curl https://unihv/api/v1/vm/providers/{providerID}/clusters -H "Cookie: …"
# Topologie (nœuds + états)
curl https://unihv/api/v1/vm/providers/{providerID}/clusters/{clusterID}/topology -H "Cookie: …"
# Recommandations DRS natives (backend live uniquement)
curl https://unihv/api/v1/vm/providers/{providerID}/clusters/{clusterID}/placement -H "Cookie: …"
```

Routes : `api/vm_routes.go:36,38,43`.

Le placement lit `ClusterComputeResource.Recommendation` plus la liste dépréciée
`drsRecommendation` (seul endroit où vSphere expose l'hôte de destination). DRS désactivé
ou cluster équilibré ⇒ **résultat vide, jamais fabriqué**
(`esxi/live_vsphere_placement.go`).

### Limite connue — la garde de cluster ne se déclenche jamais

`pickFailoverTarget` (`esxi/esxi.go:992-1022`) exclut correctement l'hôte de départ
(`:995`), les hôtes en maintenance (`:998`) et les hôtes déconnectés (`:1001`), puis choisit
le moins chargé. La garde de frontière de cluster est bien **écrite** :

```go
// esxi/esxi.go:1004-1006
if vm.ClusterID != "" && h.ClusterID != "" && h.ClusterID != vm.ClusterID {
    continue // keep the VM inside its own cluster (HA boundary)
}
```

…mais `convertVM` (`esxi/live_convert.go:18`) **ne pose jamais `ClusterID` sur une VM** —
seul `convertHost` (`:110`) le fait, à `:118`. Sur un backend live, `vm.ClusterID` est donc
toujours vide et la condition court-circuite : **rien ne garantit que la cible choisie
automatiquement appartienne au cluster de la VM.**

**Passez toujours un `targetNodeId` explicite** tant que `VM.ClusterID` n'est pas peuplé
(plan V7-B pour la jointure host→cluster, V9 pour la garde).

---

## 4. Xen — le pool XAPI comme cluster

Le **pool** est le cluster. Le master (`pool.get_all_records`) fournit :

- `Cluster.HostIDs` ← membres du pool ;
- `Cluster.HAEnabled` ← `pool.ha_enabled` (`xen/live_records.go:129`) ;
- `Cluster.ID` ← ref opaque du pool.

La migration intra-pool utilise `VM.pool_migrate` (`CapMigrate`, `xen/xen.go:645`) et elle
est réelle.

> ❌ **Il n'y a pas de failover Xen.** `xen` n'implémente pas `FailoverProvider` et
> n'annonce pas `CapFailover` ; `POST …/vms/{id}/failover` répond **405**.
> La révision précédente affirmait *« le failover réutilise cette primitive quand un host
> sain existe dans le pool »* — cette phrase ne correspond à aucune ligne de code.
> Pour évacuer un hôte XCP-ng, utilisez `xe` directement, ou la HA XenServer si elle est
> activée sur le pool.

```bash
# Activation de la HA côté pool (à faire dans Xen, pas dans UniHV)
xe pool-ha-enable
xe host-set-ha-enabled host=<host-uuid> enabled=true
```

UniHV **reflète** cet état dans `Cluster.HAEnabled` ; il ne le pilote pas.

---

## 5. Hyper-V — Failover Clustering (MSCluster)

### Pré-requis côté Windows

```powershell
Install-WindowsFeature -Name Failover-Clustering, RSAT-Clustering -IncludeManagementTools
Test-Cluster -Node "HV1","HV2","HV3"
New-Cluster -Name "HV-Cluster" -Node "HV1","HV2","HV3" -StaticAddress 10.0.0.50
```

### Lecture par UniHV

Le transport **COM** (`hyperv/live_windows.go:682-760`) énumère réellement
`MSCluster_Cluster` et `MSCluster_Node` dans `root\MSCluster`, avec repli propre quand la
fonctionnalité Failover Clustering n'est pas installée. `Cluster.ID` ← nom du cluster,
`Cluster.HostIDs` ← `MSCluster_Node.Name`.

Deux réserves à connaître avant de s'appuyer dessus :

| Réserve | Effet | Preuve |
|---|---|---|
| `Cluster.HAEnabled` est **codé en dur à `true`** | la règle `cluster.ha_disabled` (`insights/insights.go:234`) ne peut jamais se déclencher sur Hyper-V | `live_windows.go:765`, `live_winrm.go:464` |
| Le transport **WinRM** dépend du module `FailoverClusters` | `listClustersScript` fait `Get-Cluster` puis `@($c.Nodes.Name)` (`live_winrm.go:806-810`) : l'énumération paraît complète, et si le module est absent **aucun cluster** n'est rapporté (comportement honnête). *L'audit du 2026-08-09 affirmait « un seul nœud rapporté » ; l'affirmation n'a pas été reproductible dans le code et est retirée ici en attendant une mesure sur un cluster réel de 2 nœuds.* Si elle se confirme, la règle `cluster.single_host` (`insights/insights.go:221-237`) émettra un critique permanent | `live_winrm.go:806-810` |

> ❌ **Il n'y a pas de failover Hyper-V, ni de mode maintenance Hyper-V.** Aucun
> `FailoverVM`, aucun `EnterMaintenance`, aucun `Suspend-ClusterNode` dans le dépôt.
> `Move-VM` n'est pas non plus câblé : `MigrateVM` hard-erreure sur les deux transports
> live (`hyperv/provider.go:810`). Utilisez le Gestionnaire du cluster de basculement.

---

## 6. KVM — cluster logique multi-nœuds

libvirt n'a pas de cluster natif. UniHV modélise un cluster logique :

1. enregistrer **N connexions KVM** (une par nœud physique) ;
2. regrouper les hôtes par `labels` / convention de nommage côté inventaire.

> ⚠️ **La migration cross-hôte KVM n'est pas atteignable aujourd'hui.** Le provider ne
> sait pas résoudre l'URI libvirtd d'un pair depuis un identifiant d'hôte logique, et
> `MigrateVM` **retourne une erreur explicite** au lieu de faire semblant
> (`kvm/kvm.go:838`, commentaire à `:35-37`). Par conséquent :
> **`EnterMaintenance(evacuate: true)` sur un multi-nœuds KVM rapportera une évacuation
> incomplète**, pas un succès.

### Mode maintenance KVM — la seule implémentation du dépôt

`kvm/kvm_maintenance.go:47` est le modèle d'honnêteté à copier ailleurs. Ses trois issues :

| Situation | Message rendu |
|---|---|
| Hôte unique, `evacuate=true` | `host marked maintenance; no evacuation target (single host) — running VMs left in place` |
| Toutes les VM migrées | `host marked maintenance; evacuated N running VM(s) to <target>` |
| Migration partielle | `host marked maintenance; evacuation INCOMPLETE: N of M running VM(s) moved to <target>, K still on <host> (first error: …)` |

Le troisième cas est le point important : le message **ne commence pas** par une
affirmation d'évacuation quand l'hôte n'a pas été vidé, et il **nomme les VM restées en
place**. C'est `MigrateVM` — qui erreure plutôt que de prétendre — qui est la source de
vérité du compte, pas une hypothèse.

**Limite** : l'état maintenance vit dans une map en mémoire (`p.maint`) et **ne survit pas
à un redémarrage du conteneur** (plan V7-D).

---

## 7. Failover HA — `POST /vms/{id}/failover`

**ESXi live uniquement.** Sur KVM, Xen et Hyper-V cette route répond `405`
(pré-flight : le bouton est grisé avant le clic).

```mermaid
sequenceDiagram
    participant U as Opérateur (UI)
    participant A as API UniHV
    participant P as FailoverProvider (ESXi)
    participant VS as vCenter

    U->>A: POST /vm/providers/{pid}/vms/{vid}/failover {targetNodeId:""}
    A->>A: type-assert FailoverProvider + CapFailover (sinon 405)
    A->>P: FailoverVM(ctx, vmID, "")
    P->>P: choisir un host sain (⚠️ garde de cluster inactive, esxi.go:1004-1006)
    P->>VS: VirtualMachine.Relocate (RelocateVM_Task) priority=HighPriority
    VS-->>P: tâche terminée
    P-->>A: Task{state:done}
    A-->>U: 200 Task
```

```bash
curl -X POST https://unihv/api/v1/vm/providers/{providerID}/vms/{vmID}/failover \
  -H "Cookie: castor_session=…" \
  -d '{"targetNodeId":"host-7"}'   # préférez un id explicite (voir §3, limite connue)
```

- **Permission** : `vm.failover` + AAL 2 (`api/vm_routes.go:77-78`) ;
- **Backend** : `VirtualMachine.Relocate` avec
  `VirtualMachineRelocateSpec{Host: targetHostRef}`, priorité
  `VirtualMachineMovePriorityHighPriority`, capé à 30 min
  (`esxi/live_vsphere_failover.go`) ;
- VM allumée → **vMotion** ; VM éteinte → relocate à froid.

> **Ce n'est pas de la HA.** C'est une relocalisation déclenchée par un humain. Un nœud
> qui tombe ne déclenche rien : UniHV n'a pas de watchdog et aucun provider n'émet
> `EventHostStateChanged`. Pour un redémarrage automatique, la HA doit être activée
> **dans vSphere**.

---

## 8. Placement DRS — `GET /clusters/{id}/placement`

Lecture **read-only** des recommandations natives. **ESXi live uniquement** (405 ailleurs).

```bash
curl https://unihv/api/v1/vm/providers/{providerID}/clusters/{clusterID}/placement \
  -H "Cookie: castor_session=…"
```

**Permission** : `inventory.read` (`api/vm_routes.go:43`). Réponse :

```jsonc
[
  { "vmId":"vm-42","vmName":"db-prod",
    "targetNodeId":"host-7","targetName":"esxi7.lab",
    "reason":"balance-load","priority":2 }   // 1=haute, 5=basse
]
```

> Priorité inversée vs vSphere : DRS note 1..5 (5 = confiance max) → UniHV
> `priority = 6 - rating`. Voir `esxi/live_vsphere_placement.go`.
>
> UniHV **n'applique jamais** une recommandation automatiquement, et n'en fabrique jamais :
> DRS désactivé ⇒ liste vide.

---

## 9. Mode maintenance + évacuation

**KVM uniquement.** Sur ESXi, Xen et Hyper-V ces deux routes répondent `405`.

```bash
# Entrer en maintenance, avec évacuation des VM en marche
curl -X POST https://unihv/api/v1/vm/providers/{providerID}/hosts/{hostID}/maintenance \
  -H "Cookie: castor_session=…" -d '{"evacuate":true}'

# Sortir de maintenance
curl -X DELETE https://unihv/api/v1/vm/providers/{providerID}/hosts/{hostID}/maintenance \
  -H "Cookie: castor_session=…"
```

- **Permission** : `vm.host.maintenance` + AAL 2 (`api/router.go:599-602`) — ce n'est
  **pas** `vm.maintenance`, qui n'existe pas dans le catalogue ;
- corps absent ou vide ⇒ `evacuate=false` (`api/maintenance.go:32-38`).

| Plateforme | `EnterMaintenance` | État |
|---|---|---|
| **KVM** | flag maintenance + `MigrateVM` des domaines actifs, avec compte-rendu honnête | ✅ implémenté, non persisté |
| **ESXi** | *serait* `HostSystem.EnterMaintenanceMode_Task` | ❌ **non implémenté** — plan V9 |
| **Xen** | *serait* `host.disable` + `host.evacuate` | ❌ **non implémenté** — plan V7-C/V9 |
| **Hyper-V** | *serait* `Suspend-ClusterNode -Drain` | ❌ **non implémenté** — plan V9 |

---

## 10. Procédure de bascule sur panne d'un nœud ESXi

Il n'y a **aucune automatisation**. Voici la procédure réelle, telle que le code la permet.

```mermaid
flowchart TB
    subgraph CL["Cluster vSphere (3 nœuds, datastore partagé)"]
        N1["ESXi-1 · up"]
        N2["ESXi-2 · up"]
        N3["ESXi-3 · down ⚠️"]
        DS[("Datastore partagé VMFS/NFS")]
        N1 -.shared.-> DS
        N2 -.shared.-> DS
        N3 -.shared.-> DS
    end

    OP["Opérateur"]
    OP -->|"1 · GET .../topology → NodeDown"| A["API UniHV"]
    OP -->|"2 · POST .../vms/{id}/failover<br/>avec targetNodeId explicite"| A
    A -->|"3 · RelocateVM_Task priority=high"| VS["vCenter"]
    VS -->|"4 · relocalise"| N2
    OP -->|"5 · GET .../topology → confirmation"| A

    HA["vSphere HA (si activée)"] -.redémarre seule, hors UniHV.-> N2
```

1. UniHV **affiche** `NodeState = down` — il ne le détecte pas tout seul, il faut regarder
   ou interroger la route ;
2. l'opérateur déclenche `POST /vms/{id}/failover`, de préférence avec un `targetNodeId`
   explicite (§3, limite connue) ;
3. vSphere relocalise via le datastore partagé ;
4. la vérification se fait en relisant la topologie.

Si **vSphere HA** est activée côté cluster, elle redémarrera les VM **d'elle-même**, sans
UniHV. C'est le chemin recommandé pour la production.

---

## 11. Alarmes

Le moteur d'alarmes (`server/internal/alarms`, API `api/alarms.go:466-487`) évalue des
seuils sur CPU / mémoire / stockage / état et notifie par **webhook HTTP réel** ou **SMTP
réel** (`alarms/alarms.go:119,121`).

> ❌ **Les alarmes ne déclenchent aucun failover.** `grep -i failover server/internal/alarms/`
> ⇒ **zéro résultat**. Il n'y a pas de moteur d'action, seulement de la notification.
> La révision précédente de ce guide affirmait le contraire.

> ⚠️ **Deux métriques sur trois sont fausses aujourd'hui.** `metricValue`
> (`alarms/alarms.go:607-620`) retourne `0` pour la mémoire quand `MemLimitBytes == 0`, et
> `vmReading` / `hostReading` posent `hasData = true` **inconditionnellement**
> (`:564`, `:588`). Résultat : une alarme « mémoire > 90 % » ne se déclenche **jamais**, et
> une alarme « mémoire < 10 % » se déclenche **partout**. `dsReading` (`:592-604`) fait la
> distinction correctement — c'est le modèle. Correction planifiée : `metricValue` retourne
> `(float64, bool)` (plan V1.7).
>
> N'appuyez aucune exploitation sur une alarme mémoire tant que ce point n'est pas corrigé.
> Les alarmes d'**état** (`MetricState`) et de **stockage** sont fiables.

---

## Références code

- Entités cluster : `server/internal/vprovider/types.go`
- Interfaces optionnelles + bits : `server/internal/vprovider/extended.go:361,377,380`
- API failover : `server/internal/api/vm_failover.go` (routes : `vm_routes.go:74-78`)
- API maintenance : `server/internal/api/maintenance.go` (routes : `router.go:589-602`)
- API clusters : `server/internal/api/vm_routes.go:36,38,43`
- Failover + placement ESXi : `esxi/esxi.go:956,1038`,
  `esxi/live_vsphere_{failover,placement}.go`
- Maintenance KVM : `kvm/kvm_maintenance.go:47,118`
- Lecture cluster : `esxi/live_convert.go:144-148`, `xen/live_records.go:129`,
  `hyperv/live_windows.go:682-760`
- Suite de conformité (y compris les harnais live) :
  `server/internal/vprovider/conformance/conformance.go:87,791,1007`
