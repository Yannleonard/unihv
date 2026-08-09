# Configuration des endpoints conteneurs — UniHV

> **Ré-dérivé depuis le code le 2026-08-09** (plan V1 item 11). Chaque affirmation porte
> son `fichier:ligne`.
>
> **Correction principale** : la révision précédente décrivait un « modèle V1 mono-hôte,
> le multi-host est V2 ». C'est **partiellement dépassé** — l'enrôlement d'endpoints
> distants existe (`api/container_endpoints.go:253-259`, `store` migration
> `0015_container_endpoints_*`). Ce qui reste mono-hôte, c'est le **cache de métriques
> temps réel** (`cache/poller.go:16`, `const HostID = "local"`). Les deux affirmations ne
> sont pas interchangeables. Voir §1.
>
> ⚠️ Ce domaine (**6 905 lignes**) est le seul du produit qui **n'a jamais été audité**
> (risque R6 du plan). Les affirmations ci-dessous sont vérifiées au niveau du fichier et
> de la route ; elles n'ont pas la même profondeur de contrôle que les guides hyperviseur.

---

## 1. Deux modèles coexistent — il faut savoir lequel on utilise

### 1.a Provider local par variable d'environnement (au démarrage)

| Orchestrateur | Activation | ID provider | Capacités |
|---|---|---|---|
| **Docker** | socket monté + `CASTOR_DOCKER_HOST` | `local-docker` | read + write complet |
| **Swarm** | `CASTOR_ENABLE_SWARM=true` (défaut) | `local-swarm` | write (services, scale, secrets, nodes) |
| **Kubernetes** | `CASTOR_KUBECONFIG=<path>` | `local-kube` | write (scale, rollout, HPA, namespaces, PVC, Helm) |

Câblage : `server/cmd/castor/main.go`.

### 1.b Endpoints distants enrôlés dynamiquement (comme les hyperviseurs)

`api/container_endpoints.go` est le jumeau côté conteneurs de `hvconnections.go` : un
endpoint enrôlé (Docker sur TCP+mTLS/SSH, Swarm, ou un cluster Kubernetes via kubeconfig
téléversé) est persisté **credential scellé** (`authz.SealSecret`), un `provider.Provider`
vivant est construit par la factory docker/kube et enregistré dans la registry sous l'id de
l'endpoint. À la suppression, le provider est désenregistré et fermé.
Rechargement au démarrage : `apiServer.LoadContainerEndpoints(rootCtx)`
(`cmd/castor/main.go:265`).

| Méthode | Route | Description |
|---|---|---|
| GET | `/api/v1/container/endpoints` | Liste (jamais de secret — seulement `hasSecret`) |
| POST | `/api/v1/container/endpoints/test` | Test **sans persister** |
| POST | `/api/v1/container/endpoints` | Crée + enregistre le provider |
| DELETE | `/api/v1/container/endpoints/{id}` | Désenregistre + supprime |

