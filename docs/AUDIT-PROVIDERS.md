# Audit Expert — Providers Hyperviseurs UniHV

> Audit multi-hyperviseurs (KVM/libvirt, Hyper-V/WMI, ESXi/govmomi, Xen/XAPI).
> Réalisé par l'agent `multi-hypervisor-expert`. Destiné à être fusionné avec 4 autres audits.
> Base de code audée : `server/internal/vprovider/{kvm,hyperv,xen,esxi}/`, `server/internal/hvconnect/`,
> `server/internal/store/hypervisors.go`, `server/internal/authz/crypto.go`, `server/internal/config/config.go`.
> Date : 2026-07-09.

## Synthèse exécutive

Les 4 providers respectent le contrat `HypervisorProvider` (`server/internal/vprovider/vprovider.go:64`) et passent
la suite de conformance en mode simulateur (FullCaps + ReadOnlyCaps). L'architecture en « seam » (core pure-Go +
backend injectable) est saine et symétrique au domaine conteneurs (ADR-CASTOR-002 / ADR-UNIHV-002).

**Cependant, il existe une asymétrie majeure de maturité entre le provider KVM et les 3 autres :**

| Provider | Core contrat | Extensions live (console/storage/hotplug/agent/QoS/...) | Métriques live | Événements live | Maintenance |
|---|---|---|---|---|---|
| **KVM** | ✅ complet | ✅ quasi-complet (10/10 bits d'extension) | ✅ réel (libvirt RPC) | ✅ réel (polling state) | ✅ CapMaintenance |
| **ESXi** | ✅ complet | ❌ 0/10 (govmomi sous-utilisé) | ❌ fabriqués (fixture) | ❌ snapshot one-shot | ❌ |
| **Xen** | ✅ complet | ❌ 0/10 (XAPI sous-utilisé) | ❌ fabriqués (fixture) | ❌ snapshot one-shot | ❌ |
| **Hyper-V** | ✅ complet | ⚠️ 3/10 (console/network/storage write) | ❌ fabriqués (fixture) | ❌ snapshot one-shot | ❌ |

**3 bugs d'intégrité P0** (violation du principe « pas de faux succès » de `travaux.md §7.4`) :
les providers **ESXi, Xen, Hyper-V** annoncent `CapMetrics`/`CapEvents` et retournent, sur un hôte **réel**,
des **valeurs fabriquées** (fixture déterministe) au lieu de brancher les APIs natives
(vSphere PerformanceManager, XAPI RRD, Hyper-V Measure-VM / WMI events). Seul KVM fait la type-assertion
`metricsBackend`/`eventBackend` correctement (`kvm.go:776`, `kvm.go:856`).

---

## 1. KVM / libvirt

### A. État de l'implémentation

**Fichiers** : `server/internal/vprovider/kvm/kvm.go`, `libvirt.go`, `live_libvirt.go`, `live_metrics.go`,
`kvm_maintenance.go`, `cloudinit.go`, `sysprep.go`, `resource_qos.go`, `sim_backend.go`.

**Caps déclarées** : `FullCaps` (`kvm.go:34`) couvre tout le contrat core + `CapMaintenance` + `CapTemplates`.
Le live backend ajoute `LiveCaps` (`live_libvirt.go:76`) = FullCaps + 10 bits d'extension :
`CapConsole | CapNetworkWrite | CapStorageWrite | CapHotPlug | CapGuestAgent | CapDiskResize |
CapResourceControl | CapDiskQoS | CapStorageMigrate`.

| Méthode contrat | État | Notes |
|---|---|---|
| Identity/Health/Close | ✅ | `HealthCheck` fait un `ConnectGetLibVersion` actif (`live_libvirt.go:185`) |
| ListHosts/VMs/Clusters/Storage/Networks | ✅ | `ConnectListAllDomains`, `NodeGetInfo`, `ConnectListAllStoragePools`, `ConnectListAllNetworks` |
| GetVM | ✅ | `DomainGetXMLDesc` parsé |
| CreateVM | ✅ | `DomainDefineXML` + cloud-init NoCloud seed (`cloudinit.go`) + sysprep (`sysprep.go`) + CPU topology + TPM/SecureBoot + templates |
| PowerOp | ✅ | `DomainCreate/Shutdown/Destroy/Reset/Suspend/Resume` ; shutdown préférentiel via qemu-ga (`kvm.go:446`) |
| DeleteVM | ✅ | `DomainUndefineFlags` ; force -> destroy d'abord |
| ReconfigureVM | ✅ | `DomainSetVcpusFlags`/`DomainSetMemoryFlags` (CONFIG+LIVE) + resources (`<cputune>`/`<memtune>`) |
| Snapshot/Revert/ListSnapshots | ✅ | `DomainSnapshotCreateXML`/`DomainRevertToSnapshot`/`DomainListAllSnapshots` |
| Clone | ✅ | virt-clone équivalent (deep-copy domain) |
| MigrateVM | ✅ | `DomainMigratePerform3Params` (live/offline) |
| ExportVM | ✅ | `qemu-img convert` pour disques file-backed ; non-file (block/RBD/iSCSI) -> `errNoRealDisk` -> `ErrUnsupported` (`kvm.go:697`) — **comportement honnête** |
| GetClusterTopology/NodeState | ✅ | cluster logique (KVM n'a pas de cluster natif) |
| GetMetrics | ✅ **RÉEL** | `live_metrics.go` : `DomainGetInfo` (cpuTime 2 reads), `DomainMemoryStats`, `DomainInterfaceStats`, `DomainBlockStats` ; **VM éteinte -> 0 samples** (`live_metrics.go:96`) |
| StreamEvents | ✅ **RÉEL** | `eventBackend` polling `DomainGetState` |
| **Extensions** (Console/NetworkWrite/StorageWriter/DeviceManager/GuestAgent/DiskResizer/ResourceController/DiskQoSManager/StorageMigrator/MaintenanceProvider/TemplateManager/SnapshotManager) | ✅ quasi-tout | implémentés derrière `extBackend` |

**Conformance** : `TestKVMConformance_FullCaps` + `ReadOnlyCaps` passent (`kvm_conformance_test.go`) — **mais
uniquement contre le sim_backend**. Le live backend n'est **pas** exercé par la gate de conformance.

**Qualité du code** :
- ✅ Gestion d'erreurs fine : `fail()` distingue erreurs transport (-> unhealthy) vs erreurs logiques libvirt (`libvirt.Error`) (`live_libvirt.go:215`).
- ✅ Mapping d'états libvirt -> contrat fidèle et documenté (`libvirt.go:14-67`).
- ❌ **Aucun timeout par RPC** : le seam `libvirtBackend` ne prend pas de `context.Context`. Les appels
  `l.ConnectListAllDomains` etc. sont synchrones et **sans délai**. Un `libvirtd` bloqué fige la goroutine
  indéfiniment. Seul `net.DialTimeout(15s)` (`live_libvirt.go:103`) protège la connexion initiale.
- ❌ **Aucun retry/backoff** : `fail()` marque unhealthy mais aucune reconnexion automatique.
- ⚠️ Le cache `domHandles` est rafraîchi à chaque `listDomains()` mais les write paths le réutilisent sans
  vérifier la fraîcheur — possible race si le domaine est supprimé entre list et write.

### B. Méthode de connexion actuelle

- **Transport** : libvirt RPC wire protocol via `github.com/digitalocean/go-libvirt` (pure-Go, **sans CGO**,
  aucun build tag — conforme à D-005/D-007). Socket unix (défaut `/var/run/libvirt/libvirt-sock`) ou TCP.
- **Construction** : `hvconnect.Build` -> `kvm.NewLiveWithID(conn.ID, ep)` (`factory.go:39`). **N'utilise
  PAS `conn.Username`/`conn.Password`** — seul l'endpoint est passé.
- **Credentials** : **AUCUN** au niveau libvirt pour la connexion actuelle. Le store seal les credentials
  (`SecretEnc` AES-256-GCM, `store/hypervisors.go:11`), mais pour KVM ils ne sont **jamais transmis** au
  backend. Cela fonctionne uniquement en socket unix local (auth via permissions fichier) ou TCP sans auth.
- **Sécurité** : libvirt supporte TLS (port 16514) + SASL (digest-md5/gssapi) pour TCP, mais **non câblé**
  ici. `InsecureTLS` est ignoré pour KVM. La gestion KVM **distante** est donc effectivement cassée.

### C. Gestion des clusters

- KVM/libvirt n'a **pas de cluster natif**. Le provider modélise **un cluster logique unique**
  (`clusterID = "kvm-logical-cluster"`, `kvm.go:118`) groupant les hôtes connus.
- `HAEnabled = false` (libvirt n'a pas de HA built-in, `kvm.go:368`).
- `GetClusterTopology`/`NodeState` implémentés (`kvm.go:755`, `kvm.go:773`) — retournent la topologie logique.
- **`CapMaintenance` implémenté** (`kvm_maintenance.go`) : `EnterMaintenance` avec évacuation (live-migrate
  des VMs running vers un autre hôte), gestion du cas single-host (note honnête « no evacuation target »).
- ❌ **Pas de HA/failover réel** : pas d'auto-restart de VM sur panne d'hôte (cohérent avec libvirt, mais à
  documenter comme limitation vs vSphere HA / Proxmox HA).

### D. Recommandation connexion KVM

| Méthode | Verdict | Justification |
|---|---|---|
| **API native libvirt RPC (actuel)** | ✅ **PRIMAIRE** | C'est l'API officielle, la plus complète, pure-Go. Supporte TLS + SASL. Aucune raison de la remplacer. |
| Agent UniHV dédié | ⚠️ Complément uniquement | Utile pour ops host-level hors-libvirt (swtpm setup, OVMF vars, hugepages, bridges hors-libvirt, MAJ paquets). Pas un remplacement. |
| SSH | ⚠️ Fallback/tunnel | Pour tunneliser le socket unix distant (`ssh -L /var/run/libvirt/libvirt-sock:/var/run/libvirt/libvirt-sock`) quand TLS n'est pas déployé. Insuffisant seul (pas de live migration/console native). |
| WinRM | N/A | Linux uniquement. |

**Action requise** : câbler SASL/TLS — `hvconnect.Build` doit passer `conn.Username`/`conn.Password` à
`kvm.NewLiveWithID` et le live backend doit invoquer `libvirt.Connect` avec auth callback SASL. Ajouter le
scheme `tls://` et `sasl://` à `parseEndpoint` (`live_libvirt.go:97`).

---

## 2. Microsoft Hyper-V

### A. État de l'implémentation

**Fichiers** : `server/internal/vprovider/hyperv/provider.go`, `hyperv.go`, `live_windows.go` (//go:build windows), `sim_backend.go`.

**Caps déclarées** : `FullCaps` (`provider.go:33`) = contrat core uniquement (pas de Maintenance/Templates/
HotPlug/GuestAgent/DiskResize/ResourceControl/DiskQoS/StorageMigrate). Le live backend Windows ajoute
`liveFullCaps` (`live_windows.go:62`) = FullCaps + `CapConsole | CapNetworkWrite | CapStorageWrite`.

| Méthode contrat | État | Notes |
|---|---|---|
| Core inventory/lifecycle/snapshots/clone/migrate | ✅ | via WMI `Msvm_*` (DefineSystem/DestroySystem/RequestStateChange/CreateSnapshot/ApplySnapshot) |
| ExportVM | ✅ | `liveExportVM` (`live_windows.go:1516`) stream les VHDX réels depuis `Msvm_StorageAllocationSettingData.HostResource` ; VM allumée -> `ErrConflict` |
| GetClusterTopology/NodeState | ✅ | Failover Cluster (`MSCluster_*`) |
| GetMetrics | ❌ **FABRIQUÉ** | `provider.go:605` génère une fixture déterministe **même sur host live**. Pas de type-assertion `metricsBackend`. `Measure-VM` (resource metering) non câblé. |
| StreamEvents | ❌ **SNAPSHOT** | `provider.go:640` émet un seul event par VM puis ferme. Pas de subscription WMI `__InstanceModificationEvent`. |
| Extensions | ⚠️ partiel | Console (RDP/VMConnect), NetworkWrite, StorageWrite oui. **Manquent** : HotPlug, GuestAgent, DiskResize, ResourceControl, DiskQoS, StorageMigrate, Maintenance, Templates, SnapshotManager. |
| EnterMaintenance/ExitMaintenance | ❌ | `CapMaintenance` non déclaré. Hyper-V Failover Cluster a `Suspend-ClusterNode`/`Resume-ClusterNode` — non câblé. |

**Conformance** : `TestHyperVConformance_FullCaps` passe (sim seulement). Le backend Windows live n'est pas
testé par la gate (compile uniquement sur Windows).

**Qualité du code** :
- ✅ Isolation COM correcte : `withCOM` sérialise via mutex + `CoInitializeEx(COINIT_MULTITHREADED)` (`live_windows.go:130`).
- ✅ Gestion des `Msvm_ConcreteJob` (async WMI, return code 4096) — pattern officiel respecté.
- ❌ **Aucun timeout** sur les appels COM — un WMI bloqué fige le backend.
- ❌ **`CoUninitialize` jamais appelé** au `close()` — fuite COM potentielle sur le cycle de vie du provider.
- ❌ `InsecureTLS` **ignoré** par Hyper-V (DCOM n'utilise pas un flag TLS de la même façon).
- ❌ Aucun retry.

### B. Méthode de connexion actuelle

- **Transport** : WMI/CIM via `github.com/go-ole/go-ole` (COM direct, **sans PowerShell, sans os/exec**).
  Namespace `root\virtualization\v2`. CGO-free (syscall).
- **Construction** : `hvconnect.buildHyperV` (`factory_windows.go:11`) -> `hyperv.NewLiveRemote(id, endpoint, user, pass)`.
- **Local** : `ConnectServer(".", virtNamespace)` — auth intégrée (token process), credentials ignorées.
- **Distant** : `ConnectServer(computerName, virtNamespace, user, password)` sur DCOM.
- **Credentials** : sealed `SecretEnc` (AES-256-GCM), ouverts par l'API layer avant `Build`.
- **Sécurité** : DCOM = RPC dynamique (port 135 endpoint-mapper + ports hauts 49152+). Auth NTLM/Kerberos
  selon le provider SSP. **Niveau d'auth/encryption non explicité** — le code utilise les defaults de
  `ConnectServer` qui peuvent être `PacketIntegrity` (signé mais non chiffré) au lieu de `PacketPrivacy`
  (chiffré). Surface d'attaque réseau large (ports dynamiques).

### C. Gestion des clusters

- ✅ **Failover Clustering** natif : `MSCluster_Cluster` / `MSCluster_Node` lus (`hyperv.go:128`).
- `HAEnabled = true` par défaut (le failover clustering fournit le HA, `provider.go` normalizeCluster).
- `GetClusterTopology`/`NodeState` implémentés (`provider.go:560`, `provider.go:585`).
- ❌ **Pas de maintenance mode** (`CapMaintenance` absent). `Suspend-ClusterNode` (pause) + évacuation non câblés.
- ❌ Pas d'orchestration HA/failover déclenchable depuis UniHV (lecture seule de l'état cluster).

### D. Recommandation connexion Hyper-V

| Méthode | Verdict | Justification |
|---|---|---|
| **WMI/DCOM (actuel)** | ✅ **PRIMAIRE** | API officielle la plus complète (Msvm_*). Accès direct COM, pas d'overhead PowerShell. **Mais** durcir : `RPC_C_AUTHN_LEVEL_PKT_PRIVACY` (chiffrement) + Kerberos. |
| **WinRM/HTTPS (5986)** | ⚠️ **FALLBACK** | Plus simple firewall (1 port HTTPS), moderne. Invoque les cmdlets Hyper-V / CIM. Moins performant (overhead par cmdlet). Utile si DCOM bloqué. |
| **Agent UniHV dédié (Windows service)** | ✅ **Complément recommandé** | Daemon tournant sur l'hôte Hyper-V, exposant une API REST mTLS. Évite d'ouvrir DCOM/WinRM au réseau ; le daemon parle WMI en local. Idéal pour sécurité renforcée + ops privilégiées. |
| SSH | N/A | Windows. |

**Action requise** : (1) définir `AuthenticationLevel = pktPrivacy` dans `ConnectServer` (via
`SWbemSecurity` ou `CoSetProxyBlanket`). (2) Évaluer un agent Windows en mTLS pour remplacer DCOM distant
en production — réduit drastiquement la surface d'attaque (1 port TLS vs DCOM dynamique).

---

## 3. VMware ESXi / vSphere

### A. État de l'implémentation

**Fichiers** : `server/internal/vprovider/esxi/esxi.go`, `live_vsphere.go`, `live_convert.go`, `vsphere.go`, `sim_backend.go`.

**Caps déclarées** : `FullCaps` (`esxi.go:34`) = contrat core uniquement. **Le live backend n'ajoute AUCUNE
cap d'extension** — `NewLive` (`live_vsphere.go:73`) fait `WithBackend(be)` sans `WithCaps(LiveCaps)`. Donc
ESXi live n'expose **pas** Console/NetworkWrite/StorageWrite/HotPlug/GuestAgent/DiskResize/ResourceControl/
DiskQoS/StorageMigrate, **alors que govmomi supporte tout cela**. C'est le gaspillage le plus flagrant.

| Méthode contrat | État | Notes |
|---|---|---|
| Core inventory/lifecycle/snapshots/clone/migrate | ✅ | govmomi : `Folder.CreateVM_Task`, `VirtualMachine.PowerOn/Off/Suspend/Reset`, `Destroy_Task`, `Reconfigure`, `CreateSnapshot`, `RevertToSnapshot`, `Clone`, `Relocate` (vMotion) |
| ExportVM | ✅ **RÉEL** | `live_vsphere.go:844` : `VirtualMachine.ExportVm` -> `HttpNfcLease` -> device URL download ; `leaseKeeper` maintient le bail (`live_vsphere.go:754`) ; fallback `ExportSnapshot` pour vcsim |
| GetClusterTopology/NodeState | ✅ | `ClusterComputeResource` (DRS/HA) ; `HostSystem.Runtime.InMaintenanceMode` lu |
| GetMetrics | ❌ **FABRIQUÉ** | `esxi.go:605` fixture déterministe même sur vCenter live. `PerformanceManager` govmomi non câblé. |
| StreamEvents | ❌ **SNAPSHOT** | `esxi.go:640` one-shot. `EventManager` + property collector non câblés. |
| Extensions | ❌ **AUCUNE** | 0/10 alors que govmomi supporte : VMRC/MKS (console), DVPG (network), datastore browser (storage), hotplug (config), VMware Tools (guest), VirtualDisk grow (resize), ResourcePool (resources), SIOC (QoS), svMotion (storage migrate). **Tout est câblable mais non fait.** |
| EnterMaintenance/ExitMaintenance | ❌ | `CapMaintenance` absent. vSphere a `HostSystem.EnterMaintenanceMode_Task` — non câblé. |

**Conformance** : `TestESXiConformance_FullCaps` passe (sim). `live_vsphere_test.go` existe (vcsim) mais la
gate de conformance ne l'utilise pas.

**Qualité du code** :
- ✅ **Timeouts corrects** : `retrieve()` 30s, `healthy()` 10s, `close()` 10s (`live_vsphere.go:233, 248, 270`). Le seul provider avec des timeouts par opération.
- ✅ Distinction erreurs transport vs `task.Error`/`soap.Fault` (`live_vsphere.go:135`).
- ✅ Mapping `mapVimErr` des faults vim -> sentinels contrat.
- ❌ **Pas de retry**.
- ❌ `getHost`/`getVM` rappellent `listHosts()`/`listVMs()` à chaque fois (re-font le `ContainerView` + retrieve) — **pas de cache** : N+1 queries.
- ❌ `InsecureTLS` booléen coarse — pas de CA bundle / cert pinning configurables.

### B. Méthode de connexion actuelle

- **Transport** : govmomi SOAP over HTTPS (`github.com/vmware/govmomi`, pure-Go, CGO-free, aucun build tag).
- **Construction** : `hvconnect.Build` -> `esxi.NewLive(conn.ID, conn.Endpoint, conn.Username, conn.Password, conn.InsecureTLS)` (`factory.go:44`).
- **URL** : `soap.ParseURL(endpoint)` ; user/pass via `url.UserPassword`.
- **Credentials** : sealed `SecretEnc`, ouverts par l'API.
- **Sécurité** : **HTTPS/TLS par défaut** — c'est le modèle le plus sain des 4. `InsecureTLS` skip la
  vérif certificat (lab/self-signed). ❌ Pas de CA bundle / cert pinning par connexion.

### C. Gestion des clusters

- ✅ **ClusterComputeResource** natif (HA + DRS) — `listClusters` + `convertCluster` (`live_convert.go`).
- `HAEnabled`/`DRSEnabled` lus depuis `configuration.dasConfig`/`drsConfig`.
- `GetClusterTopology`/`NodeState` implémentés (`esxi.go:649`, `esxi.go:670`).
- ❌ **Pas de maintenance mode** (`CapMaintenance` absent). `EnterMaintenanceMode_Task` non câblé (alors que `InMaintenanceMode` est lu — asymétrie lecture/écriture).
- ❌ Pas d'orchestration DRS/HA déclenchable.

### D. Recommandation connexion ESXi

| Méthode | Verdict | Justification |
|---|---|---|
| **govmomi SOAP/HTTPS (actuel)** | ✅ **PRIMAIRE** | API officielle vSphere, la plus complète et sécurisée. TLS natif. Aucune raison de changer. |
| Agent UniHV dédié | ❌ N/A | ESXi est locked-down (no custom agents, pas de shell persistant). |
| SSH | ❌ Déconseillé | ESXi shell restreint, désactivé par défaut. À n'utiliser que pour debug. |
| WinRM | N/A | |

**Action requise** : (1) remplacer le booléen `InsecureTLS` par `CA bundle` + `verify` option (per-connection
CA cert). (2) **Câbler les extensions govmomi** (console VMRC ticket, datastore browser, hotplug, VMware
Tools guest info, svMotion, VirtualDisk resize) — gain fonctionnel massif pour un coût modéré.

---

## 4. Xen / XAPI

### A. État de l'implémentation

**Fichiers** : `server/internal/vprovider/xen/xen.go`, `live_xapi.go`, `live_xmlrpc.go`, `xapi.go`, `sim_backend.go`.

**Caps déclarées** : `FullCaps` (`xen.go:35`) = contrat core uniquement. **Live backend n'ajoute AUCUNE
cap d'extension** — `NewLive` (`live_xapi.go:62`) fait `WithBackend(be)` sans `WithCaps`. XAPI supporte
pourtant console (VNC), network/SR write, hotplug, guest tools, VDI resize, storage migrate, templates.

| Méthode contrat | État | Notes |
|---|---|---|
| Core inventory/lifecycle/snapshots/clone/migrate | ✅ | XAPI : `VM.create/start/clean_shutdown/hard_reboot/suspend/resume/destroy/snapshot/revert/clone/copy/pool_migrate` (XenMotion) |
| ExportVM | ✅ **RÉEL** | `live_xapi.go:451` : `GET /export?session_id=<sid>&uuid=<vm-uuid>` stream le body XVA. Erreurs 403/404 mappées clairement. |
| GetClusterTopology/NodeState | ✅ | Pool XAPI natif (`pool.get_all_records`) modélisé comme cluster |
| GetMetrics | ❌ **FABRIQUÉ** | `xen.go:585` fixture. RRD XAPI non câblé. |
| StreamEvents | ❌ **SNAPSHOT** | `xen.go:610` one-shot. `event.next`/`event.from` non câblés. |
| Extensions | ❌ **AUCUNE** | 0/10. XAPI supporte : `console.getRecord` (VNC), `network.create/destroy`, `SR.create`, `VBD.plug/unplug` (hotplug), `VM.get_guest_metrics` (agent), `VDI.resize`, `VDI.pool_migrate` (storage migrate), `VM.set_is_a_template`. Non câblés. |
| EnterMaintenance/ExitMaintenance | ❌ | `CapMaintenance` absent. XAPI a `host.disable/enable` — non câblé. |

**Conformance** : `TestXenConformance_FullCaps` passe (sim). `live_xapi_test.go` + `live_xmlrpc.go` testés
contre des réponses XAPI réelles enregistrées (httptest), mais pas contre un pool réel.

**Qualité du code** :
- ✅ Codec XML-RPC maison **sans dépendance** (`live_xmlrpc.go`) — go.mod lean.
- ✅ Distinction erreurs transport vs `*xapiFault` (`live_xapi.go:147`).
- ✅ `mapXapiErr` des codes XAPI (`HANDLE_INVALID`, `VM_BAD_POWER_STATE`) -> sentinels.
- ⚠️ **Timeout coarse** : `http.Client{Timeout: 60s}` global (`live_xapi.go:73`). Pas de per-call ctx.
- ❌ **Pas de retry**.
- ❌ `getHost`/`getVM`/`pool()` rappellent `listHosts()` etc. (re-font `get_all_records`) — pas de cache.
- ❌ **`session_id` dans l'URL query** de `/export` (`live_xapi.go:464`) — se retrouve dans les access logs du master XAPI. Risque de fuite de session.

### B. Méthode de connexion actuelle

- **Transport** : XAPI XML-RPC over HTTPS (stdlib `net/http` + `encoding/xml`, pure-Go, CGO-free, aucun build tag, **aucune dépendance externe**).
- **Construction** : `hvconnect.Build` -> `xen.NewLive(conn.ID, conn.Endpoint, conn.Username, conn.Password, conn.InsecureTLS)` (`factory.go:49`).
- **Auth** : `session.login_with_password(user, pass, "", "")` -> session opaque ref, gardé en mémoire.
- **Credentials** : sealed `SecretEnc`, ouverts par l'API.
- **Sécurité** : HTTPS/TLS par défaut. `InsecureTLS` skip verification. ❌ Pas de CA bundle. ⚠️ session_id en URL pour l'export.

### C. Gestion des clusters

- ✅ **Pool XAPI natif** (`pool.get_all_records`) — modélisé comme le cluster contrat (`xen.go:209`).
- `HAEnabled` lu depuis le record pool (`xapi.go` parsePoolRecord).
- `GetClusterTopology`/`NodeState` implémentés (`xen.go:549`, `xen.go:570`).
- ❌ **Pas de maintenance mode**. `host.disable/enable` non câblés.
- ✅ XenMotion (live migration intra-pool) fonctionnel via `VM.pool_migrate`.

### D. Recommandation connexion Xen

| Méthode | Verdict | Justification |
|---|---|---|
| **XAPI/HTTPS (actuel)** | ✅ **PRIMAIRE** | API officielle XenServer/XCP-ng, complète. TLS natif. Codec XML-RPC maison sans dépendance = atout maintenance. |
| Agent UniHV dédié | ❌ Pas nécessaire | XAPI couvre tout ; un agent n'apporterait rien que XAPI ne fait déjà. |
| SSH | ⚠️ Fallback ops host | Pour ops LVM/bonding réseau sur le master (hors-XAPI). Pas pour la gestion VM. |
| WinRM | N/A | Linux. |

**Action requise** : (1) déplacer le `session_id` de l'URL query vers un cookie/Authorization header pour
l'export (`live_xapi.go:464`). (2) CA bundle par connexion. (3) **Câbler les extensions XAPI** (VNC console,
SR/network write, hotplug, guest metrics, VDI resize, storage migrate).

---

## 5. Tableau comparatif final — Méthodes de connexion recommandées

| Hyperviseur | Méthode PRIMAIRE | Méthode FALLBACK | Agent dédié ? | TLS natif | Auth | Surface d'attaque |
|---|---|---|---|---|---|---|
| **KVM** | libvirt RPC over **TLS** (16514) + SASL | SSH tunnel unix socket | Complément (ops host) | ✅ (à câbler) | SASL/GSSAPI (à câbler) | Faible (1 port TLS) |
| **Hyper-V** | WMI/DCOM **+ pktPrivacy** + Kerberos | WinRM/HTTPS (5986) | ✅ Recommandé (remplace DCOM distant) | ❌ (DCOM RPC) | NTLM/Kerberos | **Élevée** (ports dynamiques DCOM) |
| **ESXi** | govmomi **SOAP/HTTPS** (443) | — | N/A (ESXi locked) | ✅ | session SOAP | Faible (1 port HTTPS) |
| **Xen** | **XAPI/HTTPS** (443) | SSH (ops master) | Non requis | ✅ | session XAPI | Faible (1 port HTTPS) |

**Hiérarchie de sécurité** : ESXi ≈ Xen (HTTPS/TLS, 1 port) > KVM (TLS+câblage SASL requis) > Hyper-V (DCOM
dynamique, à durcir ou remplacer par agent mTLS).

---

## 6. Améliorations et corrections proposées

### P0 — Critique (intégrité / sécurité / fonctionnalité bloquante)

1. **[Intégrité] Métriques fabriquées sur host live (ESXi, Xen, Hyper-V)** — `esxi.go:605`, `xen.go:585`,
   `hyperv/provider.go:605`. Annoncent `CapMetrics` mais retournent une fixture déterministe même sur un
   host réel. **Correction** : implémenter un `metricsBackend` (comme KVM `live_metrics.go`) câblant
   vSphere `PerformanceManager` (govmomi `performance.Manager`), XAPI RRD (`rrd_updates`), Hyper-V
   `Measure-VM`/`Msvm_MetricSvc`. Ou, à défaut, **retirer `CapMetrics`** des live backends et le garder
   seulement sim. Violation explicite de `travaux.md §7.4`.

2. **[Intégrité] Événements fabriqués/snapshot sur host live (ESXi, Xen, Hyper-V)** — `esxi.go:640`,
   `xen.go:610`, `hyperv/provider.go:640`. `StreamEvents` émet un event one-shot par VM au lieu de
   s'abonner. **Correction** : vSphere `EventManager` + property collector (wait-for-updates), XAPI
   `event.next`/`event.from` (long-poll), WMI `__InstanceModificationEvent` (via `ExecNotificationQuery`).

3. **[Sécurité/Fonctionnalité] KVM distant cassé** — `hvconnect/factory.go:39` ignore
   `conn.Username`/`conn.Password` pour KVM. **Correction** : passer les credentials à
   `kvm.NewLiveWithID` + implémenter l'auth callback SASL dans `newLiveBackend` (go-libvirt supporte
   `libvirt.New` avec `ConnectAuth`).

4. **[Robustesse] Aucun timeout/contexte par RPC sur KVM live** — le seam `libvirtBackend` ne prend pas
   `context.Context`. Un `libvirtd` bloqué fige les goroutines. **Correction** : wrappers context-aware
   (go-libvirt expose `libvirt.Libvirt` qui peut être étendu ; utiliser un done-channel + timeout par call).

5. **[Sécurité] Hyper-V DCOM non chiffré** — `live_windows.go:107` `ConnectServer` sans niveau d'auth
   explicite. **Correction** : `CoSetProxyBlanket` avec `RPC_C_AUTHN_LEVEL_PKT_PRIVACY` +
   `RPC_C_AUTHN_GSS_KERBEROS` sur le proxy `svc`.

6. **[Fonctionnalité] ESXi/Xen sous-utilisés** — `live_vsphere.go:73` et `live_xapi.go:62` n'ajoutent pas
   les caps d'extension. **Correction** : `WithCaps(LiveCaps)` + implémenter `extBackend` équivalent
   (console, storage write, hotplug, guest agent, disk resize, storage migrate). govmomi et XAPI supportent
   tout. Gain fonctionnel énorme pour un coût modéré.

### P1 — Important (robustesse / sécurité / parité)

7. **[Robustesse] Aucun retry/reconnect** sur les 4 providers. `fail()` marque unhealthy mais ne retente
   pas. **Correction** : backoff exponentiel + reconnexion transparente (KVM: `libvirt.Connect` retry ;
   ESXi: `govmomi.NewClient` retry ; Xen: re-`login` ; Hyper-V: re-`ConnectServer`).

8. **[Sécurité] CA bundle / cert pinning** pour ESXi (`live_vsphere.go:60`) et Xen (`live_xapi.go:67`) —
   le booléen `InsecureTLS` est trop coarse. **Correction** : `tls.Config{RootCAs: pool}` configurable par
   connexion + champ `ca_cert` dans `hypervisor_connections`.

9. **[Sécurité] Xen session_id dans URL query** — `live_xapi.go:464`. **Correction** : utiliser un cookie
   de session XAPI (`Set-Cookie: session_id=...`) ou un header `Authorization`.

10. **[Fonctionnalité] Maintenance mode pour Hyper-V/ESXi/Xen** — `CapMaintenance` seulement sur KVM.
    **Correction** : Hyper-V `Suspend-ClusterNode`+évacuation, ESXi `EnterMaintenanceMode_Task`, Xen
    `host.disable`+`VM.pool_migrate`.

11. **[Fonctionnalité] SnapshotManager (delete-single) sur ESXi/Xen/Hyper-V** — `DeleteSnapshot` seulement
    KVM. vSphere `RemoveSnapshot_Task`, XAPI `VM.destroy` (sur le snapshot VM), Hyper-V
    `Remove-VMSnapshot`. Câbler.

12. **[Performance] Pas de cache inventory sur ESXi/Xen** — `getHost`/`getVM` re-font un
    `get_all_records`/`ContainerView` à chaque appel (N+1). **Correction** : cache TTL court (5-15s) avec
    invalidation sur write.

13. **[Robustesse] Hyper-V `CoUninitialize` jamais appelé** au `close()` — fuite COM. **Correction** :
    appeler `ole.CoUninitialize()` dans `liveBackend.close()` (avec compteur de refs si multiple instances).

14. **[Test] Conformance n'exerce que les sim backends** — la gate de DoD (ADR-UNIHV-002) ne valide pas
    les live backends. **Correction** : ajouter des tests live d'intégration (vcsim pour ESXi, httptest
    XAPI enregistré pour Xen, WMI mock Windows pour Hyper-V) dans la suite de conformance.

15. **[Fonctionnalité] Templates sur ESXi/Xen/Hyper-V** — `CapTemplates` seulement KVM. vSphere
    `markAsTemplate`/`markAsVirtualMachine`, XAPI `VM.set_is_a_template`. Hyper-V n'a pas de template
    natif (clone + convention). Câbler ou documenter.

16. **[Fonctionnalité] Guest agent sur ESXi/Hyper-V/Xen** — `CapGuestAgent` seulement KVM (qemu-ga).
    vSphere `GuestInfo` (VMware Tools), Hyper-V Integration Services (`Msvm_KvpExchangeComponent`),
    XAPI `VM.get_guest_metrics`. Câbler pour IPs/hostname/OS/shutdown propre.

### P2 — Souhaitable (parité avancée / architecture)

17. **[Architecture] HA/failover orchestration** — `Cluster.HAEnabled` est read-only partout. Aucun
    auto-restart de VM sur panne d'hôte. vSphere HA, Proxmox HA, Hyper-V failover sont des engine-features
    mais UniHV ne expose pas de déclenchement/test. À spécifier par deal pressure.

18. **[Architecture] Agent UniHV dédié pour ops privilégiées** — daemon mTLS sur chaque hôte, pour :
    - KVM : swtpm setup, OVMF vars, hugepages, bridges hors-libvirt, MAJ paquets.
    - Hyper-V : **remplacement de DCOM distant** (agent Windows service parlant WMI en local, exposant
      REST mTLS) — réduit la surface d'attaque (1 port TLS vs ports dynamiques DCOM).
    - ESXi : N/A (locked-down).
    - Xen : ops LVM/bonding sur le master.
    L'agent ne remplace pas les APIs natives (libvirt/govmomi/XAPI/WMI) mais les **complète** pour ce
    qu'elles ne peuvent pas faire, et offre un canal de secours chiffré mTLS.

19. **[Sécurité] Rotation de la clé de scellement** — `CASTOR_SECRET_KEY` (`config.go:125`) scelle tous
    les `SecretEnc`. Pas d'API de rotation. **Correction** : endpoint de re-chiffrement de tous les
    secrets (hyperviseurs + registries + SMTP + LDAP/OIDC) avec nouvelle clé.

20. **[Audit] Opérations de connexion non auditées** — `hvconnect.Build`/`Verify`/`Close` ne passent pas
    par `AuditWrap`. **Correction** : logger chaque build/verify/close de connexion hyperviseur dans
    l'audit trail (qui, quelle connexion, quel endpoint, succès/échec).

21. **[Performance] KVM events par polling au lieu de l'API event libvirt** — `live_metrics.go`/event
    backend utilise `DomainGetState` polling au lieu de `DomainEventRegister` (libvirt event API).
    Latence plus élevée. **Correction** : câbler le loop d'events libvirt (nécessite un goroutine dédié
    + `libvirt.EventRegisterDefaultImpl`).

