<!-- Audit produit le 2026-08-08. Méthode : 8 agents de cartographie (un par chemin
     provider + clusters + UI), 3 agents de critique adversariale, 1 synthèse.
     308 entrées de matrice. Les six accusations les plus graves ont été
     re-vérifiées à la main dans le code avant publication — voir « Vérifications
     manuelles » ci-dessous. -->

# Audit de capacités UniHV — 2026-08-08

## Vérifications manuelles (re-contrôlées ligne par ligne)

| # | Accusation | Verdict | Preuve |
|---|---|---|---|
| 1 | `GetMetrics` sert une série **fabriquée** sur le chemin WinRM/Linux de production | ✅ CONFIRMÉ | `hyperv/provider.go:642-679`. `metricsBackend` (`provider.go:625`) n'a qu'une implémentation, `live_windows_metrics.go:57`, sous `//go:build windows`. Sur Linux l'assertion échoue et la boucle `CPUPercent: 11+i*5`, `MemLimitBytes: 4<<30` s'exécute — sous un commentaire qui affirme « NOTHING is fabricated ». Alimente aussi le moteur d'alarmes. |
| 2 | `listStorage()` retourne un pool inventé | ✅ CONFIRMÉ | `hyperv/live_windows.go:782-791` : aucune requête WMI, littéral `{local-1, Local VM Storage, local, Accessible:true}`. |
| 3 | `CapStorageWrite` annoncé par le provider agent sans implémentation | ✅ CONFIRMÉ | `hypervagent/provider.go:30` pose le bit ; zéro méthode `ListVolumes`/`CreateVolume`/`DeleteVolume`/`UploadISO` dans le fichier. |
| 4 | `power_reset` est mappé sur `start` | ✅ CONFIRMÉ | `hyperv/provider.go:346-348` : `case vp.PowerStart, vp.PowerResume, vp.PowerReset:` → même branche `enabledRunning`. |
| 5 | Un `Start` KVM sur un domaine déjà lancé exécute un **reset destructif** | ✅ CONFIRMÉ | `kvm/live_libvirt.go:613` : `err = l.DomainReset(dom, 0) // already running -> treat as reset`. |
| 6 | L'onglet Monitor n'est pas conditionné à `metrics` | ✅ CONFIRMÉ | `ui/src/views/VirtualMachineDetail.tsx:106` : entrée statique du tableau `tabs`, contrairement à Console (`:110-112`) qui est conditionnelle. |

---
# Plan de remédiation UniHV — hôte Hyper-V client via agent mTLS

> Contexte : agent déployé en **0.1.0** annonçant `["inventory.read","vm.power"]`. HEAD embarque un agent **0.6.0** (`server/cmd/hyperv-agent/main_windows.go:286`) qui annonce `inventory.read, vm.power, vm.create, vm.delete, iso.cache, console.native`.
> Symptômes rapportés : pas de console, pas de monitoring, pas de configuration réseau, très peu d'informations sur la page VM.

---

## 1. Pourquoi l'écran est vide

### 1.1 Couche agent → gateway : le hello n'est jamais vérifié

L'agent 0.1.0 envoie un hello avec 2 tokens. Le gateway accepte **n'importe quelle version** :

- `server/internal/agentgateway/gateway.go:184` — seule validation : `hello.Type == "hello"` et `strings.TrimSpace(hello.Version) == ""`. Aucune comparaison de version, aucun minimum.
- `gateway.go:189` — la version et les capacités sont persistées (`TouchHyperVAgent`, table `hyperv_agents`, `server/internal/store/migrations/0018_hyperv_agents.sql:9`) puis **jamais relues pour décider quoi que ce soit**.
- `gateway.go:315-327` (`replaceSession`) stocke le set déclaré sur la session vivante ; `gateway.go:264-269` (`HasCapability`) le lit correctement — c'est la seule partie propre de la chaîne.

**Le point de rupture** : `HasCapability` n'a que **3 sites d'appel dans tout le dépôt**, tous avec le littéral `"console.native"` — `server/internal/vprovider/hypervagent/provider.go:32`, `:158`, `:167`. Les cinq autres tokens (`inventory.read`, `vm.power`, `vm.create`, `vm.delete`, `iso.cache`) ne sont **jamais lus**.

### 1.2 Couche provider : 12 bits annoncés en dur, quelle que soit la version de l'agent

`server/internal/vprovider/hypervagent/provider.go:29-31` :

```go
caps := vp.CapListHosts | vp.CapListVMs | vp.CapGetVM |
    vp.CapListStorage | vp.CapListNetworks | vp.CapStorageWrite | vp.CapCreateVM | vp.CapDeleteVM |
    vp.CapPowerStart | vp.CapPowerStop | vp.CapPowerReset | vp.CapPowerSuspend
if p.gateway.HasCapability(p.id, "console.native") {   // :32 — le SEUL conditionnel
    caps |= vp.CapConsole | vp.CapNativeConsole
}
```

Tokens réellement servis à l'UI pour l'agent 0.1.0 (`server/internal/api/vm.go:70-81` → `ui/src/lib/hooks.ts:604-613`) :

```
list_hosts, list_vms, get_vm, list_storage, list_networks,
create_vm, power_start, power_stop, power_reset, power_suspend,
delete_vm, storage_write
```

Sur ces 12, **seuls les 4 `power_*` correspondent à une méthode que l'agent 0.1.0 sait exécuter**.

### 1.3 « Pas de console »

