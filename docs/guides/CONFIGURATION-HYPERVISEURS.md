# Configuration des hyperviseurs — UniHV

> **Ré-dérivé depuis le code le 2026-08-09** (plan V1 item 11). Chaque affirmation porte
> son `fichier:ligne`.
>
> **Quatre corrections importantes** par rapport à la révision précédente :
> (1) l'endpoint KVM `tls://…` documenté **n'est pas supporté** par le code, et les
> credentials SASL sont **silencieusement ignorés** (§4) ;
> (2) Hyper-V **n'exige plus un nœud UniHV Windows** — un transport WinRM distant existe
> (§6) ; (3) il existe un **agent Hyper-V propriétaire**, contrairement à ce qu'affirmait
> l'en-tête (§6) ; (4) `LiveCaps` ESXi **ne contient plus `CapClone`** (§5).

---

## 0. Ce que chaque provider sait vraiment faire

C'est la table à lire en premier. `refus` = erreur explicite ou `405` pré-flight, **pas**
un plantage : le bouton est grisé avec sa raison.

| Opération | KVM | Hyper-V (COM/WinRM/agent) | ESXi | Xen |
|---|:-:|:-:|:-:|:-:|
| Inventaire (VM/hosts/pools/réseaux) | ✅ | ✅ | ✅ | ✅ |
| Power start/stop/reset/suspend | ✅ | ✅ | ✅ | ✅ |
| Arrêt **gracieux** confirmé | ✅ (agent → ACPI → shutdown → destroy, état terminal vérifié) | ❌ *coupure brutale* (`RequestedState 3`) | ❌ *coupure brutale* (`vm.PowerOff`) | ⚠️ |
| `CreateVM` avec disques + NIC réels | ✅ | ⚠️ seam sans erreur | ⚠️ seam sans erreur | ⚠️ `VM.create` sans `VDI/VBD/VIF` |
| `ReconfigureVM` (vCPU/mém) appliqué | ✅ | ⚠️ | ❌ **mute une structure jetée** | ❌ **idem** |
| **Clone** | ✅ **réel** | 🛑 **refus** | 🛑 **refus** | 🛑 **refus** |
| **`DeleteVM` avec `DeleteDisks:true`** | 🛑 refus | 🛑 refus | ✅ `Destroy_Task` | 🛑 refus |
| **`DeleteVM` avec `DeleteDisks:false`** | ✅ `undefine` | ✅ `Remove-VM` | ✅ `UnregisterVM` *(corrigé — c'était `Destroy_Task`)* | ✅ `VM.destroy` |
| Snapshot créer / revert | ✅ | ✅ | ⚠️ | ⚠️ |
| **`DeleteSnapshot`** | ✅ | ✅ agent uniquement | ❌ | ❌ |
| Migration intra-plateforme | 🛑 refus (cross-hôte non câblé) | 🛑 refus | ✅ vMotion + svMotion | ✅ `pool_migrate` |
| **Export (V2V)** | ✅ `qemu-img` | 🛑 refus | ✅ OVF `HttpNfcLease` | ✅ |
| **Console** | ✅ VNC via guacd | ✅ native (framebuffer WMI) | ❌ **aucune** | ❌ **aucune** |
| Hot-plug disque/NIC/ISO | ✅ | ❌ | ❌ | ❌ |
| Templates / cloud-init / sysprep | ✅ | ❌ | ❌ | ❌ |
| Resize disque en ligne / QoS disque | ✅ | ❌ | ❌ | ❌ |
| Failover / placement DRS | ❌ | ❌ | ✅ | ❌ |
| Mode maintenance | ✅ | ❌ | ❌ | ❌ |
| Métriques VM | ✅ réelles | ⚠️ **classes WMI non vérifiées** | ✅ `PerformanceManager` | ⚠️ |

Preuves : `kvm/kvm.go:43`, `kvm/live_libvirt.go:97,576,1005-1056` · `esxi/esxi.go:30-35`,
`esxi/live_vsphere.go:91,449-493` · `xen/xen.go:32-38`, `xen/live_xapi.go:76` ·
`hyperv/provider.go:283-300,745,810,864`, `hyperv/live_winrm.go:99-122`.
Détail complet : `docs/VM-FEATURE-GAPS.md`.

> **Un mot sur la colonne « refus ».** Ces cases sont un **livrable**, pas une régression.
> Avant le 2026-08-09, `Clone` sur ESXi/Xen/Hyper-V rapportait une tâche réussie et
> produisait une VM **vide** (démarrée si `PowerOn` était coché), et sur KVM produisait une
> copie pointée sur le **qcow2 de la source** avec la **MAC de la source** — donc deux
> invités écrivant sur une même image. Un refus visible vaut mieux qu'une corruption
> silencieuse.

---

## 1. Architecture d'interconnexion

UniHV ouvre une connexion persistée (credential scellé AES-256-GCM) vers chaque
hyperviseur, instancie le `HypervisorProvider` concret, l'enregistre dans la
`vprovider.Registry`, puis expose l'inventaire agrégé.

```mermaid
flowchart TB
    UI["UI React — page Connections"] -->|POST /api/v1/vm/connections| API["API REST"]
    API --> HVC["hvconnect.Build"] --> REG[("vprovider.Registry")]

    REG -->|kind=kvm| KVM["KVM / libvirt<br/>RPC pur Go, socket unix ou TCP"]
    REG -->|kind=vmware| ESXI["ESXi / vSphere<br/>govmomi SOAP HTTPS"]
    REG -->|kind=xen| XEN["Xen / XAPI<br/>XML-RPC HTTPS"]
    REG -->|kind=hyperv| HV["Hyper-V<br/>COM/WMI local · WinRM distant"]

    AG["Agent Hyper-V Windows<br/>(sortant, mTLS :9443)"] --> GW["agentgateway"] --> REG
```

`hvconnect/factory.go:36-57` dispatche par `kind` :

| Kind | Constructeur | SDK / transport | Fichier live |
|---|---|---|---|
| `kvm` | `kvm.NewLiveWithID(id, endpoint)` | `digitalocean/go-libvirt` (pur Go) | `vprovider/kvm/live_libvirt.go` |
| `vmware` | `esxi.NewLive(id, ep, user, pass, insecure)` | `vmware/govmomi` (SOAP vim25) | `vprovider/esxi/live_vsphere.go` |
| `xen` | `xen.NewLive(id, ep, user, pass, insecure)` | client XAPI XML-RPC (net/http + encoding/xml) | `vprovider/xen/live_xapi.go` |
| `hyperv` | `buildHyperV(conn)` | **WinRM** sur build non-Windows (`factory_other.go:29`) · **COM/WMI** sur build Windows (`factory_windows.go:13`) | `hyperv/live_winrm.go` · `hyperv/live_windows.go` |

**Quatrième chemin, non couvert par cette factory** : l'**agent Hyper-V**. Il n'est pas une
« connexion » : il s'enrôle (`POST /api/v1/hyperv/agents/enrollments`,
`api/hyperv_agents.go:61`), se connecte **en sortant** vers la gateway mTLS, et ses
capacités sont dérivées **strictement** des tokens de son message hello
(`hypervagent/provider.go:102-135` — chaque bit conditionné par `gateway.HasCapability`).
C'est le modèle d'honnêteté du dépôt. Voir `docs/runbooks/hyperv-agent-mtls.md`.

