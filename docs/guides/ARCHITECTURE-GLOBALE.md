# Architecture globale — UniHV

> **Ré-dérivé depuis le code le 2026-08-09** (plan V1 item 11). Chaque affirmation porte
> son `fichier:ligne`. Trois descriptions de la révision précédente étaient fausses et sont
> corrigées ici : le flux V2V (qui **refuse** désormais), le flux de backup (chiffrement
> **obligatoire**, restore **refusé**, routes et permissions erronées), et l'image finale
> (**debian-slim**, pas distroless). La phrase « aucun agent propriétaire » est également
> retirée : il existe un agent Hyper-V.
>
> UniHV (module Go `github.com/gtek-it/castor`) unifie la gestion **VM + conteneurs**
> derrière une API REST/WebSocket unique et une UI React embarquée (mono-binaire Go).

---

## 1. Vue d'ensemble

UniHV est un **plan de contrôle unifié** qui parle à 4 familles d'hyperviseurs (KVM,
Hyper-V, ESXi, Xen) et 3 orchestrateurs (Docker, Swarm, Kubernetes). Chaque
hyperviseur/endpoint devient un `Provider` enregistré dans une `Registry`.

> ⚠️ **Correction : il existe un agent propriétaire.** Les guides affirmaient
> « aucun agent à installer sur les hôtes ». C'est vrai pour KVM, ESXi et Xen, et pour
> Hyper-V **en local ou via WinRM**. Ce n'est **pas** vrai du chemin Hyper-V recommandé :
> un agent Windows sortant en mTLS existe (`server/cmd/hyperv-agent`, gateway
> `server/internal/agentgateway/`, enrôlement `api/hyperv_agents.go:59-63`, runbook
> `docs/runbooks/hyperv-agent-mtls.md`). C'est même le seul déploiement client réel.
> **Son certificat expire à date fixe et aucun code ne le renouvelle** (`config/config.go:173`
> TTL 30 j, `agentgateway/gateway.go:289` refus à l'expiration, aucun `UPDATE` de
> `cert_fingerprint` dans `store/hyperv_agents.go`) — bloquant B2 du plan.

```mermaid
flowchart TB
    subgraph Navigateur["Navigateur"]
        UI["UI React (embed.FS, mono-binaire)"]
    end

    subgraph UniHV["UniHV — binaire Go statique CGO-free, conteneur debian-slim non-root (uid 65532)"]
        WEB["web.Handler — SPA + assets"]
        API["API REST chi — /api/v1/* + /ws"]
        AUTH["authz — session + TOTP + RBAC + audit"]
        VREG[("vprovider.Registry — KVM/ESXi/Xen/Hyper-V")]
        CREG[("provider.Registry — Docker/Swarm/K8s")]
        MIG["migrate.Engine (V2V) — REFUSE"]
        BKP["backup.Engine — backup OK / restore REFUSE"]
        REPL["replication.Engine — REFUSE"]
        GW["agentgateway — mTLS :9443"]
        GUAC["guac proxy — VNC/RDP"]
        STORE[("store SQLite + secrets scellés")]
    end

    subgraph VM["Hyperviseurs (API natives)"]
        KVM["KVM/libvirt"]
        ESXI["ESXi/vSphere (govmomi)"]
        XEN["Xen/XAPI"]
        HV["Hyper-V (WMI local / WinRM)"]
        AG["Agent Hyper-V Windows<br/>(sortant, mTLS)"]
    end

    subgraph CTR["Orchestrateurs (mono-hôte)"]
        DOCK["Docker Engine"]
        SWARM["Swarm"]
        K8S["kube-apiserver"]
    end

    subgraph STOR["Cibles de stockage"]
        OBJ["S3 / Azure Blob (REST) ✅"]
        NAS["NFS/SMB via pool libvirt ⚠️ voir §5"]
    end

    UI <-->|"HTTP/WS :8080"| WEB
    WEB --> API
    API <--> AUTH
    AUTH --> STORE
    API --> VREG & CREG & MIG & BKP & REPL & GUAC
    AG -->|"connexion sortante"| GW --> VREG

    VREG --> KVM & ESXI & XEN & HV
    CREG --> DOCK --> SWARM
    CREG --> K8S
    BKP --> OBJ & NAS
    GUAC -.console KVM uniquement.-> KVM
```

### Caractéristiques clés (vérifiées)

- **Mono-binaire** : API JSON/WS **+** UI React embarquée (`//go:embed all:dist`,
  `server/web/embed.go`) sur un seul port `:8080`.
