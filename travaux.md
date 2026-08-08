## Agent Windows Hyper-V mTLS — implémentation locale

- ✅ Migration 0018 : identités agents, empreintes/expiration/révocation certificats et jetons d'enrôlement hashés à usage unique.
- ✅ PKI interne ECDSA, CSR signé, certificat client court, identité URI liée à l'agent, TLS 1.3 et contrôle de révocation à la connexion.
- ✅ Gateway WebSocket mTLS dédié, heartbeat borné, limites de trame et RPC allowlist sans PowerShell générique.
- ✅ Service Windows natif : clé privée générée et conservée sous ACL locale, WMI Hyper-V direct, inventaire réel et opérations power.
- ✅ Provider agent intégré à l'inventaire UniHV ; agent déconnecté = erreur explicite, jamais un faux inventaire vide.
- ✅ UI : liste, heartbeat, création/téléchargement d'un bundle court et révocation.
- ✅ Binaire local `dist/UniHV-HyperV-Agent.exe` construit (windows/amd64) ; suite Go complète et build UI validés.
- ⏳ À valider sur l'hôte Azure réel après rotation du mot de passe exposé et création du VPN privé.
- ⏳ Export VHDX streaming + SHA-256 bout en bout à implémenter avant validation complète des backups/migrations Hyper-V.

# Travaux UniHV

Ce fichier coordonne les tâches restantes pour rendre l'application UniHV 100 % fonctionnelle en production.
Il est conçu pour être utilisé par les agents experts et par l’équipe QA.

## 0. Journal de coordination (coordination-lead)

- **2026-08-06 — architecture agent Windows Hyper-V mTLS acceptée** :
  - Le chemin de production retenu est un service Windows qui initie une connexion
    sortante mTLS vers un gateway UniHV ; aucun port WinRM/DCOM/SMB/agent ne sera
    exposé en entrée sur l'hôte Azure.
  - Décisions verrouillées : TLS 1.3, CSR et clé privée générées côté Windows,
    certificat court avec rotation, enrôlement à usage unique, révocation immédiate,
    RPC en liste blanche sans PowerShell arbitraire, opérations mutantes vérifiées
    contre WMI et streaming VHDX avec SHA-256 de bout en bout.
  - ADR : `docs/adr/ADR-UNIHV-003-hyperv-agent-mtls.md`.
    Runbook : `docs/runbooks/hyperv-agent-mtls.md`.
  - Pour la recette locale Azure, le seul prérequis réseau externe restant est un
    chemin VPN privé de l'agent Azure vers le gateway UniHV TCP 9443. WinRM reste
    fermé ; l'adresse publique Azure et ses identifiants ne doivent pas être utilisés
    comme architecture de production.