---

## 2. Comparatif des méthodes de connexion — **tel que le code les implémente**

| Famille | Transport implémenté | Authentification **réellement transmise** | Chiffrement | Réserve |
|---|---|---|---|---|
| KVM | libvirt RPC sur **socket unix** ou **TCP en clair** | **aucune** — `username`/`secret` sont acceptés par l'API puis **jetés** (`hvconnect/factory.go:41-44` n'appelle `NewLiveWithID(id, ep)` qu'avec l'endpoint) | **aucun** — `net.DialTimeout` nu (`kvm/live_libvirt.go:102-106`) | ⚠️ **TLS et SASL ne sont pas implémentés.** Voir §4 |
| ESXi | govmomi SOAP | user/pass (session SOAP) | TLS ; `insecureTls` désactive la vérification | — |
| Xen | XAPI XML-RPC | user/pass (session XAPI) | TLS ; `insecureTls` désactive la vérification | Pas de re-login sur `SESSION_INVALID` |
| Hyper-V (WinRM) | WinRM HTTP/HTTPS | user/pass | TLS si HTTPS ; `insecureTls` pour cert auto-signé | Inventaire filtré sur une propriété **localisée** (`Caption='Virtual Machine'`) — casse sur un hôte non anglophone |
| Hyper-V (COM) | DCOM/WMI local ou distant | passés à `SWbemLocator.ConnectServer` | DCOM | Build Windows uniquement |
| Hyper-V (agent) | **mTLS sortant** vers `:9443` | certificat client émis à l'enrôlement | TLS 1.3 | **Certificat à TTL fixe, sans renouvellement** (B2) |

> Le secret n'est **jamais** renvoyé par l'API : il est scellé via `authz.SealSecret`
> (AES-256-GCM sous `CASTOR_SECRET_KEY`) et la vue n'expose que `hasSecret: true`
> (`api/hvconnections.go::hvConnView`).

