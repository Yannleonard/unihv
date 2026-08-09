# AUDIT COMPLET — Application v360-leonard (UniHV / Castor)

> Date : 2026-07-09
> Périmètre : `c:\Users\yleon\.vscode\v360-leonard\unihv\`
> Module Go : `github.com/gtek-it/castor` (produit UniHV)
> Stack réelle : **Go 1.25 + chi v5 + SQLite (CGO-free) + React 18 + Vite + TS**
> Auditeurs : 5 agents experts (hyperviseurs VM, conteneurs, backend, frontend, stockage/réseau)

---

## 0. SYNTHÈSE EXÉCUTIVE

UniHV est une **plateforme de gestion unifiée VM + conteneurs** de qualité architecturale élevée, héritée de Castor (réutilisation D-001). Le socle couvre déjà **4 hyperviseurs** (KVM, Hyper-V, ESXi, Xen) et **3 orchestrateurs** (Docker, Swarm, K8s) avec un seam provider propre, un moteur V2V fonctionnel, un RBAC/AAL solide et une UI React mature.

### Score global par domaine

| Domaine | Maturité | Score | Verdict |
|---|---|---|---|
| Providers hyperviseurs (VM) | KVM excellent, autres asymétriques | 6/10 | KVM complet ; ESXi/Xen/Hyper-V incomplets |
| Providers conteneurs | Docker complet, Swarm/K8s writables | 8/10 | Bon, mais mono-hôte |
| Architecture backend | Seam propre, RBAC fort | 7/10 | Mono-tenant, Postgres/Redis non câblés |
| Frontend / UI | Mature, capability gating exemplaire | 8/10 | Manque tests, lazy routes, dark mode |
| Stockage & réseau | KVM/Hyper-V write, autres read-only | 4/10 | Aucun backend SAN/NAS entreprise, pas de réseau physique |

### 3 écarts critiques vs positionnement produit "500+ tenants multi-tenant agnostique"

1. **Multi-tenant absent** (P0) — aucune colonne `tenant_id`, aucun scope tenant, aucun test d'isolation.
2. **Postgres + Redis non câblés** (P0) — les services tournent dans le compose mais le code Go n'utilise que SQLite single-writer + cache in-process.
3. **Doc divergente du code** (P0 transversal) — DECISIONS.md, compose, PROGRESS.md affirment des fonctionnalités non implémentées.

### Top 10 des corrections prioritaires (P0)

| # | Correction | Domaine | Effort |
|---|---|---|---|
| 1 | Implémenter le multi-tenant (`tenant_id` + scope + tests isolation) | Backend | L |
| 2 | Câbler réellement PostgreSQL (ou retirer du compose + corriger doc) | Backend | M |
| 3 | Câbler Redis (ou retirer du compose) | Backend | M |
| 4 | Métriques fabriquées ESXi/Xen/Hyper-V → branchements natifs | Hyperviseurs | M |
| 5 | `StorageProvider` + `NetworkWriter` pour ESXi et Xen | Stockage/Réseau | M |
| 6 | Multi-host conteneurs (enrôlement endpoints distants) | Conteneurs | M |
| 7 | Chiffrer les artifacts de backup avant upload | Backend | S |
| 8 | Supprimer le fallback passthrough de `QemuImgConverter` en prod | Backend | S |
| 9 | Code splitting routes + tests unitaires frontend | Frontend | M |
| 10 | Backends TrueNAS + NFS générique dé-corrélé de KVM | Stockage | M |

---

## 1. AUDIT PROVIDERS HYPERVISEURS (VM)

### 1.1 Asymétrie de maturité majeure

| Provider | Extensions live | Métriques live | Événements live | Maintenance |
|---|---|---|---|---|
| **KVM** | ✅ quasi-complet (10/10) | ✅ réel (libvirt RPC) | ✅ réel | ✅ |
| **ESXi** | ❌ 0/10 (govmomi sous-utilisé) | ❌ fabriqués | ❌ snapshot | ❌ |
| **Xen** | ❌ 0/10 (XAPI sous-utilisé) | ❌ fabriqués | ❌ snapshot | ❌ |
| **Hyper-V** | ⚠️ 3/10 | ❌ fabriqués | ❌ snapshot | ❌ |

### 1.2 Bugs P0 d'intégrité

ESXi, Xen et Hyper-V annoncent `CapMetrics`/`CapEvents` mais retournent sur un hôte réel des **valeurs fabriquées** (fixture déterministe) au lieu de branchements natifs (vSphere PerformanceManager, XAPI RRD, Hyper-V Measure-VM). Seul KVM fait la type-assertion `metricsBackend`/`eventBackend` correctement.

- `esxi.go:605`, `xen.go:585`, `hyperv/provider.go:605` — métriques fabriquées
- `esxi.go:640`, `xen.go:610`, `hyperv/provider.go:640` — événements snapshot au lieu d'abonnement natif
- `hvconnect/factory.go:39` — KVM distant ignore user/pass (SASL non câblé)
- `live_windows.go:107` — Hyper-V DCOM non chiffré (sans `pktPrivacy`)
- `live_vsphere.go:73`, `live_xapi.go:62` — caps d'extension non ajoutés sur live

### 1.3 Méthodes de connexion recommandées

| Hyperviseur | Méthode primaire | Fallback | Justification |
|---|---|---|---|
| **KVM** | libvirt RPC over TLS + SASL (à câbler) | SSH tunnel | API native la plus riche, TLS natif |
| **Hyper-V** | WMI/DCOM + `pktPrivacy` + Kerberos | WinRM/HTTPS | DCOM pour ops WMI ; **agent dédié mTLS recommandé** pour remplacer DCOM distant |
| **ESXi** | govmomi SOAP/HTTPS | — | Le plus sain, TLS natif, pas besoin d'agent |
| **Xen** | XAPI/HTTPS | SSH (ops master) | API HTTPS native, TLS natif |

Hiérarchie de sécurité : **ESXi ≈ Xen > KVM (durcir SASL) > Hyper-V (DCOM à durcir)**.

### 1.4 Gestion des clusters

- KVM : topologie via libvirt (clusters libvirt limités)
- Hyper-V : Failover Clustering — **non implémenté** dans le provider
- ESXi : vSphere HA/DRS — **non implémenté** (read-only topologie)
- Xen : pools Xen — **non implémenté**

---

## 2. AUDIT PROVIDERS CONTENEURS (Docker / Swarm / K8s)

### 2.1 État réel (la doc est obsolète — Swarm et K8s sont WRITABLES)

| Provider | Niveau | Write ops | Multi-host |
|---|---|---|---|
| **Docker** | READ + WRITE complet | ✅ via interface `Provider` générique | ❌ mono-hôte local |
| **Swarm** | READ + WRITE | ✅ via endpoints `/swarm` dédiés (services, nodes, secrets, configs) | ❌ mono-cluster local |
| **K8s** | READ + WRITE | ✅ via endpoints `/k8s_*` (ApplyManifest, scale, rollout, HPA, PVC, Helm) | ❌ mono-cluster |

> ⚠️ `CASTOR-REUSE.md` et README affirment Swarm/K8s read-only — **FAUX**. Mettre à jour la doc.

### 2.2 Forces

- **Docker** : sécurité host-mount excellente (`mounts.go` bloque docker.sock, /, /etc, /proc, /sys...), self-protection (Castor lui-même protégé), backup volumes, compose parser pur Go.
- **Swarm** : inspect-then-update systématique, gestion ressources (CPU/mem limits), secrets write-only.
- **K8s** : `ApplyManifest` server-side apply robuste multi-doc YAML, exec SPDY, QoS compute (BestEffort/Guaranteed/Burstable), **Helm pleinement exploité** (install/upgrade/rollback/repos/charts/releases).
- **Compose** (`compose/`) : parser YAML pur in-process, BuildPlan topologique.

### 2.3 Gaps critiques

- **Multi-host/multi-cluster absent (P0)** : aucun enrôlement d'endpoint distant (pas de `POST /endpoints/docker`, pas de kubeconfig upload). Le wiring `main.go` construit 1 provider de chaque au démarrage contre ressources locales montées.
- **Scan de vulnérabilités images** : `PullImage` existe mais pas de scan (Trivy/Grype).
- **K8s Stats streaming** : `Stats` retourne `ErrUnsupported`.
- **Swarm cluster lifecycle** : pas de join/leave/init/promote.
- **K8s RBAC management** : pas de gestion Role/RoleBinding.

---

## 3. AUDIT ARCHITECTURE BACKEND

### 3.1 Architecture globale

Mono-binaire Go (chi v5, :8080) avec 2 seams provider symétriques :
- `provider.Provider` (conteneurs, 16 méthodes) — docker/swarm/kube
- `vprovider.HypervisorProvider` (VM, 24 méthodes) — kvm/hyperv/xen/esxi

API Gateway : `/api/v1` versionné, REST + WebSocket multiplexé (1 socket/tab, channels stats/logs/events/exec), re-vérification session par frame, Origin allowlist.

### 3.2 Persistance — DIVERGENCE DOC/CODE MAJEURE

- **SQLite uniquement** (`store/db.go::Connect` ouvre SQLite, `SetMaxOpenConns(1)` + WAL = 1 writer).
- Postgres : `UNIHV_DB_DRIVER`/`UNIHV_POSTGRES_DSN` **définis dans le compose mais jamais lus par le code Go**. Le service postgres tourne à vide.
- Redis : `UNIHV_REDIS_ADDR` **jamais lu**. Cache in-process uniquement.
- 11 migrations SQL embed (forward-only, idempotentes via `IF NOT EXISTS`).
- Audit log : immuable **par convention uniquement** (aucun trigger DB, pas de hash-chain).

### 3.3 RBAC & Sécurité — solide

- Permissions notation pointée + wildcards, 3 rôles builtin (admin/operator/viewer), custom roles.
- Scope : `global | host | cluster` — **pas de scope `tenant`**.
- Auth : local (argon2id) + OIDC (PKCE) + LDAP (TLS) + TOTP 2FA + codes récupération.
- Sessions server-side, id hashé SHA-256, sliding 12h + absolu 24h, CSRF double-submit.
- Secrets : AES-256-GCM partout (TOTP, creds hyperviseurs, registries, SMTP) — mais **clé unique** `CASTOR_SECRET_KEY` (pas de DEK/KEK, pas de rotation).
- API tokens : hash SHA-256, permissions scoped, intersection token×owner.

### 3.4 Moteur V2V

Pipeline 6 phases (Preflight → Export → Convert → Import → Finalize → Done/Failed), `qemu-img convert` pour VMDK↔qcow2↔raw↔VHDX↔VHD. 2 sens validés (vmdk→qcow2, qcow2→vhdx).

Gaps : pas de push WS progression (polling), pas de retry/checkpoint, `Progress` in-memory (perdu au restart), pas de cleanup VM zombie sur échec, **fallback passthrough dangereux** si `qemu-img` absent.

### 3.5 Modules avancés

- **Backup** : S3/Azure/NFS/iSCSI/SMB/local — mais **pas de chiffrement artifacts**, pas d'incremental, single-image même pour VM multi-disques.
- **Replication** : thin layer sur V2V — **full-copy à chaque cycle** (pas de CBT), pas de prune implémenté.
- **Finops** : cost showback VMs+conteneurs, rightsizing recommendations — mais pas de facturation réelle (pas de multi-tenant).
- **Alarms** : vSphere-style, state machine, SMTP réel (prouvé MailHog) + webhook.
- **Insights** : best-practices cross-domain (différenciateur produit réel).

### 3.6 Scalabilité — limites à 500+ tenants

| Risque | Détail |
|---|---|
| SQLite single-writer | Inadapté à 500 tenants concurrents en écriture |
| Cache in-memory | Pas de cohérence inter-instances → pas de scale-out |
| Scheduler in-process | 2 instances = 2× les cycles (double exécution) |
| HV connections par instance | Pas de pooling/partage |
| WS sticky sessions | Nécessite sticky sessions LB ou shared pubsub |

**Pas besoin de microservices** : un déploiement multi-instance stateless + workers séparés suffit. Le seam provider permet d'isoler le moteur V2V dans un worker dédié sans refactor majeur.

---

## 4. AUDIT FRONTEND / UI

### 4.1 Stack & forces

React 18.3 + TS 5.5 strict + Vite 5.3 + TanStack Query 5 + Zustand 4 + react-router 6. **Aucune lib UI externe** (design system 100% maison, CSS variables, pas de Tailwind). WebSocket robuste (reconnexion backoff, resubscription auto).

### 4.2 Capability gating — point fort UX

`CapabilityGate` + moteur `lib/rbac.ts` : chaque action combine **capability provider** + **permission utilisateur**. Bouton désactivé → tooltip avec la raison. **Jamais "click-then-405"**. Tests unitaires couvrent les gates (16 tests).

### 4.3 Couverture fonctionnelle

- ✅ Dashboard global unifié VM + conteneurs (single pane of glass)
- ✅ Vues VM (liste bulk-ops, détail 7 tabs, wizard 6 étapes avec vTPM/Secure Boot/cloud-init/sysprep)
- ✅ Console VNC/RDP via guacd (réellement intégrée), terminal xterm.js (exec Docker/K8s)
- ✅ Vues conteneurs (workloads, images, networks, volumes, stacks, Helm, K8s cluster)
- ✅ FinOps + Alarms + Insights + RBAC/SSO/TOTP + Audit
- ✅ Wizard migration V2V, replication DR

### 4.4 Gaps

- **Tests unitaires <5%** (seulement utils + RBAC + smoke Login).
- **Aucun code splitting routes** (45 vues importées statiquement → 1 bundle monolithique).
- **Light-only + desktop-first** (pas de dark mode, pas de mobile réel).
- **a11y partielle** (pas de skip-to-content, div cliquables sans rôle/clavier).
- Gaps vSphere : arbre snapshots (liste plate), perf history ranges, HA/DRS UI, per-object perms, datastore browser, console série VM.

---

## 5. AUDIT STOCKAGE & RÉSEAU

### 5.1 Abstraction storage — partielle

Contrat `StorageProvider` (optionnel, type assertion + `CapStorageWrite`) : `ListVolumes`, `CreateVolume`, `DeleteVolume`, `UploadISO`. **Manquent** : `ResizeVolume` standalone, `SnapshotVolume`, `CloneVolume`, `MigrateVolume` standalone.

| Provider | List pools | Storage write | Source |
|---|---|---|---|
| KVM (live) | ✅ | ✅ | libvirt storage pools |
| Hyper-V (live) | ✅ | ✅ | WMI CSV/SMB/FS |
| **ESXi** | ✅ | ❌ read-only | govmomi datastore (read) |
| **Xen** | ✅ | ❌ read-only | XAPI SR (read) |

### 5.2 Abstraction réseau — partielle

`NetworkWriter` (optionnel, `CapNetworkWrite`) : `CreateNetwork`, `DeleteNetwork`. **Manquent** : `ReconfigureNetwork`, port-group management, VLAN trunk, IPAM.

| Provider | List networks | Network write |
|---|---|---|
| KVM (live) | ✅ | ✅ |
| Hyper-V (live) | ✅ | ✅ |
| **ESXi** | ✅ | ❌ read-only |
| **Xen** | ✅ | ❌ read-only |

### 5.3 Backends SAN/NAS — RECOMMANDATIONS EXPERT

| Backend | Méthode | API | Priorité | Effort |
|---|---|---|---|---|
| **TrueNAS/FreeNAS** | REST directe | REST v2.0 (clé API) | P0 | S |
| **NFS générique** | Agent / natif | mount + statfs | P0 | M |
| **iSCSI générique** | **Agent dédié** | iscsiadm + targetcli | P0 | L |
| **NetApp ONTAP** | REST directe | REST HTTPS (/api/storage/volumes) | P0 | M |
| **Ceph** | radosgw (S3-compat) | REST (réutiliser client S3) | P1 | M |
| **Dell EMC Unity** | REST directe | REST HTTPS | P1 | M |
| **Dell EMC Isilon/PowerScale** | REST directe | REST HTTPS (/platform/1) | P1 | M |
| **Synology DSM** | HTTP + token | HTTP API (/webapi/entry.cgi) | P1 | S |
| **Dell EMC PowerMax/VMAX** | REST directe | REST HTTPS (Unisphere) | P2 | L |
| **Huawei OceanStor** | REST + token | REST HTTPS (/deviceManager/rest) | P2 | M |

### 5.4 Composants réseau — RECOMMANDATIONS EXPERT

| Composant | Méthode | API | Priorité | Effort |
|---|---|---|---|---|
| **Open vSwitch (OVS)** | OVSDB (libovsdb, pure-Go) | OVSDB JSON-RPC | P0 | M |
| **HAProxy** | REST directe | Data Plane API (/v2/...) | P0 | S |
| **VLAN centralisé** | Service transactionnel | Agrégation SwitchProvider | P0 | M |
| **Switches Cisco** | SNMP read + NETCONF write | gosnmp + scrapligo | P1 (read) / P2 (write) | L |
| **Switches HP/Aruba** | REST + SNMP | REST Aruba CX | P1 | M |
| **pfSense** | REST + token | REST API (/api/v1/firewall) | P1 | S |
| **Infoblox IPAM** | REST + cookie | WAPI (/wapi/v2.12) | P1 | M |
| **Fortinet FortiGate** | REST + token | REST (/api/v2/cmdb) | P2 | M |
| **Palo Alto** | REST + clé API | REST (/restapi/v9.1) | P2 | M |
| **F5 BIG-IP** | REST + token | iControl REST (/mgmt/tm) | P2 | L |
| **Neutron OpenStack** | REST + Keystone | REST (/v2.0/networks) | P2 | M |

### 5.5 Architecture recommandée

**Promouvoir `StorageProvider`/`NetworkProvider` en contrats autonomes** (découplés de `HypervisorProvider`) pour instancier des backends storage/network sans hyperviseur (NetApp, TrueNAS, switch Cisco, pfSense).

**Modélisation stockage partagé** : introduire `SharedStoragePool` cross-provider avec `correlationKey` (WWN LUN / IQN target / NFS export) pour fusionner les pools vus par plusieurs hyperviseurs → débloque le live-migrate cross-host-aware.

**Agent dédié obligatoire** pour : LUN provisioning iSCSI/FC, Ceph RBD natif (CGo), OVS flows complexes, switches physiques write. Le seam `RemoteAgentProvider` est prévu (ADR-CASTOR-003 §2 D2).

---

## 6. PLAN D'ACTION PRIORISÉ

### Phase 1 — Fondations multi-tenant (P0, ~4 sprints)

1. Multi-tenant : `tenant_id` sur toutes tables métier + scope `tenant` + tests isolation CI
2. Câbler PostgreSQL (ou retirer du compose + corriger doc)
3. Câbler Redis (sessions distribuées, cache partagé, queue jobs, pubsub WS)
4. Aligner doc/code (DECISIONS.md, compose, PROGRESS.md, CASTOR-REUSE.md)
5. Chiffrer artifacts backup + supprimer fallback passthrough V2V

### Phase 2 — Parité hyperviseurs (P0, ~3 sprints)

6. Métriques natives ESXi (PerformanceManager), Xen (RRD), Hyper-V (Measure-VM)
7. Événements natifs ESXi/Xen/Hyper-V (abonnement au lieu de snapshot)
8. `StorageProvider` + `NetworkWriter` pour ESXi et Xen
9. KVM distant : câbler SASL + timeouts/contexte par RPC
10. Hyper-V : DCOM `pktPrivacy` + agent dédié mTLS

### Phase 3 — Multi-host conteneurs & stockage (P0-P1, ~4 sprints)

11. Enrôlement endpoints conteneurs distants (pattern `hvconnections.go`)
12. Backend TrueNAS (REST v2.0) + NFS générique dé-corrélé de KVM
13. Agent dédié iSCSI (provisioning LUN + attach cross-provider)
14. `storageCorrelator` (fusion cross-provider shared pools)
15. Scan vulnérabilités images (Trivy)

### Phase 4 — Réseau entreprise (P1, ~4 sprints)

16. Intégration OVS (`libovsdb`)
17. HAProxy LB provider (Data Plane API)
18. VLAN management centralisé transactionnel
19. Switches Cisco/HP (SNMP read topologie physique + NETCONF write)
20. pfSense + Infoblox IPAM

### Phase 5 — Frontend & qualité (P1, ~3 sprints)

21. Code splitting routes (`React.lazy` + `Suspense`)
22. Tests unitaires frontend (api.ts, ws.ts, hooks, composants critiques)
23. Dark mode + support mobile réel
24. a11y (axe-core CI, skip-to-content, handlers clavier)
25. Coverage gate CI (Go 80% + frontend)

### Phase 6 — Backends SAN/NAS entreprise (P1-P2, ~5 sprints)

26. NetApp ONTAP (REST API)
27. Ceph radosgw (réutiliser client S3)
28. Dell EMC Unity + Isilon/PowerScale
29. Synology DSM
30. Dell EMC PowerMax + Huawei OceanStor + Ceph RBD natif (agent)

### Phase 7 — Observabilité & durcissement (P1, ~2 sprints)

31. Logging structuré `log/slog` + corrélation request_id
32. `/metrics` Prometheus + OTLP tracing
33. Immuabilité audit log (triggers DB + hash-chain)
34. Rotation secrets (DEK/KEK versionné)
35. Persistance jobs V2V/backup/replication + reprise sur erreur

---

## 7. FEUILLE DE ROUTE INTÉGRATION STOCKAGE

| Phase | Backends | Effort | Critère de sortie |
|---|---|---|---|
| Phase 1 (P0) | TrueNAS, NFS générique, iSCSI agent, `ResizeVolume`/`SnapshotVolume`/`CloneVolume` | ~3 sprints | StorageProvider mandatory sur 4 hyperviseurs + 2 backends SAN autonomes |
| Phase 2 (P1) | NetApp ONTAP, Ceph radosgw, EMC Unity, EMC Isilon, `storageCorrelator` | ~4 sprints | 5 backends SAN/NAS entreprise + corrélation cross-provider |
| Phase 3 (P2) | EMC PowerMax, Synology DSM, Huawei OceanStor, Ceph RBD natif, multipath FC | ~5 sprints | Couverture SAN/NAS enterprise complète |

## 8. FEUILLE DE ROUTE INTÉGRATION RÉSEAU

| Phase | Composants | Effort | Critère de sortie |
|---|---|---|---|
| Phase 1 (P0) | OVS, HAProxy, VLAN centralisé, `ReconfigureNetwork`, `NetworkWriter` ESXi+Xen | ~3 sprints | Write réseau sur 4 hyperviseurs + OVS + 1 LB + VLAN cross-switch |
| Phase 2 (P1) | Switches Cisco/HP/Juniper (SNMP + NETCONF), pfSense, Infoblox IPAM, `PortGroup` vDS | ~4 sprints | Topologie physique auto + 1 firewall + IPAM centralisé |
| Phase 3 (P2) | Fortinet, Palo Alto, F5, Neutron, OpenFlow, AD DNS/DHCP | ~5 sprints | Couverture réseau entreprise complète |

---

## 9. POINTS DE VIGILANCE TRANSVERSES

1. **`docs/VM-FEATURE-GAPS.md` est STALE** — indique comme "missing" : online disk resize, delete single snapshot, disk QoS, templates, cloud-init/sysprep — **tous implémentés**. À mettre à jour.
2. **Module path `github.com/gtek-it/castor`** conservé (D-001 justifié) mais crée une confusion produit (UniHV vs Castor) — le Dockerfile dit encore "Castor" dans les LABELS.
3. **`vprovider/sim`** présent dans le module bien que non enregistré en prod — reco : build tag `//go:build conformance`.
4. **`mapError` ne couvre pas `vprovider`** — `api/errors.go` ne mappe que `provider.*`, pas `vprovider.ErrUnsupported/ErrNotFound/ErrConflict/ErrInvalidSpec`.
5. **`backup.go` single-image** — stocke un seul `disk-0.qcow2` même pour VM multi-disques.
6. **`replication.go` full-copy** — chaque cycle = V2V complet, pas de CBT/incremental.
7. **`san.go` couplé KVM** — durcit le path `/var/lib/libvirt/storage/<pool>`, fonctionne uniquement sur host KVM.
8. **Duplication `toStatSample`** — `docker/stats.go` soustrait le cache mémoire, `swarm/swarm.go` non.

---

## 10. CONCLUSION

UniHV est un **socle de qualité architecturale élevée** avec un seam provider propre, un RBAC/AAL solide, un moteur V2V fonctionnel et une UI mature. La réutilisation de Castor (D-001) est pertinente et bien exécutée.

**Les 3 chantiers structurants** pour atteindre le positionnement "500+ tenants multi-tenant agnostique" :
1. **Multi-tenant + Postgres + Redis** (Phase 1) — débloque la scalabilité.
2. **Parité hyperviseurs** (Phase 2) — comble l'asymétrie ESXi/Xen/Hyper-V vs KVM.
3. **Backends stockage/réseau entreprise** (Phases 3-6) — NetApp, TrueNAS, Ceph, OVS, switches, HAProxy.

Le seam provider est **conçu pour l'extension** : l'ajout d'un agent dédié, d'un backend SAN autonome ou d'un switch physique se fait sans refactor majeur. Les fondations sont solides ; les efforts P0 sont à forte valeur pour un coût modéré vu la structure en place.
