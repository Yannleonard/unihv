# Guides UniHV — index

Documentation utilisateur et d'architecture pour **UniHV**, la plateforme unifiée de
gestion **VM + conteneurs** (module Go `github.com/gtek-it/castor`).

> **Ces cinq guides ont été ré-dérivés depuis le code le 2026-08-09** (plan V1 item 11,
> `../PLAN-LIVRAISON-2026-08-09.md:258`). Chaque affirmation d'état porte son
> `fichier:ligne`. Une révision antérieure décrivait des capacités qui n'existaient dans
> aucun provider ; les rétractations sont listées en tête de chaque guide.

## Comment lire l'état d'une capacité

| Marqueur | Sens |
|---|---|
| ✅ | l'API native est appelée et sa post-condition vérifiée — la citation est le code |
| ⚠️ | un chemin réel existe mais ne couvre pas la surface annoncée ; la restriction est nommée |
| 🛑 **refus** | retourne délibérément une erreur explicite (`ErrUnsupported`) au lieu de fabriquer un succès. **C'est un état livré**, l'affordance est grisée avec sa raison |
| ❌ | aucun code, et rien n'est annoncé non plus |

**Niveau de preuve.** La distinction a déjà coûté cher à ce projet, elle est donc portée
explicitement : `sim` (simulateur en mémoire), `vcsim` (client govmomi réel sur vCenter
factice), `libvirt` (démon réel), **`hôte réel`**, `aucune`.
**Aucune capacité de ce produit ne porte aujourd'hui le niveau `hôte réel`.**

## 📚 Guides

| # | Guide | Contenu |
|:-:|---|---|
| 1 | [Configuration des hyperviseurs](./CONFIGURATION-HYPERVISEURS.md) | Table « qui peut quoi » par provider, connexion des 4 familles, **les 3 transports Hyper-V** (agent mTLS, WinRM distant, COM local), limites réelles du transport KVM (**ni TLS ni SASL**), matrices de capacités live exactes, troubleshooting. |
| 2 | [Configuration du stockage](./CONFIGURATION-STOCKAGE.md) | Quelle cible de sauvegarde utiliser (**S3/Azure/local oui, NFS/SMB non — bloquant B11**), backends SAN/NAS comme pools libvirt, object stores, chiffrement obligatoire + SHA-256 des artefacts, formats disque. |
| 3 | [Configuration des clusters](./CONFIGURATION-CLUSTERS.md) | Résumé exécutable des capacités cluster (**failover = ESXi seul, maintenance = KVM seul**), lecture HA/DRS, failover manuel, placement DRS, mode maintenance, ce qui n'est **pas** automatisé. |
| 4 | [Configuration des conteneurs](./CONFIGURATION-CONTENEURS.md) | Endpoints Docker locaux **et distants enrôlés**, Swarm, Kubernetes + Helm, host-mount guards, anti-SSRF, self-protection, ce qui reste réellement mono-hôte. |
| 5 | [Architecture globale](./ARCHITECTURE-GLOBALE.md) | Vue d'ensemble, stack, **V2V (refus)**, RBAC et ses trois trous ouverts, **flux de backup (chiffrement obligatoire, restore refusé)**, réplication (refus), ports, sécurité, build et CI. |

## 🗺️ Parcours conseillés

- **Opérateur qui démarre** : `ARCHITECTURE-GLOBALE` §1–2 → `CONFIGURATION-HYPERVISEURS` §0
  (la table « qui peut quoi ») → `CONFIGURATION-CONTENEURS`.
- **Administrateur stockage / sauvegarde** : `CONFIGURATION-STOCKAGE` §0 (choix de la
  cible) → `ARCHITECTURE-GLOBALE` §5 (pipeline et prérequis de la clé de chiffrement).
- **Architecte HA / DR** : `CONFIGURATION-CLUSTERS` §0 → `ARCHITECTURE-GLOBALE` §6
  (réplication) — **et lire les refus avant de concevoir un plan de reprise.**
- **Avant un engagement client** : `../VM-FEATURE-GAPS.md` et
  `../COMPETITIVE-GAP-ANALYSIS.md`, qui portent l'inventaire complet des écarts.

