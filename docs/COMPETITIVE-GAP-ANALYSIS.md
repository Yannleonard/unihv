# UniHV — Analyse concurrentielle & écarts promesse / réalité

> **Ré-dérivé ligne par ligne depuis le code le 2026-08-09** (plan V1 item 11,
> `docs/PLAN-LIVRAISON-2026-08-09.md:258`). Chaque cellule d'état porte le `fichier:ligne`
> d'où elle a été lue.
>
> **Ce document mentait.** La révision précédente notait « ✅ livré / différenciateur »
> cinq lignes qui étaient exactement les bloquants 1 à 6 du produit — au premier rang
> **« V2V cross-hyperviseur (4 HV) : ✅ UNI »** alors que le moteur envoyait le disque
> converti dans `io.Discard`. Un document qui surestime relève de la même classe de défaut
> qu'un bit de capacité qui surestime : dans les deux cas quelqu'un prend une décision sur
> une affirmation fausse. La correction est en §0.
>
> **Convention de preuve** (elle a déjà coûté cher à ce projet) :
> `sim` = prouvé contre un simulateur en mémoire · `vcsim` = prouvé contre vcsim (client
> govmomi réel, vCenter factice) · `libvirt` = prouvé contre un `libvirtd` réel ·
> **`hôte réel`** = prouvé contre un hyperviseur de production avec la commande native de
> vérification enregistrée · `aucune` = aucun test n'emprunte ce chemin.
> **Aucune ligne de ce document ne porte `hôte réel` aujourd'hui.**

---

## 0. Rétractations — ce que cette page affirmait et que le code contredit

| Affirmation retirée | Vérité mesurée | Preuve |
|---|---|---|
| « **V2V cross-hyperviseur libre (4 HV) — ✅ UNI**, différenciateur n° 1 » | **Refus.** Le moteur bloque toute migration en pré-vol en nommant le provider cible ; `target.CreateVM` n'est appelé nulle part dans le paquet. Avant le 2026-08-09 il jetait le disque converti dans `io.Discard`, gardait le compteur d'octets et s'en servait pour **dimensionner un disque vide** | `migrate/migrate.go:57,190-192,223-239` |
| « **FinOps unifié VM + conteneurs — ✅ UNI** » | Le moteur est correct ; **ses entrées sont fausses**. La mémoire Hyper-V WinRM est lue dans `Msvm_MemorySettingData.Limit` (le maximum dynamique, 1 048 576 Mo par défaut) ⇒ ~2 665 \$/mois/VM ; les conteneurs sont tous facturés à une constante | `hyperv/live_winrm.go:771` ; `finops/engine.go:200-206` |
| « Backup **⚠️ (chiffré, pas de schedule)** » | **Deux erreurs.** (a) le chiffrement était du **code mort** — `EncryptKey` n'avait aucun appelant hors du paquet, donc tous les qcow2 partaient en clair vers S3/Azure/NAS ; (b) un **ordonnanceur existe** depuis longtemps, avec rétention | avant : audit #4 / B10 · maintenant : `backup/backup.go:170,385-393,521-527` · scheduler : `backup.go:184,313,338-350` |
| « **Console VNC/RDP — ✅ (guacd)** » | **KVM et Hyper-V uniquement.** Ni `esxi` ni `xen` ne définissent de méthode `Console`, et ni l'un ni l'autre ne pose `CapConsole`. Les deux produits cités comme cibles de remplacement n'ont **aucune console** | `kvm/kvm.go:1127`, `hyperv/live_windows.go:2166`, `hypervagent/provider.go:399` ; `esxi/esxi.go:30-35`, `xen/xen.go:32-38` |
| « **Templates / Content Library — ✅** » | **KVM uniquement.** `MarkTemplate` n'existe que là ; `CapTemplates` n'apparaît que dans `kvm.go:43` | `kvm/kvm.go:750` |
| « Snapshots ⚠️ (liste plate + delete OK) » | `DeleteSnapshot` n'existe que sur **KVM et l'agent Hyper-V**. ESXi, Xen et les deux transports Hyper-V directs annoncent `CapSnapshot` **sans** pouvoir supprimer | `kvm/kvm.go:1381`, `hypervagent/provider.go:534` |
| « DR : réplication + failover **have** » | **Les deux refusent.** Un cycle qui n'a transféré aucun octet est marqué en erreur (pas de RPO frais, pas d'adoption de réplica) et `Failover` refuse un réplica vide | `replication/replication.go:44-49,421-431,517-534` |
| « aucun agent propriétaire à installer sur les hôtes » (repris dans tous les guides) | **Faux.** Il existe un agent Hyper-V sortant en mTLS : binaire `server/cmd/hyperv-agent`, gateway `server/internal/agentgateway/`, routes `/hyperv/agents`, runbook dédié | `api/hyperv_agents.go:59-63`, `docs/runbooks/hyperv-agent-mtls.md` |

