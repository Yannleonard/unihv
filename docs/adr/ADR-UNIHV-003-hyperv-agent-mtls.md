# ADR-UNIHV-003 — Agent Windows Hyper-V sortant avec mTLS

- **Statut** : accepté
- **Date** : 2026-08-06
- **Décision** : remplacer l'administration Hyper-V distante exposée par un agent Windows sortant, authentifié mutuellement par certificats.

## Contexte

UniHV s'exécute actuellement dans un conteneur Linux. Le transport Hyper-V distant existant utilise WinRM (5985/5986). Il permet l'inventaire et les opérations PowerShell/CIM, mais impose d'exposer un service d'administration Windows et ne fournit pas un canal adapté au streaming fiable des VHDX.

Le serveur Hyper-V cible peut être hébergé sur Azure. Ouvrir WinRM ou DCOM sur Internet augmenterait inutilement la surface d'attaque. L'agent doit donc initier la connexion vers UniHV et ne doit écouter sur aucun port entrant.

## Décision

### Topologie

```mermaid
flowchart LR
    A[Service Windows UniHV Agent] -->|TLS 1.3 sortant| V[VPN privé]
    V -->|mTLS WebSocket 443 ou 9443| U[UniHV Agent Gateway]
    A --> W[WMI/CIM local Hyper-V]
    A --> D[VHDX locaux]
    U --> P[Provider Hyper-V]
    P --> B[Backup / Migration / UI]
```

- L'agent Windows initie et maintient une connexion WebSocket mTLS vers UniHV.
- Aucun port WinRM, DCOM, SMB ou agent n'est exposé en entrée sur l'hôte Windows.
- Le premier déploiement local passe par un VPN privé entre le poste UniHV et Azure. Le gateway agent n'est pas publié directement sur Internet.
- Le transport WinRM reste uniquement un fallback explicite de diagnostic ; il n'est pas le chemin de production recommandé.

### Identité et enrôlement

1. Un administrateur crée dans UniHV un jeton d'enrôlement à usage unique, aléatoire, valable 10 minutes.
2. L'agent génère localement une clé ECDSA P-256 non exportable lorsque le magasin Windows le permet, puis envoie uniquement une CSR.
3. UniHV signe un certificat client court (30 jours) contenant l'identifiant immuable de l'agent dans le SAN URI.
4. Après délivrance, le jeton est invalidé atomiquement et n'est jamais réutilisable.
5. Le certificat est renouvelé automatiquement avant expiration à travers la connexion mTLS existante.
6. La révocation côté UniHV coupe immédiatement la session et interdit toute reconnexion.

Aucune clé privée client n'est générée ou stockée côté serveur.

### Sécurité du transport

- TLS 1.3 minimum ; TLS 1.2 désactivé si l'environnement le permet.
- Vérification mutuelle obligatoire : CA serveur épinglée par l'agent et CA agent vérifiée par UniHV.
- Pas de mode `insecure`, pas de certificat autosigné accepté implicitement en production.
- Limites strictes de taille, délais, keepalive et nombre de commandes concurrentes.
- Nonces de commande, identifiants uniques et protection contre le rejeu.
- Journal d'audit pour enrôlement, connexion, commande, export, rotation et révocation.

### Contrat RPC

Le protocole est versionné et limité à une liste blanche. Il n'expose jamais un shell PowerShell générique.

Version initiale :

- `agent.hello`, `agent.heartbeat`, `agent.capabilities` ;
- `hyperv.health`, `hyperv.inventory`, `hyperv.metrics` ;
- `hyperv.power`, `hyperv.snapshot`, `hyperv.snapshot.delete` ;
- `hyperv.network.list`, `hyperv.storage.list` ;
- `hyperv.export.prepare`, `hyperv.export.chunk`, `hyperv.export.complete`, `hyperv.export.abort`.

Chaque commande porte une échéance, un identifiant de corrélation et une cible explicite. Les opérations mutantes sont vérifiées après exécution contre l'état WMI réel avant de retourner un succès.

### Export VHDX

- L'agent résout les disques par WMI local, jamais à partir d'un chemin fourni arbitrairement par le serveur.
- Pour une VM arrêtée, il ouvre le VHDX en lecture seule et le transmet par blocs bornés.
- Pour une VM en cours d'exécution, il utilise un mécanisme Hyper-V cohérent (checkpoint de production/export) ou retourne une erreur explicite si indisponible.
- SHA-256 est calculé pendant le transfert côté agent et côté serveur ; les deux valeurs doivent correspondre avant de finaliser le backup.
- Un transfert interrompu reste `failed`/`aborted`, jamais `completed`.
- Les fichiers temporaires et checkpoints sont supprimés dans un bloc de compensation vérifié.

### Service Windows

- Binaire Go signé, installé comme véritable service Windows sans NSSM.
- Compte par défaut : `LocalSystem` pour l'accès WMI/VHDX local, avec ACL dédiées sur le répertoire de configuration ; gMSA recommandé en domaine.
- Configuration et certificats sous `%ProgramData%\UniHV\Agent` avec ACL `SYSTEM` et `Administrators` uniquement.
- Logs dans Windows Event Log, sans secret ni contenu des disques.
- Mise à jour automatique exclue de la première version ; les mises à jour seront signées et explicites.

## Déploiement réseau retenu pour Azure

Pour la recette locale :

- VPN privé entre l'hôte Azure et la machine qui exécute UniHV ;
- agent Azure → adresse VPN UniHV, TCP 9443 sortant ;
- aucune règle NSG entrante 5985/5986 ;
- aucune règle entrante spécifique à l'agent ;
- règle du pare-feu Windows autorisant uniquement la sortie vers l'adresse VPN/port du gateway.

En production, le gateway pourra être publié derrière un frontal TLS dédié sur 443, tout en conservant le mTLS de bout en bout.

## Conséquences

### Positives

- Suppression de WinRM/DCOM exposés ;
- fonctionnement derrière NAT ;
- streaming VHDX réel et vérifiable ;
- identité de machine révocable ;
- opérations locales WMI plus fiables et plus rapides.

### Contraintes

- PKI interne et rotation à maintenir ;
- nouveau service Windows à construire, signer et mettre à jour ;
- gateway agent distinct à superviser ;
- nécessité d'un chemin réseau sortant de l'hôte Azure vers UniHV.

## Critères d'acceptation

1. L'hôte Windows n'a aucun port WinRM/DCOM/agent ouvert depuis Internet.
2. Une connexion sans certificat client valide est rejetée avant HTTP/WebSocket.
3. Un jeton d'enrôlement ne fonctionne qu'une fois et expire.
4. L'agent apparaît `connected` uniquement après heartbeat mTLS authentifié.
5. Une perte de connexion bascule l'agent et le provider en `disconnected`.
6. Inventaire et cycle power réels sont vérifiés contre WMI.
7. Un VHDX réel est transféré avec SHA-256 identique et format validé.
8. Toute erreur de transfert produit un statut explicite et aucun faux succès.
9. La révocation coupe une session active et bloque la reconnexion.
10. Aucun secret ni clé privée n'apparaît dans les logs ou l'API.