## ⚠️ À connaître avant tout déploiement

Ces points sont documentés en détail dans les guides ; ils sont rappelés ici parce qu'ils
changent une décision d'exploitation.

| Sujet | État | Où |
|---|---|---|
| **V2V, restore de sauvegarde, réplication** | 🛑 les trois **refusent** : aucun provider n'a de seam d'import de disque | `ARCHITECTURE-GLOBALE` §3, §5, §6 |
| **Clé de chiffrement de sauvegarde** | obligatoire, et **pas encore câblée** au démarrage : tout backup échoue tant que le réglage n'est pas lu | `ARCHITECTURE-GLOBALE` §5 |
| **Backend NFS/SMB comme cible de sauvegarde** | écrit dans le conteneur, pas sur le NAS | `CONFIGURATION-STOCKAGE` §0, §2 |
| **TOTP** | collecté mais **non appliqué** : la session est authentifiée avant l'étape TOTP | `ARCHITECTURE-GLOBALE` §4 |
| **`POST /vm/bulk`** | sans `RequireAAL` — contournement d'élévation de privilège | `ARCHITECTURE-GLOBALE` §4 |
| **Certificat de l'agent Hyper-V** | TTL 30 j, **aucun code de renouvellement** ; le ré-enrôlement change l'`agent_id` | `CONFIGURATION-HYPERVISEURS` §6.1 |
| **Aucune ressource à credentials n'est modifiable** | pas de `PUT` ; rien ne se reconnecte tout seul | `CONFIGURATION-HYPERVISEURS` §3 |
| **`/healthz` renvoie 200 avec une base morte** | c'est l'endpoint du `HEALTHCHECK` du conteneur | `ARCHITECTURE-GLOBALE` §8 |
| **Un échec de lecture d'inventaire = liste vide en 200** | et l'UI ne sait pas afficher une erreur de liste | `CONFIGURATION-HYPERVISEURS` §9 |
| **Runbook d'installation faux** | mauvais dépôt, mauvais compose, sauvegarde qui **brique les agents enrôlés** | `../runbooks/install.md` — **à corriger avant usage** |
| **Console** | KVM et Hyper-V uniquement ; **rien sur ESXi ni Xen** | `CONFIGURATION-HYPERVISEURS` §0 |
| **Alarmes mémoire** | ne se déclenchent jamais au-dessus d'un seuil, et se déclenchent partout en dessous | `CONFIGURATION-CLUSTERS` §11 |

## 🔗 Documentation connexe

- **Audit et plan de livraison** : [`../PLAN-LIVRAISON-2026-08-09.md`](../PLAN-LIVRAISON-2026-08-09.md)
  — la référence pour l'ordonnancement des vagues V0 à V11
- Écarts fonctionnels détaillés : [`../VM-FEATURE-GAPS.md`](../VM-FEATURE-GAPS.md)
- Analyse concurrentielle : [`../COMPETITIVE-GAP-ANALYSIS.md`](../COMPETITIVE-GAP-ANALYSIS.md)
- ADR : [`../adr/`](../adr/) · Décisions : [`../DECISIONS.md`](../DECISIONS.md) (D-003 store)
- Runbooks : [`../runbooks/`](../runbooks/) (`install.md` ⚠️, `security.md`,
  `hyperv-agent-mtls.md`)

## 📌 Conventions

- Schémas en **Mermaid** ; endpoints au format réel (`/api/v1/…`) avec la permission et
  l'AAL **relus dans le routeur**, pas reconstitués ;
- références code en chemins relatifs depuis la racine `unihv/`, avec le numéro de ligne
  quand l'affirmation en dépend ;
- rédigés en **français** ;
- **règle d'écriture** : une capacité ne peut être décrite comme existante que si la
  citation pointe le code qui l'exécute. Un guide qui surestime relève de la même classe de
  défaut qu'un bit de capacité qui surestime.

---

*UniHV — Gérer · Déployer · Orchestrer. Édité par LEONARD-IT/GTEK-IT · Apache-2.0.*