- **CGO_ENABLED=0** : pur Go (libvirt via `digitalocean/go-libvirt`, vSphere via
  `vmware/govmomi`, WMI via `go-ole`, K8s via `client-go`), donc cross-compilation
  multi-arch sans toolchain C.
- **Stateless côté hyperviseur** : l'état live n'est jamais persisté ; seules les
  définitions durables (connexions, backends, policies, users, audit) vivent dans le store.
- **Console** : `internal/guac` est réel, mais **seul KVM expose un endpoint console**
  côté VM (`kvm/kvm.go:1127`). Hyper-V a une console **native** (framebuffer WMI, pas
  guacd — `hyperv/live_windows.go:2166`). **ESXi et Xen n'ont aucune console** : ni
  méthode `Console`, ni `CapConsole` (`esxi/esxi.go:30-35`, `xen/xen.go:32-38`).
  Le commentaire `deploy/docker-compose.unihv.yml:72` qui annonce « VNC pour KVM/ESXi/Xen »
  est faux.

---

## 2. Stack technique

| Couche | Technologie | Fichier / paquet |
|---|---|---|
| Langage | **Go 1.25** (`toolchain go1.25.11`) | `go.mod:3-5` |
| Router HTTP | `go-chi/chi/v5` | `server/internal/api/router.go` |
| UI | React + Vite, embarquée via `embed.FS` | `ui/`, `server/web/embed.go` |
| Datastore (prod) | **SQLite** (`modernc.org/sqlite`, pur Go), **mono-connexion** | `store/db.go:108` (`SetMaxOpenConns(1)` + WAL) |
| Datastore (option) | PostgreSQL — **sélectionnable, non démarrable** (voir ci-dessous) | `store/db.go:78-125` |
| Cache/Queue | Redis 7 provisionné dans le compose, **aucun client Go importé** | `docker-compose.unihv.yml:148-150` |
| Console VM | guacd 1.5.5 (VNC/RDP) — **KVM uniquement** côté VM | `server/internal/guac`, service `guacd` |
| Conversion disque | **qemu-img** (`qemu-utils` installé dans l'image) | `migrate/convert.go`, `Dockerfile:106` |
| WS temps réel | `coder/websocket` (events Docker, logs, stats, console) | `server/internal/api/ws.go` |
| Auth | argon2id, TOTP (`pquerna/otp`), OIDC (`coreos/go-oidc`), LDAP, tokens API bearer | `server/internal/authz/` |
| Secrets | AES-256-GCM, nonce prépendu, sous `CASTOR_SECRET_KEY` | `authz/crypto.go` |

> ⚠️ **PostgreSQL n'est pas démarrable aujourd'hui.** `UNIHV_DB_DRIVER=postgres` est
> accepté par `store.Connect` (`db.go:78-79`) mais **5 fichiers du store sur 36** appellent
> `rebind()` (`?` → `$N`), `0017_network_devices.sql:35` déclare `secret_enc BLOB` dans un
> fichier portable, et `seed.go` utilise encore `INSERT OR IGNORE` (3 sites). Les
> migrations `0001`–`0005` et `0011` ont bien été scindées en variantes
> `_sqlite`/`_postgres`, mais le travail n'est pas terminé et **aucun job CI ne tourne
> contre un vrai Postgres**. Le compose le documente honnêtement
> (`docker-compose.unihv.yml:63-66`). Décision à trancher : câbler ou refuser (plan V11.1).

> ⚠️ **Redis n'est câblé à aucun consommateur.** `UNIHV_REDIS_ADDR` est passé, le conteneur
> tourne, aucun client Go ne le lit.

---

## 3. Flux V2V — **actuellement un refus explicite**

Le moteur `server/internal/migrate` est conçu pour déplacer une VM entre deux familles
d'hyperviseurs (export → convert → import). **Les étapes 1 à 3 existent ; l'étape 4
n'existe pour aucun provider**, et depuis le 2026-08-09 le moteur refuse au lieu de
prétendre.

```mermaid
flowchart LR
    SRC["VM source"]
    PRE["① Preflight<br/>caps + formats + existence"]
    STOP(("🛑 REFUS<br/>ErrNoImportSeam"))
    EXP["② Export — existe<br/>vp.CapExport / ExportVM"]
    CONV["③ Convert — existe<br/>qemu-img"]
    IMP["④ Import — N'EXISTE PAS<br/>aucun ImportDisk sur aucun provider"]

    SRC --> PRE --> STOP
    EXP -.non atteint.-> CONV -.non atteint.-> IMP

    classDef bad fill:#fdecea,stroke:#c0392b,color:#c0392b;
    class STOP bad;
```

### Ce que fait réellement `Preflight` / `Run`

| Étape | Code | Comportement |
|---|---|---|
| `Preflight` | `migrate/migrate.go:171-211` | Vérifie `CapExport` (source), `CapCreateVM` (cible), l'existence de la VM source, la cohérence des formats natifs, et **émet en premier un problème bloquant** nommant le provider cible et son kind : *« target provider "kvm-1" (kvm) has no disk-import path … would create a VM with EMPTY disks — refused »*. `res.OK = len(res.Issues) == 0` (`:211`), donc aucun contrôle ajouté plus tard ne peut produire un pré-vol vert par oubli |
| `Run` | `migrate/migrate.go:223-239` | Rejoue le pré-vol puis échoue avec `fmt.Errorf("%w (…)", ErrNoImportSeam)`. **Ne crée rien** |

### Ce qui a été supprimé du paquet, et pourquoi c'est important

`io.Copy(io.Discard, pr)` — le flux converti partait dans `io.Discard`, seul le **compteur
d'octets** survivait, et il servait à **dimensionner un disque vide**. `mapToTargetSpec`
(avec ses littéraux `VCPUs: 2`, `MemoryMB: 4096` et son clamp `gb < 1 → 20`),
`tgt.CreateVM`, le `PowerOp` post-migration, et les helpers `update` / `annotate` /
`finishOK`. **`fail` (`migrate.go:322`) est désormais la seule transition terminale du
paquet** : rapporter une migration terminée est structurellement impossible, pas
conditionnellement évité. Un test (`TestPackageCannotDiscardOrCreate`) parse l'AST du
paquet et échoue si `io.Discard` ou `CreateVM` réapparaissent.

### API V2V (`server/internal/api/migrate.go:81-85`)

| Méthode | Route | Permission | AAL | Comportement aujourd'hui |
|---|---|---|:-:|---|
| POST | `/api/v1/v2v/preflight` | `v2v.read` | — | Retourne `ok:false` + le problème bloquant nommant la cible |
| POST | `/api/v1/v2v/migrate` | `v2v.migrate` | 2 | **201 + un id de job**, puis le job échoue. `Engine.Start` ne retourne qu'un id ; pour un 422 immédiat, `V2VStart` devra appeler `Preflight` (correction hors périmètre `migrate/`) |
| GET | `/api/v1/v2v/jobs` | `v2v.read` | — | Liste des jobs |
| GET | `/api/v1/v2v/jobs/{jobID}` | `v2v.read` | — | `Phase` = `failed`, message = la raison |

> **La conversion, elle, est réelle et de bonne qualité.** `QemuImgConverter`
> (`migrate/convert.go:48-101`) ne fait du passthrough qu'à format identique, refuse un
> format inconnu *« rather than emit a misnamed, unbootable disk »*, refuse si `qemu-img`
> est absent, et propage la sortie de `CombinedOutput`. Elle reste utilisée par le moteur
> de backup (`backup/backup.go:142,156`).

---

## 4. Modèle RBAC

RBAC **resource-scoped** avec wildcards hiérarchiques et un seul point de contrôle :
`authz.RequirePermission(perm, scopeFn)`.

```mermaid
flowchart TB
    USER["User (argon2id + TOTP)"] --> BIND["RoleBinding"]
    ROLE["Role — admin / operator / viewer"] --> BIND
    BIND --> SCOPE["Scope — global | host:{id} | provider:{id}"]
    BIND --> PERM["Permission — vm.* / docker.* / v2v.* / storage.* …"]
    PERM --> CHECK{"u.Can(perm, scope)"}
    CHECK -->|"match ou wildcard"| ALLOW(("✅"))
    CHECK -->|"pas de match"| DENY(("❌ 403 + audit"))
    REQ["/api/v1/…"] --> MW["RequirePermission"] --> CHECK
```

### Règles (`authz/rbac.go`)

1. Un grant **global** (scope `""`) s'applique partout ;
2. un grant scopé (`host:kvm-node1`) ne s'applique qu'à ce scope ;
3. wildcards : `"*"`, `"docker.container.*"`, `"docker.*"` ;
4. rôles intégrés : `admin` (`*`), `operator`, `viewer` ;
5. « on ne donne que ce qu'on détient » : un utilisateur ne peut pas accorder une
   permission qu'il n'a pas.

### Chaîne middleware fixe (~200 routes)

```
RequestID → RealIP → Recoverer → SecurityHeaders
  → bootstrapGate → BearerOrSession → CSRF
    → AuditWrap(<action>) → RequireAAL → RequirePermission(perm, scope)
      → handler (→ GuardDestructive → provider)
```

`AuditWrap` est **outermost** : exactement une ligne d'audit est écrite même quand un gate
ultérieur refuse. Les secrets sont sanitizés (`authz/redact.go`).

### Trois défauts de sécurité ouverts — à connaître avant de déployer

| # | Défaut | Preuve |
|---|---|---|
| **B3** | **Le TOTP n'est pas appliqué.** `Login` émet une session authentifiée **et pose les cookies** avant l'étape TOTP, puis retourne `requiresTotp: true` alors que le cookie est déjà valide. Un attaquant qui n'a que le mot de passe ignore l'invite et pilote toute l'API. `/auth/totp/verify` n'a **aucun** throttle, et `authz.ErrRateLimited` a **zéro site d'appel** dans le dépôt | `api/auth.go:196-208` ; `authz/middleware.go:316-338` ; `store/seed.go:188` (`SettingTOTPRequiredForMut` = `"false"`) |
| **B4** | **`POST /vm/bulk` n'a pas `RequireAAL`**, alors que toutes les routes VM unitaires en ont un. Actions atteignables sans step-up : power, snapshot, delete avec `Force` | `api/router.go:116` vs `api/vm_routes.go:50-78` ; `api/bulk.go:128-135` |
| — | **Permissions sans route** : `vm.export`, `docker.container.pause`, `docker.container.unpause`, `tenant.*`. `mustChangePassword` est collecté, persisté, affiché, et appliqué par rien | `api/permissions.go:131`, `store/seed.go:132`, `api/auth.go:58,68` |

> **Multi-tenant** : le vocabulaire (permissions, colonnes, page `Tenants.tsx`) existe ;
> `grep -rn "internal/tenant" server/` retourne **un commentaire** (`authz/rbac.go:78`).
> Il n'y a aucune isolation par tenant.

---

## 5. Flux de backup VM

Le moteur `server/internal/backup` produit des sauvegardes point-in-time poussées vers un
backend de stockage, avec rétention. **Trois changements majeurs le 2026-08-09** :
le chiffrement est **obligatoire**, les artefacts portent une **empreinte SHA-256**, et le
**restore refuse** au lieu de créer une VM vide.

```mermaid
flowchart LR
    KEY{"① Clé de chiffrement<br/>configurée ?"}
    NOKEY(("🛑 ErrEncryptionKeyMissing<br/>rien n'est créé"))
    SNAP["② Snapshot source"]
    EXP["③ ExportVM (1 disque max)"]
    CONV["④ Convert → qcow2"]
    ENC["⑤ AES-256-GCM (OBLIGATOIRE)<br/>+ SHA-256 chiffré ET clair<br/>en un seul passage (TeeReader/MultiWriter)"]
    UP["⑥ Upload ObjectStore<br/>vm/&lt;vmId&gt;/&lt;unix&gt;-&lt;id&gt;/disk-0.qcow2"]
    MAN["⑦ manifest.json + DiskArtifact[]"]
    REC["⑧ Record en base"]
    DROP["⑨ Suppression du snapshot"]
    DONE(("✅"))

    KEY -->|non| NOKEY
    KEY -->|oui| SNAP --> EXP --> CONV --> ENC --> UP --> MAN --> REC --> DROP --> DONE
    RET["Rétention — prune au-delà de retentionCount"] -.goroutine par policy.-> REC

    classDef bad fill:#fdecea,stroke:#c0392b,color:#c0392b;
    class NOKEY bad;
```

### Pipeline `BackupNow` (`backup/backup.go`)

1. **La clé est résolue en premier** (`:385-393`) — avant la résolution du provider, avant
   la ligne de record, avant le snapshot. Pas de clé ⇒ `ErrEncryptionKeyMissing` (`:170`)
   nommant le réglage `SettingBackupEncryptionKey`, et **rien n'est laissé derrière**.
   La branche « en clair » de `exportAndUpload` est **supprimée** ; la fonction hard-erreure
   si on lui passe une clé qui ne fait pas 32 octets (`:521-527`).
   *Avant cette correction, `EncryptKey` n'avait aucun appelant hors du paquet : tous les
   qcow2 partaient en clair vers S3/Azure/NAS (bloquant B10).*
2. **Snapshot** sur la source (quiesced si le guest-agent le permet, sinon
   crash-consistent).
3. **Export** — **un seul disque**. Une VM à 2 disques était enregistrée comme une
   sauvegarde *complète* à 1 disque ; c'est désormais un **refus** (`:421-427`).
4. **Conversion** en qcow2 via `migrate.Converter`.
5. **Chiffrement + empreintes** : `DiskArtifact.SHA256` (octets **tels que stockés**,
   donc le ciphertext) et `PlainSHA256` (image avant chiffrement), calculés **à l'intérieur
   de la copie existante** avec `io.TeeReader` + `io.MultiWriter` — **aucune passe
   supplémentaire** sur une image de plusieurs Go (`:98-110,1153-1193`).
6. **Upload** sous `vm/<vmId>/<unix>-<id>/` — l'identifiant a été ajouté au préfixe car deux
   sauvegardes lancées dans la même seconde partageaient le même chemin, s'écrasaient, et
   l'élagage de la plus ancienne supprimait l'artefact de la plus récente (`:430-436`).
   Un `PutObject` qui retourne moins d'octets que prévu est désormais une **erreur dure** :
   un upload tronqué finalise en `error`, pas en `completed`.
7. **Record**, **rétention** (`:338-350`), **suppression du snapshot**.

### Vérification d'intégrité

`Engine.VerifyBackup(ctx, backupID, key)` (`backup/backup.go:715`) relit l'artefact stocké
et compare les empreintes. Avec `key == nil` il vérifie le `SHA256` du ciphertext — **sans
aucun secret** ; avec la clé il déchiffre aussi et vérifie `PlainSHA256`. Un artefact
**sans** empreinte est rapporté **invérifiable**, jamais supposé bon.

> ⚠️ **Aucune route HTTP n'expose `VerifyBackup` aujourd'hui.** C'est du code Go
> atteignable et testé, mais un opérateur ne peut pas le déclencher. À ajouter :
> `POST /vm-backups/{id}/verify`, permission `vm.backup`.

### Restauration — **refus explicite**

`Restore` (`backup/backup.go:630`) valide le record, son statut, le provider cible,
`CapCreateVM`, le backend, le manifeste et l'accessibilité de l'artefact — puis retourne
`ErrRestoreUnsupported` (`:176`) en nommant le provider cible et son kind, le backend, la
clé de l'artefact, sa taille, son SHA-256 **et la procédure de récupération manuelle**.
Il n'appelle **ni `CreateVM` ni `PowerOp`**.

*Avant : l'artefact était téléchargé, déchiffré, converti dans un fichier temporaire,
`os.Stat` en lisait la **taille**, `defer os.Remove` le supprimait, et une VM était créée
avec `VCPUs: 2, MemoryMB: 4096` **codés en dur**. La VM restaurée était vide et l'UI
disait « restauré ».*

`readManifest` (`:682`) hard-erreure maintenant sur un `manifest.json` absent, illisible ou
sans disque ; auparavant `Restore` retombait silencieusement sur la liste de disques de la
ligne SQL, si bien qu'une sauvegarde dont le manifeste n'avait jamais été écrit paraissait
restaurable.

### API backup VM — routes et permissions réelles

Les quatre lignes de la révision précédente étaient toutes fausses (chemins **et**
permissions). Valeurs exactes (`api/backups_vm.go:331-348`) :

| Méthode | Route | Permission | AAL |
|---|---|---|:-:|
| GET | `/api/v1/vm-backups` | `vm.backup` | — |
| POST | `/api/v1/vm-backups/run` | `vm.backup` | 2 |
| DELETE | `/api/v1/vm-backups/{id}` | `vm.backup` | 2 |
| POST | `/api/v1/vm-backups/{id}/restore` | **`vm.backup.restore`** | 2 |
| GET | `/api/v1/vm-backup-policies` | `vm.backup` | — |
| POST | `/api/v1/vm-backup-policies` | `vm.backup` | 2 |
| POST | `/api/v1/vm-backup-policies/{id}/run` | `vm.backup` | 2 |
| DELETE | `/api/v1/vm-backup-policies/{id}` | `vm.backup` | 2 |

### Deux prérequis d'exploitation

1. **La clé de chiffrement doit être câblée, sinon tout backup échoue.** Le réglage
   `backup.encryption_key` doit être lu au démarrage, ouvert avec
   `authz.OpenSecret(cfg.SecretKey, …)`, parsé par `bk.ParseEncryptionKey` et installé via
   `Engine.SetEncryptionKey`. Ce câblage n'existe pas encore (`api/server.go:104`).
   **Ne semez jamais une clé par défaut** : une clé auto-générée que personne n'a mise sous
   séquestre produit des sauvegardes que personne ne peut restaurer. Semez le réglage vide
   et laissez l'UI l'exiger ; `bk.NewEncryptionKey()` fournit une clé fraîche pour un
   bouton « générer ».
2. **Backend NFS/SMB : les octets n'atteignent pas le NAS.** `storage/san.go:83-94`
   (`fsDelegate`) retourne un `localBackend` enraciné sur
   `/var/lib/libvirt/storage/<pool>` — un chemin qui existe **sur l'hôte hyperviseur**,
   pas dans le conteneur UniHV — et le pool de test est détruit puis désenregistré juste
   après le `Test` (`san.go:73,79`). Donc « Test connection » passe et rien n'arrive sur le
   NAS (bloquant B11). **Utilisez S3, Azure Blob ou `local` comme cible de sauvegarde**
   jusqu'à correction.

---

## 6. Réplication / DR — **actuellement un refus**

`server/internal/replication` exécute des cycles V2V planifiés. Comme le V2V refuse, chaque
cycle refuse — et le moteur le dit au lieu de marquer la police « idle » avec un RPO frais.

| Comportement | Code |
|---|---|
| Un cycle qui n'a transféré **aucun octet** ⇒ `StatusError`, **pas** de `LastSyncAt`, **pas** d'adoption de réplica, erreur `ErrNoDataTransferred` nommant la VM vide laissée sur la cible | `replication.go:44-49,417-431` |
| `BytesTransferred` retourne 0 et explique pourquoi. *Avant : c'était la **capacité provisionnée** du réplica — 500 Go annoncés pour une VM qui n'avait rien reçu, avec le commentaire « so RPO dashboards have a figure »* | `replication.go:446-463` |
| **Le snapshot de cohérence source est supprimé sur tous les chemins** (succès, échec, panique), résolu **par nom** via `ListSnapshots` sous `context.WithoutCancel`. *Avant : `unihv-repl-<unix>` était créé à chaque cycle et `DeleteSnapshot` n'était appelé nulle part — 288 snapshots/jour à RPO 5 min* | `replication.go:356-392,475-509` |
| Quand la source **ne sait pas** supprimer un snapshot (pas de `SnapshotManager` — ESXi et Xen live), le snapshot **n'est pas pris du tout** et le cycle enregistre « crash-consistent uniquement » | `replication.go:356-366` |
| `Failover` refuse un réplica sans données : rien n'est allumé, la police n'est pas marquée `failed_over`. La décision est prise **à un seul endroit**, `failoverRefusal`, et sa phrase est ce que retournent `Engine.Failover`, `State.FailoverBlockedReason`, le 409 de l'API et le bouton grisé de l'UI | `replication.go:301,684,152` |
| `Retain` est **retiré du contrat** : rien n'élague un réplica, donc le réglage n'est plus collectable. La clé JSON reste déclarée une release en compatibilité et toute valeur non nulle est refusée en la nommant | `api/replication.go:40,60` |

---

## 7. Ports réseau

| Source → cible | Port / proto | Usage |
|---|---|---|
| Navigateur → UniHV | `8080/tcp` (TLS via proxy) | UI + API + WS |
| Agent Hyper-V → UniHV | `9443/tcp` **sortant depuis l'hôte Windows** | gateway mTLS ; bindé sur `127.0.0.1` par défaut (`docker-compose.unihv.yml:57`) |
| UniHV → guacd | `4822/tcp` | proxy console (KVM) |
| UniHV → KVM | socket unix, `16509` (TCP clair) ou `16514` (TLS) | libvirt RPC |
| UniHV → vCenter/ESXi | `443/tcp` | govmomi SOAP |
| UniHV → Xen master | `443/tcp` | XAPI |
| UniHV → Hyper-V (WinRM) | `5986/tcp` | WinRM HTTPS |
| UniHV → Docker | socket ou `2376/tcp` TLS | Engine API |
| UniHV → kube-apiserver | `6443/tcp` | client-go |
| UniHV → object store | `443/tcp` | S3 / Azure Blob |
| UniHV → postgres / redis | `5432` / `6379` | **provisionnés, non consommés** |

> **Durcissement** : segmenter UniHV dans un VLAN de management, restreindre les flux
> sortants, exposer l'UI uniquement derrière un reverse-proxy TLS. Le port `9443` de la
> gateway agent ne doit **jamais** être exposé publiquement.

---

## 8. Modèle de sécurité

```mermaid
mindmap
  root((Sécurité UniHV))
    Authentification
      argon2id
      TOTP 2FA ⚠️ non appliqué (B3)
      OIDC SSO — 0 test
      LDAP — 0 test
      Tokens API bearer, hashés SHA-256
    Autorisation
      RBAC resource-scoped
      Wildcards hiérarchiques
      AAL2 sur mutations ⚠️ sauf /vm/bulk (B4)
      Self-protection conteneur + volume /data
    Crypto
      AES-256-GCM au repos (9 tables)
      CASTOR_SECRET_KEY 32 octets
      Sauvegardes chiffrées OBLIGATOIREMENT + SHA-256
    Audit
      Append-only, 1 ligne par mutation même refusée
      Sanitization des secrets
    Durcissement image
      debian-slim, uid 65532 non-root
      rootfs read-only, cap_drop ALL, no-new-privileges
```

### Détails vérifiés

- **AES-256-GCM** (`authz/crypto.go::SealSecret/OpenSecret`), nonce aléatoire prépendu.
  Sert pour : secrets TOTP, credentials hyperviseurs, secrets des backends de stockage,
  canaux d'alarme, clé de chiffrement des sauvegardes. **SQL paramétré partout** (~205
  sites, aucune injection trouvée), discipline `json:"-"`.