- `ui/src/views/VirtualMachineDetail.tsx:102` → `gateVMConsole` (`ui/src/lib/rbac.ts:480-486`) exige le token `console`. Absent (l'agent 0.1.0 ne déclare pas `console.native`, donc `provider.go:33` ne pose ni `CapConsole` ni `CapNativeConsole`).
- L'onglet est ajouté conditionnellement à `VirtualMachineDetail.tsx:110-112` → **il n'existe pas**, il n'est pas grisé.
- `onConsole` n'est passé à `VMActions` que si autorisé (`:148`), donc `ui/src/components/VMActions.tsx:140` ne rend **aucun bouton**.

⚠️ **Piège à éviter** : ne pas « retirer `CapConsole` et garder `CapNativeConsole` ». L'onglet Console naît uniquement du token `console` ; `native_console` n'est lu qu'ensuite, comme sélecteur de rendu (`VirtualMachineDetail.tsx:212` → `ui/src/components/ConsolePanel.tsx:57-58`). Le couplage des deux bits à `provider.go:33` est **porteur**.

**La bonne nouvelle** : toute la chaîne console est déjà câblée pour un agent qui déclare `console.native`. Allowlist (`gateway.go:275`), provider (`hypervagent/provider.go:157-193`), API qui préfère le natif (`server/internal/api/console.go:45-48`), UI. Le code WMI de l'agent est réel et vérifie chaque `ReturnValue` (`main_windows.go:513-586` : `GetVirtualSystemThumbnailImage` RGB565→PNG, `Msvm_Keyboard`, `Msvm_SyntheticMouse` rescalé sur `Msvm_VideoHead`). **Seule la version binaire déployée manque.**

### 1.4 « Pas de monitoring » — une boucle d'erreur permanente

- L'onglet Monitor est **inconditionnel** : `ui/src/views/VirtualMachineDetail.tsx:106`. Le token `metrics` n'est **jamais lu** dans `ui/src` (il n'existe que comme membre d'union dans `ui/src/lib/types.ts:1213`).
- `ui/src/lib/hooks.ts:655-661` : `refetchInterval: 10_000`, sans garde `enabled`.
- `server/internal/vprovider/hypervagent/provider.go:221-223` retourne `vp.ErrUnsupported` → `server/internal/api/vm.go:171-183` → **HTTP 405**.

Résultat : **6 requêtes en erreur par minute, à vie**, derrière un panneau vide.

Cause racine : aucune méthode `metrics` n'existe dans l'allowlist (`gateway.go:275` — 8 méthodes) ni dans le dispatcher de l'agent (`main_windows.go:373-483`, même 8). Or **le provider local de l'agent a déjà des métriques réelles** : l'agent instancie `hyperv.NewLive` (`main_windows.go:229`), c'est-à-dire le build COM/WMI, dont `metricsBackend` interroge `Win32_PerfFormattedData_HyperV_*` (`server/internal/vprovider/hyperv/live_windows_metrics.go:57-157`). **Les données sont sur l'hôte, à trois lignes de tuyauterie.**

### 1.5 « Pas de configuration réseau »

- Lecture : `hypervagent/provider.go:100-106` sert le cache. Mais la source hardcode le type : `server/internal/vprovider/hyperv/live_windows.go:794-806` fait un vrai `SELECT Name,ElementName FROM Msvm_VirtualEthernetSwitch` puis pose `Type: "external"` pour **chaque** switch, et ne lit jamais le VLAN. Un switch Private ou Internal est présenté comme External. **Métadonnée fabriquée sur une lecture réelle.**
- Écriture : `ui/src/views/VMNetworks.tsx:51` (`gateVMNetworkWrite`, `rbac.ts:326-337`) exige `network_write`, absent → boutons correctement grisés. Honnête, mais la page ne sert à rien.
- Le provider `hypervagent` **n'implémente pas du tout** `vprovider.NetworkWriter` — aucune méthode `CreateNetwork`/`DeleteNetwork` dans les 226 lignes de `provider.go`. Alors que le provider local de l'agent a un `Msvm_VirtualEthernetSwitchManagementService.DefineSystem/DestroySystem` **réel avec validation de `ReturnValue` et polling** (`live_windows.go:1168-1206`, `:1237-1387`).

### 1.6 « Très peu d'informations sur la page VM »

Les lectures sont un **cache poussé**, pas une lecture à la demande : inventaire envoyé à la connexion puis toutes les 60 s (ticker `main_windows.go:296`), plus un refresh après `vm.power`/`vm.create`/`vm.delete` (`main_windows.go:364-368`).

Champs manquants, un par un :

| Champ vide dans l'UI | Cause exacte |
|---|---|
| Capacité de chaque disque = 0 Go | `live_windows.go:676-684` ne lit jamais `SizeBytes` → `hyperv.go:225-232` normalise à 0.0 |
| Réseau de chaque NIC = vide | `live_windows.go:690-696` ne résout jamais `SwitchID` → `NIC.NetworkID` vide |
| OS invité, adresses IP | Aucune lecture `Msvm_KvpExchangeComponent` / `Msvm_GuestNetworkAdapterConfiguration` (`live_windows.go:644-698`) ; `CapGuestAgent` absent, donc les lignes « Guest agent »/« Guest hostname » (`VirtualMachineDetail.tsx:382-402`, garde `:178`) ne rendent jamais |
| Onglet Inspect vide | `hypervagent/provider.go:79-90` : `GetVM` est un scan linéaire du cache, `Raw` **toujours nil** |
| Pool de stockage « 0 Go » | `live_windows.go:782-791` : `listStorage()` n'exécute **aucune requête WMI** et retourne le littéral codé en dur `{StorageID:"local-1", Name:"Local VM Storage", Type:"local", Accessible:true}`. Le pool, son nom, son type et son accessibilité sont **inventés** |
| Onglet Snapshots : « 3 checkpoints » mais liste vide | `SnapshotCount` est **réel** (calculé côté agent, `hyperv/hyperv.go:242` → `live_windows.go:992-1026`) et voyage dans l'inventaire, mais `ListSnapshots` → `provider.go:203-205` → 405 |

Points corrects à signaler : les **actions** snapshot (Créer/Revert/Supprimer) sont bien grisées avec motif (`VirtualMachineDetail.tsx:667-714` via `CapabilityGate`), et le message vide des métriques (`:817-822`) est véridique.

### 1.7 Les clics qui échouent quand même

| Affordance | Pourquoi elle est active | Ce qui se passe au clic |
|---|---|---|
| **Créer une VM** (`ui/src/views/VirtualMachines.tsx:66`) | token `create_vm` annoncé en dur | Gateway forwarde (`gateway.go:275`), agent 0.1.0 tombe sur `main_windows.go:483` → `unsupported RPC method "vm.create"` → **HTTP 500** |
| **Supprimer** (`VMActions.tsx:101,318`) | token `delete_vm` | idem, **500** |
| **Volumes / Upload ISO** (`ui/src/views/VMStorage.tsx:47,152,183,242`) | token `storage_write` posé **inconditionnellement** (`provider.go:30`) alors que le provider n'implémente pas `vprovider.StorageProvider` | **405** aux 4 endpoints (`server/internal/api/vm_ext.go:102, :123, :150, :171`). Même la **lecture** des volumes échoue : `vm_ext.go:97-106` teste l'interface sans vérifier la capacité |
| **Edit Settings** (onglet Configure) | `VirtualMachineDetail.tsx:1025` : `const editBtn = (label, onClick, gated = false)` — les deux appels `:1042` et `:1090` omettent l'argument | **405** (`provider.go:194-196`). Le bouton de l'en-tête, lui, est correctement grisé (`VMActions.tsx:99,208-217`) — incohérence entre les deux chemins |

### 1.8 Le message d'erreur de l'agent est détruit en route

Chaîne complète :

1. L'agent retourne une chaîne (`main_windows.go:352-356`).
2. `gateway.go:305-307` l'enveloppe en `fmt.Errorf("Hyper-V agent: %s", frame.Error)` — **erreur non typée**.
3. `server/internal/api/vm.go:21-31` (`vmProviderError`) ne matche que des sentinelles `errors.Is` → tombe dans `default: return err`.
4. `server/internal/authz/errors.go:63-67` remplace tout non-`*APIError` par `ErrInternal` et ne sérialise que `ae.Message` (`:70-76`) = **« An internal error occurred. »**

Conséquence opérationnelle : sur l'hôte client, *aucun* diagnostic ne remonte. « VM not found » → 500. « VM is running; enable force removal » → 500. `errUnavailable` (`provider.go:15`, retourné `:53, :61, :96, :103`) → 500 au lieu de 503.

### 1.9 Aucune désinscription à la déconnexion

`server/cmd/castor/main.go:216-218` enregistre le provider via `SetOnConnect`. Il n'existe **aucun `SetOnDisconnect`** dans `server/`. `gateway.go:197-201` supprime la session et marque la ligne DB, mais `vprovider.Registry.Deregister` (`registry.go:26-34`) n'est jamais appelé pour un agent. Le provider fantôme reste listé dans `/vm/providers`, perd silencieusement les 2 bits console, et toutes ses lectures partent en 500.

---

## 2. Correctifs immédiats

Ordonnés par valeur utilisateur par heure de travail.

### C0 — Déployer l'agent 0.6.0 · effort **S** · ~1 h + fenêtre de maintenance · **aucun changement serveur**

`build.ps1:161` produit `dist/UniHV-HyperV-Agent.exe`. Le remplacement du binaire sur l'hôte client débloque immédiatement :

- **Console native réelle** (thumbnail + clavier + souris + Ctrl-Alt-Suppr), tout est déjà câblé de bout en bout.
- `vm.create` (script réel avec rollback et vérification post-création : `main_windows.go:688-800`, vérifie `VMId`, `ProcessorCount`, `MemoryStartup`).
- `vm.delete` (refus des disques référencés ailleurs, vérification d'absence : `main_windows.go:802-841`).
- `iso.cache` (vérification taille + SHA-256 : `main_windows.go:588-644`).

⚠️ 0.6.0 change les paramètres de `console.mouse` (position **normalisée** 0..absMax au lieu de pixels) — cf. commentaire `main_windows.go:283-285`. Le serveur HEAD attend déjà ce format ; ne pas déployer 0.6.0 contre un serveur antérieur.

### C1 — Conditionner chaque bit d'écriture à son token hello · effort **S** · ~2 h

`hypervagent/provider.go:29-31`. Aujourd'hui un agent qui n'annonce rien reçoit `create_vm`, `delete_vm`, `power_*`, `storage_write`. Mapper :

- `inventory.read` → `CapListHosts|CapListVMs|CapGetVM|CapListStorage|CapListNetworks`
- `vm.power` → `CapPowerStart|CapPowerStop|CapPowerSuspend` (**pas** `CapPowerReset`, cf. C3)
- `vm.create` → `CapCreateVM` · `vm.delete` → `CapDeleteVM`
- `console.native` → `CapConsole|CapNativeConsole` (garder le couplage)

Ajouter en parallèle un minimum de version à `gateway.go:184` (refus explicite, message clair) — la donnée est déjà persistée en base.

### C2 — Retirer `CapStorageWrite` du provider agent · effort **XS** · ~10 min

`provider.go:30`. C'est le **seul faux-positif qui survit à la mise à jour de l'agent** : bit annoncé, interface `StorageProvider` non implémentée, 4 endpoints en 405. À réactiver en vague 1.3.

### C3 — Retirer `CapPowerReset` du provider agent · effort **XS**

`provider.go:31`. `hyperv/provider.go:346-349` mappe `vp.PowerReset` sur la **même branche que Start** → `RequestStateChange(2)` (`live_windows.go:969-970`). Sur une VM en marche : appel rejeté, `ReturnValue` jeté (`live_windows.go:981-986`), `finishTask` → **TaskSucceeded**. L'utilisateur clique Reset, voit « réussi », rien ne redémarre.

### C4 — Fidélité des erreurs · effort **S** · ~3 h

1. Ajouter un champ `code` à la frame de réponse de l'agent (`main_windows.go:352-356`) : `not_found` / `conflict` / `invalid_spec` / `unsupported`.
2. Le remapper en sentinelles typées dans `gateway.Call` (`gateway.go:305-307`).
3. Faire de `errUnavailable` (`provider.go:15`) une erreur mappée en **503**, pas 500.
4. Ne plus écraser le message : `authz/errors.go:63-67` doit préserver le texte des erreurs provider (ou au minimum les logger avec l'ID de corrélation).

### C5 — Honnêteté UI, trois modifications d'une ligne · effort **S** · ~2 h

- `ui/src/views/VirtualMachineDetail.tsx:106` — conditionner l'onglet Monitor à `hasVMCap(caps,'metrics')`. **Arrête immédiatement la boucle de 6×405/min.**
- `VirtualMachineDetail.tsx:1025, :1042, :1090` — passer `gateVMAction('reconfigure', caps, permissions)` à `editBtn`. Noter au passage que `editBtn` avec `gated=true` teste `hotPlug.allowed`, jamais un gate reconfigure : les boutons « Add disk »/« Add adapter »/« Mount ISO » ouvrent un tiroir qui exige `CapReconfigureVM`.
- `VirtualMachineDetail.tsx:109` — conditionner la **liste** snapshots à `hasVMCap(caps,'snapshot')` (les actions sont déjà correctement gardées).

### C6 — Bandeau « agent obsolète » · effort **S**

Les données existent déjà : `hyperv_agents.version` (`0018_hyperv_agents.sql:9`) exposé par `GET /hyperv/agents` (`server/internal/api/hyperv_agents.go:59`). Afficher version + capacités déclarées + version minimale recommandée sur la fiche connexion.

### C7 — `SetOnDisconnect` → `Deregister` · effort **S**

`castor/main.go:216-218` + `vprovider/registry.go:26-34`, ou listing conscient de la santé qui remonte le message honnête de `HealthCheck` (`provider.go:39-48`) au lieu de 500 sur chaque lecture.

---

## 3. Parité fonctionnelle par hyperviseur

Légende : ✅ réel · 🟡 partiel · ❌ absent (et honnêtement non annoncé) · 🔴 **mensonge** (bit annoncé, code inexistant ou succès fabriqué)

| Capacité | HV agent (0.6.0) | HV WinRM (Linux prod) | ESXi | KVM | Xen |
|---|---|---|---|---|---|
| `list_hosts` | 🟡 cache 60 s, 1 hôte | 🟡 1 seul hôte, `NodeState:"Up"` codé en dur (`live_winrm.go:292,304`) | ✅ | 🟡 erreur RPC = liste vide (`live_libvirt.go:253`) | 🟡 `Live:true` en dur (`live_records.go:80`) |
| `list_vms` | ✅ (cache) | ✅ mais 1er disque/NIC seulement (`live_winrm.go:620-621`) | ✅ | ✅ | 🟡 disques/NIC = refs vides |
| `get_vm` | 🟡 `Raw` toujours nil | 🟡 `Raw` synthétisé, O(n) WinRM | 🟡 `Raw` re-sérialisé | ✅ | 🟡 |
| `list_clusters` | ❌ | 🟡 nom + nœuds seulement | ✅ | 🟡 cluster logique synthétique | ✅ |
| `list_storage` | 🔴 pool `local-1` **fabriqué** | 🟡 volumes locaux, pas de CSV/SMB | ✅ | ✅ | 🟡 `HostIDs=["",""]`, `Accessible` en dur |
| `list_networks` | 🟡 type `"external"` en dur | 🟡 Internal/Private **deviné** | 🟡 type `"portgroup"`/VLAN 0 en dur | ✅ (VLAN jamais peuplé) | 🟡 VLAN 0 en dur |
| `create_vm` | ✅ script réel + rollback + vérif | 🔴 sans disque ni NIC, succès factice | 🟡 sans disque ni NIC, succès factice | ✅ (cloud-init, UEFI, vTPM) | 🔴 sans disque ni NIC, succès factice |
| `power_start` | 🟡 `ReturnValue` ignoré | 🟡 erreur avalée → succès | 🟡 idem | 🟡 start sur VM déjà lancée = **reset destructif** | 🟡 idem |
| `power_stop` | 🟡 `ReturnValue` ignoré ; toujours dur | 🟡 toujours `-Force` | 🟡 toujours hard power-off | ✅ agent invité + **vérification d'arrêt** | 🟡 hard_shutdown automatique |
| `power_reset` | 🔴 = start | 🔴 = start | 🔴 = powerOn | 🟡 reset réel seulement si running | 🔴 = start |
| `power_suspend` | 🟡 non vérifié | 🟡 non vérifié | 🟡 non vérifié | 🟡 pause CPU, pas save-to-disk | 🟡 non vérifié |
| `delete_vm` | ✅ vérifié, refus disques partagés | 🟡 succès factice + VHDX orphelins | 🟡 succès factice | 🟡 `DeleteDisks` **ignoré** | 🟡 succès factice, course sur Force |
| `reconfigure_vm` | ❌ (405 honnête) | 🔴 struct jetable | 🔴 struct jetable | 🟡 CPU/RAM réels ; disques/NIC/labels = no-op | 🔴 struct jetable |
| `snapshot` (create) | ❌ | 🟡 succès factice, id inventé | 🟡 succès factice, id inventé | ✅ (quiesce réel) | 🟡 `HasMemory` menti |
| `snapshot` (list) | ❌ | ✅ | ✅ (arbre correct) | ✅ | 🟡 `ParentID` = ref de la **VM** |
| `revert_snapshot` | ❌ | ✅ (erreur → 404 trompeur) | ✅ | ✅ | ✅ |
| `clone` | ❌ | 🔴 VM vide sans disque | 🔴 VM vide sans disque | 🔴 partage le qcow2 source + MAC dupliquée | 🔴 VM vide sans disque |
| `migrate` | ❌ | 🔴 | 🔴 | 🔴 | 🔴 |
| `export` | ❌ (honnête) | 🔴 bit annoncé, erreur dure à 100 % | ✅ (HttpNfcLease) | ✅ (1er disque) | ✅ (XVA) |
| `cluster_topology` | ❌ | 🟡 1 nœud, `Placement` vide | 🟡 `Placement` **toujours** vide | 🟡 mono-nœud | ✅ |
| `node_state` | ❌ | 🔴 `"Up"` en dur | ✅ | 🟡 `Down` inatteignable | 🔴 `Down` inatteignable |
| `metrics` | ❌ (405 honnête) | 🔴 **série synthétique servie pour un hôte réel** | ✅ (PerformanceManager) | ✅ (2 échantillons cpuTime) | ✅ (1 seul point) |
| `events` | ❌ | 🟡 snapshot puis canal fermé | 🟡 poll 5 s (pas EventManager) | ✅ poll 2 s | ✅ `event.from` |
| `console` | ✅ si 0.6.0 (endpoint fictif mais natif OK) | 🔴 bit annoncé, 405 | ❌ | ✅ VNC/SPICE | ❌ |
| `native_console` | ✅ | ✅ (meilleure capacité du build) | ❌ | ❌ | ❌ |
| `network_write` | ❌ (interface absente) | 🔴 bit annoncé, 405 | ✅ vSwitch standard seulement | ✅ | 🟡 VLAN **ignoré** |
| `storage_write` | 🔴 bit annoncé, aucune méthode | 🔴 bit annoncé, 405 | 🟡 identité de volume aveugle au dossier | ✅ | 🟡 param `sr_ref` non vérifié |
| `hotplug` | ❌ | ❌ | ❌ | ✅ (LIVE+CONFIG) | ❌ |
| `guest_agent` | ❌ | ❌ | ❌ | ✅ | ❌ |
| `disk_resize` | ❌ | ❌ | ❌ | ✅ (refus du shrink) | ❌ |
| `maintenance` | ❌ | ❌ | ❌ | 🟡 drapeau en mémoire ; **rapport d'évacuation mensonger** | ❌ |
| `templates` | ❌ | ❌ | ❌ | ✅ (métadonnée libvirt) | ❌ |
| `resource_control` | ❌ | ❌ | ❌ | 🟡 réel mais 2000 MHz codés en dur | ❌ |
| `disk_qos` | ❌ | ❌ | ❌ | ✅ | ❌ |
| `storage_migrate` | ❌ | ❌ | ❌ | ✅ (copy + pivot) | ❌ |
| `failover` | ❌ | ❌ | ✅ (garde-fou cluster mort) | ❌ | ❌ |
| `drs_placement` | ❌ | ❌ | ✅ (seule surface DRS réelle) | ❌ | ❌ |

**Lecture rapide** : KVM est le provider le plus complet et le plus honnête. Le chemin **Hyper-V WinRM**, qui est le chemin Linux de production (`server/internal/hvconnect/factory_other.go:34`), est celui qui ment le plus. Le chemin **agent** ment peu mais ne fait presque rien.

---

## 4. Clusters

### Ce qui marche

- **ESXi** : `ClusterComputeResource` réel avec `DasConfig.Enabled` (HA) et `DrsConfig.Enabled` (DRS) authentiques — `live_vsphere.go:284-300`, `live_convert.go:136-151`. `NodeState` complet et honnête (`vsphere.go:188-196` : maintenance / up / degraded / down).
- **Xen** : pool XAPI natif, `ha_enabled` réel (`live_xapi.go:281-299`, `live_records.go:99-108`). `Topology.Placement` **réellement peuplé** depuis `resident_on` (`xen.go:585-587`) — le seul provider dans ce cas.
- **Hyper-V build Windows** : vrai `root\MSCluster` — `MSCluster_Cluster` + `MSCluster_Node` avec mapping d'état correct (`live_windows.go:438-474`, `:560-602`), et **nil honnête** quand le Failover Clustering est absent (`:441-447`).
- **Couche API** : exemplaire. `server/internal/api/vm.go:83-113`, `vm_failover.go:22-73`, `maintenance.go:22-68` testent systématiquement **l'interface ET le bit** avant dispatch. Les capacités absentes remontent 405, jamais un demi-résultat.

### Ce qui ne marche pas

| Problème | Portée | Preuve |
|---|---|---|
| **`MigrateVM` ne migre rien, nulle part** | KVM, ESXi, Xen, Hyper-V | `kvm.go:709-722`, `esxi.go:471-485`, `xen.go:503-517`, `hyperv/provider.go:514-528` : assignation sur une struct jetable puis `finishTask` → `TaskSucceeded`. Les transports réels sont **du code mort** : `esxi/live_vsphere.go:648` (`RelocateVM_Task`), `xen/live_xapi.go:431` (`VM.pool_migrate`), `kvm/live_libvirt.go:1124` (`DomainMigratePerform3Params`) — zéro appelant |
| **`VM.ClusterID` jamais renseigné** | ESXi, Hyper-V (COM et WinRM) | `esxi/live_convert.go:18-98`, `hyperv/live_windows.go:630-637`, `live_winrm.go:879-889`. Conséquences en cascade : `Topology.Placement` **toujours vide** (`esxi.go:552-555`, `hyperv/provider.go:594-598`) ; `?cluster=<id>` renvoie une liste vide au lieu d'un 400 ; le garde-fou de frontière de cluster du failover ESXi (`esxi.go:832`) est **du code mort** |
| **Hyper-V WinRM ne sait pas énumérer les nœuds** | chemin Linux de prod | `live_winrm.go:307-314` ne cherche que dans `listHosts()`, qui n'interroge que l'hôte connecté (`:606-612`). Un cluster à 3 nœuds s'affiche à **1 nœud possédant toutes les VM** |
| **`EventHostStateChanged` jamais émis** | tous | Le type existe (`types.go:378`) ; aucun provider ne l'émet. Un nœud qui tombe ne produit **aucun événement** → aucun HA piloté par événement n'est constructible |
| **Rapport d'évacuation KVM mensonger** | KVM | `kvm_maintenance.go:59-65` boucle sur `p.MigrateVM` puis annonce « evacuated N running VM(s) to X ». Sauvé aujourd'hui uniquement par le mono-nœud qui force la note honnête `:47` |
| **Pas de persistance cluster** | tous | Aucune table cluster dans les migrations. Lecture directe agrégée à `inventory/inventory.go:191-196`. Honnête, mais : aucun historique, aucune piste d'audit d'un nœud tombé |
| **Écritures réseau/stockage par hôte** | tous | `NetworkSpec` porte un unique `HostID` (`extended.go:95`). Créer un vSwitch sur un nœud ne le crée pas sur les autres → **casse silencieusement la migration à chaud** des VM sur ce réseau |
| **Hyper-V ignore les CSV** | COM et WinRM | `csvOrDefault` (`hyperv/provider.go:751-756`) code en dur `C:\ClusterStorage\Volume1` dans les chemins de disque des VM créées, alors qu'aucune énumération CSV n'existe. Prérequis manquant à toute migration à chaud |
| **Agent** | Hyper-V agent | Aucun support cluster (`hypervagent/provider.go:92, :215-217, :218-220` → `ErrUnsupported`, bits non déclarés). Honnête. La frame d'inventaire (`gateway.go:31-40`) ne transporte que hosts/vms/storage/networks |

---

## 5. Mensonges de capacité

Bits annoncés (donc UI activée) sans code fonctionnel derrière. Classés par gravité.

### Niveau 1 — Fabrication de données présentées comme réelles

| # | Où | Nature |
|---|---|---|
| 1 | `hyperv/provider.go:655-679` | **`GetMetrics` sur le chemin WinRM Linux de production**. `winrmBackend` ne satisfait pas `metricsBackend` (implémenté uniquement dans `live_windows_metrics.go`, `//go:build windows`) → fallback sur une série **inventée** : `CPUPercent = 11+i*5`, `MemLimit = 4 GiB`, `NetRx = i*1500`… Servie à l'onglet Monitor **et au moteur d'alarmes**. Contredit frontalement les garanties écrites dans le même fichier (`provider.go:620-624`, `:651-654`) |
| 2 | `hyperv/live_windows.go:782-791` | `listStorage()` n'exécute **aucune** requête et retourne un pool inventé `{local-1, Local VM Storage, local, Accessible:true}`. Affecte le build COM **et** le chemin agent. De surcroît l'id `local-1` est incompatible avec `ListVolumes`, qui exige un **chemin de dossier** (`live_windows.go:1410-1413`) : le pool listé ne peut jamais être ouvert |
| 3 | `hyperv/live_winrm.go:292, :304` | `NodeState` codé en dur à `"Up"`. `MSCluster_Node.State` jamais interrogé → cette capacité ne peut structurellement **jamais** répondre Down/Paused |
| 4 | `xen/live_records.go:80` | `Live: true` codé en dur → `NodeDown` inatteignable. Un hôte mort du pool est rapporté sain |
| 5 | `hyperv/live_windows.go:802` · `hypervagent` | Chaque switch virtuel étiqueté `"external"` |
| 6 | `esxi/live_convert.go:170-176` | Chaque réseau étiqueté `"portgroup"`, VLAN 0 — un DVPortgroup taggé s'affiche en portgroup standard non taggé |
| 7 | `xen/live_records.go:124-126` | `StoragePool.HostIDs` = `["",""]` (une chaîne vide par PBD) |
| 8 | `kvm/kvm_maintenance.go:59-65` | Rapport « evacuated N running VM(s) to X » alors qu'aucune migration n'a lieu |
| 9 | `hyperv/live_windows.go` `vhdMaxSizeGB` | Parse `"MaxInternalSize"` dans le **`ReturnValue` entier** de `GetVirtualHardDiskSettingData` — le parse ne peut jamais matcher, un VHDX thin de 100 Go s'affiche à sa taille allouée |

### Niveau 2 — Succès fabriqué sur une opération destructive ou structurante

| # | Capacité | Providers | Cause |
|---|---|---|---|
| 10 | `migrate` | **les 4** | struct jetable + `TaskSucceeded` (§4) |
| 11 | `power_reset` | agent, WinRM, COM, ESXi, Xen | mappé sur Start ; `ReturnValue` jeté ; succès rapporté |
| 12 | `reconfigure_vm` | WinRM, COM, ESXi, Xen | mutation d'une struct que `getVM` reconstruit à chaque appel. Aucun `ModifyResourceSettings` / `ReconfigureVM_Task` / `VM.set_VCPUs_max` n'existe. Partiel sur KVM : `AddDisks`/`AddNICs`/`Labels` sont des no-op (`kvm.go:534,546,561`) |
| 13 | `clone` | **les 4** | Hyper-V/ESXi/Xen appellent `createVM` → VM **vide sans disque** vendue comme un clone. KVM crée bien un domaine mais pointe sur le **qcow2 de la source** avec la **même MAC** (corruption garantie si les deux démarrent) |
| 14 | `create_vm` | WinRM, COM, ESXi, Xen | `spec.Disks` et `spec.NICs` construits puis **abandonnés** ; erreur avalée ; `TaskSucceeded` ; l'`EntityID` retourné est un compteur local (`vm-N`, `provider.go:295`), pas le GUID réel |
| 15 | `delete_vm` | WinRM, COM, ESXi, Xen | `ReturnValue`/erreur jetés ; `DeleteOptions.DeleteDisks` **jamais honoré** (KVM inclus, `kvm.go:480`) → disques orphelins avec un rapport de suppression propre |
| 16 | `snapshot` (create) | WinRM, COM, ESXi, Xen | erreur avalée + `TaskSucceeded` ; id retourné fabriqué (`checkpoint-N`/`snapshot-N`) sans rapport avec le snapshot réel. Sur COM, `CreateSnapshot` passe la REF en `VT_DISPATCH`, ce que **le code console du même paquet documente comme rejeté par WMI** (`live_windows_console.go:91-98`) |
| 17 | `power_start` KVM | KVM | un start sur un domaine **déjà en marche** exécute un `DomainReset` — reboot destructif non demandé, rapporté comme un start réussi (`live_libvirt.go:614`) |

**Racine commune de 14/15/16** : le seam `wmiBackend` (`hyperv/provider.go:69-99`) déclare `createVM`/`destroyVM`/`setState`/`createSnapshot` **sans retour d'erreur**, et le même schéma existe dans `esxi.go:42-68` et `xen.go:43-70`. `live_winrm.go:233` range l'échec dans `w.lastErr`, qui n'est **lu nulle part dans le dépôt**.

### Niveau 3 — Bit annoncé, interface absente → 405 au clic

| # | Capacité | Provider | Détail |
|---|---|---|---|
| 18 | `storage_write` | **agent** | Bit posé inconditionnellement (`hypervagent/provider.go:30`), `StorageProvider` non implémenté → 4 endpoints en 405 (`vm_ext.go:102,123,150,171`), UI activée par `rbac.ts:339-350`. **Le seul faux-positif qui survit à la mise à jour de l'agent** |
| 19 | `console`, `network_write`, `storage_write`, `export` | **WinRM** | Annoncés à `live_winrm.go:49` ; les implémentations n'existent qu'en `live_windows.go` sous `//go:build windows`. Les assertions de type (`vm_ext.go:28,53,79,102,123,150,171`, `iso_library.go:132`) échouent silencieusement → 405 alors que l'UI allume les boutons |

### Niveau 4 — Défauts d'honnêteté côté UI

| # | Où | Détail |
|---|---|---|
| 20 | `ui/src/lib/rbac.ts:384, :400, :416` | `gateVMResource`, `gateVMDiskQoS`, `gateVMStorageMigrate` sont **du code mort — zéro import**. Pendant ce temps `ui/src/views/useVMActions.tsx:1329-1336` (allocation de ressources), `:1437-1462` (QoS disque) et `:1464-1476` (migration de stockage) rendent leurs affordances **sans aucun gate**, pour tous les providers. Seul KVM live déclare ces trois capacités → 405 partout ailleurs. C'est exactement la panne que `CapabilityGate.tsx` existe pour empêcher |
| 21 | `ui/src/views/VirtualMachineDetail.tsx:1025` | `editBtn(..., gated = false)` — les deux « Edit Settings » de l'onglet Configure toujours actifs |
| 22 | `VirtualMachineDetail.tsx:106` + `hooks.ts:655` | Onglet Monitor inconditionnel + polling 10 s sans garde |
| 23 | `ui/src` | Les tokens `metrics`, `cluster_topology` et `node_state` ne sont **jamais lus** |
| 24 | `useVMActions.tsx:1564-1566` | Cible de migration de stockage en **champ texte libre** au lieu d'un sélecteur alimenté par `ListStorage` |
| 25 | `VMActions.tsx:381-382, :498-501` | « Shut Down » / « Power Off » / « Restart Guest » / « Reset » — quatre libellés vSphere câblés sur **deux** opérations API. Distinction gracieux/forcé inventée |
| 26 | `VirtualMachineDetail.tsx:850, 867-946` | Carte « Events » de l'onglet Monitor = **journal d'audit** (`api.audit({targetType:'vm'})`), pas les événements hyperviseur. Un opérateur vSphere lira « Events » comme les tâches/alarmes vCenter |

### Surfaces backend sans aucune UI

`POST .../failover` (`vm_routes.go:77-78`, réel sur vSphere) · `GET .../clusters/{id}/placement` (`vm_routes.go:42-43`, DRS réel) · `GET .../templates` (`vm_routes.go:141-142` — client `api.ts:878` **jamais appelé**) · aucune route pour `StreamEvents` ni `NodeState`.

Aggravant : `ui/src/views/VMClusters.tsx:103` affiche une puce « DRS » décorative et `Dashboard.tsx:248` libelle la tuile « HA / DRS », alors que l'endpoint de recommandations n'est **jamais appelé**.

---

## 6. Feuille de route

### Vague 1 — Extension du protocole RPC agent · **L** (3–4 semaines)

C'est ce dont l'hôte client a besoin. **Rappel décisif** : l'agent instancie `hyperv.NewLive` localement (`main_windows.go:229`), donc il a déjà, sur l'hôte, des implémentations WMI **réelles** pour presque tout ce qui manque. Le travail est majoritairement de la tuyauterie, pas du WMI neuf.

Pour chaque méthode, **quatre couches obligatoires** :
1. handler agent — `server/cmd/hyperv-agent/main_windows.go:373-483` (+ token dans le hello `:286`, bump 0.7.0)
2. entrée d'allowlist — `server/internal/agentgateway/gateway.go:275` *(l'oublier = « method not allowed » silencieux)*
3. provider — `server/internal/vprovider/hypervagent/provider.go` (remplacer le stub + poser le bit conditionnellement)
4. UI — gate correspondant

| # | Méthode(s) | Effort | Source locale déjà réelle | Notes |
|---|---|---|---|---|
| 1.1 | `metrics.get` | **S** | `hyperv/live_windows_metrics.go:57-157` (compteurs `Win32_PerfFormattedData_HyperV_*`) | **Priorité absolue.** Débloque graphiques, alarmes (`api/alarms.go:135`) et FinOps (`api/finops.go:87-90`). Remplacer `provider.go:221-223` |
| 1.2 | `vm.get` + `guest.info` | **S** | à écrire : `Msvm_KvpExchangeComponent`, `Msvm_GuestNetworkAdapterConfiguration` | Remplit `Raw`, capacité disque, `NIC.NetworkID`, OS invité, IP. Corrige `live_windows.go:676-696` en amont |
| 1.3 | `storage.volumes` / `.create` / `.delete` | **M** | `live_windows.go:1402/1500/1607` (`Msvm_ImageManagementService.CreateVirtualHardDisk` réel) | Rend `CapStorageWrite` honnête (annulation de C2). **Avantage du chemin agent** : les opérations FS locales sont ici *sur l'hôte*, contrairement au `NewLiveRemote` serveur. Corriger `vhdMaxSizeGB` au passage |
| 1.4 | `net.create` / `net.delete` | **S** | `live_windows.go:1168-1206`, `:1237-1387` (validation `ReturnValue` + `waitSwitchGone`) | Implémenter `vprovider.NetworkWriter` sur `hypervagent` (absent). Corriger `spec.Type` ignoré (`live_windows.go:1276 _ = kind`) et le `Type:"external"` en dur (`:802`). Aucun changement UI : `VMNetworks.tsx:51,104,131` gate déjà sur `network_write` |
| 1.5 | `vm.snapshot.list` / `.create` / `.revert` / `.delete` | **M** | `live_windows.go:992-1027` (list, réel) | ⚠️ **Ne pas proxifier** `hyperv.Provider.Snapshot` tel quel : succès factice (`provider.go:451-452`) et REF passée en `VT_DISPATCH` (`live_windows.go:1030-1053`). Corriger le backend (`path(vmObj)`, `Msvm_VirtualSystemSnapshotSettingData` avec `ElementName`, polling `Msvm_ConcreteJob`, propagation `ReturnValue`) **avant** d'exposer. `DeleteSnapshot` n'existe sur aucun build |
| 1.6 | `cluster.list` / `cluster.topology` / `node.state` | **M** | `live_windows.go:438-474`, `:560-602` (MSCluster réel) | `node.state` est le moins cher : les `Host` sont **déjà dans le cache** (`provider.go:50-56`), dérivable sans nouveau RPC. Étendre la frame d'inventaire (`gateway.go:31-40`) avec `Clusters`. Renseigner `ClusterID`/`vmsOnHost` par nœud pour que `Placement` cesse d'être vide |
| 1.7 | `vm.reconfigure` | **L** | **rien** — code WMI neuf | `Msvm_VirtualSystemManagementService.ModifyResourceSettings` (proc/mem) + `AddResourceSettings` (nouveaux devices) + polling de job. ⚠️ **Ne jamais proxifier** `hyperv/provider.go:382-429` (no-op sur struct jetable) |
| 1.8 | frame `event` (push) + fan-out gateway | **M** | `live_windows_metrics.go:277-331` (poller réel `EnabledState`) | Changement **bilatéral** : `gateway.go:211-238` ferme la socket sur tout type de frame inconnu. Ajouter un registre de diffusion, puis `hypervagent.StreamEvents` |
| 1.9 | Pagination de l'inventaire | **S** | — | Cap 1 MiB des deux côtés (`gateway.go:23`, `main_windows.go:274`) contre 10 000 VM annoncées (`gateway.go:214`) : un gros hôte **coupe la connexion** au lieu de paginer |
| 1.10 | `vm.clone` | **L** | **rien** | `Export-VM` + `Import-VM -Copy -GenerateNewId`. ⚠️ Ne pas proxifier `hyperv/provider.go:479-510` |
| 1.11 | Route HTTP mTLS d'upload (export) | **L** | `live_windows.go:1718-1801` (streaming VHDX réel) | Impossible sur le canal JSON (cap 1 MiB). Miroir du download ISO existant (`gateway.go:82,104-121`), authentifié par `authenticatedAgent` (`gateway.go:94-102`) |

**Fichiers touchés en vague 1** : `server/cmd/hyperv-agent/main_windows.go` · `server/internal/agentgateway/gateway.go` · `server/internal/vprovider/hypervagent/provider.go` · `server/internal/vprovider/hyperv/live_windows.go` · `live_windows_metrics.go` · `live_windows_console.go` · `server/internal/vprovider/hyperv/provider.go` · `ui/src/views/VirtualMachineDetail.tsx` · `ui/src/lib/rbac.ts` · `build.ps1`

### Vague 2 — Supprimer les succès factices du cœur Hyper-V · **L**

Élargir le seam `wmiBackend` (`hyperv/provider.go:69-99`) : `createVM`/`destroyVM`/`setState`/`createSnapshot` doivent **retourner `error`**. Supprimer `lastErr` (`live_winrm.go:233`, jamais lu). Remplacer `finishTask` (`provider.go:151-155`) par une variante qui produit `TaskFailed` avec le message. Vérifier `ReturnValue` et poller `Msvm_ConcreteJob` partout (`live_windows.go:981-986`, `:934`, `:1048`).
*Fichiers* : `hyperv/provider.go`, `live_winrm.go`, `live_windows.go`. **Appliquer ensuite le même patron à `esxi.go:42-68` et `xen.go:43-70`.**

### Vague 3 — Migration réelle sur les 4 providers · **M**

Ajouter un seam optionnel `migrateBackend` (calqué sur `failoverBackend`/`metricsBackend`) et **appeler le code déjà écrit** : `esxi/live_vsphere.go:648`, `xen/live_xapi.go:431`, `kvm/live_libvirt.go:1124`. **Erreur dure quand `backend.isLive()` et qu'aucun hook n'est câblé** — exactement le patron d'`ExportVM` (`hyperv/provider.go:556-562`), qui est la référence du dépôt en matière de non-mensonge.
Prérequis KVM : résolution `targetHost` → URI libvirt de destination (aujourd'hui un seul nœud est modélisé, `live_libvirt.go:268`). Hyper-V : neuf (`Msvm_VirtualSystemMigrationService`).
Corriger aussi le commentaire faux de `live_vsphere.go:647` et l'évacuation KVM (`kvm_maintenance.go:59-65`).

### Vague 4 — `power_reset` réel · **S** (4 × ~2 h)

Xen : branche `psReset` → `VM.hard_reboot` (`xen.go:335-338`, `live_xapi.go:347-369`). ESXi : `vm.Reset` (`esxi.go:308`). Hyper-V : `RequestStateChange(10/11)` (`hyperv/provider.go:346-349`). KVM : `DomainReset` avec précondition d'état (`kvm.go:457`).

### Vague 5 — Clone réel · **L** (4 × 1 semaine)

ESXi `vm.Clone` + `VirtualMachineCloneSpec` · Xen `VM.clone`/`VM.copy` · KVM `StorageVolCreateXMLFrom` (ou backing qcow2 pour `Linked`) **+ régénération MAC** · Hyper-V `Export-VM`/`Import-VM`.

### Vague 6 — Reconfigure réel ESXi/Xen · **L**

ESXi `ReconfigureVM_Task` + `VirtualDeviceConfigSpec` (`esxi.go:343-390`) · Xen `VM.set_VCPUs_max` / `set_memory_limits` / `VDI.create` / `VBD.create` / `VIF.create` (`xen.go:372-420`). Débloque mécaniquement `hotplug`, `disk_resize` et `resource_control` sur ces deux providers, qui partagent la même primitive manquante.

### Vague 7 — Import : débloquer V2V et la restauration · **L**

**Trou le plus large du contrat** : `CapExport` n'a **aucune contrepartie**. Les deux pipelines de déplacement de données créent des VM **vides** :
- `server/internal/migrate/migrate.go:199` fait `io.Copy(io.Discard, pr)` — **jette les octets** ; `mapToTargetSpec` (`:372-382`) construit un `DiskSpec` sans `SourcePath` → `migrate.go:210` crée une VM blanche à la bonne taille.
- `server/internal/backup/backup.go:599-609` stocke le disque converti réel dans `tmpPath`, puis `:636-638` construit un `DiskSpec` sans `SourcePath` et `:604` `defer os.Remove(tmpPath)` le **supprime**.
- `DiskSpec.SourcePath` n'est posé que par `server/cmd/kvmprobe/main.go` et lu que par `kvm/kvm.go:422,538`.

*Travail* : `CapImport` dans `capability.go` + `ImportProvider` dans `extended.go` (`ImportDisk(ctx, storageID, name, format, size, io.Reader)`), puis câbler `migrate.go:381` et `backup.go:637`.

### Vague 8 — Honnêteté et surfaces manquantes côté UI · **M**

Brancher les 3 gates morts (`rbac.ts:384,400,416`) sur `useVMActions.tsx:1329,1437,1464` · gate reconfigure sur `editBtn` · gate `metrics`/`cluster_topology`/`node_state` · sélecteur de stockage au lieu du champ libre (`:1564`) · **ajouter le token `failover`** à `ui/src/lib/types.ts:1192-1228` + `api.vmFailover` + entrée de menu · **panneau de recommandations DRS** sur la fiche cluster (l'endpoint est réel et complet) · galerie de templates (`api.ts:878` sans appelant) · renommer la carte « Events » en « Journal d'audit » tant que les événements hyperviseur ne sont pas routés · fusionner les libellés power dupliqués.

### Vague 9 — Remettre le chemin WinRM à niveau · **L**

`metricsBackend` sur `winrmBackend` (`Get-CimInstance Win32_PerfFormattedData_HyperV_*` / `Measure-VM`) — **et d'ici là, retourner une série VIDE quand `isLive()`**, jamais la boucle synthétique de `provider.go:658-679` · `MSCluster_Node` sur WinRM (état + énumération des pairs) · CSV et partages SMB dans `listStorage` · lever le `Select-Object -First 1` sur disques et NIC (`live_winrm.go:620-621`) · résoudre le N+1 : `hyperv.go:242` appelle `listSnapshots` par VM, soit **1+N allers-retours WinRM** par `ListVMs` · **retirer les bits `console`/`network_write`/`storage_write`/`export` de `liveFullCaps` (`live_winrm.go:49`) tant que le code n'existe pas**.

### Vague 10 — Combler l'écart concurrentiel · **XL**

Voir §7. Ordre de priorité recommandé : CBT/incrémental → passthrough GPU/PCI → firewall par VM → HA auto-restart → affinity/anti-affinity → autostart/boot order.

---

## 7. Ce qui manque face à la concurrence

Fonctionnalités **totalement absentes du modèle de capacités** — pas un bit, pas une interface, pas un champ. Aucun audit par capacité ne peut les détecter, puisqu'il n'y a rien à auditer.

| Domaine | Ce qu'ont vCenter / Proxmox / XO / Prism | Où ça devrait vivre dans UniHV |
|---|---|---|
| **Import de disque** | Toutes les plateformes | `CapImport` + `ImportProvider` (`capability.go`, `extended.go`) ; câbler `migrate.go:381`, `backup.go:637`. **Bloquant pour V2V et restauration** |
| **CBT / sauvegarde incrémentale** | vCenter CBT, Proxmox dirty-bitmaps, XO CBT | `ChangedBlockProvider.QueryChangedBlocks(vmID, diskID, sinceChangeID)` + `CapCBT`. Aujourd'hui `backup.go:436` refait une **copie complète à chaque cycle**, à perpétuité |
| **Passthrough GPU / PCI / vGPU** | DirectPath I/O, NVIDIA vGPU, `hostpci`, XCP-ng | `VMSpec.HostDevices` + `PassthroughProvider` + `CapDevicePassthrough` ; KVM `<hostdev>` (`live_libvirt.go:2718`), ESXi `VirtualPCIPassthrough`, Hyper-V DDA |
| **Firewall par VM / microsegmentation** | Firewall natif Proxmox, NSX DFW, Prism Flow | `FirewallProvider` + `CapFirewall` ; KVM `nwfilter`/`<filterref>`, Xen VIF locking. **Zéro occurrence de `firewall`/`security_group` dans tout le dépôt** |
| **Affinité / anti-affinité** | `ClusterAffinityRuleSpec`, groupes HA Proxmox | `AffinityRule` + `AffinityProvider` + `CapAffinityRules`. Aujourd'hui le mot n'apparaît **qu'en commentaire** (`extended.go:327`) : le DRS ne peut être contraint, le failover peut co-localiser une paire répliquée |
| **HA automatique** | Redémarrage auto, priorités, réponse à l'isolation, admission control | `HAConfigProvider` + orchestrateur. `Cluster.HAEnabled` est en **lecture seule** ; `CapFailover` est un déclenchement **manuel** ; `EventHostStateChanged` n'est jamais émis, donc rien ne pourrait piloter un watchdog |
| **Autostart / ordre de démarrage / boot order** | `onboot`+ordre Proxmox, Autostart Manager vCenter | `VMSpec.BootOrder`, `Autostart`, `StartDelaySec` + `CapAutostart`. Conséquence actuelle : **un redémarrage d'hôte géré par UniHV ne relance aucune VM** |
| **Cycle de vie hôte** | `RebootHost_Task`, patching, ajout/retrait de nœud | `HostLifecycleProvider` + `CapHostPower`. Les hôtes sont aujourd'hui des objets en lecture seule + un drapeau maintenance |
| **Santé matérielle hôte** | Capteurs (température, ventilateurs, PSU, RAID) | `Host.Sensors` + `HostHealthProvider`. Alimenterait le moteur d'alarmes, qui ne connaît que 5 métriques (`alarms.go:83-87`) |
| **Cycle de vie datastore / pool** | Créer/monter un NFS, iSCSI, SMB, pool libvirt | `StoragePoolManager` + `CapStoragePoolWrite`. `CapStorageWrite` ne couvre que les volumes **dans** un pool existant → un hôte neuf ne peut pas recevoir de stockage depuis UniHV |
| **Console série** | xterm.js Proxmox, série vCenter/XO | `ConsoleSerial` dans `extended.go:21-26` + `<serial type='pty'>` dans `renderDomainXML`. Aucune console de secours pour un invité Linux headless |
| **Capture d'écran VM** | `DomainScreenshot`, `CreateScreenshot_Task`, vignettes XO/Proxmox | `ScreenshotProvider` + `CapScreenshot`. **La brique existe déjà** (thumbnail Hyper-V), simplement non exposée hors session console interactive |
| **Exécution et transfert de fichiers dans l'invité** | `GuestOperationsManager`, `guest-exec`, PowerShell Direct | Étendre `GuestAgentProvider` (aujourd'hui : `GuestInfo` seul) derrière un bit `CapGuestExec` **séparé** — privilège bien supérieur, à gérer distinctement dans `authz/rbac.go` |
| **VLAN et QoS par NIC** | `tag=`/`rate=` Proxmox, NIOC, VIF QoS XO | `NICSpec.VLAN`/`TrunkVLANs` + `NICQoS` + `CapNetworkQoS`. `NICSpec` (`types.go:279-283`) n'a que `NetworkID`, `Model`, `MAC`. Asymétrie notable : `CapDiskQoS` existe, pas d'équivalent réseau |
| **Switch distribué / SDN overlay** | vDS, zones SDN VXLAN/EVPN, NSX | `DistributedSwitchProvider` + `CapDistributedSwitch`. `NetworkSpec` porte un `HostID` **unique** — structurellement per-host |
| **Personnalisation invité (token)** | — | `VMSpec.CloudInit`/`Sysprep` **existent** (`types.go:204,217`) mais **aucun token**. L'agent les refuse à l'exécution (`main_windows.go:695-697`) — refus honnête qu'aucun gate pré-vol ne peut exprimer. Idem `VMSpec.CPU`, `TPM`, `SecureBoot` |
| **Pools de ressources et quotas** | Pools vCenter avec réservations et admission control | `VMSpec.ResourcePoolID` + `ResourcePoolManager` + `CapResourcePools`. Aujourd'hui purement applicatif : appartenance par label `unihv.pool=<id>` (`0009_resource_pools.sql`), quotas « soft » (`0012_tenant.sql:25-29`) |
| **Tags de première classe** | Tags+Catégories vAPI, catégories Prism, tags XO | Taxonomie en base + `TagProvider` + `CapTags`. Aujourd'hui un `map[string]string` non typé, **déjà détourné** comme canal latéral pour `unihv.qos.*` et `unihv.template` (`extended.go:277-278`) — collision garantie avec les tags utilisateur |
| **Chiffrement des disques VM** | VM Encryption + KMS, LUKS | `DiskSpec.Encryption` + `CapDiskEncryption` + seam KMS. Le seul chiffrement actuel protège l'**artefact de sauvegarde** (`backup.go:727-748`), pas le disque en fonctionnement |
| **Alarmes natives de l'hyperviseur** | AlarmManager vCenter, messages XAPI | `AlarmProvider` + `CapNativeAlarms`. Une alarme vCenter déjà déclenchée est **invisible** dans UniHV |
| **Migration multi-dimensionnelle** | Cross-vCenter vMotion, cross-pool XO, bande passante | `MigrateOptions` (`vprovider.go:164-167`) = `Live bool` + `TargetStorage` seulement. Pas de cluster cible, provider cible, réseau de migration, cap de bande passante ni priorité |
| **Réglages matériels fins** | Bus de disque, USB, watchdog, virtualisation imbriquée, hugepages, vNUMA, pinning CPU | Aucun n'existe. Le bus de disque est **codé en dur en virtio**. Minimum acceptable : rejeter en `ErrInvalidSpec` plutôt que d'ignorer silencieusement |

---

## Ce qui est déjà bon — à ne pas casser

- **`ExportVM` sur Hyper-V** (`hyperv/provider.go:556-562`) : erreur dure quand le backend est live et que le hook n'est pas câblé, verrouillée par `TestExportVM_LivePathNeverPlaceholder`. **C'est le patron de référence du dépôt** ; `MigrateVM` doit le copier.
- **Console native Hyper-V** (`live_windows_console.go`, `live_winrm_console.go`) : chaque `ReturnValue` vérifié, ids validés en GUID avant WQL, double échappement `wqlEscape`+`psQuote`, aucun frame factice. La meilleure capacité du produit.
- **Couche API cluster/failover/maintenance** : teste systématiquement l'interface **et** le bit avant dispatch (`api/vm.go:83-113`, `vm_failover.go:29,61`, `maintenance.go:28,57`).
- **`gateway.HasCapability`** (`gateway.go:264-269`) : lit la session vivante, jamais les métadonnées DB périmées. Le commentaire `:262-263` est exact.
- **KVM live** : `hotplug`, `disk_resize`, `disk_qos`, `storage_migrate`, `templates`, `guest_agent`, `network_write`, `storage_write` sont tous authentiques et complets, avec un `PowerStop` **vérifié** (`live_libvirt.go:988`) — le seul provider qui ne peut pas signaler un arrêt réussi qui ne l'est pas.
- **`vm.create` / `vm.delete` de l'agent 0.6.0** (`main_windows.go:688-841`) : rollback complet, vérification post-opération, refus explicite des specs non supportées, aucun script transmis via le canal RPC.
- **DRS ESXi** (`live_vsphere_placement.go:50-124`) : liste vide honnête quand DRS est désactivé ou le cluster équilibré, rien d'inventé.
- **`CapabilityGate` + les 14 helpers `gateVM*`** : l'architecture de grisage pré-clic est correcte. Le problème n'est pas le design, c'est la **couverture** (3 gates morts, 4 affordances non gardées).