22. **[Fonctionnalité] Live migration cross-hypervisor (V2V) coordonnée au niveau provider** —
    `ExportVM` existe mais pas d'import/preview capability dans le contrat. Le package `migrate` gère la
    conversion mais les providers n'exposent pas d'`ImportVM` standardisé. À spécifier.

23. **[Conformité] `InsecureTLS` devrait être refusé en production** — ajouter un flag `allow_insecure`
    global (défaut false) qui bloque la persistance d'une connexion avec `InsecureTLS=true` hors mode lab.

---

## 7. Risques de sécurité identifiés (synthèse)

| Risque | Provider | Sévérité | Localisation |
|---|---|---|---|
| Métriques/événements fabriqués sur host live (faux succès monitoring) | ESXi, Xen, Hyper-V | **Élevée** | `esxi.go:605,640` / `xen.go:585,610` / `hyperv/provider.go:605,640` |
| KVM distant sans auth (SASL non câblé) | KVM | **Élevée** | `hvconnect/factory.go:39` |
| DCOM non chiffré (niveau auth par défaut) | Hyper-V | **Élevée** | `hyperv/live_windows.go:107` |
| session_id XAPI dans URL (logs) | Xen | Moyenne | `xen/live_xapi.go:464` |
| `InsecureTLS` coarse (pas de CA bundle) | ESXi, Xen | Moyenne | `live_vsphere.go:60` / `live_xapi.go:67` |
| Aucun timeout par RPC (DoS par libvirtd/WMI bloqué) | KVM, Hyper-V | Moyenne | seam sans ctx |
| `CoUninitialize` manquant (fuite COM) | Hyper-V | Basse | `live_windows.go` close() |
| Pas de rotation clé de scellement | Tous | Basse | `config.go` |