- **`CASTOR_SECRET_KEY`** : **32 octets** (64 hex). Refus de démarrer si absent ou de
  mauvaise taille. **Le perdre = 2FA et credentials non récupérables.**
- **Audit append-only**, paginé par keyset. Réserve : les entrées du domaine VM n'ont pas
  de `TargetType`/`TargetID`.
- **Self-protection** : le conteneur UniHV et le volume `/data` ne sont jamais supprimables
  via l'UI ; `io.castor.protected="true"` étend la protection.

> ⚠️ **`/healthz` retourne 200 même avec une base morte.** `s.store.BootstrapCompleted`
> voit son erreur jetée (`completed, _ := …`) puis `StatusOK` est écrit inconditionnellement
> (`api/auth.go:76-82`). C'est l'endpoint du `HEALTHCHECK` du conteneur
> (`Dockerfile:141-145`) : le conteneur restera `healthy` sur une base injoignable.
> Il n'y a ni `/readyz`, ni ping SQL (bloquant B7).

---

## 9. Build & packaging

Build **three-stage** (`Dockerfile`) :

```
ui    (node:24-alpine)          ── vite build ──▶ /server/web/dist
build (golang:1.25.11-alpine)   ── copie dist dans le chemin d'embed
                                   CGO_ENABLED=0 go build ──▶ /usr/local/bin/castor
final (debian:12-slim)          ── + qemu-utils + ca-certificates ; uid:gid 65532
```