---

## 3. API de gestion des connexions

`mountHypervisorConnRoutes` (`api/hvconnections.go:214-220`) :

| Méthode | Route | Permission | AAL | Description |
|---|---|---|:-:|---|
| GET | `/api/v1/vm/connections` | `vm.read` | — | Liste (sans secret) |
| POST | `/api/v1/vm/connections/test` | `vm.create` | 2 | Test sans persister (`hvconnect.Verify` : build + health-check + close) |
| POST | `/api/v1/vm/connections` | `vm.create` | 2 | Crée + connecte si `enabled` |
| DELETE | `/api/v1/vm/connections/{id}` | `vm.create` | 2 | Désenregistre le provider live + supprime |

> ⚠️ **Il n'y a pas de `PUT` / `PATCH`, et rien ne se reconnecte tout seul.**
> `store/hypervisors.go` n'a pas d'`UpdateHypervisorConn`. Faire tourner un mot de passe
> vCenter impose **delete + re-create**, ce qui change l'`id` de la connexion et orpheline
> les bindings RBAC host-scopés (`api/vm.go:131-135`), les polices de sauvegarde et de
> réplication qui la référencent.
> De plus `LoadHypervisorConnections` est un **one-shot** au démarrage
> (`cmd/castor/main.go:261`) : **redémarrer vCenter ou `libvirtd` impose de redémarrer
> UniHV**. Bloquant B8 ; correction en vague V6 (PUT + superviseur de reconnexion).

### Corps `hvConnInput`

```jsonc
{
  "name":        "vcenter-prod",
  "kind":        "vmware",                  // kvm | hyperv | vmware | xen
  "endpoint":    "https://vcenter.lab/sdk",
  "username":    "administrator@vsphere.local",
  "secret":      "********",                // plaintext UNE fois, scellé server-side
  "insecureTls": false,
  "enabled":     true
}
```