Ce qui **reste vrai** de la révision précédente : le single-pane VM + conteneurs, le
capability-gating pré-flight, l'absence de lock-in, et le diagnostic P0 sur le
multi-tenant, Postgres/Redis et le mono-hôte conteneurs. Ces quatre-là ont été
re-vérifiés et sont confirmés (§1).

---

## 1. Promesse produit vs réalité code

Légende : **Verdict** = `Tenu` / `Partiel` / `Gap` / `Refus`.
`Refus` signifie : la capacité retourne aujourd'hui une erreur explicite au lieu de
fabriquer un succès. **C'est un état livré, pas un manque** — le manque est
l'implémentation derrière le refus.

| # | Promesse | Réalité mesurée | Verdict | Preuve | Pri |
|---|---|---|---|---|:-:|
| **P1** | « Console unique agnostique au-dessus des VM **et** des conteneurs » | `Dashboard.tsx` affiche `counts.vms` et `counts.containers` côte à côte via `useInventory()`. 4 familles d'hyperviseurs enregistrables dynamiquement (`api/hvconnections.go:214-220`), mais **asymétrie sévère** : KVM ~N2, ESXi/Xen/Hyper-V ~N1. Conteneurs : **mono-hôte** (`cache/poller.go` fige `HostID = "local"`) | **Partiel** | sim | P0 |
| **P2** | « Inventaire + monitoring unifié cross-hyperviseur et cross-orchestrateur » | Agrégateur réel (`internal/inventory`). Métriques réelles KVM (zéro échantillon pour un domaine arrêté) et ESXi (`PerformanceManager`). **Hyper-V COM interroge quatre classes WMI inexistantes** — désormais fencé par des drapeaux `measured` qui produisent une **erreur** au lieu d'un zéro, mais les noms réels restent **UNVERIFIED**. **K8s `Stats()` retourne `ErrUnsupported`** inconditionnellement. **Un échec de lecture d'inventaire devient une liste vide en HTTP 200** sur Xen, KVM et Hyper-V (audit #25) | **Partiel** | libvirt, vcsim | P0 |
| **P3** | « Migration V2V cross-hyperviseur » | **Refus dur.** Pré-vol bloquant nommant le provider cible et son kind ; `Run` échoue en enveloppant `ErrNoImportSeam` ; aucune VM n'est créée sur la cible. `mapToTargetSpec` (avec ses littéraux `2 vCPU / 4096 Mo`) et `io.Copy(io.Discard, pr)` sont **supprimés** ; `fail` est la seule transition terminale du paquet, donc « migration complete » est structurellement inatteignable. Un test AST échoue si `io.Discard` ou `CreateVM` réapparaissent | **Refus** | sim | P0 |
| **P4** | « RBAC multi-tenant + facturation » | RBAC scopé `global\|host\|provider` réellement bon (AAL step-up, TOTP, OIDC, LDAP, argon2id, AES-256-GCM, tokens API hashés). **Multi-tenant : vocabulaire seul** — `grep -rn "internal/tenant" server/` ⇒ **un commentaire** (`authz/rbac.go:78`) ; la page `Tenants.tsx` appelle des routes inexistantes. **Aggravant : le TOTP n'est pas appliqué** (`api/auth.go:196-208` pose les cookies avant l'étape TOTP). Facturation = showback, pas de facturation | **Gap** | unit (dont un test qui épingle le défaut TOTP) | P0 |
| **P5** | « Vue unique VM + conteneurs côte à côte » | **Tenu.** C'est le seul point de la promesse d'origine qui est intégralement livré, et il reste unique sur le marché (§2) | **Tenu** | aucune (pas de test UI dessus) | — |
| **P6** | « Monitoring unifié temps réel » | WS multiplexé (1 socket/onglet, canaux stats/logs/events/exec), backoff, re-souscription, re-vérification de session par frame : réel. **Mais** `StreamEvents` n'a **aucun consommateur en production**, la carte « Events » du détail VM interroge en réalité l'audit (`VirtualMachineDetail.tsx:933`), et il n'y a **aucune rétention de métriques côté serveur** — donc `MetricWindow.Since` ne sélectionne rien et le rightsizing FinOps est structurellement mort | **Partiel** | aucune | P1 |
| **P7** | « `docker compose up` lève toute la stack » | Le compose lève app + PostgreSQL 15 + Redis 7. **Le code n'utilise que SQLite** (`store/db.go:108` `SetMaxOpenConns(1)` + WAL) et un cache in-process. Postgres reste **sélectionnable et non démarrable** : **5 fichiers du store sur 36** appellent `rebind()`, `0017_network_devices.sql:35` déclare `secret_enc BLOB` dans un fichier portable, et `seed.go` utilise encore `INSERT OR IGNORE` (3 sites). Le compose le dit honnêtement (`docker-compose.unihv.yml:63-66,121,148-150`) — le défaut est de laisser l'option ouverte, pas de la documenter | **Partiel** | aucune (aucun job CI contre un vrai Postgres) | P0 |
| **P8** | « Documentation complète » | Les trois documents produit ont été ré-dérivés le 2026-08-09 (celui-ci, `VM-FEATURE-GAPS.md`, `docs/guides/*`). **Restent faux et hors périmètre de cette passe** : `docs/runbooks/install.md:22,28,158-183` (mauvais dépôt, mauvais compose, mauvais chemin de base, et une procédure de sauvegarde qui omet `/data/agent-pki` — **un restore selon la doc brique tous les agents enrôlés**), et `docs/runbooks/hyperv-agent-mtls.md:60,67` (deux critères d'acceptation impossibles) | **Partiel** | — | P0 |

### Les quatre chantiers P0 structurants

| Chantier | Pourquoi il bloque le positionnement | Effort | Débloque |
|---|---|---|---|
| **Le pipeline de données** (import de disque) | V2V, restore et DR **refusent tous les trois** aujourd'hui. C'est honnête, et c'est aussi la totalité du différenciateur commercial n° 1 | XL | V2V, restore, DR, failback |
| **Multi-tenant + Postgres** | « 500+ tenants » est faux tant que `tenant_id` n'existe dans aucune table métier et que le store est mono-connexion SQLite | L | scale-out, facturation, MSP |
| **Multi-host conteneurs** | mono-hôte codé en dur ⇒ ce n'est pas une alternative Portainer/Rancher | M | parité orchestrateurs |
| **Asymétrie hyperviseurs** | KVM est le seul provider où clone, hot-plug, resize, QoS, templates, cloud-init et maintenance existent. Les trois autres annoncent moins et refusent le reste | XL | parité vCenter |

> **Conclusion honnête.** Sur 8 promesses : **1 tenue** (P5), **1 convertie en refus
> explicite** (P3), **5 partielles**, **1 gap** (P4). Le positionnement « console unique
> agnostique VM + conteneurs » est défendable **en lecture**. Il ne l'est pas en écriture,
> et il ne l'est pas du tout sur la mobilité des données.

---

## 2. Matrice concurrentielle

Légende : ✅ = livré et vérifié · ⚠️ = partiel, la restriction est nommée · 🛑 = **refus
explicite livré** · ❌ = absent. **UNI** = personne d'autre ne l'a.
La colonne UniHV cite le code.

| Feature | vCenter | Portainer | Rancher | Prism | Proxmox | **UniHV** | Preuve UniHV |
|---|---|---|---|---|---|---|---|
| Gestion VM (KVM) | — | — | — | ⚠️ AHV | ✅ | ✅ | `kvm/live_libvirt.go` — le seul provider N2 |
| Gestion VM (Hyper-V) | — | — | — | — | — | ⚠️ | COM + WinRM + agent mTLS ; ni clone, ni migrate, ni export |
| Gestion VM (ESXi) | ✅ | — | — | — | — | ⚠️ | lectures + vMotion réels ; create/reconfigure traversent un seam sans erreur |
| Gestion VM (Xen) | — | — | — | — | — | ⚠️ | lectures + `pool_migrate` réels ; toute l'écriture reste à prouver |
| Docker / Swarm / K8s | — / — / ⚠️ | ✅ ✅ ✅ | ⚠️ ⚠️ ✅ | — | — | ✅ mono-hôte | `provider/` ; `cache/poller.go` fige `HostID="local"` |
| **Single-pane VM + conteneurs** | ❌ | ❌ | ❌ | ❌ | ❌ | **✅ UNI** | `ui/src/views/Dashboard.tsx` + `internal/inventory` |
| **Capability matrix pré-flight** | ❌ click-then-fail | ❌ | ❌ | ❌ | ❌ | **✅ UNI** | `vprovider/extended.go` + `ui/src/components/CapabilityGate.tsx` — voir la réserve ci-dessous |
| **V2V cross-hyperviseur** | ❌ | ❌ | ❌ | ⚠️ Move | ❌ | **🛑 refus** | `migrate/migrate.go:223` — l'architecture existe, le transport de données n'existe pas |
| FinOps unifié VM + conteneurs | ⚠️ vRealize | ❌ | ❌ | ✅ Xi | ❌ | ⚠️ **entrées fausses** | `finops/` réel ; `hyperv/live_winrm.go:771`, `finops/engine.go:200-206` |
| Backup VM intégré | ⚠️ VDP | ⚠️ | ⚠️ Velero | ✅ | ✅ vzdump | ⚠️ **backup oui, restore 🛑** | `backup/backup.go` (chiffrement obligatoire + SHA-256 + rétention) ; restore : `:630` |
| Intégrité / chiffrement des sauvegardes | ⚠️ | — | — | ✅ | ⚠️ | ✅ | AES-256-GCM **obligatoire** (`backup.go:385-393`), SHA-256 chiffré + clair calculés en un seul passage (`:1153-1193`), `VerifyBackup` (`:715`) |
| CBT / incrémental | ✅ | — | — | ✅ | ⚠️ | ❌ **GAP** | export = conversion complète à chaque cycle |
| Réplication DR + failover | ✅ SRM | — | — | ✅ | ✅ | 🛑 **refus** | `replication/replication.go:421,527` |
| Clone de VM | ✅ | — | — | ✅ | ✅ | ⚠️ **KVM seul** | `kvm/live_libvirt.go:576` réel ; 🛑 sur ESXi/Xen/Hyper-V (`esxi/esxi.go:564`, `xen/xen.go:588`, `hyperv/provider.go:745`) |
| Templates / Content Library | ✅ | ✅ | ✅ | ✅ | ✅ | ⚠️ **KVM seul** | `kvm/kvm.go:750` |
| Snapshots (arbre + delete-single) | ✅ | — | — | ✅ | ✅ | ⚠️ liste plate ; delete **KVM + agent seuls** | `kvm/kvm.go:1381`, `hypervagent/provider.go:534` |
| Clustering HA auto-restart | ✅ | — | — | ✅ | ✅ | ❌ **GAP** | aucun watchdog ; `EventHostStateChanged` émis par zéro provider |
| DRS load balancing | ✅ | — | — | ✅ ADS | ❌ | ⚠️ **lecture ESXi seule** | `esxi/esxi.go:1038` — lit les recommandations natives, ne décide rien |
| Mode maintenance + évacuation | ✅ | — | — | ✅ | ✅ | ⚠️ **KVM seul** | `kvm/kvm_maintenance.go:47` |
| vMotion / live migration | ✅ | — | — | ✅ | ✅ | ⚠️ intra-hyperviseur, ESXi + Xen | `esxi/esxi.go:621`, `xen/xen.go:645` ; KVM et Hyper-V refusent |
| Distributed switch | ✅ | — | — | ⚠️ Flow | ⚠️ SDN | ❌ **GAP** | DVPG ESXi lus puis rétrogradés (`esxi/live_convert.go:169-176`) |
| Multi-tenant RBAC | ⚠️ vCloud | ⚠️ BE | ⚠️ projects | ✅ | ❌ | ❌ **GAP** | `authz/rbac.go:78` — un commentaire |
| Terraform provider | ✅ | ⚠️ | ✅ | ✅ | ✅ | ❌ **GAP** | — |
| API tokens (non interactif) | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | `authz/bearer.go:10,30`, `api/router.go:605-614` |
| Opérations en lot | ✅ | ✅ | ✅ | ✅ | ✅ | ⚠️ **sans step-up** | `api/router.go:116` — `/vm/bulk` n'a pas `RequireAAL` (B4) |
| Console graphique VM | ✅ webmks | ✅ | ✅ | ✅ | ✅ | ⚠️ **KVM + Hyper-V seuls** | guacd pour KVM ; framebuffer WMI natif pour Hyper-V. **Rien sur ESXi ni Xen** |
| Terminal web (exec conteneurs) | — | ✅ | ✅ | — | ⚠️ | ✅ | xterm.js + SPDY remotecommand |
| Recherche globale | ✅ | ⚠️ | ⚠️ | ✅ | ❌ | ✅ | `ui/src/components/CommandPalette.tsx` (Cmd+K, routes + actions + inventaire live) |
| Dark / light theme | ❌ | ❌ | ❌ | ⚠️ | ❌ | ✅ | `ui/src/components/ThemeToggle.tsx` |
| Alarmes seuil + notification | ✅ | — | — | ✅ | ⚠️ | ⚠️ **moteur réel, lectures fausses** | `api/alarms.go:466-487` ; `alarms/alarms.go:564,588,606-620` |
| Open-source sans lock-in | ❌ Broadcom | ✅ CE | ✅ | ❌ | ✅ | ✅ | Apache-2.0, mono-binaire distroless |
| Catalog / App store | ✅ | ✅ | ✅ | ✅ Calm | ⚠️ | ✅ | `api/router.go:481-499` + `ui/src/views/marketplace/` |
| Edge agents | — | ✅ | ✅ Fleet | — | — | ⚠️ **Hyper-V seulement** | `server/cmd/hyperv-agent` + `agentgateway/` — et son certificat **expire à date fixe sans code de renouvellement** (B2) |

### Réserve sur le différenciateur « capability gating »

C'est le meilleur atout architectural du produit et il faut le défendre avec précision :
le gating **fonctionne** (`CapabilityGate` + ~25 helpers `gateVM*`), et il vient de faire
son travail — retirer `CapClone` des matrices live a immédiatement grisé le bouton Clone
sur ESXi, Xen et Hyper-V (`esxi/live_vsphere.go:91`, `xen/live_xapi.go:76`,
`hyperv/provider.go:289-300`).

**Mais** quatre boutons de hot-plug sont posés **nus** dans un tiroir ouvert sur
`reconfigure` (`ui/src/views/useVMActions.tsx:1464,1546,1704,1731`) alors que les routes
exigent `CapHotPlug`, que ni ESXi ni Xen n'annoncent : ces quatre-là font 405 après le clic.
Et `DataTable` n'a **pas de prop `error`** (`Props<T>`, `ui/src/components/DataTable.tsx:26-40`).
Mesuré : 43 vues référencent `isLoading`, **10 gèrent `isError`** avec leur propre bandeau —
mais **pas les listes principales** : `VirtualMachines.tsx:404-407` ne teste que `isLoading`
et passe le résultat tel quel à `DataTable`, `VMStorage.tsx:226,288,367` idem. Ce 405
s'affiche donc « No volumes ». Tant que ces deux points sont ouverts,
« jamais de click-then-405 » est une affirmation à nuancer en démo, pas à claironner.

### Où UniHV gagne réellement, aujourd'hui

1. **Single-pane VM + conteneurs natif** — vérifié, unique, et le seul élément de la
   promesse d'origine intégralement tenu.
2. **Capability matrix pré-flight** — sous la réserve ci-dessus.
3. **Intégrité et chiffrement des sauvegardes** — depuis le 2026-08-09, chiffrement
   AES-256-GCM **obligatoire** (un backup sans clé configurée refuse de démarrer en
   nommant le réglage manquant), double SHA-256 calculé **sans passe supplémentaire** sur
   l'image, et `VerifyBackup` qui traite un artefact sans empreinte comme *invérifiable* et
   non comme *bon*. C'est au-dessus de ce que fait Proxmox `vzdump` par défaut.
4. **Discipline d'honnêteté des refus** — les quatre providers hard-errorent plutôt que de
   fabriquer (`ExportVM` sur Hyper-V/agent/KVM, `MigrateVM` sur KVM/Hyper-V, `Clone` sur
   ESXi/Xen/Hyper-V, `DeleteDisks:true` sur KVM/Xen/Hyper-V). Ce n'est pas un argument de
   vente, c'est un argument d'**achat** : ce qui est annoncé peut être cru.
5. **Agnosticisme on-prem sans lock-in** face à la taxe Broadcom.

### Où UniHV perd

1. **Le pipeline de données** — V2V, restore et DR refusent. Le différenciateur n° 1 ne
   déplace aucun octet.
2. **Multi-tenant absent** — bloque le marché MSP/hosting.
3. **HA + DRS** — aucun orchestrateur de bascule.
4. **Terraform / IaC** — les tokens et le bulk existent, le provider n'existe pas.
5. **Console ESXi et Xen** — les deux plateformes citées comme cibles de remplacement.
6. **Multi-host conteneurs** — mono-hôte codé en dur.
7. **CBT / incrémental** — pas de passage à l'échelle.

---

## 3. Quick wins UX — état réel

Trois des dix quick wins de la révision précédente **sont livrés** ; les re-lister comme
« à faire » enverrait un sprint reconstruire ce qui existe (risque R8 du plan).

| # | Quick win | État | Preuve |
|:-:|---|---|---|
| 1 | Recherche globale Cmd+K | **Livré** | `ui/src/components/CommandPalette.tsx` — navigation perm-filtrée + actions rapides + ressources live depuis `/inventory`, debounce 200 ms, clavier d'abord |
| 2 | Health Score global | **Livré** | `ui/src/components/HealthScore.tsx` |
| 3 | Topologie interactive | **À faire** | pas de `Topology.tsx` |
| 4 | Onboarding wizard | **À faire** | pas de `OnboardingTour.tsx` |
| 5 | Empty states illustrés | **À faire** — et **à ne pas faire seul** | `EmptyState.tsx` est textuel. **Prérequis bloquant : `DataTable` n'a pas de prop `error`.** Enrichir l'état vide avant de distinguer « vide » de « échec » rend l'erreur *plus* convaincante et *plus* fausse. Faire le prop `error` d'abord |
| 6 | Timeline d'événements persistée | **À faire** | `StreamEvents` n'a aucun consommateur ; la carte « Events » lit l'audit (`VirtualMachineDetail.tsx:933`) |
| 7 | Skeletons / micro-interactions | **À faire** | — |
| 8 | Toasts animés + undo | **À faire** | `Toasts.tsx` existe, statique |
| 9 | Heatmap clusters | **À faire** — et **structurellement bloquée** | `VM.ClusterID` n'est peuplé que par Xen, donc une heatmap par cluster serait vide sur 3 providers sur 4 |
| 10 | Console/Terminal polish | **À faire** | `Terminal.tsx` basique ; noter que la console VM n'existe pas sur ESXi/Xen |
| — | Dark / light toggle | **Livré** | `ui/src/components/ThemeToggle.tsx` |
| — | Code splitting / lazy routes | **Livré** | `ui/src/routes.tsx:22+` |

### Ce qui doit passer avant tout polish

Trois défauts UI **affirment quelque chose de faux à l'opérateur**. Ils sont petits et ils
priment sur les dix items ci-dessus :

| Défaut | Ligne | Ce qui est affiché | Réalité |
|---|---|---|---|
| Erreur de liste invisible | `ui/src/components/DataTable.tsx` | « No volumes » | un 405 du provider (B14) |
| Matériel inventé | `useVMActions.tsx:1792-1793,1796` | « TPM », « Boot order », sous *« Reported by hypervisor »* | des labels qu'aucun provider ne pose |
| Clone lié | `useVMActions.tsx:633-636` | « Linked clone (share base disks) » | le seul clone réel copie **chaque** volume ; il n'y a aucun chemin linked |
| Migration terminée | `Migration.tsx:349` | « Migration complete » | branche désormais inatteignable ; le bouton n'est pas gaté sur le verdict de pré-vol |
| ~~Rétention de réplication~~ **CORRIGÉ 2026-08-10** | ~~`Replication.tsx:357,393,492`~~ | ~~champ « Retain (cycles) »~~ | le champ est retiré du formulaire, du corps de requête, du store et du moteur. `api/replication.go:40` ne garde la clé JSON qu'en compatibilité (pointeur, une release) et `validate()` refuse toute valeur non nulle **en la nommant** |

---

## 4. Différenciateurs — lesquels sont encore défendables

Le critère retenu : (a) l'actif existe **et fonctionne** aujourd'hui, (b) 6–12 mois de
retard pour les concurrents, (c) effet démo.

| # | Différenciateur | Actif réel | Statut |
|:-:|---|---|---|
| 1 | **Action Preview** (simulation d'impact pré-mutation) | `CapabilityMatrix` (gating réel) + `migrate.Preflight`, qui **émet déjà** des issues bloquantes rendues verbatim par l'UI (`ui/src/views/Migration.tsx:293-320`) | **Défendable.** C'est l'extension naturelle d'un mécanisme qui marche |
| 2 | **Unified Cost Drift** | `internal/finops` (rate card + rightsizing) + `alarms` (webhook + SMTP réels) | **À suspendre.** Les entrées de FinOps sont fausses (§0) et il n'y a **aucune rétention de métriques** côté serveur, donc le rightsizing est structurellement mort. Alerter sur des chiffres réfutables en 30 secondes est pire que ne pas alerter |
| 3 | **Migration Sandbox** (V2V testable, rollback) | `migrate` + `replication` | **À suspendre.** Un mode sandbox au-dessus d'un moteur qui refuse toute migration n'a rien à sandboxer. Redevient pertinent le jour où V4 livre le premier seam d'import |
| 4 | **Cross-Domain Insights** | `internal/insights` (`Rule` + moteur, réel et testé) | **Défendable, après réparation.** Les règles existantes mentent (`vm.no_backup` se déclenche sur 100 % des VM en marche, `vm.reclaim_candidate` présente l'âge comme durée d'arrêt). Réparer les 4 règles existantes avant d'en écrire 8 nouvelles |
| 5 | **Live Topology** | `useInventory()` + `subscribeEvents` (WS réel) | **Partiellement bloqué.** Le graphe host→VM→réseau est constructible ; le regroupement par cluster ne l'est pas tant que `VM.ClusterID` n'est peuplé que par Xen |

---

## 5. Cinq actions immédiates

Classées par valeur ÷ effort, re-dérivées de l'état du code.

| # | Action | Type | Effort | Pourquoi maintenant |
|:-:|---|---|---|---|
| 1 | **Câbler la clé de chiffrement de sauvegarde** (`api/server.go:104`, `store/seed.go`, UI Settings) | Backend | S | **Tant que ce n'est pas fait, tout backup échoue.** C'est correct et voulu, mais cela ne doit pas se découvrir en production. Semer le réglage **vide** : une clé auto-générée que personne n'a mise sous séquestre est un backup que personne ne peut restaurer |
| 2 | **`RequireAAL` sur `/vm/bulk`** + application réelle du TOTP | Sécurité | S puis M | `api/router.go:116` : contournement d'élévation de privilège vers power/snapshot/delete-`Force`. Inverser `authz/stepup_test.go:24-28` dans le même commit que la correction TOTP |
| 3 | **Prop `error` sur `DataTable`** + les vues qui l'utilisent | Frontend | M | Les listes principales (`VirtualMachines`, `VMStorage`, `Volumes`) ne distinguent pas « échec » de « vide ». Dix vues ont déjà résolu le problème chacune de leur côté : porter la solution dans le composant, pas la dupliquer une onzième fois. Prérequis de tout polish UX honnête |
| 4 | **Trancher Postgres et multi-tenant** — câbler ou retirer | Backend | L | Entre les deux il n'y a rien d'honnête. Aujourd'hui Postgres est sélectionnable et non démarrable (5/36 fichiers `rebind()`), et « multi-tenant » est un commentaire |
| 5 | **`vprovider.ImportProvider` + KVM `StorageVolUpload`** | Backend | L | Lève d'un coup les trois refus (V2V, restore, réplication) sur le premier provider. Livrer par provider : KVM → Xen → ESXi → Hyper-V ; chaque provider sans seam continue de refuser explicitement, donc la valeur arrive par incréments **sans jamais mentir** |

> **Conclusion stratégique.** UniHV a **trois atouts vérifiés** (single-pane VM+conteneurs,
> capability gating pré-flight, discipline de refus honnête) que les leaders ne rattrapent
> pas sans réécriture, et **un quatrième en devenir** (intégrité/chiffrement des
> sauvegardes). Il a **quatre gaps P0** — pipeline de données, multi-tenant, Postgres,
> mono-hôte conteneurs — dont le premier annule à lui seul l'argument commercial n° 1.
>
> Ne pas viser la parité vCenter fonctionnalité par fonctionnalité : c'est perdu d'avance.
> Gagner sur l'expérience unifiée, l'absence de lock-in face à la taxe Broadcom, et — c'est
> nouveau et c'est vendable — le fait que **ce que le produit annonce, il le fait, et ce
> qu'il ne fait pas, il le refuse en le disant**.