> ⚠️ **L'image finale n'est pas distroless.** La révision précédente annonçait
> `distroless/static:nonroot`. Le `Dockerfile:96-104` explique pourquoi : UniHV embarque
> **`qemu-img`** (paquet `qemu-utils`) pour faire la conversion de format côté serveur, ce
> qui exige des bibliothèques système. Le durcissement réel est : uid/gid **65532**
> non-root, rootfs **read-only** en compose, `cap_drop: ALL`, `no-new-privileges`, images
> épinglées, rotation des logs, arrêt gracieux. Plusieurs commentaires du `Dockerfile`
> (`:136`, `:150`) parlent encore d'« image distroless sans shell » et sont périmés.

**Contrat d'embed** (doit rester synchronisé) :
- `ui/vite.config.ts` → `build.outDir = "../server/web/dist"` ;
- `server/web/embed.go` → `//go:embed all:dist` (un `dist/index.html` de remplacement est
  committé pour que l'embed ne casse jamais avant un build UI) ;
- le `Dockerfile` copie le dist **avant** `go build`.

### CI

`.github/workflows/ci.yml` :

- `go-linux` — build, `go vet`, gofmt (portée : fichiers modifiés, insensible aux CR),
  `go test -race -count=1 -coverprofile`, golangci-lint, govulncheck ;
- **`go-windows-cross`** (`:310-337`) — **bloquant sur chaque PR** : `GOOS=windows go build ./...`,
  `go vet`, et l'édition de liens réelle de `./server/cmd/hyperv-agent` et `./server/cmd/hypervprobe`.
  Avant le 2026-08-09, **~6 600 lignes derrière `//go:build windows` n'étaient jamais
  typées** — dont l'intégralité du binaire qui tourne chez le client ;
- `go-windows-native` (`:354-385`) — `go test ./...` sur `windows-latest`, sur les pushes
  vers `main`, en `workflow_dispatch`, ou sur une PR portant le label `ci:windows` ;
- `ui` — `tsc -b --force`, eslint, vite build, vitest.

`.github/workflows/integration.yml` (opt-in, label `ci:integration`) installe `qemu-utils`
et libvirt, amorce un domaine, et **fait échouer le job si un test d'intégration
`SKIP`** — un skip silencieux ne peut plus se faire passer pour une couverture.

> ⚠️ **Les tags d'action ne sont pas épinglés par SHA** (`@v4/@v5/@v6/@v8`) : à convertir
> par quelqu'un ayant un accès réseau. Les versions d'outils, elles, sont épinglées.

### Suite de conformité

`vprovider/conformance` ne tourne plus seulement contre les simulateurs :
`RunConformanceWithOptions` (`conformance.go:87`), `RunNoFabricatedSuccess` (`:791` — un
backend qui refuse toute écriture ne doit produire aucun `TaskSucceeded`),
`RunCapabilityReachability` (`:1007` — chaque bit annoncé doit satisfaire son interface
**et** ne pas retourner `ErrUnsupported`), `RequireLiveEnv` (`:1364` — un skip nomme ce qui
reste non prouvé et **échoue** quand `UNIHV_REQUIRE_LIVE` est posé).
Harnais : `esxi/live_conformance_test.go` (vcsim), `xen/live_conformance_test.go` (fil XAPI
enregistré), `kvm/live_conformance_test.go` (libvirtd réel),
`hyperv/live_{,com_,winrm_}conformance_test.go`.

**Ces suites sont rouges aujourd'hui, et c'est voulu** : les échecs (`ReconfigureVM` sans
aller-retour, `Task.EntityID` non résolvable, `DeleteDisks`, `Clone`) sont le backlog V3/V7,
pas des régressions.

---

## 10. Démarrage & bootstrap

```bash
export CASTOR_SECRET_KEY=$(openssl rand -hex 32)
docker compose -f deploy/docker-compose.unihv.yml --env-file .env up -d
# → http://localhost:8080 : écran bootstrap « créer le premier admin »
```

Au démarrage, `LoadHypervisorConnections()` reconnecte les connexions persistées
`enabled=true` en best-effort : une connexion qui échoue est marquée `error` et ignorée,
sans bloquer le démarrage. Le moteur de backup reprend ses policies ; le cache poller
démarre pour le provider conteneur local.

> ⚠️ **Aucune reconnexion périodique.** `LoadHypervisorConnections` est un **one-shot**
> (`cmd/castor/main.go:261`), et le serveur entier n'a que **deux** tickers
> (`api/ws.go:284`, `cmd/castor/main.go:338`). Redémarrer vCenter ou `libvirtd` impose
> aujourd'hui de redémarrer UniHV. De même, **aucune ressource porteuse de credentials n'a
> de route de mise à jour** : `store/hypervisors.go` n'a pas d'`UpdateHypervisorConn`, et
> les routes sont `Get`/`Post`/`Post /test`/`Delete` (`api/hvconnections.go:214-220`).
> Faire tourner un mot de passe vCenter impose donc delete + re-create, ce qui orpheline le
> RBAC scopé, les polices de sauvegarde et de réplication (bloquant B8, correction V6).

---

## Références clés

- Router API : `server/internal/api/router.go`
- Sécurité : `server/internal/authz/{crypto,rbac,middleware,bearer,audit,redact}.go`
- V2V : `server/internal/migrate/{migrate,convert}.go`
- Backup : `server/internal/backup/backup.go`
- Réplication : `server/internal/replication/replication.go`
- Gateway agent Hyper-V : `server/internal/agentgateway/{manager,gateway,pki}.go`
- Conformité providers : `server/internal/vprovider/conformance/conformance.go`
- Compose prod : `deploy/docker-compose.unihv.yml`
- Plan de livraison et audit : `docs/PLAN-LIVRAISON-2026-08-09.md`
- Décisions : `docs/DECISIONS.md` (D-003 store, D-005/D-007 build CGO-free)
- ADR : `docs/adr/ADR-UNIHV-001-castor-as-base.md`,
  `ADR-UNIHV-002-hypervisor-provider-seam.md`,
  `ADR-CASTOR-003-stack-storage-auth-security.md`