Validation (`hvConnInput.validate`) : `name` requis ; `kind` ∈ {`kvm`,`hyperv`,`vmware`,`xen`} ;
`endpoint` obligatoire pour `vmware` et `xen`, optionnel pour `kvm` (défaut
`/var/run/libvirt/libvirt-sock`) et pour `hyperv` **sur un build Windows** (`""` = hôte
local ; sur un build Linux l'endpoint est **obligatoire**, `factory_other.go:31-33`).

`status` ∈ {`pending`, `connected`, `error`}.

---

## 4. KVM / libvirt

### ⚠️ Ce que le transport supporte réellement

`newLiveBackend` (`kvm/live_libvirt.go:101-131`) fait exactement ceci :

```go
network, addr := parseEndpoint(endpoint)              // :154-171
conn, err := net.DialTimeout(network, addr, 15*time.Second)
l := libvirt.New(conn); l.Connect()
```

Il n'y a **ni `tls.Dial`, ni SASL, ni `ConnectToURI`, ni `ConnectOpenAuth`**.
Conséquences directes, à connaître avant de rédiger une procédure :

| Forme d'endpoint | Ce que fait le code | Utilisable ? |
|---|---|---|
| `/var/run/libvirt/libvirt-sock` (ou vide) | socket unix | ✅ |
| `unix:///chemin/sock` | socket unix | ✅ |
| `tcp://kvm1.lab:16509` ou `kvm1.lab:16509` | TCP **en clair, non authentifié** | ✅ techniquement — **à réserver à un segment de management isolé** |
| **`tls://kvm1.lab:16514`** | tombe dans la branche `strings.Contains(":")` et tente un dial TCP vers l'adresse littérale `tls://kvm1.lab:16514` ⇒ **échec** | ❌ **non supporté** |
| `qemu+ssh://…` | idem | ❌ **non supporté** |
| `username` / `secret` | **jetés** par `hvconnect/factory.go:41-44` | ❌ ignorés |

**Recommandation d'exploitation aujourd'hui** : socket unix local (UniHV sur l'hôte KVM),
ou TCP en clair **dans un VLAN de management fermé**, avec `listen_tcp = 1` et
`auth_tcp = "none"` côté `libvirtd`. Ne documentez pas TLS+SASL comme faisable : ce serait
promettre un durcissement que le produit n'applique pas.
Correction planifiée : `ConnectToURI` + dialers TLS/SSH (déjà vendorés) câblés depuis la
factory (plan V7-D).

### Prérequis côté hôte

```bash
sudo apt install -y qemu-kvm libvirt-daemon-system libvirt-clients
sudo systemctl enable --now libvirtd
# Le compte UniHV doit être dans le groupe `libvirt` pour la socket unix.
```

### Ajout

```bash
curl -X POST https://unihv/api/v1/vm/connections \
  -H "Content-Type: application/json" -H "Cookie: castor_session=…" \
  -d '{"name":"kvm-node1","kind":"kvm",
       "endpoint":"/var/run/libvirt/libvirt-sock","enabled":true}'
```

### Ce que KVM apporte, et qu'aucun autre provider n'a

C'est le seul provider de niveau N2, et le modèle de référence du dépôt :

- **arrêt gracieux confirmé** : escalade agent invité → ACPI → shutdown → destroy, avec
  vérification de l'état terminal (`live_libvirt.go:1005-1056`). Le seul provider qui ne
  peut pas rapporter un arrêt qui n'a pas eu lieu ;
- **clone réel** (`live_libvirt.go:576-684`) : chaque disque copié via
  `StorageVolCreateXMLFrom` dans le pool du volume source, **MAC effacées** (libvirt en
  attribue de nouvelles), cloud-init/sysprep/seed ISO **abandonnés** pour que le clone
  n'hérite pas de l'identité de la source, refus explicite sur un disque non résolvable en
  volume libvirt (block, RBD, iSCSI, hors pool) **avec suppression des copies déjà
  faites**, et refus `ErrConflict` si la **source tourne** (copier un qcow2 sous un
  écrivain vivant produit une image déchirée) ;
- **nommage de volume sûr** : `volumeNameFor` (`live_libvirt.go:1907-1952`), 48 caractères
  + suffixe aléatoire `crypto/rand`. *Avant, les noms étaient construits avec
  `sanitizeBridge`, dont la boucle s'arrête à 8 caractères : `web-server-prod-01` et `-02`
  demandaient tous deux `webserve-vda.qcow2`, et le second **adoptait silencieusement**
  l'image du premier. Un volume préexistant est maintenant un `ErrConflict` (`:1979-1990`).*
- hot-plug, resize en ligne, QoS disque, migration de stockage, templates, cloud-init,
  sysprep, Secure Boot avec chemin nvram par VM non tronqué.

### Limite : pas de cluster, pas de migration cross-hôte

libvirt n'a pas de cluster natif ; UniHV modélise un cluster **logique** (§
`CONFIGURATION-CLUSTERS.md` §6). **`MigrateVM` retourne une erreur explicite** faute de
mapping hôte logique → URI libvirtd pair (`kvm/kvm.go:838`, commentaire `:35-37`) — donc
`EnterMaintenance(evacuate:true)` sur du multi-nœuds rapportera une évacuation
**incomplète**, honnêtement.

### Troubleshooting KVM

| Symptôme | Cause | Résolution |
|---|---|---|
| `kvm: dial libvirt tcp://tls://…` | endpoint `tls://` | **non supporté** — utiliser la socket unix ou `tcp://host:16509` |
| `libvirt handshake: connection refused` | `libvirtd` arrêté / port fermé | `systemctl status libvirtd` ; `listen_tcp=1` + ouvrir `16509/tcp` |
| Connexion OK mais « auth failed » côté libvirtd | `auth_tcp` exige SASL | **non supporté** — passer `auth_tcp = "none"` sur un segment fermé, ou attendre V7-D |
| `permission denied` sur la socket unix | user UniHV hors du groupe `libvirt` | `usermod -aG libvirt <user>` (ou `group_add` côté Docker) |

---

## 5. VMware ESXi / vSphere (govmomi)

### Prérequis

- **vCenter Server** recommandé (obligatoire pour HA/DRS et
  `ClusterComputeResource`) ; un host ESXi nu fonctionne en standalone ;
- compte : **Read-only** suffit pour l'inventaire ; **Operator/Admin** pour power, migrate,
  failover ;
- port `443/tcp` ; SDK sur `/sdk`.

### Endpoint

`vcenter.lab.local` ou `https://vcenter.lab.local/sdk` (`soap.ParseURL` normalise).
User : `administrator@vsphere.local`, `DOMAIN\user`, ou un compte local ESXi.

```bash
curl -X POST https://unihv/api/v1/vm/connections \
  -d '{"name":"vcenter-prod","kind":"vmware","endpoint":"https://vcenter.lab.local/sdk",
       "username":"administrator@vsphere.local","secret":"********",
       "insecureTls":false,"enabled":true}'
```

### Matrice de capacités du backend live — **valeur exacte**

```go
// esxi/live_vsphere.go:91
const LiveCaps = (FullCaps &^ vp.CapClone) | vp.CapStorageWrite | vp.CapNetworkWrite |
    vp.CapFailover | vp.CapDRSPlacement
```

> ⚠️ **`CapClone` a été retiré le 2026-08-09** : il n'existe aucun `CloneVM_Task` dans le
> paquet, et `Clone` hard-erreure désormais sur le backend live (`esxi/esxi.go:564`).
> **Il n'y a pas non plus `CapConsole`** : `esxi` ne définit aucune méthode `Console`.
> Ouvrir une console sur un invité ESXi n'est pas possible aujourd'hui (plan V8.1 :
> `AcquireTicket("webmks")`).

Le backend **sim** garde `FullCaps` nu : ni `CapFailover`, ni `CapDRSPlacement`.

### Ce qui est réel sur ESXi

Power avec `WaitForResult` et `mapVimErr`, **vMotion et storage vMotion réelles**, export
OVF via `HttpNfcLease`, métriques `PerformanceManager`, recommandations DRS lues et
**jamais fabriquées** (liste vide quand DRS est off), lecture cluster
`dasConfig`/`drsConfig` (`esxi/live_convert.go:144-148`).

### Ce qui ne l'est pas encore

`CreateVM` et `createSnapshot` traversent un seam **qui ne peut pas retourner d'erreur** —
les signatures `createVM(vm *vsphereVM)` et `createSnapshot(moRef string, snap vp.Snapshot)`
(`esxi/esxi.go:72,86`) ne rendent rien, et les appelants (`:313`, `:537`) produisent
`TaskSucceeded` quoi qu'il arrive —, `ReconfigureVM` mute une structure que le prochain `getVM`
reconstruit depuis le fil (`esxi/esxi.go:440-487`, `live_vsphere.go:275-282`),
`Task.EntityID` désigne un compteur local et non un moRef, il n'y a ni `EventManager` ni
keepalive de session, et tout réseau est rapporté « portgroup VLAN 0 »
(`live_convert.go:169-176`). Ces points sont le backlog V3/V7-B, et la suite de conformité
branchée sur **vcsim** (`esxi/live_conformance_test.go`) les fait **échouer aujourd'hui** —
c'est la preuve que le filet fonctionne.

**Correction livrée le 2026-08-09** : `DeleteVM` était **inversé**. `Destroy_Task`
s'exécutait dans les deux cas, donc décocher « supprimer aussi les disques » détruisait
quand même les VMDK. Désormais `deleteDisks=false → UnregisterVM`,
`true → Destroy_Task` (`esxi/live_vsphere.go:449-493`), et un `PowerOffVM_Task` refusé
**annule** la suppression (`esxi/esxi.go:450-465`).

### Troubleshooting ESXi

| Symptôme | Cause | Résolution |
|---|---|---|
| `vSphere SOAP login: … 401` | user/pass ou SSO expiré | vérifier le compte |
| `x509: cannot validate certificate` | CA vCenter auto-signée | `insecureTls:true` en lab, monter la CA en prod |
| Placement vide | DRS désactivé ou cluster équilibré | comportement **correct** — jamais fabriqué |
| `405` sur failover/placement | provider sim, ou connexion pas `connected` | vérifier `status=connected` |
| **Bouton Clone grisé** | `CapClone` retiré | comportement **voulu** — pas de `CloneVM_Task` implémenté |
| **Onglet Console absent** | pas de `CapConsole` | non implémenté sur ESXi |
| Session expirée après une longue inactivité | pas de keepalive | redémarrer UniHV (correction V3.8) |

---

## 6. Microsoft Hyper-V

Trois transports, par ordre de préférence.

### 6.1 Agent sortant (mTLS) — le chemin déployé chez le client

> **Correction d'en-tête** : les guides affirmaient « aucun agent propriétaire à installer
> sur les hôtes ». C'est faux pour Hyper-V.

Un service Windows (`server/cmd/hyperv-agent`) ouvre une connexion **sortante** vers la
gateway UniHV (`:9443`, TLS 1.3 mutuel). Avantages : aucun port entrant à ouvrir sur
l'hôte, COM in-process (donc console native performante), et **capacités dérivées
strictement des tokens du hello** (`hypervagent/provider.go:102-135`) — un bit sans code
côté agent ne peut pas être annoncé.

- Enrôlement : `POST /api/v1/hyperv/agents/enrollments` (`api/hyperv_agents.go:61`) ;
- liste : `GET /api/v1/hyperv/agents` (`vm.read`) ;
- révocation : `DELETE /api/v1/hyperv/agents/{id}` ;
- allowlist de la gateway : 15 méthodes, chacune annotée avec son token de garde
  (`agentgateway/gateway.go:537-553`) ;
- runbook : `docs/runbooks/hyperv-agent-mtls.md`.

> ⚠️ **Bloquant B2 — le certificat de l'agent expire à date fixe et rien ne le renouvelle.**
> TTL 30 j (`config/config.go:173`), refus à l'expiration (`agentgateway/gateway.go:289`),
> et `store/hyperv_agents.go` n'a **aucune** requête qui met à jour `cert_fingerprint` /
> `cert_expires_at`. Le seul chemin d'émission est `Manager.Enroll`, qui alloue un
> **nouvel** `agent_id` — ce qui orpheline les scopes RBAC, les polices de sauvegarde et de
> réplication. **Prévoyez la date d'expiration** en attendant la vague V2.
>
> ⚠️ **L'agent déployé est en 0.7.0 alors que la source déclare 0.8.0** : la vague console
> n'est déployée nulle part, et rien ne compare la version de l'agent à un minimum serveur.

### 6.2 WinRM distant — depuis un UniHV Linux

**Ne nécessite plus un nœud UniHV Windows.** `factory_other.go:29-35` (build `!windows`)
construit `hyperv.NewWinRM(id, endpoint, user, pass, insecure)` : la connexion est
distante, donc l'OS local n'a pas besoin d'être Windows. L'endpoint est obligatoire
(`host`, `host:port`, ou `http(s)://host[:port]`).

```powershell
# Côté hôte Windows
Install-WindowsFeature -Name Hyper-V
winrm quickconfig                       # préférer un listener HTTPS (5986)
net localgroup "Hyper-V Administrators" LAB\hv-admin /add
```

```bash
curl -X POST https://unihv/api/v1/vm/connections \
  -d '{"name":"hyperv-node1","kind":"hyperv","endpoint":"hyperv1.lab.local",
       "username":"LAB\\hv-admin","secret":"********","insecureTls":true,"enabled":true}'
```

**Limites mesurées du transport WinRM** — à connaître avant de s'y fier :

| Limite | Effet | Preuve |
|---|---|---|
| Filtre `Caption='Virtual Machine'` | propriété **localisée** : l'inventaire se vide sur un hôte non anglophone | `live_winrm.go:757,854,888,913,930,957,974` (7 sites) |
| **1 disque et 1 NIC par VM** | `$disk`/`$nic` sont `Select-Object -First 1` et `DiskPath` ne lit que `HostResource[0]` (`:775`) ; côté Go un seul `hypervDisk` est construit, **format `vp.DiskVHDX` codé en dur et capacité absente** (`:1033`), et le NIC porte `Connected: true` **codé en dur** (`:1040`) | `live_winrm.go:775,1033,1040` |
| Mémoire = `Msvm_MemorySettingData.Limit` | c'est le **maximum dynamique** (1 048 576 Mo par défaut) ⇒ FinOps facture ~2 665 \$/mois/VM. `VirtualQuantity` (la quantité assignée) est écrite à la création (`:864`) mais jamais relue | `live_winrm.go:771` |
| `HAEnabled` codé en dur à `true` | `cluster.ha_disabled` inatteignable sur Hyper-V | `live_winrm.go:464` |
| Cluster : dépend du module `FailoverClusters` | `listClustersScript` fait `Get-Cluster` puis `@($c.Nodes.Name)` (`:806-810`), donc l'énumération **paraît complète**. *L'audit du 2026-08-09 affirmait « un seul nœud rapporté » : cette affirmation n'a pas pu être reproduite dans le code et est retirée ici en attendant une mesure sur un cluster réel.* Si le module est absent, `$c` est nul et **aucun cluster** n'est rapporté (comportement honnête) | `live_winrm.go:806-810` |
| Capacités retirées le 2026-08-09 | `CapExport`, `CapMetrics`, `CapMigrate`, `CapReconfigureVM`, `CapClone`, **`CapEvents`** — ce dernier parce qu'il n'y a **aucune source d'événements** dans le fichier : `StreamEvents` retombait sur un instantané unique qui fermait le canal | `live_winrm.go:99-122` |

### 6.3 COM/WMI — nœud UniHV Windows

`factory_windows.go:13` → `hyperv.NewLiveRemote(id, endpoint, user, pass)` ;
`endpoint == ""` = hôte local, sinon `SWbemLocator.ConnectServer` en DCOM.

Ce qui est **bon** dans ce transport : l'inventaire enrichi (`MaxInternalSize` VHDX via
out-params `ExecMethod_`, jointure NIC→switch, dérivation du type de switch, OS/IP invité
via KVP, états `MSCluster_Node`) et la **console native** (préfixe 4 octets big-endian,
`png.BestSpeed`, un seul memcpy `SafeArrayAccessData`, clamp `Msvm_VideoHead`, cache TTL).