---

## 8. Conclusion

L'architecture provider de UniHV est **saine et bien conçue** : seam unique, capability matrix déclarative,
conformance suite, séparation core/backend, normalizeurs fidèles. **KVM est le provider de référence** —
le plus complet, le plus honnête (métriques/événements réels), le seul à implémenter les extensions.

**Les 3 autres providers (ESXi, Xen, Hyper-V) ont le même profil : core contrat complet + export réel
honnête, MAIS (a) sous-utilisent massivement leur API native (0 à 3 extensions sur 10+ possibles), (b)
fabriquent métriques et événements sur host live, (c) n'ont pas de maintenance mode.**

Les méthodes de connexion choisies sont **les bonnes** (libvirt RPC, WMI/DCOM, govmomi SOAP, XAPI HTTPS) —
il n'y a pas lieu de les changer, mais de les **durcir** (SASL KVM, pktPrivacy Hyper-V, CA bundle ESXi/Xen)
et de les **compléter** par un agent dédié mTLS pour Hyper-V (remplaçant DCOM distant) et les ops
privilégiées hors-API sur KVM.

**Priorité immédiate** : corriger les 6 items P0 (intégrité métriques/événements, auth KVM, timeouts,
DCOM chiffrement, câblage extensions ESXi/Xen) — ce sont des bloqueurs pour une mise en production honnête.
