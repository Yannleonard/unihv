# Runbook — Agent Windows Hyper-V mTLS

## État

Fondation implémentée : gateway TLS 1.3/mTLS, enrôlement par CSR, service Windows natif, inventaire WMI réel et opérations power via RPC strict. L'export VHDX reste à compléter avant de considérer toute la matrice Hyper-V terminée.

## Préparation Azure sûre

1. Ne pas créer de règle NSG entrante pour 5985, 5986, 135, 445 ou les ports RPC dynamiques.
2. Installer un VPN privé entre l'hôte Azure et la machine UniHV.
3. Autoriser en sortie TCP 9443 uniquement vers l'adresse VPN du gateway UniHV.
4. Conserver RDP derrière Azure Bastion, JIT ou une restriction d'IP stricte ; RDP n'est pas utilisé par l'agent.
5. Activer Hyper-V et vérifier localement que `root\virtualization\v2` est disponible.

## Prérequis Windows

- Windows Server 2022 à jour ;
- rôle Hyper-V installé ;
- PowerShell 5.1 ou supérieur ;
- droits administrateur pour installer le service ;
- horloge synchronisée ;
- répertoire `%ProgramData%\UniHV\Agent` protégé par ACL ;
- VM de recette dédiée, arrêtée, sans donnée importante, pour l'export VHDX.

## Construction locale

```text
./build.ps1 agent
```

Le binaire est produit dans `dist/UniHV-HyperV-Agent.exe` (répertoire ignoré par Git).

## Activation du gateway

Définir seulement après mise en place du VPN :

```text
UNIHV_AGENT_GATEWAY_ADDR=:9443
UNIHV_AGENT_GATEWAY_PUBLIC_URL=https://<adresse-vpn-unihv>:9443
UNIHV_AGENT_GATEWAY_BIND_IP=<adresse-vpn-unihv>
```

Le PKI interne est créé sous `/data/agent-pki`. Le port publié par Compose reste lié à `127.0.0.1` tant que `UNIHV_AGENT_GATEWAY_BIND_IP` n'est pas explicitement défini.

## Enrôlement Windows

1. Ouvrir **Connections → Secure Hyper-V agents** dans UniHV.
2. Créer un enrôlement et transférer le fichier JSON téléchargé vers Windows par un canal sûr.
3. Dans une console administrateur :

```text
UniHV-HyperV-Agent.exe enroll <fichier-enrolement.json>
UniHV-HyperV-Agent.exe install
```

L'agent génère sa clé privée ECDSA P-256 localement, soumet uniquement un CSR, protège `%ProgramData%\UniHV\Agent` par ACL SYSTEM/Administrateurs, puis supprime le fichier d'enrôlement. Le serveur ne conserve que le hash SHA-256 du jeton à usage unique.

## Contrôles après installation

- Service `UniHV Hyper-V Agent` en `Running` et démarrage automatique différé ;
- aucune écoute réseau ajoutée sur Windows ;
- connexion TCP sortante vers le gateway seulement ;
- certificat client présent, non expiré et associé à l'identifiant de l'agent ;
- agent `connected` dans UniHV avec heartbeat récent ;
- inventaire identique à `Get-VM`/WMI local ;
- opération power réversible sur une VM de recette ;
- export d'une VM arrêtée, SHA-256 identique et VHDX reconnu ;
- révocation testée en fin de recette puis nouvel enrôlement.

## Retour arrière

1. Révoquer l'agent dans UniHV.
2. Arrêter et supprimer le service Windows.
3. Supprimer `%ProgramData%\UniHV\Agent` après sauvegarde des seuls logs nécessaires.
4. Supprimer la règle de sortie firewall dédiée.
5. Confirmer qu'aucun certificat client de l'agent ne subsiste dans le magasin machine.

## Interdictions

- ne jamais utiliser `AllowUnencrypted=true` ;
- ne jamais activer WinRM Basic sur Internet ;
- ne jamais désactiver la validation du certificat du gateway ;
- ne jamais transmettre une clé privée client au serveur ;
- ne jamais exposer une méthode RPC PowerShell arbitraire ;
- ne jamais déclarer un export réussi avant vérification de taille, SHA-256 et format.