Ce qui ne l'est pas : quatre écritures **ne peuvent pas signaler d'échec**
(`hyperv/provider.go:96-97,106`), aucun `Msvm_ConcreteJob` n'est jamais interrogé — le code
retour est explicitement jeté (`live_windows.go:1751-1753`, `rv := int(res.Val); _ = rv`) —
et `ReturnValue 4096` (« en cours ») est traité comme « terminé ».

> ⚠️ **Les métriques VM COM interrogent quatre classes WMI qui n'existent pas**
> (`live_windows_metrics.go:93,111,121,134`, `Win32_PerfFormattedData_HyperV_HyperV_*` ; la
> forme correcte est utilisée 50 lignes plus bas, `:186`). Des drapeaux `measured`
> (`:106,180-215`) ont été ajoutés le 2026-08-09 : une VM en marche sans instance de
> compteur produit désormais une **erreur nommant la classe**, plus un échantillon à zéro.
> **Les quatre noms restent UNVERIFIED** — le bloc d'en-tête `:11-46` le dit explicitement.
> Relevé à faire sur l'hôte de référence :
> `Get-CimClass -Namespace root\cimv2 -ClassName Win32_PerfFormattedData_*HyperV*` (V2.10).
> D'ici là, l'issue honnête sur une VM live est probablement une erreur.