> ⚠️ **Un bouton de l'UI appelle une route qui n'existe pas.**
> `ui/src/views/ContainerEndpoints.tsx:125` fait
> `POST /container/endpoints/{id}/test` (test **par ligne**, sur un endpoint déjà
> enregistré). Seul `POST /container/endpoints/test` (test d'un corps non persisté) existe.
> Ce bouton produit un 404. Correction UI en V10.4.

> ⚠️ **Pas de `PUT` / `PATCH` ici non plus.** Faire tourner un certificat client Docker ou
> un kubeconfig impose delete + re-create, donc un changement d'`id` (bloquant B8).

### 1.c Ce qui reste réellement mono-hôte

`cache/poller.go:16` — `const HostID = "local"` : le gestionnaire de snapshots, le broker
d'événements et les goroutines de polling ne couvrent **que l'hôte local**. Les routes
d'inventaire et de mutation sont bien paramétrées par `{hostID}`
(`api/router.go:142,144,159-165`), mais le **temps réel** (stats, events) ne l'est pas.

```mermaid
flowchart TB
    subgraph UniHV
        REG[("provider.Registry — par Provider.ID()")]
        DOCK["dockerProvider"]
        SWARM["swarmProvider (client Docker partagé)"]
        KUBE["kubeProvider (client-go)"]
        HELM["helm.Service — /data/helm, driver secret"]
        POLL["cache.Manager — HostID='local' UNIQUEMENT"]
    end

    SOCK["/var/run/docker.sock"] --> DOCK
    DK["CASTOR_DOCKER_HOST tcp://…:2376"] -.optionnel.-> DOCK
    KC["kubeconfig monté ro"] --> KUBE --> HELM
    EP["POST /container/endpoints<br/>(endpoints distants enrôlés)"] --> REG

    DOCK --> SWARM
    REG --> DOCK & SWARM & KUBE
    POLL -.stats/events temps réel.-> DOCK
```

---

## 2. Docker — local (socket monté)

### Compose — socket lecture seule vs lecture/écriture

```yaml
services:
  unihv:
    volumes:
      # read-only (défaut) : list/inspect/logs/stats OK, pas de mutation
      - /var/run/docker.sock:/var/run/docker.sock:ro
      # POUR LE LIFECYCLE COMPLET (start/stop/restart/remove/exec) → :rw
      # - /var/run/docker.sock:/var/run/docker.sock:rw
    user: "65532:65532"
    group_add:
      - "${DOCKER_GID:-0}"   # getent group docker | cut -d: -f3
```

> ⚠️ **L'accès en écriture au socket Docker équivaut à root sur l'hôte**
> (ADR-CASTOR-003 §7, T1). Le serveur tourne non-root (uid 65532) et l'entrypoint lit le
> groupe du socket avant de droper. Pour un déploiement durci, mettez un
> `docker-socket-proxy` scopé devant et pointez `CASTOR_DOCKER_HOST` dessus.

| Variable | Défaut | Rôle |
|---|---|---|
| `CASTOR_DOCKER_HOST` | `unix:///var/run/docker.sock` | Override (socket-proxy, TCP distant) |
| `DOCKER_GID` | `0` | GID du groupe docker côté hôte |

---

## 3. Docker — distant (TCP + TLS)

```json
// /etc/docker/daemon.json côté daemon distant
{
  "tlsverify": true,
  "tlscacert": "/etc/docker/ca.pem",
  "tlscert":   "/etc/docker/server-cert.pem",
  "tlskey":    "/etc/docker/server-key.pem",
  "hosts":     ["unix:///var/run/docker.sock", "tcp://0.0.0.0:2376"]
}
```

Deux façons de le brancher côté UniHV :

1. **Variable d'environnement** (endpoint unique, résolu au démarrage) :
   `CASTOR_DOCKER_HOST=tcp://docker-remote.lab:2376`, avec les certs client aux
   emplacements standards (`DOCKER_CERT_PATH`) ou montés dans le conteneur ;
2. **Enrôlement** via `POST /api/v1/container/endpoints` (§1.b) — c'est le chemin qui
   permet plusieurs daemons, avec le credential scellé en base.

---

## 4. Docker Swarm

```bash
export CASTOR_ENABLE_SWARM=true   # défaut : activé
```

Le provider Swarm **partage le client Docker** du provider local (pas de second endpoint).
UniHV détecte si le daemon est en mode Swarm.

| Domaine | Primitives | Fichier |
|---|---|---|
| Services | `ServiceCreate`, `Scale`, `UpdateSpec`, `RollingRestart`, `Remove` | `provider/swarm/write.go` |
| Nodes | `NodeUpdateAvailability` (drain/active/pause) | `provider/swarm/write.go` |
| Secrets / Configs | CRUD complet | `provider/swarm/secrets.go` |

`CapReadOnly` n'est **pas** posé pour Swarm (`provider/swarm/swarm.go:57-62`) — les
mutations sont réelles. Le README Castor d'origine disait « Swarm = read-only » : dépassé.

---

## 5. Kubernetes (namespaces, Helm)

### Prérequis

- overlay `deploy/docker-compose.kube.yml` ;
- un **kubeconfig** ; en production, préférez un ServiceAccount scopé plutôt que des
  credentials d'admin ;
- `metrics-server` pour les snapshots de métriques.

```bash
export CASTOR_SECRET_KEY=$(openssl rand -hex 32)
docker compose -f deploy/docker-compose.unihv.yml -f deploy/docker-compose.kube.yml up -d
```

L'overlay monte `${HOME}/.kube/config` en lecture seule et pose
`CASTOR_KUBECONFIG=/home/nonroot/.kube/config`.

> ⚠️ **Le compose contient un bind-mount en dur vers un poste de développement**
> (`C:/Users/yleon/.kube`). À retirer avant toute distribution (plan V11.7).

### Pièges

| Piège | Solution |
|---|---|
| kubeconfig pointant sur `127.0.0.1` (kind/minikube) | le loopback est celui du **conteneur** → utiliser une IP joignable depuis le conteneur, ou host networking |
| Cert/CA référencés **par chemin** | ils doivent exister au même chemin dans le conteneur → préférer des credentials **inline base64** |
| Credentials en clair dans le kubeconfig | monter `~/.kube` entier en `ro`, ou passer par l'enrôlement (§1.b), qui **scelle** le credential |

### Opérations

- Workloads : `ScaleDeployment`, `RolloutRestart`, `DeletePod`, `DeleteDeployment`,
  `ApplyManifest` (`provider/kube/write.go`) ;
- Cluster : HPA CRUD, Namespace CRUD (`provider/kube/cluster.go`) ; Ingress
  (`provider/kube/ingress.go`) ;
- Storage : PVC CRUD (`provider/kube/storage.go`), `SetDeploymentResources`
  (`provider/kube/resources.go`) ;
- **Helm** : `provider/kube/helm/{repo,release,getter,helm}.go` — repos
  (Add/List/Remove/Update/Search) et releases
  (Install/Upgrade/Rollback/Uninstall/List/Get/History/Values). Service construit depuis
  `KubeProvider.RestConfig()` + `/data/helm` ; driver storage **secret**, `MaxHistory=10`,
  `installTimeout=5min`.

> **Streaming** : logs OK (`GetLogs.Stream`), exec OK (SPDY remotecommand).
> **Stats : `ErrUnsupported` inconditionnel** (`provider/kube/kube.go:97-100`, commentaire
> *« unsupported in V1 (metrics-server out of perimeter) »*). Les métriques K8s passent par
> des snapshots `metrics-server` (`provider/kube/metrics.go`), pas par du streaming.

---

## 6. Sécurité conteneurs

### Host-mount guards (`provider/docker/mounts.go`)

Validation stricte des bind mounts à la création/mise à jour :

```go
// ValidateMounts rejette toujours ces chemins hôtes :
alwaysBlockedHostPaths = {
    "/var/run/docker.sock",   // escalade de privilège
    "/", "/etc", "/proc", "/sys", "/boot", "/dev",
    "/usr", "/bin", "/sbin", "/lib", "/lib64",
}
```

- Un bind sur un chemin bloqué → `provider.ErrHostMountDenied` (`provider/provider.go:52-58`),
  mappé en **HTTP 403** ;
- exception réservée à la permission `docker.host_mount.allow` (admin) ;
- appliqué aussi côté stacks et templates (`api/stacks.go`, `api/templates.go`,
  `compose/plan.go`), pas seulement à la création directe.

### Refs d'images

Anti-SSRF sur les refs (`provider.ValidImageRef`). **Aucun scan de vulnérabilités** intégré
(ni Trivy ni Grype) — brancher un registry avec scan natif (Harbor) en amont.

### Self-protection (`provider/docker/self.go`)

- `ResolveSelfContainerID` via `/proc/self/cgroup` ou le hostname ;
- le conteneur UniHV et le volume `/data` ne sont **jamais** supprimables via l'UI, même
  par un admin ;
- les conteneurs labelisés `io.castor.protected="true"` sont également gardés.

### RBAC conteneurs

| Action | Permission | Rôle conseillé |
|---|---|---|
| list/inspect/logs/stats | `docker.container.read` / `.logs` / `.stats` | viewer |
| start/stop/restart/remove | `docker.container.*` | operator |
| pull/delete image | `docker.image.*` | operator |
| network/volume delete | `docker.network.*` / `docker.volume.*` | operator |
| exception host-mount | `docker.host_mount.allow` | admin |

> ⚠️ **Deux permissions du catalogue n'ont aucune route** : `docker.container.pause` et
> `docker.container.unpause` (`api/permissions.go:131`, `store/seed.go:132`). Elles sont
> attribuables dans l'UI des rôles et ne gardent rien. Retrait prévu en V1.9, avec un test
> qui échoue si une entrée du catalogue n'est référencée par aucun `RequirePermission`.

---

## 7. Chaîne de mutation

Toute mutation conteneur passe par la chaîne **immuable** :
`AuditWrap` (outermost) → `RequireAAL` → `RequirePermission` → handler → `GuardDestructive`
→ provider.

```mermaid
sequenceDiagram
    participant U as Operator
    participant MW as Middleware
    participant H as Handler
    participant P as Provider
    participant D as Docker/K8s

    U->>MW: POST /hosts/local/workloads/{id}/restart
    MW->>MW: AuditWrap("docker.container.restart") — 1 ligne même si refus
    MW->>MW: RequireAAL (2FA si activée)
    MW->>MW: RequirePermission("docker.container.restart", host:local)
    MW->>H: handler
    H->>H: GuardDestructive (self-protection)
    H->>P: Restart(ctx, id)
    P->>D: ContainerRestart
    D-->>P: ok
    P-->>H: nil
    H-->>U: 200
```

> ⚠️ **`RequireAAL` a un trou connu, mais côté VM** : `POST /vm/bulk`
> (`api/router.go:116`) n'en a pas. Les routes conteneurs, elles, sont conformes. Voir
> `ARCHITECTURE-GLOBALE.md` §4.

---

## 8. Troubleshooting

| Symptôme | Cause | Résolution |
|---|---|---|
| `Cannot connect to the Docker daemon` | socket non monté / GID manquant | vérifier `volumes` + `DOCKER_GID` |
| Mutations Docker 403 | socket monté `:ro` | passer à `:rw` (avec la réserve sécurité §2) |
| `kubeconfig has no cluster context` | chemin incorrect / creds par chemin | kubeconfig self-contained, creds inline |
| Loopback `127.0.0.1` | kind/minikube vu depuis le conteneur | URL kube-apiserver joignable depuis le conteneur |
| `ErrHostMountDenied` | bind sur un chemin bloqué | exception admin `docker.host_mount.allow` |
| Helm release non listée | driver mismatch | UniHV force le driver `secret` ; vérifier le namespace |
| Stats K8s indisponibles | `ErrUnsupported` **par conception** | utiliser les snapshots `metrics-server` |
| Bouton « Test » d'une ligne d'endpoint → 404 | la route par id n'existe pas | **défaut UI connu** (§1.b) ; utiliser le test au moment de la création |
| Un endpoint distant n'apparaît pas dans les stats temps réel | le poller ne couvre que `HostID = "local"` | limite connue (§1.c) |

---

## Références code

- Contrat Provider : `server/internal/provider/provider.go`
- Registry : `server/internal/provider/registry.go`
- Endpoints distants : `server/internal/api/container_endpoints.go:253-259`,
  `server/internal/provider/container_endpoint.go`
- Câblage local : `server/cmd/castor/main.go` (endpoints : `:265`)
- Docker : `server/internal/provider/docker/` (mounts : `mounts.go` · self : `self.go`)
- Swarm : `server/internal/provider/swarm/{swarm,write,secrets,extra}.go`
- Kubernetes : `server/internal/provider/kube/{kube,write,cluster,storage,metrics,resources,ingress,exec}.go`
- Helm : `server/internal/provider/kube/helm/{repo,release,getter,helm}.go`
- Cache temps réel : `server/internal/cache/poller.go:16`
- Routes workloads : `server/internal/api/router.go:142-165`
