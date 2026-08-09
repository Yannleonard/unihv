# Configuration du stockage — UniHV

> **Ré-dérivé depuis le code le 2026-08-09** (plan V1 item 11). Chaque affirmation porte
> son `fichier:ligne`.
>
> **Une correction majeure par rapport à la révision précédente** : celle-ci affirmait
> qu'un backend **NFS/SMB** servait d'`ObjectStore` pour les sauvegardes, « fichiers plats
> sous `/var/lib/libvirt/storage/<pool>` ». C'est faux et c'est dangereux — ce chemin
> existe **sur l'hôte hyperviseur**, pas dans le conteneur UniHV, et le pool est détruit
> juste après le test de connectivité. Résultat : « Test connection » passe, la sauvegarde
> est enregistrée « terminée », et **aucun octet n'atteint le NAS**. Voir §2.
>
> Code : `server/internal/storage/` · API : `server/internal/api/storage_backends.go`.

---

## 0. Résumé décisionnel — quelle cible de sauvegarde utiliser

| Type | Test de connectivité | **Cible de sauvegarde VM réelle ?** | Preuve |
|---|:-:|:-:|---|
| `s3` (AWS, MinIO, Ceph radosgw) | ✅ `ListObjectsV2` SigV4 | **✅ oui** | `storage/s3.go` |
| `azureblob` | ✅ SharedKey | **✅ oui** | `storage/azure.go` |
| `local` | ✅ | **✅ oui** (dans le volume `/data` du conteneur) | `storage/local.go` |
| `nfs` | ✅ define + start (mount) réel du pool libvirt | **❌ NON — écrit dans le conteneur** | `storage/san.go:83-94` |
| `smb` | ✅ idem, protocole `cifs` | **❌ NON — idem** | `storage/san.go:83-94` |
| `iscsi` | ✅ login réel du pool | **❌ NON — refus explicite** (block brut, pas d'espace de noms objet) | `storage/san.go:88-90` |

> **Recommandation actuelle : utilisez `s3`, `azureblob` ou `local` comme cible de
> sauvegarde.** `nfs`/`smb` restent utiles comme **pools libvirt** (stockage de disques VM
> vu par l'hyperviseur) ; ils ne sont pas encore des cibles de sauvegarde. Correction
> planifiée : streamer via `StorageVolUpload`/`Download`, ou refuser explicitement quand le
> chemin du pool n'est pas local (plan V4.8).

> ⚠️ **Toute sauvegarde exige une clé de chiffrement configurée.** Depuis le 2026-08-09 le
> chiffrement AES-256-GCM est **obligatoire** : sans clé, `BackupNow` refuse en nommant le
> réglage manquant, **avant** de prendre le moindre snapshot
> (`backup/backup.go:170,385-393`). Voir `ARCHITECTURE-GLOBALE.md` §5.

---

## 1. Les deux plans de stockage

UniHV distingue deux choses qui ne se confondent jamais :

| Plan | Contrat Go | Rôle | Où |
|---|---|---|---|
| **Stockage VM** (inventaire) | `HypervisorProvider.ListStorage()` + `StorageProvider` (optionnel) | Datastores/pools vus **par l'hyperviseur** (VMFS, mount NFS, SR Xen, CSV…) | `vprovider/extended.go` |
| **Backends de stockage** (gestion) | `storage.Backend` (`Type()`, `Test()`) + `storage.ObjectStore` | Cibles **externes** enregistrées : SAN/NAS via pool libvirt, object stores pour sauvegarde et ISO | `server/internal/storage/` |

```mermaid
flowchart LR
    SB["POST /api/v1/storage/backends"] --> NEW{"storage.New(cfg) — Type"}
    NEW -->|nfs/iscsi/smb| SAN["sanBackend — pool libvirt (define + start + destroy)"]
    NEW -->|s3| S3["s3Backend — SigV4 stdlib"]
    NEW -->|azureblob| AZ["azureBackend — SharedKey stdlib"]
    NEW -->|local| LOC["localBackend — répertoire"]

    SAN -->|"Test uniquement"| LIBVIRT["Hôte KVM (libvirt RPC)"]
    SAN -.PutObject écrit ICI, pas sur le NAS.-> CONT["/var/lib/libvirt/storage/&lt;pool&gt;<br/>DANS le conteneur UniHV ⚠️"]
    S3 --> AWS["AWS S3 / MinIO / Ceph radosgw"]
    AZ --> AZB["Azure Blob Storage"]
    LOC --> DIR["/data (volume du conteneur)"]

    classDef bad fill:#fdecea,stroke:#c0392b,color:#c0392b;
    class CONT bad;
```

### Type `storage.Type` (`storage/storage.go`)

```go
const (
    TypeNFS       Type = "nfs"
    TypeISCSI     Type = "iscsi"
    TypeSMB       Type = "smb"
    TypeAzureBlob Type = "azureblob"
    TypeS3        Type = "s3"
    TypeLocal     Type = "local"
)
```

- `IsSAN` (nfs/iscsi/smb) → parle le **wire protocol libvirt** directement
  (`digitalocean/go-libvirt`) pour définir et démarrer un pool de test, puis le détruire
  (`storage/san.go`).
- `IsCloud` (azureblob/s3) → client REST **minimal, CGO-free, stdlib only** (Azure
  SharedKey, AWS SigV4). Voir `storage/s3.go`, `storage/azure.go`.

---

## 2. SAN/NAS — ce que fait réellement le backend

C'est le point le plus important de ce guide.

### `Test()` — réel et fiable

`sanBackend.Test` (`storage/san.go:55-81`) fait un vrai aller-retour :
`StoragePoolDefineXML` (validation du XML), puis **`StoragePoolCreate`, qui exécute le
mount / le login iSCSI réel**. Un succès prouve que l'export est atteignable et montable
depuis l'hôte KVM ciblé. La sonde ne laisse rien derrière : `StoragePoolDestroy` puis
`StoragePoolUndefine` en `defer` (`:73,79`).

**C'est donc un bon test — et c'est précisément ce qui rend le piège suivant crédible.**

### `PutObject()` — écrit au mauvais endroit

```go
// storage/san.go:88-94 (fsDelegate)
mount := "/var/lib/libvirt/storage/" + sanitizeName(b.poolName)
return &localBackend{base: mount}, nil
```

`PutObject` / `GetObject` délèguent à ce `localBackend`. Trois problèmes cumulés :

1. `/var/lib/libvirt/storage/<pool>` est le chemin de montage **sur l'hôte hyperviseur**,
   pas dans le conteneur UniHV ;
2. le pool n'est de toute façon **plus monté** — `Test` l'a détruit et désenregistré ;
3. le rootfs du conteneur est `read_only: true` (`docker-compose.unihv.yml:102`), donc
   l'écriture échoue ou atterrit dans le `tmpfs` `/tmp`.

**Conséquence** : un backend NFS/SMB est proposé comme cible de sauvegarde VM, le test
passe, et le NAS reste vide (bloquant B11 du plan).

### iSCSI — refus explicite, et c'est correct

`fsDelegate` retourne une erreur pour iSCSI : *« iscsi backend does not support object
operations (raw block target) »* (`san.go:88-90`). Un LUN iSCSI expose des block devices
bruts : ce n'est pas un espace de noms objet. C'est le bon comportement.

---

## 3. API de gestion des backends

Routes montées par `mountStorageBackendRoutes` (`api/storage_backends.go:238-244`) :

| Méthode | Route | Permission | AAL | Description |
|---|---|---|:-:|---|
| GET | `/api/v1/storage/backends` | `storage.backend.read` | — | Liste (sans secret) |
| POST | `/api/v1/storage/backends/test` | `storage.backend.write` | 2 | Test sans persister |
| POST | `/api/v1/storage/backends` | `storage.backend.write` | 2 | Crée + sonde si `enabled` |
| DELETE | `/api/v1/storage/backends/{id}` | `storage.backend.write` | 2 | Supprime |

> ⚠️ **Il n'y a pas de `PUT` / `PATCH`.** Faire tourner une clé S3 ou un mot de passe SMB
> impose **delete + re-create**, ce qui change l'`id` du backend et orpheline les polices
> de sauvegarde qui le référencent. Bloquant B8 du plan, correction en vague V6.

### Corps `storageBackendInput`

```jsonc
{
  "name":       "nas-backup",
  "type":       "nfs",               // nfs|iscsi|smb|azureblob|s3|local
  "endpoint":   "nas.lab.local",
  "target":     "/volume1/backups",
  "username":   "",                  // user SMB / compte Azure / access key id S3
  "secret":     "********",          // plaintext UNE fois, scellé AES-256-GCM
  "region":     "",                  // S3 uniquement
  "providerId": "kvm-node1",         // SAN/NAS : hôte KVM qui définira le pool libvirt
  "options":    "",
  "enabled":    true
}
```

| Type | `endpoint` | `target` | `username` / `secret` | `region` |
|---|---|---|---|:-:|
| `nfs` | hôte NFS | chemin d'export | — | — |
| `iscsi` | portal `host[:port]` | IQN cible | — | — |
| `smb` | serveur SMB | share/UNC | user / mot de passe | — |
| `s3` | `serviceUrl` (optionnel) | bucket | access key id / secret key | **requis** |
| `azureblob` | — | container | account name / account key | — |
| `local` | — | répertoire | — | — |

`storage.Config.Validate()` (`storage/storage.go:113`) retourne des messages clairs et
sans secret : `"s3 requires a region"` (`:143`), `"azureblob requires an account key"`
(`:133`).

### Résolution de l'hôte libvirt pour un backend SAN/NAS

`Server.libvirtEndpointForProvider` (`api/storage_backends.go:101-111`) résout l'endpoint
libvirt depuis le provider KVM enregistré (`providerId`) via une assertion d'interface
`LibvirtEndpoint() string`. Si le provider n'est pas un provider libvirt, ou si
`providerId` est vide, le repli est la **socket libvirt locale de l'hôte UniHV** — ce qui,
dans un conteneur, n'existe généralement pas. Renseignez toujours `providerId`.

---

## 4. NFS

### Côté serveur

```bash
sudo apt install -y nfs-kernel-server
echo "/volume1/backups  10.0.0.0/24(rw,sync,no_subtree_check,no_root_squash)" >> /etc/exports
exportfs -ra
```

### Enregistrement

```bash
curl -X POST https://unihv/api/v1/storage/backends \
  -d '{"name":"nas-nfs","type":"nfs","endpoint":"nas.lab.local",
       "target":"/volume1/backups","providerId":"kvm-node1","enabled":true}'
```

**Utilisation réelle** : pool libvirt de type `netfs` sur l'hôte `kvm-node1`, visible
ensuite comme `StoragePool` côté provider KVM. **Pas** comme cible de sauvegarde (§2).

---

## 5. iSCSI

```bash
# Côté target
targetcli /backstores/block create name=lun0 dev=/dev/sdb
targetcli /iscsi create iqn.2025-04.lab:target.unihv
targetcli /iscsi/iqn.2025-04.lab:target.unihv/tpg1/luns create /backstores/block/lun0
targetcli /iscsi/iqn.2025-04.lab:target.unihv/tpg1/acls create iqn.2025-04.lab:client.kvm1
targetcli saveconfig
```

```bash
curl -X POST https://unihv/api/v1/storage/backends \
  -d '{"name":"san-iscsi-01","type":"iscsi","endpoint":"san.lab.local:3260",
       "target":"iqn.2025-04.lab:target.unihv","providerId":"kvm-node1","enabled":true}'
```

L'hôte KVM ciblé doit avoir `open-iscsi` installé et son IQN dans l'ACL du target. UniHV
délègue le login au pool libvirt (`StoragePoolCreate`).

---

## 6. SMB / CIFS

```bash
curl -X POST https://unihv/api/v1/storage/backends \
  -d '{"name":"smb-share-prod","type":"smb","endpoint":"smb.lab.local","target":"vms-share",
       "username":"LAB\\svc-unihv","secret":"********","providerId":"kvm-node1","enabled":true}'
```

Pool libvirt `netfs` protocole `cifs`. Adapté au stockage Hyper-V (SMB 3.0 / SOFS) et aux
NAS Synology en mode Windows. Même réserve qu'en §2 pour la sauvegarde.

---

## 7. SAN entreprise & stockage distribué

UniHV n'embarque **aucun SDK propriétaire** par constructeur. La stratégie est d'utiliser
les protocoles standards, et de brancher les API REST objet comme object stores
S3-compatibles.

| Constructeur / solution | Enregistrement dans UniHV |
|---|---|
| **NetApp ONTAP** | volumes en NFS/iSCSI → `nfs`/`iscsi` ; ONTAP S3 → `s3` |
| **Dell EMC** (Unity / PowerMax) | LUN iSCSI (ou FC via initiateur) → `iscsi` |
| **TrueNAS** | partages NFS/SMB → `nfs`/`smb` |
| **Synology DSM** | SMB ou NFS |
| **Huawei OceanStor** | LUN iSCSI/FC → `iscsi` |
| **Ceph** | `radosgw` (S3-compatible) → `s3` avec le `serviceUrl` du RGW |
| **MinIO** | `s3` avec `serviceUrl=https://minio.lab:9000` |

```bash
# Ceph radosgw
curl -X POST https://unihv/api/v1/storage/backends \
  -d '{"name":"ceph-rgw","type":"s3","endpoint":"https://rgw.lab:7480",
       "target":"vm-backups","username":"ACCESS_KEY","secret":"********",
       "region":"default","enabled":true}'
```

Le client S3 utilise le **path-style addressing** pour rester compatible avec tout endpoint
S3-compatible (`storage/s3.go`).

---

## 8. Object stores cloud

### AWS S3

```bash
curl -X POST https://unihv/api/v1/storage/backends \
  -d '{"name":"aws-s3-backups","type":"s3","target":"unihv-backups-prod",
       "username":"AKIA…","secret":"********","region":"eu-west-1","enabled":true}'
```

Test = `ListObjectsV2` SigV4. Un 2xx confirme credentials, région **et** bucket.

### Azure Blob

```bash
curl -X POST https://unihv/api/v1/storage/backends \
  -d '{"name":"az-blob-backups","type":"azureblob","target":"backups",
       "username":"unihvstorageacct","secret":"<account-key-base64>","enabled":true}'
```

Authentification **SharedKey** (stdlib, `storage/azure.go`). Le compte doit autoriser
l'accès par clé (désactivé si Entra-only).

### Ce qui est réellement stocké

```
vm/<vmId>/<unix>-<backupId>/disk-0.qcow2   ← chiffré AES-256-GCM, magic UNIHBK1
vm/<vmId>/<unix>-<backupId>/manifest.json  ← EN CLAIR (métadonnées + empreintes)
```

- Le préfixe porte l'**id du backup** en plus de l'horodatage : deux sauvegardes lancées
  dans la même seconde partageaient auparavant le même préfixe, s'écrasaient, et l'élagage
  de la plus ancienne détruisait l'artefact de la plus récente (`backup/backup.go:430-436`).
- `manifest.json` reste lisible **sans la clé** — il porte les empreintes que
  `VerifyBackup` doit pouvoir contrôler.
- Chaque `DiskArtifact` porte `SHA256` (les octets **tels que stockés**, donc le
  ciphertext) et `PlainSHA256` (l'image avant chiffrement), calculés **sans passe
  supplémentaire** sur l'image (`backup/backup.go:98-110,1153-1193`).
- Un `PutObject` court est une **erreur dure** : un upload tronqué finalise en `error`,
  jamais en `completed`.

Vérification : `Engine.VerifyBackup` (`backup/backup.go:715`) — sans clé il contrôle le
ciphertext, avec la clé il déchiffre et contrôle aussi le clair. Un artefact **sans
empreinte** est rapporté **invérifiable**, jamais supposé bon.
⚠️ **Aucune route HTTP ne l'expose encore.**

---

## 9. Formats disque

Définis dans `vprovider/types.go::DiskFormat` :

| Format | Constante | Usage natif | Conversion |
|---|---|---|---|
| `vmdk` | `DiskVMDK` | VMware ESXi/vSphere | `qemu-img` |
| `qcow2` | `DiskQcow2` | KVM/QEMU | `qemu-img` |
| `raw` | `DiskRaw` | KVM/QEMU, générique | `qemu-img` (passthrough si `from == to`) |
| `vhdx` | `DiskVHDX` | Hyper-V | `qemu-img` |
| `vhd` | `DiskVHD` | Hyper-V (legacy) | `qemu-img` |

`qemu-img` est **installé dans l'image** (`Dockerfile:106`, paquet `qemu-utils`) — c'est la
raison pour laquelle l'image finale est `debian:12-slim` et non distroless.

> **Correction** : la révision précédente présentait `PassthroughConverter` comme un
> « fallback sans qemu-img ». C'est faux et ce l'était déjà : `QemuImgConverter`
> (`migrate/convert.go:48-101`) **refuse** si `qemu-img` est absent et **refuse** un format
> inconnu *« rather than emit a misnamed, unbootable disk »*. `PassthroughConverter`
> (`convert.go:103`) est un **double de test**, rien d'autre.

> ⚠️ **La conversion écrit dans `/tmp`, qui est un `tmpfs` en RAM non borné.**
> `docker-compose.unihv.yml:103-104` monte `tmpfs: - /tmp` **sans `size=`** (défaut Docker :
> 50 % de la RAM hôte), et `migrate/convert.go:68,80-90` y copie la source puis y écrit la
> sortie — soit **2× la taille du disque en RAM**. Aucun contrôle d'espace libre n'existe
> (`grep Statfs server/internal` ⇒ 0). Bloquant B12 ; correction prévue :
> `UNIHV_WORK_DIR` sur `/data`, contrôle `Statfs` avant démarrage de job, `size=` sur le
> tmpfs (plan V4.9).

---

## 10. Topologies

```mermaid
flowchart TB
    UNIHV["UniHV (plan de contrôle)"]

    subgraph OK["Cibles de sauvegarde réelles"]
        LOCAL["local — /data"]
        RGW["s3 / azureblob — REST"]
    end

    subgraph POOLS["Pools libvirt (disques VM, PAS sauvegarde)"]
        SAN_TGT["Target iSCSI"] -.LUN.-> KVM2["Hôte KVM (initiateur)"]
        NAS_TGT["NAS NFS/SMB"] -.montage libvirt.-> KVM3["Hôte KVM"]
    end

    UNIHV --> LOCAL
    UNIHV -->|"REST SigV4 / SharedKey"| RGW
    UNIHV -->|"define+start+destroy (Test seul)"| SAN_TGT
    UNIHV -->|"define+start+destroy (Test seul)"| NAS_TGT
```

| Topologie | Backend | Avantages | Limites mesurées |
|---|---|---|---|
| **DAS** | `local` | zéro config, faible latence | pas de partage ; consomme le volume `/data` |
| **SAN partagé** | `iscsi` | block performant | **pas** de cible de sauvegarde (refus explicite) ; initiateur requis |
| **NAS** | `nfs` / `smb` | pool multi-hyperviseurs | **pas** de cible de sauvegarde aujourd'hui (§2) |
| **Distribué** | `s3` (radosgw/MinIO) | scalable, REST, multi-région | cohérence éventuelle, coût egress |

---

## 11. Troubleshooting

| Symptôme | Cause probable | Résolution |
|---|---|---|
| `define nfs pool: … permission denied` | export NFS restrictif | élargir l'export, autoriser l'IP de l'hôte KVM |
| `start iscsi pool (mount/login failed)` | IQN absent de l'ACL du target | ajouter l'IQN dans `targetcli …/acls` |
| `s3 test failed: The authorization header is malformed` | région/endpoint incohérents | vérifier `region` + `serviceUrl` (path-style) |
| `azureblob requires an account key` | secret vide | fournir l'account key base64 |
| `libvirt handshake: connection refused` | `libvirtd` injoignable sur le `providerId` | vérifier la connexion KVM + le port |
| `iscsi backend does not support object operations` | tentative d'usage objet sur un LUN | comportement **correct** ; utiliser `s3`/`azureblob`/`local` |
| **Backup « terminé », NAS vide** | backend `nfs`/`smb` utilisé comme cible de sauvegarde | **bloquant B11** — basculer sur `s3`/`azureblob`/`local` |
| `backup: refusing to run: no backup encryption key is configured` | comportement **voulu** | configurer `backup.encryption_key` (voir `ARCHITECTURE-GLOBALE.md` §5) |

---

## Références code

- Contrat backend : `server/internal/storage/storage.go` (`Validate` : `:113`)
- SAN/NAS (libvirt) : `server/internal/storage/san.go` (`Test` : `:55` · `fsDelegate` : `:83`)
- S3 (SigV4) : `server/internal/storage/s3.go`
- Azure (SharedKey) : `server/internal/storage/azure.go`
- Local FS : `server/internal/storage/local.go`
- API backends : `server/internal/api/storage_backends.go:238-244`
- Moteur de sauvegarde : `server/internal/backup/backup.go`
- Formats disque : `server/internal/vprovider/types.go::DiskFormat`
- Conversion : `server/internal/migrate/convert.go:48-101`