### Troubleshooting Hyper-V

| Symptôme | Cause | Résolution |
|---|---|---|
| `Hyper-V remote connection requires an endpoint` | build Linux + endpoint vide | fournir `host` ou `host:port` (le local n'existe que sur un UniHV Windows) |
| `WinRM cannot process the request` | WinRM non configuré / firewall | `winrm quickconfig` + ouvrir `5986/tcp` |
| `Access denied` (DCOM) | user hors `Hyper-V Administrators` | `net localgroup "Hyper-V Administrators" LAB\hv-admin /add` |
| Inventaire vide sur un hôte français/allemand | filtre `Caption` localisé | utiliser l'agent ou le transport COM (V7-A supprime le filtre) |
| Bouton Clone / Migrate grisé | `CapClone`/`CapMigrate` retirés | comportement **voulu** — aucun transport ne les implémente |
| Métriques VM en erreur | classes de compteurs non vérifiées | relevé V2.10 ci-dessus |

---

## 7. Xen (XAPI — XenServer / XCP-ng)

### Prérequis

- XenServer 7+ ou XCP-ng, idéalement en **pool** ; compte `root` ou admin du pool ;
- port `443/tcp` sur le **pool master** — toujours le point d'entrée, XAPI propage aux
  membres.

```bash
curl -X POST https://unihv/api/v1/vm/connections \
  -d '{"name":"xen-pool1","kind":"xen","endpoint":"https://xen-master.lab",
       "username":"root","secret":"********","insecureTls":false,"enabled":true}'
```

### Matrice live

```go
// xen/live_xapi.go:76
const LiveCaps = (FullCaps &^ vp.CapClone) | vp.CapStorageWrite | vp.CapNetworkWrite
```

`CapClone` retiré : ni `VM.clone` ni `VM.copy` n'existent dans le paquet (on ne les trouve
que dans des commentaires). Il n'y a pas non plus `CapConsole`, `CapFailover`,
`CapMaintenance`.