- **2026-08-06 — validation locale réelle KVM + conteneurs** :
  - Cause de l'inventaire KVM vide identifiée et corrigée : le pont Windows→WSL
    conservait un timeout de 5 s sur la socket libvirt établie et détruisait la
    session pendant l'initialisation d'UniHV. Le pont durable est désormais
    `scripts/libvirt_bridge.py` et retire ce timeout après connexion.
  - Inventaire API direct et unifié prouvé : **5 VM réelles**, **1 host KVM**,
    **1 stockage**, **1 réseau**, **29 workloads conteneur**. Aucun mock.
  - Les erreurs RPC d'inventaire libvirt sont maintenant propagées au lieu d'être
    transformées en liste vide réussie.
  - Cycle réel réversible sur `w11` prouvé : stopped → running → stopped.
    Un faux succès d'arrêt a été détecté puis corrigé : l'API attend maintenant
    l'état libvirt terminal, essaie guest-agent/ACPI/plain shutdown, puis applique
    le fallback hard-stop avant de déclarer la tâche réussie. Validation finale :
    arrêt confirmé en 11,5 s et état API/libvirt `stopped`.
  - Rebranding visible professionnel : produit **UniHV**, attribution conservée
    « Powered by Castor by Leonard », métadonnées de conteneur et version locale
    corrigées. Le fil d'Ariane couvre toutes les sections et affiche notamment
    `UniHV / Virtual Machines` au lieu d'un titre par défaut ambigu.
  - Gate finale verte : build UI, **27/27 tests UI**, `go test ./server/...` et
    `go vet ./server/...`. Image locale `unihv-2026.08.06` saine et inspectée.
    Smoke live après redéploiement : connexion KVM `connected`, **5 VM directes**,
    **5 VM / 29 conteneurs / 1 host** dans l'inventaire unifié, `w11` toujours
    `stopped`, WebSocket `Live`, aucune erreur provider/panic/fatal dans les logs.
    Le navigateur confirme le titre, la version, le fil d'Ariane et les 5 VM.
  - Console intégrée réelle prouvée de bout en bout sur `Alpine` : endpoint VNC
    `host.docker.internal:5900` joignable depuis `unihv-guacd`, négociation
    **RFB 3.8**, WebSocket Guacamole ouvert, réception de trames PNG réelles et
    état navigateur `Connected`. Aucun écran ni flux simulé.
  - Monitoring réel prouvé sur la même VM : l'API libvirt remonte CPU, mémoire
    (542 597 120 / 2 147 483 648 octets), réseau et disque horodatés ; l'onglet
    Monitor actualise les deltas réels (CPU ~1,6–1,7 %, mémoire 25,3 %) et affiche
    explicitement `no traffic` / `no I/O` lorsque les compteurs ne bougent pas.
  - Backup KVM réel prouvé, sans restauration destructive : le backend filesystem
    local `/data/vm-backups` est testé puis enregistré `connected`; `db-server-01`
    (arrêtée) est exportée vers le backup `ff84fbe5-ad41-4ad7-b04c-c8fcdd1a20c8`,
    statut `completed`, 1 disque / 196 736 octets. L'artifact commence par la
    signature qcow2 `51 46 49 fb`; `qemu-img info` confirme qcow2 8 GiB virtuels,
    `corrupt: false`, et le manifest réel est présent. Aucun snapshot temporaire
    n'est resté sur la VM. Aucun placeholder.
  - Les affirmations historiques ci-dessous datées de juin sont conservées comme
    journal mais sont supersédées par ce point pour l'état local actuel.

- **2026-06-08 (soir)** — Hosts réels **Xen / ESXi / Hyper-V disponibles DEMAIN MATIN**.
  Stratégie validée avec l'owner :
  - **Ce soir** : écrire le VRAI code d'export live (Hyper-V VHDX via WMI, ESXi OVF/VMDK via
    govmomi HttpNfcLease, Xen XVA via XAPI) + SMTP réel. Validation contre les simulateurs
    officiels (vcsim, wire XAPI, WMI fake) + build/tests verts. **Aucun faux succès** : tant
    qu'un host réel n'a pas confirmé, le live renvoie une erreur claire si l'export ne peut
    pas réellement streamer — jamais de placeholder.
  - **Demain matin** : brancher les 3 hosts réels (IP + identifiants fournis par l'owner),
    créer les connexions hyperviseur dans l'app, et **prouver chaque export en réel**.
  - Réel confirmé aujourd'hui : **KVM/libvirt uniquement** (host WSL local).

## 0bis. Avancement (2026-06-08 soir) — code écrit, validé hors-host

| Tâche | Statut | Preuve |
|---|---|---|
| `alarms-expert` SMTP réel | ✅ FAIT + prouvé | net/smtp réel, mdp scellé (migration 0011), email-stub gardé pour CI. **MailHog a reçu un vrai mail** (from/to/subject OK) ; mauvais host → erreur claire. UI SMTP + bouton Test. |
| `hyperv-expert` ExportVM live | ✅ code écrit, ⏳ host demain | Export-VM/VHDX via WMI (HostResource→stream vhdx) ; VM allumée → ErrConflict clair ; hook windows-tagged ; jamais de placeholder en live. Compile linux+windows. |
| `esxi-expert` ExportVM live | ✅ code écrit + prouvé vs vcsim, ⏳ host demain | HttpNfcLease govmomi (vm.Export→lease→stream) ; vcsim streame de vrais octets (≠ placeholder). |
| `xen-expert` ExportVM live | ✅ code écrit + prouvé vs wire, ⏳ host demain | GET /export?session_id&uuid (XAPI) streame le body XVA ; httptest prouve vrais octets ; 403/404 → erreurs claires. |
| `kvm-expert` export | ✅ déjà fait | file-backed qcow2 = export réel (qemu-img + StorageVolDownload RPC) ; non-file → ErrUnsupported clair. |
| Placeholders export (KVM/ESXi/Xen/HyperV) | ✅ confinés aux backends sim/tests | plus jamais sur le chemin live. |

## 0quater. Audit + correctifs console native Hyper-V (2026-08-08)

Audit du lot « console native » (extended.go / live_winrm_console.go / live_windows_console.go).
Vérifications rejouées : build linux + `GOOS=windows` OK, `go vet` OK sur les deux, `go test ./server/...` OK,
`ui`: `tsc -b` + `eslint` + `vitest` OK.

Schéma WMI vérifié DIRECTEMENT (`Get-CimClass` / MOF amendé sur `root\virtualization\v2`), pas de mémoire :

| Fait vérifié | Conséquence |
|---|---|
| `Msvm_Mouse` **n'existe pas** ; la classe est `Msvm_SyntheticMouse` | Le chemin COM cherchait la mauvaise classe → « no synthetic mouse » pour TOUTE VM. Corrigé. |
| `SetButtonState(ButtonIndex uint32 /*1-based*/, IsDown bool)` — 2 paramètres | Le chemin COM passait un masque en 1 seul argument. Corrigé (boucle 1..3). |
| `SetAbsolutePosition` : *"The new horizontal position of the mouse cursor, **in pixels**"* | Les 3 chemins envoyaient les pixels de la VIGNETTE (image redimensionnée) → pointeur au mauvais endroit. Corrigé : position normalisée 0..65535 côté API, ré-étalée côté host via `Msvm_VideoHead.Current{Horizontal,Vertical}Resolution`. |
| `GetVirtualSystemThumbnailImage.TargetSystem` est un `Reference` | En IDispatch tardif un REF se passe par `__PATH` (cf. `DestroySystem`), pas par l'objet. Corrigé. |
| `Msvm_VideoHead.SystemName` existe | Permet le repli par filtre si l'association VM→VideoHead est absente. |

Corrigé aussi :
- **Injection WQL** (`live_winrm_console.go`) : l'id ne traversait qu'un seul échappement (PowerShell) alors qu'il finit dans un littéral WQL ; et `getVM` résout aussi par **nom** de VM (contrôlé par l'opérateur). Une VM nommée `a' OR Name LIKE '%` pouvait viser le framebuffer/clavier d'une AUTRE VM. Désormais : GUID d'inventaire faisant autorité + regex `safeVMID` + `wqlEscape` **et** `psQuote`. Test : `TestPSConsolePreambleNeutralizesQuoteInjection`.
- **Débit d'entrée** : chaque événement souris = un process PowerShell (distant en WinRM). Le mouvement est maintenant throttlé (UI, 60 ms) puis **coalescé** côté serveur (le plus récent gagne) ; clics/touches/C-A-D jamais coalescés.
- **Erreur de frame transitoire** : ne ferme plus la session au premier échec (VM qui boote / change de mode vidéo) — 5 échecs consécutifs avant fermeture, bandeau « retrying… » côté UI.
- `wqlEscape` déplacé dans `provider.go` (sans build tag) : un seul échappeur partagé windows/WinRM.

⚠️ **Agent Windows : redéploiement requis.** Le protocole `console.mouse` passe en position normalisée (`x`,`y`,`absMax`) — hello agent `0.6.0`. Un agent < 0.6.0 renvoie une erreur explicite (« gateway older than this agent? ») au lieu de cliquer au mauvais endroit ; frame et clavier continuent de fonctionner.