### Ce qui est réel

Lectures d'inventaire, `VM.pool_migrate`, export, écriture stockage (`VDI.create/destroy` +
import HTTP) et réseau (`network.create/destroy`), lecture du pool
(`pool.ha_enabled` → `Cluster.HAEnabled`, `xen/live_records.go:129`), liveness d'hôte lue
dans `host_metrics.live` avec `NodeUnknown` plutôt qu'une supposition.

### Ce qui ne l'est pas

**Toute la surface d'écriture VM fabrique** : `CreateVM` émet un `VM.create` nu, sans
`VDI.create`, `VBD.create` ni `VIF.create` ; `DeleteVM` ignore un refus de `VM.destroy` ;
`ReconfigureVM` mute une structure jetée (aucun `VM.set_VCPUs_max` nulle part) ;
`Accessible: true` est codé en dur sur tout SR, `HostIDs` est une liste de chaînes vides,
`VLAN: 0` et `Attached: true` sont codés en dur (`xen/live_records.go:63-68,144,147-163`).
Backlog V7-C.

> **Réserve de preuve** : le harnais de conformité Xen rejoue des réponses XAPI
> enregistrées et le backend live ne tient aucun cache
> (`xen/live_xapi.go:281`), donc **une écriture est invisible à la lecture suivante quoi
> que le provider ait fait**. Les quatre sous-tests d'effet d'écriture émettent un skip
> bruyant `NOT VERIFIED —` nommant ce qui reste à construire, plutôt que des rouges qui ne
> signifieraient rien. Il faut un **faux XAPI à état** (l'équivalent de vcsim) avant de
> pouvoir prouver quoi que ce soit ici.

### Troubleshooting Xen

| Symptôme | Cause | Résolution |
|---|---|---|
| `session.login_with_password: HOST_IS_*` | master injoignable / split-brain | désigner un master sain |
| `x509: unknown authority` | CA du pool auto-signée | importer la CA, ou `insecureTls:true` en lab |
| `HOST_ENUMERATION_BAD_VERSION` | version XAPI non supportée | mettre à jour (XCP-ng 8.x / XS 7.x) |
| `SESSION_INVALID` après une longue session | pas de re-login automatique | recréer la connexion (correction V3.8) |
| Onglet Console absent | pas de `CapConsole` | non implémenté sur Xen |

---

## 8. UI — page Connections

1. **Connections → New** → choisir le `Kind` ;
2. renseigner `Endpoint`, `Username`, `Secret`, bascule `Insecure TLS` ;
3. **Test** → `POST /vm/connections/test` (sans persister) ;
4. **Save** avec `enabled=true` → persistée et provider live enregistré immédiatement ;
5. la liste affiche `status`, `lastError`, `lastSeenAt`.

Tout échec de connexion est **non bloquant au boot** : `LoadHypervisorConnections` marque
la connexion `error` et passe à la suivante.

> ⚠️ Une connexion `error` due à un **secret indéchiffrable** (mauvaise
> `CASTOR_SECRET_KEY`) est aujourd'hui dégradée en credential vide plutôt que signalée
> comme telle (`api/hvconnections.go:171-179` et 5 autres sites). Correction V6.4.

---

## 9. Vérification post-connexion

```bash
# 1) la connexion est "connected"
curl https://unihv/api/v1/vm/connections -H "Cookie: castor_session=…"

# 2) le provider live est enregistré + ses capacités réelles
curl https://unihv/api/v1/vm/providers -H "Cookie: castor_session=…"

# 3) l'inventaire agrégé
curl https://unihv/api/v1/inventory -H "Cookie: castor_session=…"
```

`GET /vm/providers` renvoie la `CapabilityMatrix` sérialisée en tokens (`list_vms`,
`migrate`, `export`, `failover`, `drs_placement`, …). L'UI grise les actions non
supportées **avant** le clic.

> ⚠️ **Deux réserves sur ce principe.** (a) Quatre boutons de hot-plug sont posés **nus**
> dans le tiroir `reconfigure` (`ui/src/views/useVMActions.tsx:1464,1546,1704,1731`) alors
> que les routes exigent `CapHotPlug`, que ni ESXi ni Xen n'annoncent : ceux-là font 405
> après le clic. (b) `DataTable` n'a **pas de prop `error`** : ce 405 s'affiche
> « No volumes » au lieu d'une erreur. Bloquants B15 et B14.

> ⚠️ **Un échec de lecture d'inventaire devient une liste vide en HTTP 200.** Session XAPI
> expirée, credential révoqué et pool vide sont **indistinguables** sur Xen, KVM et
> Hyper-V (`xen/live_xapi.go:281-296`, `kvm/live_libvirt.go:264-268`,
> `hyperv/live_windows.go:254-265` dont la doc l'assume : *« live backend errors surface as
> empty inventory »*). Correction V3.2.

---

## Références code

- Contrat provider : `server/internal/vprovider/{vprovider,types,capability,extended}.go`
- Factory de connexions : `server/internal/hvconnect/factory.go`
  (+ `factory_windows.go` COM, `factory_other.go` WinRM)
- API connexions : `server/internal/api/hvconnections.go:214-220`
- Agent Hyper-V : `server/cmd/hyperv-agent/`,
  `server/internal/agentgateway/{manager,gateway,pki}.go`,
  `server/internal/vprovider/hypervagent/provider.go`,
  `server/internal/api/hyperv_agents.go:59-63`
- Backends live : `kvm/live_libvirt.go`, `esxi/live_vsphere.go`, `xen/live_xapi.go`,
  `hyperv/live_windows.go`, `hyperv/live_winrm.go`
- Conformité (harnais live inclus) : `vprovider/conformance/conformance.go:87,791,1007,1364`
- Audit et plan : `docs/PLAN-LIVRAISON-2026-08-09.md` · écarts détaillés :
  `docs/VM-FEATURE-GAPS.md`