**Reste à prouver sur host réel** (rien de tout cela n'est prouvable hors host) : une frame réelle non noire, un clic qui atterrit au bon pixel, Ctrl+Alt+Del sur l'écran de login.

### 0ter. Point de coordination immédiat

- **2026-06-08 22:35** — `coordination-lead` a vérifié le code local :
  - `go test ./server/internal/alarms ./server/internal/api` passe dans Docker.
  - `cd ui && npm run build && npm test` passe localement.
  - Le conteneur `unihv` est en service et l’API santé répond `200`.
- Les agents sont désormais ordonnés de démarrer les tâches suivantes :
  - `hyperv-expert` : vérification finale de `server/internal/vprovider/hyperv/provider.go`, tests live et attente host réel.
  - `esxi-expert` : finaliser `server/internal/vprovider/esxi/esxi.go`, tests `govmomi` + host réel.
  - `xen-expert` : finaliser `server/internal/vprovider/xen/xen.go`, tests XAPI + host réel.
  - `alarms-expert` : vérifier le canal SMTP réel dans `server/internal/alarms/alarms.go`, ajouter tests d’envoi.
  - `frontend-engineer` : auditer `ui/src/views/Alarms.tsx` + `ui/src/lib/types.ts`, s’assurer que l’UI n’expose que les actions réellement supportées.
  - `qa-engineer` : préparer la liste de vérification live et documenter les étapes de test sur `http://localhost:8080/`.
  - `coordination-lead` : mise à jour du document toutes les 10 minutes, vérification des livrables et arbitrage.

**À PROUVER DEMAIN MATIN sur les hosts réels (Xen/ESXi/Hyper-V fournis par l'owner) :**
- Brancher chaque host (IP + identifiants) → créer la connexion hyperviseur dans l'app.
- Hyper-V : VM arrêtée → stream VHDX byte-identique (sha256) ; VM allumée → erreur "stop/checkpoint".
- ESXi : `vm.Export()` (ExportVm complet) marche directement (pas le fallback snapshot) ; tailles réelles.
- Xen : `session.login` réel → GET /export → vrai XVA importable ; comportement VM allumée ; chunked (SizeBytes=-1).

## 1. État actuel constaté

- L’application fonctionne déjà dans Docker sur `http://localhost:8080/`.
- Le backend Go et l’UI sont présents, avec une base Castor importée et des fonctions hyperviseur actives.
- Les documents de progression indiquent un socle très avancé, mais le code source montre encore des bouches d’aération critiques :
  - `server/internal/vprovider/hyperv/provider.go` : export Hyper-V live encore `ErrUnsupported`.
  - `server/internal/vprovider/esxi/esxi.go` : export ESXi live encore `ErrUnsupported`.
  - `server/internal/vprovider/xen/xen.go` : export Xen live encore `ErrUnsupported`.
  - `server/internal/alarms/alarms.go` : canal `email-stub` uniquement journalisé, pas de SMTP réel.
  - `server/internal/vprovider/kvm/kvm.go` : export KVM non-file backed disks renvoie une erreur claire, ce qui est acceptable, mais doit être validé comme comportement final.

## 2. Objectif global

Faire en sorte que l’application soit :
1. déployable et fonctionnelle dans Docker Desktop,
2. vérifiée sur une connexion Hyper-V / KVM réelle,
3. exempte de faux succès en production,
4. dotée de notifications email réelles,
5. couverte par des tests de build, API et validation live.

## 3. Priorités immédiates

1. Vérifier et valider l’état réel des exports de VM pour Hyper-V, ESXi et Xen.
2. Implémenter les exports live manquants (VHDX / OVF/VMDK / XVA).
3. Remplacer `email-stub` par un vrai canal SMTP configurable tout en conservant un mode stub pour CI hors ligne.
4. Valider le comportement KVM export pour disques non-file, en documentant le cas d’usage et l’erreur.
5. Exécuter la chaîne de vérification finale : Go build + tests Docker, UI build + tests, et validation live via `virsh` / app web.

## 4. Agents et responsabilités

### 4.1 Agent `hyperv-expert`

Objectif : supprimer la dernière implémentation stub pour Hyper-V et livrer un export réel.

Tâches :
- Fichier principal : `server/internal/vprovider/hyperv/provider.go`
- Implémenter `ExportVM()` pour la route live Hyper-V `Export-VM` / VHDX streaming via WMI.
- Ajouter ou compléter les tests dans `server/internal/vprovider/hyperv/hyperv_conformance_test.go`.
- Vérifier que le comportement live retourne bien un flux de données réelles, pas un placeholder.
- Mettre à jour le contrat `CapabilityMatrix` si nécessaire.

### 4.2 Agent `esxi-expert`

Objectif : rendre l’export ESXi réel et non plus un placeholder.

Tâches :
- Fichier principal : `server/internal/vprovider/esxi/esxi.go`
- Implémenter `ExportVM()` avec `govmomi` HttpNfcLease / VMDK export.
- Ajouter une gestion d’erreur claire si le host ne supporte pas l’export.
- Ajouter des tests unitaires / de conformance en `server/internal/vprovider/esxi`.

### 4.3 Agent `xen-expert`

Objectif : rendre l’export Xen réel.

Tâches :
- Fichier principal : `server/internal/vprovider/xen/xen.go`
- Implémenter l’export live XAPI/XVA via un HTTP handler ou streaming direct.
- S’assurer que la route renvoie une erreur claire en cas de refus ou d’absence de fonctionnalité.
- Ajouter tests correspondants.

### 4.4 Agent `kvm-expert`

Objectif : valider le comportement d’export KVM et fermer les cas limites.

Tâches :
- Fichier principal : `server/internal/vprovider/kvm/kvm.go`
- Revoir `ExportVM()` et `exportDisk()` pour confirmer que :
  - les disques file-backed qcow2 sont exportés réellement via `qemu-img`.
  - les disques non-file (block/RBD/iSCSI) échouent proprement avec `ErrUnsupported`.
- Documenter précisément ce comportement et ajouter un test live si possible.
- Si possible, identifier si un chemin d’export réseau peut être ajouté pour ces sources.

### 4.5 Agent `alarms-expert`

Objectif : activer un canal email réel et retirer le seul mode stub en production.

Tâches :
- Fichier principal : `server/internal/alarms/alarms.go`
- Ajouter un vrai émetteur SMTP configurable (`SMTP server`, port, login, from, TLS).
- Conserver `email-stub` comme option de test/CI, mais ne plus l’exposer comme seule option en prod.
- Mettre à jour l’UI et l’API si nécessaire pour gérer les paramètres SMTP.
- Ajouter tests d’envoi SMTP et tests de validation de config.

### 4.6 Agent `frontend-engineer`

Objectif : vérifier que l’UI expose correctement les nouvelles capacités et ne laisse pas l’utilisateur croire à un succès factice.

Tâches :
- Vérifier les vues `Alarms.tsx` et `Backups.tsx` / `VMDetail`.
- S’assurer que les boutons/export ne sont accessibles que si les capacités live sont présentes.
- Mettre à jour les messages d’erreur/état afin que l’utilisateur voie clairement les actions non supportées.
- Exécuter `cd ui && npm run build && npm test` et corriger les regressions.

### 4.7 Agent `qa-engineer`

Objectif : valider la version la plus récente jusqu’à 100 % fonctionnel.

Tâches :
- Exécuter la suite Go dans Docker comme indiqué dans `COORDINATION.md`.
- Exécuter `cd ui && npm run build && npm test`.
- Vérifier la plateforme en live sur `http://localhost:8080/`.
- Valider au moins : inventaire, power operations, console, backup/export, alarm SMTP.
- Produire un rapport de validation avec résultats et captures d’écran/commandes.

### 4.8 Agent `coordination-lead`

Objectif : maintenir ce fichier à jour et vérifier l’état de chaque tâche.

Tâches :
- Actualiser `travaux.md` en fin de journée.
- Faire le relais entre les agents `backend`, `frontend`, `qa`, `security`.
- Surveiller les points bloquants et adresser toute divergence entre documentation et réalité.

### 4.9 Assignations initiales

Chaque agent doit maintenir son statut dans `travaux.md` et reporter ici l’avancement.

- `hyperv-expert` : implémentation et tests de `ExportVM()` live Hyper-V. Objectif = vrai flux VHDX.
- `esxi-expert` : implémentation et tests de `ExportVM()` live ESXi. Objectif = vrai OVF/VMDK HttpNfcLease.
- `xen-expert` : implémentation et tests de `ExportVM()` live Xen. Objectif = vrai XVA/XAPI streaming.
- `kvm-expert` : validation et renforcement de l’export KVM live. Objectif = exporter les disques file-backed et documenter le comportement `ErrUnsupported` pour les autres.
- `alarms-expert` : implémenter un canal SMTP réel dans `server/internal/alarms/alarms.go` tout en conservant un mode stub pour CI.
- `frontend-engineer` : vérifier et corriger l’UI pour n’afficher que les actions réellement supportées, puis relancer `npm run build && npm test`.
- `qa-engineer` : valider la recette complète en local sur `http://localhost:8080/` et sur les flux live de l’hyperviseur.
- `coordination-lead` : suivre chaque tâche, mettre à jour le fichier et ouvrir un ticket de blocage si nécessaire.

## 5. Critères d’acceptation

1. `docker build -t unihv:latest --build-arg VERSION=<tag> .` passe.
2. `cd ui && npm run build && npm test` passe.
3. `CGO_ENABLED=0 go test ./server/...` passe dans Docker.
4. `http://localhost:8080/` est accessible et l’inventaire KVM fonctionne.
5. Les exports Hyper-V/ESXi/Xen ne renvoient plus `ErrUnsupported` en mode live.
6. Le canal email est opérationnel via SMTP réel.
7. Aucune fausse réussite ne doit exister dans le chemin de production.

## 6. Validation continue

- Utiliser les commandes de build/test du `COORDINATION.md`.
- Exécuter des tests live sur WSL/libvirt :
  - `wsl -d Ubuntu -u root -- bash -lc "virsh -c qemu:///system list --all"`
- Vérifier la session Docker Desktop et l’accès `host.docker.internal:16509`.
- Maintenir un registre des bugs réels trouvés et de leur résolution.

## 7. Gouvernance des agents

Les agents sont ordonnés de fonctionner de manière autonome et de se synchroniser toutes les 10 minutes.
Ils doivent :

1. Prendre leurs ordres dans `travaux.md` et dans ce document.
2. Valider chaque modification par des builds/tests et des preuves réelles avant de passer à la suivante.
3. Reporter immédiatement toute demande de validation ou doute dans le même fichier, sans solliciter l’utilisateur pour arbitrage.
4. Ne jamais ajouter de mock sur le chemin de production ; si une action ne peut pas être réalisée, elle doit renvoyer une erreur claire.
5. Respecter la règle : l’utilisateur n’est pas consulté pour des décisions techniques, sauf si un blocage externe le nécessite.

### 7.1 Règles de cadence

- Chaque agent doit se mettre à jour dans `travaux.md` toutes les 10 minutes au moins.
- Le `coordination-lead` se met également à jour toutes les 10 minutes et vérifie l’avancement global.
- Si un agent termine une tâche ou rencontre un blocage, il inscrit le statut, les résultats et l’étape suivante.
- Le `coordination-lead` valide les changements et ferme les tickets internes dans le document.

### 7.2 Autorité du coordination-lead

Le `coordination-lead` a la responsabilité de :

- vérifier et valider les livrables techniques.
- arbitrer les priorités entre agents.
- refuser toute implémentation qui ne respecte pas la règle "pas de faux succès".

Ce fichier fait office de commandement : les agents doivent suivre scrupuleusement les sections 3, 4 et 7.

---

> Note : ce fichier est le plan de travail principal. Les agents doivent l’utiliser comme source unique de vérité et le mettre à jour après chaque tâche majeure.
